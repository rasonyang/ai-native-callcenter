#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Fail if a service of a rendered release config would ask the registry for an
image that is already on the host.

With the release overlay a plain `docker compose pull` must work with the
registry out of reach when the images are present, as in a rollback (#1150),
so every service that names an image needs pull_policy: missing.

    docker compose -f ... -f compose.release.yml ... config --format json | scripts/stack-pull-policy-check.py
"""
import json
import sys

config = json.load(sys.stdin)
if not config.get("services"):
    sys.exit("stack-pull-policy-check: the config has no services")
bad = [
    f"{name} ({svc['image']}): pull_policy is {svc.get('pull_policy', 'unset')!r}, not 'missing'"
    for name, svc in sorted(config["services"].items())
    if svc.get("image") and svc.get("pull_policy") != "missing"
]
if bad:
    print("stack-pull-policy-check: a pull would need the registry for an image on the host:", file=sys.stderr)
    for b in bad:
        print("  " + b, file=sys.stderr)
    sys.exit(1)
