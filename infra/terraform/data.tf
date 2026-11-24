# One Postgres for all three services, in the one database `smartdrive`: their
# tables do not overlap (auth: users, refresh_tokens; events: events, photos,
# its own goose table; faces: user_face_embeddings, event_faces, processed_jobs, alembic_version).
# The master user is rds_superuser, which face-recognition's first migration
# needs for CREATE EXTENSION vector.

resource "random_password" "db" {
  length  = 32
  special = false # it goes into URL-form DSNs unescaped
}

resource "aws_db_subnet_group" "main" {
  name       = "smartdrive"
  subnet_ids = aws_subnet.private[*].id
}

resource "aws_db_instance" "main" {
  identifier            = "smartdrive"
  engine                = "postgres"
  engine_version        = "17"
  instance_class        = var.db_instance_class
  allocated_storage     = 20
  max_allocated_storage = 100
  storage_type          = "gp3"
  storage_encrypted     = true

  db_name  = "smartdrive"
  username = "smartdrive"
  password = random_password.db.result

  db_subnet_group_name   = aws_db_subnet_group.main.name
  vpc_security_group_ids = [aws_security_group.data.id]
  publicly_accessible    = false

  backup_retention_period    = 7
  auto_minor_version_upgrade = true
  deletion_protection        = true
  skip_final_snapshot        = false
  final_snapshot_identifier  = "smartdrive-final"
}

# Shared by every app instance: OTPs, OAuth exchange codes, the profile cache
# and the rate limiter live here, so a per-instance Redis would break sign-in.
# Cluster mode off: both Go services use a single-node client.
resource "aws_elasticache_subnet_group" "main" {
  name       = "smartdrive"
  subnet_ids = aws_subnet.private[*].id
}

resource "aws_elasticache_replication_group" "main" {
  replication_group_id       = "smartdrive"
  description                = "SmartDrive auth and event-service state"
  engine                     = "valkey"
  engine_version             = "8.0"
  node_type                  = var.cache_node_type
  num_cache_clusters         = 1
  port                       = 6379
  subnet_group_name          = aws_elasticache_subnet_group.main.name
  security_group_ids         = [aws_security_group.data.id]
  transit_encryption_enabled = true # rediss://
  at_rest_encryption_enabled = true
  automatic_failover_enabled = false
}
