#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Unit tests for scripts/release-notes.sh, run on throwaway git repositories in
# a temporary directory:
#
#   bash scripts/release-notes_test.sh
#
# Covers: first tag, missing contract at previous/target tag, unresolved tag,
# pre-release vs previous tag, full release after rcs, ERR/WARN/INFO grouping
# and ordering, WARN-only release, no API change, both CHANGELOG.md and
# commit-log bodies, dry-run ref skipping rcs, webhooks compared apart from the
# rest, and best-effort handling when oasdiff fails.
set -uo pipefail

here="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
script="${here}/release-notes.sh"

failures=0
tests=0
TMP="$(mktemp -d "${TMPDIR:-/tmp}/aicc-release-notes-test.XXXXXX")"
trap 'rm -rf "$TMP"' EXIT

pass() {
	tests=$((tests + 1))
	printf 'ok   %s\n' "$1"
}

fail() {
	tests=$((tests + 1))
	failures=$((failures + 1))
	printf 'FAIL %s\n  %s\n' "$1" "$2"
}

assert_contains() { # name haystack needle
	if printf '%s\n' "$2" | grep -qF -- "$3"; then
		pass "$1"
	else
		fail "$1" "expected to find: $3"
	fi
}

assert_not_contains() { # name haystack needle
	if printf '%s\n' "$2" | grep -qF -- "$3"; then
		fail "$1" "did not expect to find: $3"
	else
		pass "$1"
	fi
}

assert_before() { # name haystack first second
	local l1 l2
	l1="$(printf '%s\n' "$2" | grep -nF -- "$3" | head -n 1 | cut -d: -f1)"
	l2="$(printf '%s\n' "$2" | grep -nF -- "$4" | head -n 1 | cut -d: -f1)"
	if [ -n "$l1" ] && [ -n "$l2" ] && [ "$l1" -lt "$l2" ]; then
		pass "$1"
	else
		fail "$1" "expected '$3' (line ${l1:-none}) before '$4' (line ${l2:-none})"
	fi
}

assert_once() { # name haystack needle
	local n
	n="$(printf '%s\n' "$2" | grep -cF -- "$3")"
	if [ "$n" -eq 1 ]; then
		pass "$1"
	else
		fail "$1" "expected once, found ${n} times: $3"
	fi
}

under() { # api-section heading
	printf '%s\n' "$1" | awk -v heading="### $2" '/^### / { on = ($0 == heading); next } on { print }'
}

api_section() { # full-notes
	printf '%s\n' "$1" | awk '/^## API changes$/ { on = 1 } on { print }'
}

init_repo() { # dir
	local d="$1"
	rm -rf "$d"
	mkdir -p "$d"
	git -C "$d" init -q -b main
	git -C "$d" config user.name "Test User"
	git -C "$d" config user.email "test@example.com"
	git -C "$d" config commit.gpgsign false
	git -C "$d" config tag.gpgsign false
}

commit_and_tag() { # dir msg tag
	local d="$1" msg="$2" tag="$3"
	git -C "$d" add -A
	git -C "$d" commit -q -m "$msg"
	if [ -n "$tag" ]; then
		git -C "$d" tag -a "$tag" -m "$tag"
	fi
}

write_spec() { # dir paths_json [more_top_level_json]
	local d="$1" paths="$2" more="${3:-}"
	mkdir -p "${d}/docs"
	cat > "${d}/docs/openapi.json" <<EOF
{
  "openapi": "3.1.0",
  "info": {
    "title": "Fixture API",
    "version": "1.0.0"
  },
  "paths": {
${paths}
  }${more:+,
${more}}
}
EOF
}

ping_endpoint() { # enum_json_list
	printf '    "/ping": {"get": {"operationId": "ping", "responses": {"200": {"description": "ok", "content": {"application/json": {"schema": {"type": "object", "properties": {"status": {"type": "string", "enum": [%s]}}}}}}}}}' "$1"
}

run_notes() { # dir tag
	RELEASE_NOTES_REPO="$1" bash "$script" "$2"
}

# 1. First tag in a repository (no earlier tag).
R1="${TMP}/first-tag"
init_repo "$R1"
write_spec "$R1" "$(ping_endpoint '"OPEN"')"
commit_and_tag "$R1" "feat: initial" "v0.1.0"

