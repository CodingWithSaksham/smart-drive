#!/usr/bin/env bash
# Add a browser origin to the B2 bucket's CORS rules, keeping everything else in them.
#
#   B2_KEY_ID=... B2_KEY=... B2_BUCKET_ID=... infra/b2-cors.sh https://example.com          # dry run
#   B2_KEY_ID=... B2_KEY=... B2_BUCKET_ID=... infra/b2-cors.sh https://example.com --apply
#
# Uses B2's native API because the rule was made in the B2 dashboard, and B2
# refuses CORS changes through the S3 API on such a bucket. The key needs the
# listBuckets and writeBuckets capabilities. Browsers PUT uploads straight to B2, so the site's
# origin must be on the rule or every upload fails at the preflight.
set -euo pipefail

origin="${1:?usage: b2-cors.sh <origin> [--apply]}"
apply="${2:-}"
: "${B2_KEY_ID:?}" "${B2_KEY:?}" "${B2_BUCKET_ID:?}"

auth=$(curl -fsS -u "$B2_KEY_ID:$B2_KEY" https://api.backblazeb2.com/b2api/v3/b2_authorize_account)
api=$(jq -r .apiInfo.storageApi.apiUrl <<<"$auth")
token=$(jq -r .authorizationToken <<<"$auth")
account=$(jq -r .accountId <<<"$auth")

call() { curl -fsS -H "Authorization: $token" -d "$2" "$api/b2api/v3/$1"; }

bucket=$(call b2_list_buckets "$(jq -nc --arg a "$account" --arg b "$B2_BUCKET_ID" '{accountId:$a,bucketId:$b}')" |
	jq '.buckets[0]')
current=$(jq '.corsRules' <<<"$bucket")
revision=$(jq '.revision' <<<"$bucket")
echo "current rules:"
jq . <<<"$current"

# The origin joins every explicit-origin rule; a bucket with none gets the one the
# app needs (cover uploads always sign x-amz-checksum-sha256, which "*" admits).
updated=$(jq --arg o "$origin" '
	if length == 0 then [{
		corsRuleName: "smartdrive-browser",
		allowedOrigins: [$o],
		allowedOperations: ["s3_get", "s3_put", "s3_head"],
		allowedHeaders: ["*"],
		exposeHeaders: ["ETag"],
		maxAgeSeconds: 3000
	}]
	else map(
		# A wildcard rule ("*", or "https" for every https origin) already covers the
		# origin, and B2 refuses a wildcard alongside other entries.
		(if (.allowedOrigins | any(. == "*" or (. == "https" and ($o | startswith("https://"))))) then . else .allowedOrigins |= (. + [$o] | unique) end)
		| with_entries(select(.value != null))
	) end' <<<"$current")
echo "updated rules:"
jq . <<<"$updated"

if [ "$apply" != --apply ]; then
	echo "dry run: pass --apply to write them"
	exit 0
fi
# ifRevisionIs: B2 refuses the write if the bucket changed since it was read, so
# a concurrent edit is never overwritten by this older snapshot. Rerun to merge.
call b2_update_bucket "$(jq -nc --arg a "$account" --arg b "$B2_BUCKET_ID" --argjson r "$updated" \
	--argjson rev "$revision" '{accountId:$a,bucketId:$b,corsRules:$r,ifRevisionIs:$rev}')" | jq '.corsRules'
