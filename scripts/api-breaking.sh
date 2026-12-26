#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# api-breaking.sh BASE_SPEC REVISION_SPEC IGNORE_FILE
#
# The breaking-change gate (`make api-breaking`). oasdiff judges a webhook's
# body by the rules for a request, but the platform is what sends it: a new
# property that is always there asks nothing of the receiver, and oasdiff
# reports it as new-required-request-property. So the two are compared apart,
# and only the webhook comparison lowers that one rule, in webhook-levels.txt,
# which scripts/release-notes.sh reads too. IGNORE_FILE cannot do it: its lines
# need a path starting with "/", and a webhook's is "webhook:name".
set -eu

base=$1
revision=$2
ignore=$3

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

without_webhooks() {
	python3 -c 'import json, sys
spec = json.load(open(sys.argv[1], encoding="utf-8"))
spec.pop("webhooks", None)
json.dump(spec, sys.stdout)' "$1"
}
without_webhooks "$base" >"$work/base.json"
without_webhooks "$revision" >"$work/revision.json"

status=0
# Everything but the webhooks, by every rule.
go tool oasdiff breaking --fail-on ERR --err-ignore "$ignore" \
	"$work/base.json" "$work/revision.json" || status=$?
# The webhooks alone: a path filter drops every path and no webhook.
go tool oasdiff breaking --fail-on ERR --match-path '^$' \
	--severity-levels "$(dirname "$0")/webhook-levels.txt" "$base" "$revision" || status=$?
exit "$status"
