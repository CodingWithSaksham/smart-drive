# Two auto scaling groups, one launch template each. Instances are cattle: all
# configuration arrives through user-data (files) and SSM (secrets), and a change
# to either (image_tag, a secret, a new AMI, the compose file) rolls the group.

locals {
  al2023_ami = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"
  # face_gpu only: NVIDIA driver, Docker and nvidia-container-toolkit preinstalled.
  gpu_ami = "/aws/service/deeplearning/ami/x86_64/base-oss-nvidia-driver-gpu-ubuntu-22.04/latest/ami-id"
}

data "aws_ssm_parameter" "ami" {
  for_each = {
    app  = local.al2023_ami
    face = var.face_gpu ? local.gpu_ami : local.al2023_ami
  }
  name = each.value
}

data "aws_ami" "tier" {
  for_each = data.aws_ssm_parameter.ami
  owners   = ["amazon"]
  filter {
    name   = "image-id"
    values = [nonsensitive(each.value.value)]
  }
}

locals {
  tier = {
    app = {
      instance_type = var.app_instance_type
      min           = var.app_min
      max           = var.app_max
      disk_gb       = 30
      grace         = 300
    }
    face = {
      instance_type = coalesce(var.face_instance_type, var.face_gpu ? "g4dn.xlarge" : "c7i.large")
      min           = var.face_min
      max           = var.face_max
      disk_gb       = var.face_gpu ? 150 : 30  # the CUDA image is several GB
      grace         = var.face_gpu ? 900 : 600 # pulling the image and loading the model on a cold instance
    }
  }
  face_image = var.face_gpu ? "sat-drive-face-recognition-gpu" : "sat-drive-face-recognition"
}

locals {
  # A hash reveals nothing, so it can leave the sensitive values it is made of.
  config_hash = {
    for t in keys(local.tier) : t => nonsensitive(sha256(jsonencode([
      for k, v in local.parameters : v if startswith(k, "${t}/") || startswith(k, "shared/")
    ])))
  }
}

data "cloudinit_config" "tier" {
  for_each      = local.tier
  gzip          = true
  base64_encode = true

  part {
    content_type = "text/cloud-config"
    content = "#cloud-config\n${yamlencode({
      write_files = [
        {
          path    = "/opt/smartdrive/docker-compose.prod.yml"
          content = file("${path.module}/../../docker-compose.prod.yml")
        },
        {
          path    = "/opt/smartdrive/Caddyfile"
          content = file("${path.module}/../../caddy/Caddyfile")
        },
        {
          path        = "/opt/smartdrive/.env"
          permissions = "0600"
          content     = "IMAGE_TAG=${var.image_tag}\nGHCR_OWNER=${local.ghcr_owner}\nFACE_IMAGE=${local.face_image}\nTRUSTED_PROXY_RANGES=${var.vpc_cidr}\n"
        },
        {
          path    = "/opt/smartdrive/docker-compose.gpu.yml"
          content = file("${path.module}/../../docker-compose.gpu.yml")
        },
        {
          path = "/opt/smartdrive/boot.env"
          # CONFIG_HASH is never read: it changes the launch template whenever a
          # parameter this tier boots from changes, so the group rolls onto it.
          content = "TIER=${each.key}\nAWS_REGION=${var.region}\nSSM_PREFIX=${local.ssm_prefix}\nCOMPOSE_VERSION=v5.7.1\nFACE_GPU=${var.face_gpu}\nCONFIG_HASH=${local.config_hash[each.key]}\n"
        },
      ]
    })}"
  }

  part {
    content_type = "text/x-shellscript"
    content      = file("${path.module}/templates/boot.sh")
  }
}

resource "aws_launch_template" "tier" {
  for_each      = local.tier
  name_prefix   = "smartdrive-${each.key}-"
  image_id      = data.aws_ami.tier[each.key].id
  instance_type = each.value.instance_type
  user_data     = data.cloudinit_config.tier[each.key].rendered

  vpc_security_group_ids = [aws_security_group.tier[each.key].id]

  iam_instance_profile {
    arn = aws_iam_instance_profile.tier[each.key].arn
  }

  # IMDSv2 only; hop limit 2 so containers (one bridge hop away) reach the role.
  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 2
  }

  block_device_mappings {
    device_name = data.aws_ami.tier[each.key].root_device_name
    ebs {
      volume_size = each.value.disk_gb
      volume_type = "gp3"
      encrypted   = true
    }
  }

  tag_specifications {
    resource_type = "instance"
    tags          = { Name = "smartdrive-${each.key}" }
  }

  # The secrets must exist before the first instance asks for them.
  depends_on = [aws_ssm_parameter.boot]
}

resource "aws_autoscaling_group" "tier" {
  for_each                  = local.tier
  name                      = "smartdrive-${each.key}"
  min_size                  = each.value.min
  max_size                  = each.value.max
  vpc_zone_identifier       = aws_subnet.public[*].id
  target_group_arns         = [aws_lb_target_group.tier[each.key].arn]
  health_check_type         = "ELB"
  health_check_grace_period = each.value.grace
  enabled_metrics           = ["GroupInServiceInstances"]

  launch_template {
    id      = aws_launch_template.tier[each.key].id
    version = aws_launch_template.tier[each.key].latest_version
  }

  # A new launch template version rolls the group, starting each replacement
  # before stopping the old one, so a min-1 group never drops to zero.
  instance_refresh {
    strategy = "Rolling"
    preferences {
      min_healthy_percentage = 100
      max_healthy_percentage = 200
      instance_warmup        = each.value.grace
    }
  }

  lifecycle {
    # Scaling policies own the running count.
    ignore_changes = [desired_capacity]
  }
}

resource "aws_autoscaling_policy" "app_cpu" {
  name                   = "smartdrive-app-cpu"
  autoscaling_group_name = aws_autoscaling_group.tier["app"].name
  policy_type            = "TargetTrackingScaling"

  target_tracking_configuration {
    predefined_metric_specification {
      predefined_metric_type = "ASGAverageCPUUtilization"
    }
    target_value = 60
  }
}

# AWS's recommended SQS pattern: backlog per instance, as metric math, no custom metric.
resource "aws_autoscaling_policy" "face_backlog" {
  name                   = "smartdrive-face-backlog"
  autoscaling_group_name = aws_autoscaling_group.tier["face"].name
  policy_type            = "TargetTrackingScaling"

  target_tracking_configuration {
    target_value = var.face_backlog_per_instance

    customized_metric_specification {
      metrics {
        id          = "visible"
        return_data = false
        metric_stat {
          stat = "Sum"
          metric {
            namespace   = "AWS/SQS"
            metric_name = "ApproximateNumberOfMessagesVisible"
            dimensions {
              name  = "QueueName"
              value = aws_sqs_queue.main["job"].name
            }
          }
        }
      }
      metrics {
        id          = "instances"
        return_data = false
        metric_stat {
          stat = "Average"
          metric {
            namespace   = "AWS/AutoScaling"
            metric_name = "GroupInServiceInstances"
            dimensions {
              name  = "AutoScalingGroupName"
              value = aws_autoscaling_group.tier["face"].name
            }
          }
        }
      }
      metrics {
        id          = "backlog"
        label       = "Job backlog per face instance"
        expression  = "visible / instances"
        return_data = true
      }
    }
  }
}
