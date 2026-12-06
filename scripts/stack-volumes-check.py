#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Fail if a service of the rendered compose config leaves an image-declared
volume path without a mount.

Docker gives every container an anonymous volume for each VOLUME path of its
image that nothing mounts, and `docker compose down` leaves it behind (#763).
The declared paths are known for the two images the stack runs with VOLUMEs:
postgres (the one-shot lua-role and the macOS netns use it only for its
client) and the switch image, whose list is read from freeswitch/Dockerfile so
a new VOLUME there is caught here.

    docker compose -f ... config --format json | scripts/stack-volumes-check.py
"""
import json
import pathlib
import re
import sys

root = pathlib.Path(__file__).resolve().parent.parent
dockerfile = (root / "freeswitch" / "Dockerfile").read_text()
m = re.search(r"^VOLUME\s+(\[.*\])\s*$", dockerfile, re.M)
if not m:
    sys.exit("stack-volumes-check: no VOLUME line in freeswitch/Dockerfile")
switch_paths = json.loads(m.group(1))

declared = [
    ("postgres:", ["/var/lib/postgresql"]),
    ("freeswitch-aicc", switch_paths),
]

config = json.load(sys.stdin)
bad = []
for name, svc in config.get("services", {}).items():
    image = svc.get("image", "")
    mounted = {v.get("target") for v in svc.get("volumes", [])}
    mounted |= set(svc.get("tmpfs", []))
    for needle, paths in declared:
        if needle in image:
            for p in paths:
                if p not in mounted:
                    bad.append(f"{name} ({image}): {p} is a VOLUME of the image and has no mount")
if bad:
    print("stack-volumes-check: anonymous volumes would be created:", file=sys.stderr)
    for b in bad:
        print("  " + b, file=sys.stderr)
    sys.exit(1)
