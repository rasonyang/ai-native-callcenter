#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Tests scripts/api-breaking.sh on small contracts: what it accepts on a
# webhook, and that it accepts nothing else. Run from the module root.
set -u

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failures=0

# spec NAME REQUEST_REQUIRED WEBHOOK_REQUIRED [WEBHOOK_ID_TYPE] writes a
# contract with one operation and one webhook. A REQUIRED argument of "both"
# adds the property "extra", required, to that body.
spec() {
	python3 - "$work/$1.json" "$2" "$3" "${4:-string}" <<'EOF'
import json, sys

out, request, webhook, id_type = sys.argv[1:]


def post(required, id_type):
    props = {"id": {"type": id_type}}
    if required == "both":
        props["extra"] = {"type": "string"}
    schema = {"type": "object", "properties": props, "required": sorted(props)}
    return {"post": {
        "requestBody": {"required": True, "content": {"application/json": {"schema": schema}}},
        "responses": {"200": {"description": "ok"}}}}


spec = {"openapi": "3.1.0", "info": {"title": "t", "version": "1"},
        "paths": {"/things": post(request, "string")},
        "webhooks": {"thingDelivery": post(webhook, id_type)}}
json.dump(spec, open(out, "w"))
EOF
}

# expect NAME pass|fail REVISION [IGNORE_FILE]
expect() {
	got=pass
	sh scripts/api-breaking.sh "$work/base.json" "$work/$3.json" "${4:-$work/no-ignore}" \
		>"$work/out" 2>&1 || got=fail
	if [ "$got" = "$2" ]; then
		echo "ok   $1"
	else
		echo "FAIL $1: the gate said $got, want $2"
		cat "$work/out"
		failures=$((failures + 1))
	fi
}

: >"$work/no-ignore"
spec base one one
spec same one one
spec webhook-gains one both
spec request-gains both one
spec both-gain both both
spec webhook-retyped one one integer

expect "an unchanged contract passes" pass same
expect "a webhook's new required property passes" pass webhook-gains
expect "a request's new required property fails" fail request-gains
expect "a request's still fails beside a webhook's" fail both-gain
expect "another breaking change to a webhook fails" fail webhook-retyped

# The backquotes are oasdiff's own text.
# shellcheck disable=SC2016
echo 'api POST /things new-required-request-property added the new required request property `extra`' \
	>"$work/ignore"
expect "the ignore file still accepts a request's finding" pass request-gains "$work/ignore"

[ "$failures" -eq 0 ] || exit 1
