terraform {
  required_version = ">= 1.9"

  required_providers {
    aws       = { source = "hashicorp/aws", version = "~> 6.0" }
    cloudinit = { source = "hashicorp/cloudinit", version = "~> 2.3" }
    random    = { source = "hashicorp/random", version = "~> 3.6" }
    tls       = { source = "hashicorp/tls", version = "~> 4.0" }
  }

  # shortcut: local state (it holds every secret, so it is gitignored); move to an
  # S3 backend with locking once a second person runs terraform.
}

provider "aws" {
  region = var.region
  default_tags {
    tags = { Project = "smartdrive" }
  }
}

data "aws_caller_identity" "current" {}

locals {
  ssm_prefix = "/smartdrive"
  site_url   = "https://${var.domain_name}"
  ghcr_owner = lower(var.ghcr_owner)
}
