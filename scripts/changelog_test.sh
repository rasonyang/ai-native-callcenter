#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Unit tests for scripts/changelog.sh, run on fixtures in a temporary directory:
#
#   sh scripts/changelog_test.sh
#
# POSIX sh. Nothing outside the temporary directory is read or written, except
# that scripts/release-notes.sh is copied into it, to check that the section
# `release` writes is the one that script prints.

here=$(cd "$(dirname "$0")" && pwd)
script=$here/changelog.sh

failures=0
tests=0
TMP=$(mktemp -d "${TMPDIR:-/tmp}/aicc-changelog-test.XXXXXX")
trap 'rm -rf "$TMP"' EXIT

eq() { # name got want
	tests=$((tests + 1))
	if [ "$2" = "$3" ]; then
		printf 'ok   %s\n' "$1"
	else
		failures=$((failures + 1))
		printf 'FAIL %s\n  got:  %s\n  want: %s\n' "$1" "$2" "$3"
	fi
}

# fresh <name>: a clean fixture directory with the earlier release and the README.
fresh() {
	W=$TMP/$1
	rm -rf "$W"
	mkdir -p "$W/changelog.d" "$W/scripts"
	printf '# Changelog\n\nPreamble line.\n\n' >"$W/CHANGELOG.md"
	cat >>"$W/CHANGELOG.md" <<'EOT'
## v9.9.8 - 2026-01-02

### Fixed

- An older fix (#1).
  Wrapped line.

### Docs and CI

- An older note (#2).
EOT
	printf 'The convention.\n' >"$W/changelog.d/README.md"
	CHANGELOG_DIR=$W/changelog.d
	CHANGELOG_FILE=$W/CHANGELOG.md
	export CHANGELOG_DIR CHANGELOG_FILE
}

frag() { printf '%s\n' "$2" >"$W/changelog.d/$1"; }

# runs <name> <want-exit-0|fail> <message-fragment> command...: the command
# exits as wanted and its stderr holds the fragment.
rejects() { # name file-or-text command...
	_name=$1
	_want=$2
	shift 2
	_err=$("$@" 2>&1 >/dev/null)
	_rc=$?
	if [ "$_rc" -ne 0 ] && printf '%s' "$_err" | grep -qF -- "$_want"; then
		eq "$_name" yes yes
	else
		eq "$_name (exit $_rc, stderr: $_err)" no yes
	fi
}

# The scenario of the issue.
fresh release
frag 12.fixed.md '- Twelve fixed.'
frag 7.changed.md '- Seven changed.
  Wrapped.'
frag 7.upgrade.md '- Seven upgrade.'
frag 7.changed.2.md '- Seven changed, second.'
frag 30.ci.md '- Thirty ci.'
cp "$W/CHANGELOG.md" "$TMP/before.md"

if sh "$script" check; then eq "check passes on valid fragments" yes yes; else eq "check passes on valid fragments" no yes; fi

want='### Upgrade notes

- Seven upgrade.

### Changed

- Seven changed.
  Wrapped.
- Seven changed, second.

### Fixed

- Twelve fixed.

### Docs and CI

- Thirty ci.'
eq "preview" "$(sh "$script" preview)" "$want"

cp "$script" "$W/scripts/changelog.sh"
cp "$here/release-notes.sh" "$W/scripts/release-notes.sh"
sh "$script" release v9.9.9 2026-03-04 2>/dev/null
eq "release exits 0" "$?" 0
eq "release heading is the first section" "$(sed -n 5p "$W/CHANGELOG.md")" "## v9.9.9 - 2026-03-04"
eq "a blank line follows the heading" "$(sed -n 6p "$W/CHANGELOG.md")" ""
eq "the preamble is untouched" "$(head -n 4 "$W/CHANGELOG.md")" "$(head -n 4 "$TMP/before.md")"
got=$(awk '/^## v9\.9\.9/ { on = 1; next } /^## v9\.9\.8/ { on = 0 } on' "$W/CHANGELOG.md")
eq "release section, order and empty sections" "$got" "
$want"
eq "no empty Added heading" "$(grep -c '^### Added' "$W/CHANGELOG.md")" 0
eq "the earlier release is byte-identical" \
	"$(sed -n '/^## v9\.9\.8/,$p' "$W/CHANGELOG.md" | cksum)" \
	"$(sed -n '/^## v9\.9\.8/,$p' "$TMP/before.md" | cksum)"
eq "the directory holds only the README" "$(find "$W/changelog.d" -mindepth 1 | sed 's|.*/||')" "README.md"
want_notes=$(printf '%s\n' "$want")
got_notes=$(cd "$W" && bash scripts/release-notes.sh v9.9.9 | awk '/^## The images$/ { exit } { print }' | awk '{ l[NR] = $0 } END { n = NR; while (n > 0 && l[n] == "") n--; for (i = 1; i <= n; i++) print l[i] }')
eq "release-notes.sh prints exactly the assembled section" "$got_notes" "$want_notes"

# release refuses
rejects "release without fragments is refused" "no fragments" sh "$script" release v9.9.10
fresh again
frag 1.fixed.md '- One.'
sh "$script" release v9.9.9 2026-03-04 2>/dev/null
frag 2.fixed.md '- Two.'
rejects "release of an existing tag is refused" "already has a section" sh "$script" release v9.9.9
eq "the refused release keeps the fragment" "$(find "$W/changelog.d" -type f | sort | sed 's|.*/||' | tr '\n' ' ')" "2.fixed.md README.md "
frag 3.bugfix.md '- Bad.'
rejects "release is refused when check fails" "3.bugfix.md" sh "$script" release v9.9.11

# numeric order, not text order
fresh numeric
frag 12.fixed.md '- Twelve.'
frag 9.fixed.md '- Nine.'
frag 100.fixed.md '- Hundred.'
eq "9 sorts before 12 before 100" "$(sh "$script" preview | grep '^- ' | tr '\n' ' ')" "- Nine. - Twelve. - Hundred. "

# check failures name the file
fresh bad1
frag notes.md '- Notes.'
rejects "check names notes.md" "notes.md" sh "$script" check
fresh bad2
frag 12.bugfix.md '- Bug.'
rejects "check names 12.bugfix.md" "12.bugfix.md" sh "$script" check
rejects "check says why for 12.bugfix.md" "unknown section" sh "$script" check
fresh bad3
printf '\n  \n' >"$W/changelog.d/12.fixed.md"
rejects "check names an empty 12.fixed.md" "12.fixed.md" sh "$script" check
fresh bad4
frag 5.fixed.md '- Entry.'
printf '## Unreleased\n\n### Fixed\n\n- Held entry.\n\n' >"$TMP/unrel"
{ head -n 4 "$W/CHANGELOG.md"; cat "$TMP/unrel"; tail -n +5 "$W/CHANGELOG.md"; } >"$TMP/c" && cp "$TMP/c" "$W/CHANGELOG.md"
rejects "check fails on an Unreleased section" "Unreleased" sh "$script" check
fresh bad5
frag 5.fixed.md '- Entry.'
frag 5.fixed.x.md '- Entry.'
rejects "check names a malformed suffix" "5.fixed.x.md" sh "$script" check

fresh allsections
frag 1.ci.md '- Ci.'
frag 1.removed.md '- Removed.'
frag 1.fixed.md '- Fixed.'
frag 1.changed.md '- Changed.'
frag 1.added.md '- Added.'
frag 1.breaking.md '- Breaking.'
frag 1.upgrade.md '- Upgrade.'
frag 1.security.md '- Security.'
eq "the eight sections in release order" "$(sh "$script" preview | grep '^### ' | tr '\n' '|')" \
	"### Security|### Upgrade notes|### Breaking (API)|### Added|### Changed|### Fixed|### Removed|### Docs and CI|"

printf '\n%s tests, %s failed\n' "$tests" "$failures"
[ "$failures" -eq 0 ]