out="$(run_notes "$R1" v0.1.0)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "first tag exits 0"; else fail "first tag exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "first tag has API changes heading" "$sec" "## API changes"
assert_contains "first tag says no previous release" "$sec" "No previous release to compare"

# Case: unresolved non-dryrun tag exits non-zero.
err="$(run_notes "$R1" v1.0.O 2>&1 >/dev/null)"
rc=$?
if [ "$rc" -ne 0 ]; then pass "unresolved tag exits non-zero"; else fail "unresolved tag exits non-zero" "expected non-zero, got 0"; fi
assert_contains "unresolved tag names the missing tag on stderr" "$err" "v1.0.O"

# 2. Full timeline:
#    v0.0.1 (no spec)
#    -> v0.1.0 (base spec with /ping[OPEN] and /legacy)
#    -> v0.2.0-rc.1 (adds /orders [INFO])
#    -> v0.2.0-rc.2 (removes /legacy [ERR], adds enum CLOSED on /ping [WARN], adds /reports [INFO])
#    -> v0.2.0 (adds /health [INFO], has CHANGELOG.md section)
#    -> v0.2.1 (no spec change, commit-log body)
#    -> v0.2.2 (adds enum ARCHIVED on /ping [WARN only])
#    -> v0.3.0-rc.1 (adds /rc-feature [INFO])
#    -> untagged HEAD (adds /dryrun [INFO])
R2="${TMP}/timeline"
init_repo "$R2"

printf 'hello\n' > "${R2}/README.md"
commit_and_tag "$R2" "chore: bootstrap" "v0.0.1"

write_spec "$R2" "$(ping_endpoint '"OPEN"'),
    \"/legacy\": {\"get\": {\"operationId\": \"legacy\", \"responses\": {\"200\": {\"description\": \"ok\"}}}}"
commit_and_tag "$R2" "feat: add initial contract" "v0.1.0"

write_spec "$R2" "$(ping_endpoint '"OPEN"'),
    \"/legacy\": {\"get\": {\"operationId\": \"legacy\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/orders\": {\"get\": {\"operationId\": \"listOrders\", \"responses\": {\"200\": {\"description\": \"ok\"}}}}"
commit_and_tag "$R2" "feat: add orders endpoint" "v0.2.0-rc.1"

write_spec "$R2" "$(ping_endpoint '"OPEN", "CLOSED"'),
    \"/orders\": {\"get\": {\"operationId\": \"listOrders\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/reports\": {\"get\": {\"operationId\": \"listReports\", \"responses\": {\"200\": {\"description\": \"ok\"}}}}"
commit_and_tag "$R2" "feat: remove legacy, add CLOSED status and reports" "v0.2.0-rc.2"

cat > "${R2}/CHANGELOG.md" <<'EOF'
# Changelog

## v0.2.0 - 2026-04-01

### Added

- Orders, reports and health endpoints.
EOF
write_spec "$R2" "$(ping_endpoint '"OPEN", "CLOSED"'),
    \"/orders\": {\"get\": {\"operationId\": \"listOrders\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/reports\": {\"get\": {\"operationId\": \"listReports\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/health\": {\"get\": {\"operationId\": \"health\", \"responses\": {\"200\": {\"description\": \"ok\"}}}}"
commit_and_tag "$R2" "release: v0.2.0" "v0.2.0"

printf 'patch\n' >> "${R2}/README.md"
commit_and_tag "$R2" "fix: readme typo" "v0.2.1"

write_spec "$R2" "$(ping_endpoint '"OPEN", "CLOSED", "ARCHIVED"'),
    \"/orders\": {\"get\": {\"operationId\": \"listOrders\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/reports\": {\"get\": {\"operationId\": \"listReports\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/health\": {\"get\": {\"operationId\": \"health\", \"responses\": {\"200\": {\"description\": \"ok\"}}}}"
commit_and_tag "$R2" "feat: add ARCHIVED status" "v0.2.2"

write_spec "$R2" "$(ping_endpoint '"OPEN", "CLOSED", "ARCHIVED"'),
    \"/orders\": {\"get\": {\"operationId\": \"listOrders\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/reports\": {\"get\": {\"operationId\": \"listReports\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/health\": {\"get\": {\"operationId\": \"health\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/rc-feature\": {\"get\": {\"operationId\": \"rcFeature\", \"responses\": {\"200\": {\"description\": \"ok\"}}}}"
