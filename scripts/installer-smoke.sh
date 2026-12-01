#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Smoke install of a release: builds the bundle for <tag> exactly as the
# release does, runs the stamped install.sh from it on this Linux host against
# the published images, and requires `aicc doctor` to report no FAIL.
#
#   scripts/installer-smoke.sh <tag>
#
# The images rasonyang/ai-native-callcenter:<tag> and
# rasonyang/freeswitch-aicc:<tag> must already be on Docker Hub, because the
# installer pulls them. Run as a user that can sudo without a password (a
# GitHub-hosted runner). It installs into /opt/aicc with --provider none (the
# bot never answers, so no key is needed) and removes the install, its volumes
# and the directory afterwards, pass or fail. LAN agents and audio are not
# exercised here; they stay in docs/install-verification.md.

set -eu

die() {
    printf 'installer-smoke: %s\n' "$*" >&2
    exit 1
}

[ $# -eq 1 ] || die "usage: scripts/installer-smoke.sh <tag>"
tag=$1
[ "$(uname -s)" = Linux ] || die "this smoke test installs into /opt/aicc and needs Linux"

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/aicc-smoke.XXXXXX")
log=$work/install.log
installed=0

cleanup() {
    status=$?
    if [ "$status" -ne 0 ] && [ -f /opt/aicc/docker-compose.yml ]; then
        printf '\n--- container state and logs ---\n' >&2
        (cd /opt/aicc && sudo docker compose ps -a && sudo docker compose logs --tail 200) >&2 || true
    fi
    if [ "$installed" = 1 ]; then
        sudo sh "$work/assets/install.sh" --uninstall --purge --yes >&2 || true
    fi
    rm -rf "$work"
    exit "$status"
}
trap cleanup EXIT

"$root/scripts/release-bundle.sh" "$tag" "$work/assets"
(cd "$work/assets" && sha256sum -c checksums.txt)

sudo docker volume ls -q | sort >"$work/volumes.before"
sudo docker volume ls -q --filter label=com.docker.volume.anonymous | sort >"$work/anon.before"

# The bundle comes from the directory just built: the GitHub release that
# would serve it does not exist yet. pipefail is not POSIX, so the installer's
# status is carried through a file.
installed=1
{
    rc=0
    sudo env "AICC_INSTALL_BUNDLE_DIR=$work/assets" \
        sh "$work/assets/install.sh" --provider none --yes 2>&1 || rc=$?
    echo "$rc" >"$work/status"
} | tee "$log"
[ "$(cat "$work/status")" = 0 ] || die "install.sh failed"

# The installer exits non-zero when doctor does; the log is checked as well so
# that a FAIL line can never be passed over.
grep -q 'aicc doctor' "$log" || die "the installer never ran aicc doctor"
if grep -E '^FAIL ' "$log"; then
    die "a check reported FAIL"
fi
printf 'installer-smoke: %s installed and aicc doctor passed\n' "$tag"

# No volume the stack did not name (#763): the running stack holds no anonymous
# volume, and after --uninstall and --uninstall --purge the host's volumes are
# what they were before the install. The comparison is against the list taken
# first, so volumes of other software on a shared runner do not count.
after=$work/volumes.after
sudo docker volume ls -q --filter label=com.docker.volume.anonymous | sort >"$work/anon.up"
comm -13 "$work/anon.before" "$work/anon.up" >"$after"
if [ -s "$after" ]; then
    cat "$after" >&2
    die "the running stack created anonymous volumes (listed above)"
fi
sudo sh "$work/assets/install.sh" --uninstall --yes >&2
sudo sh "$work/assets/install.sh" --uninstall --purge --yes >&2
installed=0
sudo docker volume ls -q | sort >"$work/volumes.end"
comm -13 "$work/volumes.before" "$work/volumes.end" >"$after"
if [ -s "$after" ]; then
    cat "$after" >&2
    die "the volumes above remain after --uninstall --purge"
fi
printf 'installer-smoke: no volume left behind after --uninstall --purge\n'
