#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Unit tests for scripts/release-notes.sh, run on throwaway git repositories in
# a temporary directory:
#
#   bash scripts/release-notes_test.sh
#
# Covers: first tag, previous tag without a contract, pre-release vs previous
# tag, full release after rcs (comparing against previous full release),
# breaking changes ordered first and labelled as breaking, no API change, both
# CHANGELOG.md and commit-log bodies, and an untagged dry-run ref.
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

write_spec() { # dir paths_json
	local d="$1" paths="$2"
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
  }
}
EOF
}

run_notes() { # dir tag
	RELEASE_NOTES_REPO="$1" bash "$script" "$2"
}

# 1. First tag in a repository (no earlier tag).
R1="${TMP}/first-tag"
init_repo "$R1"
write_spec "$R1" '    "/ping": {"get": {"operationId": "ping", "responses": {"200": {"description": "ok"}}}}'
commit_and_tag "$R1" "feat: initial" "v0.1.0"

out="$(run_notes "$R1" v0.1.0)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "first tag exits 0"; else fail "first tag exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "first tag has API changes heading" "$sec" "## API changes"
assert_contains "first tag says no previous release" "$sec" "No previous release to compare"

# 2. Full timeline:
#    v0.0.1 (no spec) -> v0.1.0 (base spec with /ping and /legacy)
#    -> v0.2.0-rc.1 (adds /orders)
#    -> v0.2.0-rc.2 (removes /legacy [breaking], adds /reports)
#    -> v0.2.0 (adds /health, has CHANGELOG.md section)
#    -> v0.2.1 (no spec change, commit-log body)
#    -> untagged HEAD (adds /dryrun)
R2="${TMP}/timeline"
init_repo "$R2"

printf 'hello\n' > "${R2}/README.md"
commit_and_tag "$R2" "chore: bootstrap" "v0.0.1"

write_spec "$R2" '    "/ping": {"get": {"operationId": "ping", "responses": {"200": {"description": "ok"}}}},
    "/legacy": {"get": {"operationId": "legacy", "responses": {"200": {"description": "ok"}}}}'
commit_and_tag "$R2" "feat: add initial contract" "v0.1.0"

write_spec "$R2" '    "/ping": {"get": {"operationId": "ping", "responses": {"200": {"description": "ok"}}}},
    "/legacy": {"get": {"operationId": "legacy", "responses": {"200": {"description": "ok"}}}},
    "/orders": {"get": {"operationId": "listOrders", "responses": {"200": {"description": "ok"}}}}'
commit_and_tag "$R2" "feat: add orders endpoint" "v0.2.0-rc.1"

write_spec "$R2" '    "/ping": {"get": {"operationId": "ping", "responses": {"200": {"description": "ok"}}}},
    "/orders": {"get": {"operationId": "listOrders", "responses": {"200": {"description": "ok"}}}},
    "/reports": {"get": {"operationId": "listReports", "responses": {"200": {"description": "ok"}}}}'
commit_and_tag "$R2" "feat: remove legacy, add reports" "v0.2.0-rc.2"

cat > "${R2}/CHANGELOG.md" <<'EOF'
# Changelog

## v0.2.0 - 2026-04-01

### Added

- Orders, reports and health endpoints.
EOF
write_spec "$R2" '    "/ping": {"get": {"operationId": "ping", "responses": {"200": {"description": "ok"}}}},
    "/orders": {"get": {"operationId": "listOrders", "responses": {"200": {"description": "ok"}}}},
    "/reports": {"get": {"operationId": "listReports", "responses": {"200": {"description": "ok"}}}},
    "/health": {"get": {"operationId": "health", "responses": {"200": {"description": "ok"}}}}'
commit_and_tag "$R2" "release: v0.2.0" "v0.2.0"

printf 'patch\n' >> "${R2}/README.md"
commit_and_tag "$R2" "fix: readme typo" "v0.2.1"

write_spec "$R2" '    "/ping": {"get": {"operationId": "ping", "responses": {"200": {"description": "ok"}}}},
    "/orders": {"get": {"operationId": "listOrders", "responses": {"200": {"description": "ok"}}}},
    "/reports": {"get": {"operationId": "listReports", "responses": {"200": {"description": "ok"}}}},
    "/health": {"get": {"operationId": "health", "responses": {"200": {"description": "ok"}}}},
    "/dryrun": {"get": {"operationId": "dryrun", "responses": {"200": {"description": "ok"}}}}'