commit_and_tag "$R2" "feat: add rc-feature" "v0.3.0-rc.1"

write_spec "$R2" "$(ping_endpoint '"OPEN", "CLOSED", "ARCHIVED"'),
    \"/orders\": {\"get\": {\"operationId\": \"listOrders\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/reports\": {\"get\": {\"operationId\": \"listReports\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/health\": {\"get\": {\"operationId\": \"health\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/rc-feature\": {\"get\": {\"operationId\": \"rcFeature\", \"responses\": {\"200\": {\"description\": \"ok\"}}}},
    \"/dryrun\": {\"get\": {\"operationId\": \"dryrun\", \"responses\": {\"200\": {\"description\": \"ok\"}}}}"
commit_and_tag "$R2" "feat: add dryrun endpoint" ""

# Case: previous tag exists but had no docs/openapi.json.
out="$(run_notes "$R2" v0.1.0)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "missing contract at previous tag exits 0"; else fail "missing contract at previous tag exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "missing contract at previous tag names the tag" "$sec" "No contract at \`v0.0.1\`."
assert_not_contains "missing contract at previous tag does not say no previous release" "$sec" "No previous release to compare"

# Case: first pre-release compares against previous v* tag (v0.1.0).
out="$(run_notes "$R2" v0.2.0-rc.1)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "v0.2.0-rc.1 exits 0"; else fail "v0.2.0-rc.1 exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "v0.2.0-rc.1 compares against v0.1.0" "$sec" "Compared against \`v0.1.0\`."
assert_contains "v0.2.0-rc.1 lists added /orders under Other changes" "$sec" "### Other changes"
assert_contains "v0.2.0-rc.1 lists /orders" "$sec" 'GET /orders'
assert_not_contains "v0.2.0-rc.1 has no Breaking heading" "$sec" "### Breaking changes"

# Case: second pre-release compares against previous v* tag (v0.2.0-rc.1), not v0.1.0,
# and separates ERR, WARN and INFO in order.
out="$(run_notes "$R2" v0.2.0-rc.2)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "v0.2.0-rc.2 exits 0"; else fail "v0.2.0-rc.2 exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "v0.2.0-rc.2 compares against v0.2.0-rc.1" "$sec" "Compared against \`v0.2.0-rc.1\`."
assert_not_contains "v0.2.0-rc.2 omits /orders from rc.1" "$sec" 'GET /orders'
assert_contains "v0.2.0-rc.2 labels ERR /legacy removal as breaking" "$sec" "**Breaking** \`GET /legacy\`"
assert_contains "v0.2.0-rc.2 puts WARN enum addition in Warnings section" "$sec" "### Warnings: may affect strict clients"
assert_contains "v0.2.0-rc.2 lists CLOSED enum value" "$sec" 'CLOSED'
assert_not_contains "v0.2.0-rc.2 does not label WARN /ping as breaking" "$sec" "**Breaking** \`GET /ping\`"
assert_contains "v0.2.0-rc.2 lists INFO /reports under Other changes" "$sec" "### Other changes"
assert_contains "v0.2.0-rc.2 lists /reports" "$sec" 'GET /reports'
assert_before "v0.2.0-rc.2 puts Breaking before Warnings" "$sec" "### Breaking changes" "### Warnings: may affect strict clients"
assert_before "v0.2.0-rc.2 puts Warnings before Other changes" "$sec" "### Warnings: may affect strict clients" "### Other changes"
assert_before "v0.2.0-rc.2 puts /legacy before /ping" "$sec" 'GET /legacy' 'GET /ping'
assert_before "v0.2.0-rc.2 puts /ping before /reports" "$sec" 'GET /ping' 'GET /reports'

