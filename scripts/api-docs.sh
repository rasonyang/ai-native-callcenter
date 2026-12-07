#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Renders the API reference a full release publishes on this repository's
# GitHub Pages site (https://rasonyang.dev/ai-native-callcenter/api/):
#
#   scripts/api-docs.sh [outdir]        (default: bin/api-docs)
#
# writes into <outdir>
#   api/index.html      Scalar's standalone API reference, loaded from jsDelivr
#                       at the version pinned below, reading ./openapi.json
#   api/openapi.json    docs/openapi.json, byte for byte: the bytes the binary
#                       embeds and serves at /api/v1/openapi.json
#
# The page is read-only. The test-request and API-client buttons are hidden:
# the contract's server is the relative /api/v1 of a running deployment, which
# means nothing on the Pages site. For the same reason the server and the code
# samples resolve it against a placeholder origin (aicc.example.com, a name
# reserved for examples), not the page's own, which would name the Pages site
# as the API's host. It loads the contract by a relative URL, because the site
# lives under a sub-path. It turns off what Scalar offers beyond reading the
# contract (its AI agent, which uploads the document to Scalar, the developer
# tools it shows on a local address, telemetry), so the page fetches nothing
# but the script below and its own openapi.json.
#
# To look at it, serve <outdir> over HTTP and open /api/ (a browser will not
# fetch openapi.json for a page opened from file://):
#
#   python3 -m http.server -b 127.0.0.1 -d bin/api-docs 8000

set -eu

# An exact version, never a range: the page a release publishes runs the code
# that was checked. The script is the npm file itself (dist/browser/
# standalone.js, served unchanged by jsDelivr); the package's bare URL serves
# a copy jsDelivr minifies again, whose bytes can change. The integrity hash
# makes the browser refuse any other bytes. To move the version, take the
# latest (npm view @scalar/api-reference version), set both values, then run
# `make api-docs` and check the page in a browser:
#
#   curl -fsSL <the script URL> | openssl dgst -sha384 -binary | openssl base64 -A
scalar_version=1.87.0
scalar_integrity=sha384-+sgZYb2eSTs2GLw3iFI0qYbCoogQntMNTpDj7r+JdL53zyrzVGjlh2zhF9SPmc7M

die() {
    printf 'api-docs: %s\n' "$*" >&2
    exit 1
}

[ $# -le 1 ] || die "usage: scripts/api-docs.sh [outdir]"

root=$(cd "$(dirname "$0")/.." && pwd)
spec=$root/docs/openapi.json
[ -f "$spec" ] || die "no contract at $spec"

out=${1:-$root/bin/api-docs}
mkdir -p "$out/api"
out=$(cd "$out" && pwd)

cp "$spec" "$out/api/openapi.json"

cat >"$out/api/index.html" <<EOF
<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1" />
    <title>AI Native Call Center API reference</title>
  </head>
  <body>
    <div id="app"></div>
    <script
      src="https://cdn.jsdelivr.net/npm/@scalar/api-reference@$scalar_version/dist/browser/standalone.js"
      integrity="$scalar_integrity"
      crossorigin="anonymous"></script>
    <script>
      Scalar.createApiReference('#app', {
        url: './openapi.json',
        baseServerURL: 'https://aicc.example.com',
        hideTestRequestButton: true,
        hideClientButton: true,
        documentDownloadType: 'direct',
        agent: { disabled: true },
        showDeveloperTools: 'never',
        telemetry: false,
      })
    </script>
  </body>
</html>
EOF

printf 'api-docs: %s\n' "$out/api/index.html" "$out/api/openapi.json"
