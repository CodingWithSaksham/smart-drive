#!/usr/bin/env bash
# Edge routing checks against a running stack. Usage: caddy/routes_test.sh [origin]
# Needs Caddy, the frontend and the face-recognition API up; other upstreams may be down.
# CURL_EXTRA passes extra curl flags (e.g. --resolve) for a host that is not in DNS.
set -u
origin="${1:-https://localhost}"
fail=0

# status <path> -> HTTP status; body <path> -> response body; both skip cert checks (local CA).
status() { curl -sk ${CURL_EXTRA:-} -o /dev/null -w '%{http_code}' "$origin$1"; }
body() { curl -sk ${CURL_EXTRA:-} "$origin$1"; }
check() { # check <name> <ok-condition-exit-code> <detail>
	if [ "$2" -eq 0 ]; then echo "ok   $1"; else echo "FAIL $1 ($3)"; fail=1; fi
}

caddy404='{"error":"not found"}'

s=$(status /api/model/x); b=$(body /api/model/x)
[ "$s" = 404 ] && [ "$b" = "$caddy404" ]; check "/api/model/x -> 404 JSON" $? "got $s $b"

s=$(status /api/unknown); b=$(body /api/unknown)
[ "$s" = 404 ] && [ "$b" = "$caddy404" ]; check "/api/unknown -> 404 JSON" $? "got $s $b"

# No dedicated 500MB rule any more: the path goes through the generic event-service
# route, so Caddy's own 404 body must not be what comes back.
s=$(status /api/events/x/images); b=$(body /api/events/x/images)
[ "$s" != 000 ] && [ "$s" != 502 ] && [ "$s" != 503 ] && [ "$s" != 504 ] && [ "$b" != "$caddy404" ]; check "/api/events/x/images -> event-service, not the catch-all" $? "got $s $b"

# Every path of the face API but its probes needs a token, so an unauthenticated
# call that reaches it answers 401 (Caddy would answer 404 or 502 itself).
s=$(status /api/faces/me)
[ "$s" = 401 ]; check "/api/faces/me without a token -> 401" $? "got $s"

for p in / /nonexistent-page; do
	s=$(status "$p"); ct=$(curl -sk ${CURL_EXTRA:-} -o /dev/null -w '%{content_type}' "$origin$p")
	[ "$s" = 200 ] && [[ "$ct" == text/html* ]]; check "$p -> 200 HTML" $? "got $s $ct"
done

case "$origin" in
	*://localhost|*://localhost:*)
		hdrs=$(curl -sk ${CURL_EXTRA:-} -D - -o /dev/null "$origin/")
		# the first-line check keeps an unreachable edge from passing as "no header"
		[[ "$hdrs" == HTTP* ]] && ! grep -qi '^strict-transport-security' <<<"$hdrs"
		check "no Strict-Transport-Security on localhost" $? "got: $hdrs" ;;
esac

exit $fail