# Case: full release after rcs compares against previous full release (v0.1.0).
out="$(run_notes "$R2" v0.2.0)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "v0.2.0 exits 0"; else fail "v0.2.0 exits 0" "exit $rc"; fi
assert_contains "v0.2.0 keeps CHANGELOG.md body" "$out" "Orders, reports and health endpoints."
sec="$(api_section "$out")"
assert_contains "v0.2.0 compares against v0.1.0 (skipping rcs)" "$sec" "Compared against \`v0.1.0\`."
assert_contains "v0.2.0 includes ERR /legacy removal" "$sec" "**Breaking** \`GET /legacy\`"
assert_contains "v0.2.0 includes WARN CLOSED enum value" "$sec" 'CLOSED'
assert_contains "v0.2.0 includes /orders from rc.1" "$sec" 'GET /orders'
assert_contains "v0.2.0 includes /reports from rc.2" "$sec" 'GET /reports'
assert_contains "v0.2.0 includes /health from v0.2.0" "$sec" 'GET /health'
assert_before "v0.2.0 lists Breaking before Warnings" "$sec" "### Breaking changes" "### Warnings: may affect strict clients"
assert_before "v0.2.0 lists Warnings before Other changes" "$sec" "### Warnings: may affect strict clients" "### Other changes"

# Case: no API change (commit-log body).
out="$(run_notes "$R2" v0.2.1)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "no-change release exits 0"; else fail "no-change release exits 0" "exit $rc"; fi
assert_contains "v0.2.1 uses commit-log body" "$out" "fix: readme typo"
sec="$(api_section "$out")"
assert_contains "v0.2.1 compares against v0.2.0" "$sec" "Compared against \`v0.2.0\`."
assert_contains "v0.2.1 says No API changes" "$sec" "No API changes"

# Case: WARN-only release (like v0.9.5) shows Warnings and no Breaking section.
out="$(run_notes "$R2" v0.2.2)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "WARN-only release exits 0"; else fail "WARN-only release exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "v0.2.2 compares against v0.2.1" "$sec" "Compared against \`v0.2.1\`."
assert_contains "v0.2.2 has Warnings heading" "$sec" "### Warnings: may affect strict clients"
assert_contains "v0.2.2 lists ARCHIVED enum value" "$sec" 'ARCHIVED'
assert_not_contains "v0.2.2 has no Breaking heading" "$sec" "### Breaking changes"
assert_not_contains "v0.2.2 has no Breaking label" "$sec" "**Breaking**"
assert_not_contains "v0.2.2 has no Other changes heading" "$sec" "### Other changes"

# Case: untagged dry-run ref previews full-release comparison (skips v0.3.0-rc.1, compares v0.2.2..HEAD).
out="$(run_notes "$R2" v0.0.0-dryrun+abcdef123456)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "dry-run tag exits 0"; else fail "dry-run tag exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "dry-run compares against v0.2.2 (skipping v0.3.0-rc.1)" "$sec" "Compared against \`v0.2.2\`."
assert_contains "dry-run includes /rc-feature from skipped rc" "$sec" 'GET /rc-feature'
assert_contains "dry-run includes /dryrun from HEAD" "$sec" 'GET /dryrun'

# 3. Missing docs/openapi.json at the target tag reports "No contract at <tag>", never "No API changes".
R3="${TMP}/missing-target-contract"
init_repo "$R3"
write_spec "$R3" "$(ping_endpoint '"OPEN"')"
commit_and_tag "$R3" "feat: initial" "v0.1.0"
rm -f "${R3}/docs/openapi.json"
printf 'removed contract\n' > "${R3}/README.md"
commit_and_tag "$R3" "chore: drop contract" "v0.2.0"

out="$(run_notes "$R3" v0.2.0)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "missing contract at target tag exits 0"; else fail "missing contract at target tag exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "missing contract at target tag names the tag" "$sec" "No contract at \`v0.2.0\`."
assert_not_contains "missing contract at target tag never says No API changes" "$sec" "No API changes"

# 4. Best-effort when oasdiff fails: exit 0 with body, images section, and notice.
FAILBIN="${TMP}/failbin"
mkdir -p "$FAILBIN"
cat > "${FAILBIN}/go" <<'EOF'
#!/bin/sh
echo "simulated oasdiff failure" >&2
exit 1
EOF
chmod +x "${FAILBIN}/go"

out="$(PATH="${FAILBIN}:${PATH}" RELEASE_NOTES_REPO="$R2" bash "$script" v0.2.0 2>/dev/null)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "failing oasdiff still exits 0"; else fail "failing oasdiff still exits 0" "exit $rc"; fi
assert_contains "failing oasdiff keeps CHANGELOG.md body" "$out" "Orders, reports and health endpoints."
assert_contains "failing oasdiff keeps The images section" "$out" "## The images"
sec="$(api_section "$out")"
assert_contains "failing oasdiff prints failure notice" "$sec" "API changes could not be computed (oasdiff failed)."

