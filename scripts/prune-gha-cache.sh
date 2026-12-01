#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Deletes the GitHub Actions caches whose key starts with PREFIX, keeping the
# KEEP newest by creation time (#755). The Go build caches are saved under a
# key of their own per commit on main, so without this they pile up until the
# repository's 10 GB limit evicts the least recently used entries, which can
# be the image workflow's buildkit blobs rather than an old Go cache.
#
#   scripts/prune-gha-cache.sh PREFIX [KEEP]     KEEP defaults to 2
#
# Needs the gh CLI, GH_TOKEN and GH_REPO (or a checkout), and `actions: write`.
set -eu

prefix="${1:?usage: prune-gha-cache.sh PREFIX [KEEP]}"
keep="${2:-2}"

ids="$(gh cache list --key "$prefix" --sort created_at --order desc --limit 100 --json id --jq '.[].id')"
printf '%s\n' "$ids" | sed '/^$/d' | tail -n +"$((keep + 1))" | while read -r id; do
  echo "deleting cache $id (prefix $prefix, keeping the newest $keep)"
  gh cache delete "$id"
done
