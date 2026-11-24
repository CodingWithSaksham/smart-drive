# Everything an instance needs at boot, as SecureStrings under /smartdrive:
#   app/env, app/jwt_private_key, app/jwt_public_key   (app role only)
#   face/env                                           (face role only)
#   shared/ghcr_user, shared/ghcr_token                (both)

# One signing keypair for every auth-service instance: the JWKS `kid` is derived
# from the public key, so instances must agree. PKCS#8, the form
# services/auth-service/README.md generates with `openssl genpkey`.
resource "tls_private_key" "jwt" {
  algorithm = "RSA"
  rsa_bits  = 2048
}

locals {
  env_vars = {
    region                   = var.region
    site_url                 = local.site_url
    db_host                  = aws_db_instance.main.address
    db_name                  = aws_db_instance.main.db_name
    db_user                  = aws_db_instance.main.username
    db_password              = random_password.db.result
    redis_host               = aws_elasticache_replication_group.main.primary_endpoint_address
    job_queue_url            = aws_sqs_queue.main["job"].url
    results_queue_url        = aws_sqs_queue.main["results"].url
    google_client_id         = var.google_client_id
    google_client_secret     = var.google_client_secret
    smtp_host                = var.smtp_host
    smtp_port                = var.smtp_port
    smtp_user                = var.smtp_user
    smtp_password            = var.smtp_password
    from_email               = var.from_email
    b2_endpoint_url          = var.b2_endpoint_url
    b2_region                = var.b2_region
    b2_bucket                = var.b2_bucket
    b2_access_key_id         = var.b2_access_key_id
    b2_secret_access_key     = var.b2_secret_access_key
    match_max_distance       = var.match_max_distance
    retroactive_max_distance = var.retroactive_max_distance
  }

  parameters = {
    "app/env"             = templatefile("${path.module}/templates/app.env.tftpl", local.env_vars)
    "face/env"            = templatefile("${path.module}/templates/face.env.tftpl", merge(local.env_vars, { face_gpu = var.face_gpu }))
    "app/jwt_private_key" = tls_private_key.jwt.private_key_pem_pkcs8
    "app/jwt_public_key"  = tls_private_key.jwt.public_key_pem
    "shared/ghcr_user"    = var.ghcr_user
    "shared/ghcr_token"   = var.ghcr_token
  }
}

resource "aws_ssm_parameter" "boot" {
  # The keys are not secret, only the values are; nonsensitive() lets for_each use them.
  for_each = nonsensitive(toset(keys(local.parameters)))
  name     = "${local.ssm_prefix}/${each.key}"
  type     = "SecureString"
  value    = local.parameters[each.key]
}