# 5. Fail-safe severity split: a mismatched ERR line on the second oasdiff pass
#    lists every B line under Breaking changes with the notice and never under Warnings.
MISMATCHBIN="${TMP}/mismatchbin"
mkdir -p "$MISMATCHBIN"
REAL_GO="$(command -v go)"
cat > "${MISMATCHBIN}/go" <<EOF
#!/bin/sh
for arg in "\$@"; do
	if [ "\$arg" = "ERR" ]; then
		printf '%s\n' '\`GET /mismatch\`: an unmatched error line'
		exit 0
	fi
done
exec "${REAL_GO}" "\$@"
EOF
chmod +x "${MISMATCHBIN}/go"

out="$(PATH="${MISMATCHBIN}:${PATH}" RELEASE_NOTES_REPO="$R2" bash "$script" v0.2.0)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "mismatched ERR pass exits 0"; else fail "mismatched ERR pass exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "mismatched ERR pass has Breaking heading" "$sec" "### Breaking changes"
assert_contains "mismatched ERR pass prints split fallback notice" "$sec" "Severity could not be split reliably; every warning-level change is listed as breaking."
assert_contains "mismatched ERR pass keeps ERR /legacy under Breaking" "$sec" "**Breaking** \`GET /legacy\`"
assert_contains "mismatched ERR pass lists WARN /ping under Breaking" "$sec" "**Breaking** \`GET /ping\`"
assert_not_contains "mismatched ERR pass omits Warnings heading" "$sec" "### Warnings: may affect strict clients"
assert_contains "mismatched ERR pass keeps INFO /orders under Other changes" "$sec" "### Other changes"
assert_contains "mismatched ERR pass keeps /orders" "$sec" 'GET /orders'

# 6. Webhooks. The platform sends a webhook's body, so a new required property
#    there is not breaking; everything else is judged as before.
body_op() { # name json_type_of_id [extra]
	local props="\"id\": {\"type\": \"$2\"}" required='"id"'
	if [ "${3:-}" = "extra" ]; then
		props="${props}, \"extra\": {\"type\": \"string\"}"
		required='"id", "extra"'
	fi
	printf '"%s": {"post": {"requestBody": {"required": true, "content": {"application/json": {"schema": {"type": "object", "properties": {%s}, "required": [%s]}}}}, "responses": {"200": {"description": "ok"}}}}' \
		"$1" "$props" "$required"
}

security_scheme() { # name
	printf '"components": {"securitySchemes": {"%s": {"type": "http", "scheme": "bearer"}}}' "$1"
}

# webhook_notes NAME PATHS WEBHOOKS SCHEME prints the API changes from the
# contract with one request, one webhook and one security scheme to this one.
webhook_notes() {
	local d="${TMP}/webhook-$1"
	init_repo "$d"
	write_spec "$d" "$(body_op /things string)" \
		"\"webhooks\": {$(body_op thingDelivery string)}, $(security_scheme oldScheme)"
	commit_and_tag "$d" "feat: base" "v0.1.0"
	write_spec "$d" "$2" "\"webhooks\": {$3}, $(security_scheme "$4")"
	commit_and_tag "$d" "feat: change" "v0.2.0"
	api_section "$(run_notes "$d" v0.2.0)"
}
same_request="$(body_op /things string)"
request_gains="$(body_op /things string extra)"
webhook_gains="$(body_op thingDelivery string extra)"
webhook_line="\`POST webhook:thingDelivery\`: added the new required request property \`extra\`"
request_line="\`POST /things\`: added the new required request property \`extra\`"

# Case: only a webhook gains a required property.
sec="$(webhook_notes gains "$same_request" "$webhook_gains" oldScheme)"
assert_not_contains "webhook gains: no Breaking heading" "$sec" "### Breaking changes"
assert_contains "webhook gains: listed under Other changes" "$(under "$sec" "Other changes")" "- ${webhook_line}"
assert_once "webhook gains: listed once" "$sec" "$webhook_line"
assert_not_contains "webhook gains: the section does not say No API changes" "$sec" "No API changes"

# Case: only a request body gains one (control).
sec="$(webhook_notes request-gains "$request_gains" "$(body_op thingDelivery string)" oldScheme)"
assert_contains "request gains: listed under Breaking changes" "$(under "$sec" "Breaking changes")" "- **Breaking** ${request_line}"
assert_once "request gains: listed once" "$sec" "$request_line"

