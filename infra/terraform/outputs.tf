output "name_servers" {
  description = "Add each as an NS record for the site's name at the parent domain's DNS (Cloudflare)."
  value       = aws_route53_zone.main.name_servers
}

output "site_url" {
  value = local.site_url
}

output "alb_dns_name" {
  value = aws_lb.main.dns_name
}

output "db_address" {
  value = aws_db_instance.main.address
}

output "redis_address" {
  value = aws_elasticache_replication_group.main.primary_endpoint_address
}

output "queue_urls" {
  value = { for k, q in aws_sqs_queue.main : k => q.url }
}

output "asg_names" {
  value = { for k, g in aws_autoscaling_group.tier : k => g.name }
}
