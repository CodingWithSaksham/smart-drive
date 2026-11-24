# One instance role per tier. The SDKs in every service fall back to the default
# credential chain, so the containers use these through IMDS (hop limit 2).

locals {
  tiers = toset(["app", "face"])

  # Which queues each tier produces to and which it consumes. The face api sends
  # a scan request to the job queue when a user registers.
  queue_roles = {
    app  = { send = ["job"], consume = "results" }
    face = { send = ["job", "results"], consume = "job" }
  }
}

data "aws_iam_policy_document" "ec2_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ec2.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "tier" {
  for_each           = local.tiers
  name               = "smartdrive-${each.key}"
  assume_role_policy = data.aws_iam_policy_document.ec2_assume.json
}

# Session Manager instead of SSH.
resource "aws_iam_role_policy_attachment" "ssm_core" {
  for_each   = local.tiers
  role       = aws_iam_role.tier[each.key].name
  policy_arn = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

data "aws_iam_policy_document" "tier" {
  for_each = local.tiers

  statement {
    actions   = ["sqs:SendMessage"]
    resources = [for q in local.queue_roles[each.key].send : aws_sqs_queue.main[q].arn]
  }
  statement {
    actions = [
      "sqs:ReceiveMessage",
      "sqs:DeleteMessage",
      "sqs:ChangeMessageVisibility",
    ]
    resources = [aws_sqs_queue.main[local.queue_roles[each.key].consume].arn]
  }
  statement {
    # Consumers read the queue's RedrivePolicy for the dead-letter limit.
    actions   = ["sqs:GetQueueAttributes", "sqs:GetQueueUrl"]
    resources = [for q in aws_sqs_queue.main : q.arn]
  }
  statement {
    actions = ["ssm:GetParameter"]
    resources = [
      "arn:aws:ssm:${var.region}:${data.aws_caller_identity.current.account_id}:parameter${local.ssm_prefix}/${each.key}/*",
      "arn:aws:ssm:${var.region}:${data.aws_caller_identity.current.account_id}:parameter${local.ssm_prefix}/shared/*",
    ]
  }
  statement {
    actions   = ["kms:Decrypt"]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "kms:ViaService"
      values   = ["ssm.${var.region}.amazonaws.com"]
    }
  }
}

resource "aws_iam_role_policy" "tier" {
  for_each = local.tiers
  name     = "smartdrive-${each.key}"
  role     = aws_iam_role.tier[each.key].id
  policy   = data.aws_iam_policy_document.tier[each.key].json
}

resource "aws_iam_instance_profile" "tier" {
  for_each = local.tiers
  name     = "smartdrive-${each.key}"
  role     = aws_iam_role.tier[each.key].name
}
