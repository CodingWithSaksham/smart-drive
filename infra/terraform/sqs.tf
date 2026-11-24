# The same shape services/event-service/localstack/init-aws.sh builds locally:
# each queue with a dead-letter queue after 5 receives.
#
# The job queue's visibility is 150 s, not 60: the face worker runs a job for up
# to JOB_TIMEOUT_SECONDS (120) and never extends visibility, so a 60 s window
# hands a slow CNN job to a second worker while the first is still on it.

locals {
  queue_visibility = {
    job     = 150
    results = 60
  }
}

resource "aws_sqs_queue" "dlq" {
  for_each                  = local.queue_visibility
  name                      = "smartdrive-${each.key}-dlq"
  message_retention_seconds = 1209600 # 14 days, the maximum
}

resource "aws_sqs_queue" "main" {
  for_each                   = local.queue_visibility
  name                       = "smartdrive-${each.key}-queue"
  visibility_timeout_seconds = each.value
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq[each.key].arn
    maxReceiveCount     = 5
  })
}