commit_and_tag "$R2" "feat: add dryrun endpoint" ""

# Case: previous tag exists but had no docs/openapi.json.
out="$(run_notes "$R2" v0.1.0)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "missing contract at previous tag exits 0"; else fail "missing contract at previous tag exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "missing contract at previous tag says no previous release" "$sec" "No previous release to compare"

# Case: first pre-release compares against previous v* tag (v0.1.0).
out="$(run_notes "$R2" v0.2.0-rc.1)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "v0.2.0-rc.1 exits 0"; else fail "v0.2.0-rc.1 exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "v0.2.0-rc.1 compares against v0.1.0" "$sec" "Compared against \`v0.1.0\`."
assert_contains "v0.2.0-rc.1 lists added /orders" "$sec" 'GET /orders'

# Case: second pre-release compares against previous v* tag (v0.2.0-rc.1), not v0.1.0.
out="$(run_notes "$R2" v0.2.0-rc.2)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "v0.2.0-rc.2 exits 0"; else fail "v0.2.0-rc.2 exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "v0.2.0-rc.2 compares against v0.2.0-rc.1" "$sec" "Compared against \`v0.2.0-rc.1\`."
assert_not_contains "v0.2.0-rc.2 omits /orders from rc.1" "$sec" 'GET /orders'
assert_contains "v0.2.0-rc.2 labels /legacy removal as breaking" "$sec" "**Breaking** \`GET /legacy\`"
assert_contains "v0.2.0-rc.2 lists added /reports" "$sec" 'GET /reports'
assert_before "v0.2.0-rc.2 puts breaking change before non-breaking change" "$sec" 'GET /legacy' 'GET /reports'

# Case: full release after rcs compares against previous full release (v0.1.0).
out="$(run_notes "$R2" v0.2.0)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "v0.2.0 exits 0"; else fail "v0.2.0 exits 0" "exit $rc"; fi
assert_contains "v0.2.0 keeps CHANGELOG.md body" "$out" "Orders, reports and health endpoints."
sec="$(api_section "$out")"
assert_contains "v0.2.0 compares against v0.1.0 (skipping rcs)" "$sec" "Compared against \`v0.1.0\`."
assert_contains "v0.2.0 includes breaking /legacy removal" "$sec" "**Breaking** \`GET /legacy\`"
assert_contains "v0.2.0 includes /orders from rc.1" "$sec" 'GET /orders'
assert_contains "v0.2.0 includes /reports from rc.2" "$sec" 'GET /reports'
assert_contains "v0.2.0 includes /health from v0.2.0" "$sec" 'GET /health'
assert_before "v0.2.0 lists breaking /legacy before non-breaking /health" "$sec" 'GET /legacy' 'GET /health'
assert_before "v0.2.0 lists breaking /legacy before non-breaking /orders" "$sec" 'GET /legacy' 'GET /orders'

# Case: no API change (commit-log body).
out="$(run_notes "$R2" v0.2.1)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "no-change release exits 0"; else fail "no-change release exits 0" "exit $rc"; fi
assert_contains "v0.2.1 uses commit-log body" "$out" "fix: readme typo"
sec="$(api_section "$out")"
assert_contains "v0.2.1 compares against v0.2.0" "$sec" "Compared against \`v0.2.0\`."
assert_contains "v0.2.1 says No API changes" "$sec" "No API changes"

# Case: untagged dry-run ref compares latest v* tag (v0.2.1) against HEAD.
out="$(run_notes "$R2" v0.0.0-dryrun+abcdef123456)"
rc=$?
if [ "$rc" -eq 0 ]; then pass "dry-run tag exits 0"; else fail "dry-run tag exits 0" "exit $rc"; fi
sec="$(api_section "$out")"
assert_contains "dry-run compares against v0.2.1" "$sec" "Compared against \`v0.2.1\`."
assert_contains "dry-run lists /dryrun from HEAD" "$sec" 'GET /dryrun'

printf '\n%s tests, %s failed\n' "$tests" "$failures"
[ "$failures" -eq 0 ]
