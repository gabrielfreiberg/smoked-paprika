#!/usr/bin/env python3
"""Verify an exported Paprika snapshot offline, optionally decoding its images."""

import argparse
import base64
import hashlib
import json
import re
from pathlib import Path


def verify(root, extract):
    catalog = json.loads((root / "library.json").read_bytes())
    if catalog["format"] not in (1, 2):
        raise ValueError("Unknown backup format")
    recipes = catalog["recipes"]
    photos = catalog["photos"]
    groups = ["recipes", "categories", "photos", "cookbooks"]
    if catalog["format"] == 2:
        groups += ["mealtypes", "meals", "menus", "menuitems"]
    for group in groups:
        rows = catalog[group]
        ids = {r["uid"] for r in rows}
        if not all(ids) or len(ids) != len(rows):
            raise ValueError(f"Invalid or duplicate ID: {group}")
        if catalog["format"] == 2 and not isinstance(catalog["revision"][group], int):
            raise ValueError(f"Missing revision: {group}")
    required = {("photo", p["uid"]) for p in photos}
    required.update(("recipe", r["uid"]) for r in recipes if r.get("photo") or r.get("photo_hash"))
    checked = {}
    if extract:
        extract.mkdir(mode=0o700)
    for asset in catalog["assets"]:
        required.discard((asset["kind"], asset["uid"]))
        path = asset["file"]
        if not re.fullmatch(r"images/[0-9]+\.json", path):
            raise ValueError("Unexpected image path")
        if path not in checked:
            obj = json.loads((root / path).read_bytes())
            data = base64.b64decode(obj["data"], validate=True)
            checked[path] = hashlib.sha256(data).hexdigest()
            if extract and checked[path] == asset["sha256"]:
                ext = {"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp",
                       "image/gif": ".gif"}.get(obj["media_type"], ".bin")
                (extract / (Path(path).stem + ext)).write_bytes(data)
        if checked[path] != asset["sha256"]:
            raise ValueError(f"Checksum mismatch: {path}")
    if required:
        raise ValueError(f"Missing {len(required)} image references")
    if catalog["format"] == 2:
        print("Verified planner collections: " + ", ".join(
            f"{len(catalog[key])} {key}" for key in groups[4:]))
    print(f"Verified {len(recipes)} recipes, {len(photos)} photo records, "
          f"{len(catalog['assets'])} image references, {len(checked)} unique files.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("snapshot", type=Path)
    parser.add_argument("--extract", type=Path, help="New directory for decoded images")
    args = parser.parse_args()
    verify(args.snapshot, args.extract)
