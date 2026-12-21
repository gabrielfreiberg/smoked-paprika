#!/usr/bin/env python3
"""Mac only: export locally available, checksum-verified photos to a private tar."""

import argparse
import hashlib
import io
import os
from pathlib import Path
import sqlite3
import tarfile


def export(data_dir, destination):
    database = data_dir / "Database/Paprika.sqlite"
    with sqlite3.connect(database.as_uri() + "?mode=ro", uri=True) as db:
        needed = {h.lower() for h, in db.execute(
            "SELECT ZPHOTOHASH FROM ZRECIPE UNION SELECT ZPHOTOHASH FROM ZRECIPEPHOTO"
        ) if h}
    count = 0
    with tarfile.open(destination, "x") as tar:
        for path in (data_dir / "Photos").rglob("*"):
            if path.is_symlink() or not path.is_file():
                continue
            data = path.read_bytes()
            digest = hashlib.sha256(data).hexdigest()
            if not data or digest not in needed:
                continue
            info = tarfile.TarInfo(digest)
            info.size = len(data)
            info.mode = 0o600
            tar.addfile(info, io.BytesIO(data))
            count += 1
            needed.remove(digest)
    print(f"Exported {count} verified files. {len(needed)} more need cloud download.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("destination", type=Path, help="New tar archive")
    parser.add_argument("--data-dir", type=Path, default=Path.home() / "Library/Group Containers/72KVKW69K8.com.hindsightlabs.paprika.mac.v3/Data")
    args = parser.parse_args()
    os.umask(0o077)
    export(args.data_dir.resolve(), args.destination)