# Case: both in one release.
sec="$(webhook_notes both-gain "$request_gains" "$webhook_gains" oldScheme)"
assert_contains "both gain: the request's is under Breaking changes" "$(under "$sec" "Breaking changes")" "- **Breaking** ${request_line}"
assert_not_contains "both gain: the webhook's is not under Breaking changes" "$(under "$sec" "Breaking changes")" "webhook:"
assert_contains "both gain: the webhook's is under Other changes" "$(under "$sec" "Other changes")" "- ${webhook_line}"

# Case: a webhook's property changes type (control).
sec="$(webhook_notes retyped "$same_request" "$(body_op thingDelivery integer)" oldScheme)"
assert_contains "webhook retyped: listed under Breaking changes" "$(under "$sec" "Breaking changes")" "- **Breaking** \`POST webhook:thingDelivery\`: "

# Case: one webhook removed and one added, beside a changed security scheme
# and a breaking request. The comparisons share the components' findings.
sec="$(webhook_notes swapped "$request_gains" "$(body_op otherDelivery string)" newScheme)"
assert_contains "webhook swapped: the removed one is under Breaking changes" "$(under "$sec" "Breaking changes")" "webhook \`thingDelivery\` removed"
assert_contains "webhook swapped: the added one is under Other changes" "$(under "$sec" "Other changes")" "webhook \`otherDelivery\` added"
assert_once "webhook swapped: the removed one is listed once" "$sec" "webhook \`thingDelivery\` removed"
assert_once "webhook swapped: the added one is listed once" "$sec" "webhook \`otherDelivery\` added"
assert_once "webhook swapped: the removed scheme is listed once" "$sec" "security scheme \`oldScheme\` was removed"
assert_once "webhook swapped: the added scheme is listed once" "$sec" "security scheme \`newScheme\` was added"
repeated="$(printf '%s\n' "$sec" | grep '^- ' | sort | uniq -d)"
if [ -z "$repeated" ]; then pass "webhook swapped: no finding is repeated"; else fail "webhook swapped: no finding is repeated" "$repeated"; fi

# 7. Any one oasdiff run failing gives the notice and exit 0. The breaking
#    contract above takes four: two comparisons, each at all levels and at ERR.
FAILNTHBIN="${TMP}/failnthbin"
mkdir -p "$FAILNTHBIN"
cat > "${FAILNTHBIN}/go" <<EOF
#!/bin/sh
echo run >> "\$FAIL_COUNT_FILE"
if [ "\$(wc -l < "\$FAIL_COUNT_FILE")" -eq "\$FAIL_AT" ]; then
	echo "simulated oasdiff failure" >&2
	exit 1
fi
exec "${REAL_GO}" "\$@"
EOF
chmod +x "${FAILNTHBIN}/go"

for n in 1 2 3 4; do
	out="$(PATH="${FAILNTHBIN}:${PATH}" FAIL_AT="$n" FAIL_COUNT_FILE="${TMP}/runs-$n" \
		RELEASE_NOTES_REPO="${TMP}/webhook-swapped" bash "$script" v0.2.0 2>/dev/null)"
	rc=$?
	if [ "$rc" -eq 0 ]; then pass "oasdiff run $n failing exits 0"; else fail "oasdiff run $n failing exits 0" "exit $rc"; fi
	assert_contains "oasdiff run $n failing prints the notice" "$(api_section "$out")" "API changes could not be computed (oasdiff failed)."
done

# Case: a contract that is not JSON stops no release either (control).
R7="${TMP}/not-json"
init_repo "$R7"
write_spec "$R7" "$same_request"
commit_and_tag "$R7" "feat: base" "v0.1.0"
printf '{\n' > "${R7}/docs/openapi.json"
commit_and_tag "$R7" "feat: broken" "v0.2.0"
out="$(run_notes "$R7" v0.2.0 2>/dev/null)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "unreadable contract exits 0"; else fail "unreadable contract exits 0" "exit $rc"; fi
assert_contains "unreadable contract prints the notice" "$(api_section "$out")" "API changes could not be computed (oasdiff failed)."

printf '\n%s tests, %s failed\n' "$tests" "$failures"
[ "$failures" -eq 0 ]
