variable "region" {
  type    = string
  default = "us-east-1"
}

variable "domain_name" {
  description = "The site's hostname, e.g. smartdrive.codingwithsaksham.me. Terraform creates its Route 53 zone; the parent domain delegates it with NS records."
  type        = string
}

variable "vpc_cidr" {
  type    = string
  default = "10.20.0.0/16"
}

# --- Images -------------------------------------------------------------

variable "ghcr_owner" {
  description = "GitHub owner the images are pushed under (ghcr.io/<owner>/sat-drive-*)."
  type        = string
  default     = "deus0301"
}

variable "image_tag" {
  description = "Image tag to run. Changing it rolls both groups (instance refresh). Use a commit SHA for a pinned deploy."
  type        = string
  default     = "latest"
}

variable "ghcr_user" {
  type = string
}

variable "ghcr_token" {
  description = "GitHub PAT with read:packages, so instances can pull the private images."
  type        = string
  sensitive   = true
}

# --- Sizes --------------------------------------------------------------

variable "app_instance_type" {
  type    = string
  default = "t3.small"
}

variable "face_gpu" {
  description = "Run the face tier on a GPU (dlib CNN detector, CUDA image). Off: CPU instances with the HOG detector. Needs G-instance vCPU quota, and switching it changes the embeddings, so every user registers again."
  type        = bool
  default     = false
}

variable "face_instance_type" {
  description = "Face tier instance type. Defaults to c7i.large, or g4dn.xlarge when face_gpu is true."
  type        = string
  default     = null
}

variable "app_min" {
  type    = number
  default = 1
}

variable "app_max" {
  type    = number
  default = 3
}

variable "face_min" {
  type    = number
  default = 1
}

variable "face_max" {
  type    = number
  default = 3
}

variable "face_backlog_per_instance" {
  description = "Target job-queue backlog per face instance: acceptable latency (s) divided by seconds per photo."
  type        = number
  default     = 50
}

variable "db_instance_class" {
  type    = string
  default = "db.t4g.micro"
}

variable "cache_node_type" {
  type    = string
  default = "cache.t4g.micro"
}

# --- Third parties ------------------------------------------------------

variable "smtp_host" {
  type = string
}

variable "smtp_port" {
  type    = number
  default = 587
}

variable "smtp_user" {
  type = string
}

variable "smtp_password" {
  type      = string
  sensitive = true
}

variable "from_email" {
  type = string
}

variable "google_client_id" {
  type = string
}

variable "google_client_secret" {
  type      = string
  sensitive = true
}

variable "b2_endpoint_url" {
  description = "e.g. https://s3.us-west-004.backblazeb2.com"
  type        = string
}

variable "b2_region" {
  description = "B2 region, e.g. us-west-004 (not an AWS region)."
  type        = string
}

variable "b2_bucket" {
  type    = string
  default = "smartdrive-event-photos"
}

variable "b2_access_key_id" {
  type = string
}

variable "b2_secret_access_key" {
  type      = string
  sensitive = true
}

variable "match_max_distance" {
  description = "Cosine distance tolerance. 0.078 is the repository's uncalibrated placeholder, and it was set for HOG, not CNN."
  type        = number
  default     = 0.078
}

variable "retroactive_max_distance" {
  description = "Cosine distance tolerance for matching a new registration against every stored event face. Kept apart from match_max_distance because its false-accept rate grows with the table; 0.078 is the same uncalibrated placeholder."
  type        = number
  default     = 0.078
}
