#!/bin/sh
# LocalStack init hook — runs once the emulator is ready.
#
# Creates the bucket and the two queues a fresh stack needs, so bringing the
# stack up leaves somewhere to put an object and somewhere to publish a job,
# instead of a service that starts cleanly and then fails on its first upload.
#
# The queues are created with a redrive policy: a message that fails five
# deliveries moves to the dead-letter queue rather than cycling forever, which
# is the behaviour issue #38 asks for and the thing that is impossible to test
# if the local stack has no DLQ.

set -eu

BUCKET="${B2_BUCKET:-smartdrive-event-photos}"
MAX_RECEIVE_COUNT=5
VISIBILITY_TIMEOUT=60

awslocal s3 mb "s3://${BUCKET}" 2>/dev/null || true

# The browser PUTs straight to the bucket, so without CORS every upload from the
# dev frontend is refused before it is sent. AllowedHeaders "*" covers the signed
# x-amz-checksum-sha256 and Content-Length; ETag is read back after a PUT.
awslocal s3api put-bucket-cors --bucket "${BUCKET}" --cors-configuration '{
	"CORSRules": [{
		"AllowedOrigins": ["https://localhost", "http://localhost:3000"],
		"AllowedMethods": ["GET", "PUT", "HEAD"],
		"AllowedHeaders": ["*"],
		"ExposeHeaders": ["ETag"],
		"MaxAgeSeconds": 3000
	}]
}'

for name in job results; do
	awslocal sqs create-queue --queue-name "${name}-dlq" >/dev/null

	dlq_arn=$(awslocal sqs get-queue-attributes \
		--queue-url "http://localhost:4566/000000000000/${name}-dlq" \
		--attribute-names QueueArn \
		--query 'Attributes.QueueArn' \
		--output text)

	awslocal sqs create-queue \
		--queue-name "${name}-queue" \
		--attributes "{\"RedrivePolicy\":\"{\\\"deadLetterTargetArn\\\":\\\"${dlq_arn}\\\",\\\"maxReceiveCount\\\":\\\"${MAX_RECEIVE_COUNT}\\\"}\",\"VisibilityTimeout\":\"${VISIBILITY_TIMEOUT}\"}" \
		>/dev/null
done

echo "localstack: created s3://${BUCKET} with browser CORS and the job/results queues with their dead-letter queues"
