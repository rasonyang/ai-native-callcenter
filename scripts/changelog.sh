#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Changelog fragments: one file per entry under changelog.d/, assembled into
# CHANGELOG.md when a release is prepared. A pull request adds fragments and
# never edits CHANGELOG.md, so two pull requests cannot conflict there.
#
#   scripts/changelog.sh preview               print the pending sections
#   scripts/changelog.sh release <tag> [date]  write "## <tag> - <date>" into CHANGELOG.md
#   scripts/changelog.sh check                 validate fragments and CHANGELOG.md
#
# The convention is in changelog.d/README.md. POSIX sh and awk only.
#
# CHANGELOG_DIR and CHANGELOG_FILE point the script elsewhere (the unit test
# uses a temporary directory); by default they are in the repository root.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
dir=${CHANGELOG_DIR:-$root/changelog.d}
file=${CHANGELOG_FILE:-$root/CHANGELOG.md}

# Section suffixes in the order a release prints them, and their headings.
sections="security upgrade breaking added changed fixed removed ci"

heading() {
	case "$1" in
	security) echo "Security" ;;
	upgrade) echo "Upgrade notes" ;;
	breaking) echo "Breaking (API)" ;;
	added) echo "Added" ;;
	changed) echo "Changed" ;;
	fixed) echo "Fixed" ;;
	removed) echo "Removed" ;;
	ci) echo "Docs and CI" ;;
	esac
}

usage() {
	echo "usage: $(basename "$0") preview | release <tag> [date] | check" >&2
	exit 2
}

# Prints the fragment files of one section, by number then by suffix.
fragments_of() {
	for f in "$dir"/*.md; do
		[ -f "$f" ] || continue
		b=$(basename "$f")
		[ "$b" = README.md ] && continue
		printf '%s\n' "$b"
	done | awk -F. -v sec="$1" '
		$2 == sec {
			n = ($3 == "md") ? 1 : $3
			printf "%d %d %s\n", $1, n, $0
		}' | sort -k1,1n -k2,2n | awk '{ print $3 }'
}

do_check() {
	bad=0
	for f in "$dir"/*; do
		[ -e "$f" ] || continue
		b=$(basename "$f")
		[ "$b" = README.md ] && continue
		if [ ! -f "$f" ]; then
			echo "changelog: $b: not a file" >&2
			bad=1
			continue
		fi
		if ! printf '%s\n' "$b" | grep -Eq '^[0-9]+\.[a-z]+(\.[0-9]+)?\.md$'; then
			echo "changelog: $b: the name must be <number>.<section>.md or <number>.<section>.<n>.md (see changelog.d/README.md)" >&2
			bad=1
			continue
		fi
		sec=$(printf '%s\n' "$b" | cut -d. -f2)
		case " $sections " in
		*" $sec "*) ;;
		*)
			echo "changelog: $b: unknown section \"$sec\" (one of: $sections)" >&2
			bad=1
			continue
			;;
		esac
		if ! grep -q '[^[:space:]]' "$f"; then
			echo "changelog: $b: the fragment is empty" >&2
			bad=1
		fi
	done
	if [ -f "$file" ] && grep -Eq '^## Unreleased[[:space:]]*$' "$file"; then
		echo "changelog: $(basename "$file"): a \"## Unreleased\" section is not used; entries go in changelog.d/ (see changelog.d/README.md)" >&2
		bad=1
	fi
	return "$bad"
}

# Prints the assembled sections: "### Heading", a blank line, the fragments'
# text; sections separated by one blank line, no blank line at the end.
assemble() {
	first=1
	for sec in $sections; do
		list=$(fragments_of "$sec")
		[ -n "$list" ] || continue
		[ "$first" = 1 ] || echo
		first=0
		printf '### %s\n\n' "$(heading "$sec")"
		for b in $list; do
			awk '{ l[NR] = $0 } END { n = NR; while (n > 0 && l[n] ~ /^[ \t]*$/) n--; for (i = 1; i <= n; i++) print l[i] }' "$dir/$b"
		done
	done
}

has_fragments() {
	for sec in $sections; do
		[ -z "$(fragments_of "$sec")" ] || return 0
	done
	return 1
}

do_release() {
	tag=${1:-}
	[ -n "$tag" ] || usage
	date=${2:-$(date -u +%Y-%m-%d)}
	do_check || { echo "changelog: check failed, nothing written" >&2; exit 1; }
	if ! has_fragments; then
		echo "changelog: no fragments in $dir, nothing to release" >&2
		exit 1
	fi
	[ -f "$file" ] || { echo "changelog: $file does not exist" >&2; exit 1; }
	bare=${tag#v}
	if awk -v tag="$tag" -v bare="$bare" '
		/^## / {
			h = substr($0, 4)
			sub(/[ \t]+-.*$/, "", h)
			sub(/[ \t]+$/, "", h)
			if (h == tag || h == bare || h == "[" tag "]" || h == "[" bare "]") found = 1
		}
		END { exit(found ? 0 : 1) }' "$file"; then
		echo "changelog: $file already has a section for $tag" >&2
		exit 1
	fi

	tmp=$(mktemp "${TMPDIR:-/tmp}/changelog.XXXXXX")
	trap 'rm -f "$tmp"' EXIT
	line=$(grep -n '^## ' "$file" | head -n 1 | cut -d: -f1 || true)
	if [ -n "$line" ]; then
		head -n "$((line - 1))" "$file" >"$tmp"
	else
		cat "$file" >"$tmp"
		printf '\n' >>"$tmp"
	fi
	{
		printf '## %s - %s\n\n' "$tag" "$date"
		assemble
		[ -z "$line" ] || printf '\n'
	} >>"$tmp"
	[ -z "$line" ] || tail -n "+$line" "$file" >>"$tmp"

	cat "$tmp" >"$file"
	for sec in $sections; do
		for b in $(fragments_of "$sec"); do
			rm -f "$dir/$b"
		done
	done
	echo "changelog: wrote $tag - $date into $(basename "$file")" >&2
}

cmd=${1:-}
[ -n "$cmd" ] || usage
shift
case "$cmd" in
preview)
	do_check || exit 1
	assemble
	;;
release) do_release "$@" ;;
check) do_check ;;
*) usage ;;
esac
