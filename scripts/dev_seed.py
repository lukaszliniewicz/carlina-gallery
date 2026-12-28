#!/usr/bin/env python3
"""Seed deterministic nonprivate images through real authenticated upload APIs.

With --photos, a whole invented library follows, written straight into the database.
"""

from __future__ import annotations

import argparse
import fcntl
import hashlib
import json
import os
import re
import struct
import subprocess
import sys
import tarfile
import time
import zlib
from collections.abc import Iterable
from pathlib import Path
from typing import IO, Any
from urllib.parse import urlencode

from dev import Client, DevError, Scope

FIXTURE_COUNT = 12
# A folder of the server for everybody who wants to try one. Nothing is imported from it by itself.
FAMILY = (
    "Holidays/Hel/beach.png",
    "Holidays/mountains.png",
    "Work/office.png",
    "Work/Party/cake.png",
)


def fixture_png(index: int) -> bytes:
    """Original synthetic test patterns, not photos or codec-quality fixtures."""
    width, height = [(960, 640), (640, 960), (768, 768)][index % 3]
    pixels = bytearray()
    for y in range(height):
        pixels.append(0)
        for x in range(width):
            pixels.extend(
                (
                    (x * 255 // width + index * 19) % 256,
                    (y * 255 // height + index * 31) % 256,
                    (64 + index * 13 + (x // 80 + y // 80) % 2 * 64) % 256,
                )
            )

    def chunk(kind: bytes, data: bytes) -> bytes:
        return (
            struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))
        )

    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0))
        + chunk(b"IDAT", zlib.compress(bytes(pixels)))
        + chunk(b"IEND", b"")
    )


def write_fixture(scope: Scope, place: str, image: bytes) -> None:
    """Never follows a link, because it could lead to somebody's own files."""
    path = scope.directory
    *folders, name = Path(place).parts
    for folder in folders:
        path /= folder
        if path.is_symlink():
            raise DevError("Fixture path must not be a symlink.")
        path.mkdir(mode=0o700, exist_ok=True)
    path /= name
    if path.is_symlink():
        raise DevError("Fixture path must not be a symlink.")
    path.write_bytes(image)


def seed(scope: Scope) -> None:
    scope.verify_resources()
    client = Client(scope)
    session = client.login()
    started = time.monotonic()
    try:
        if not session["memberships"]:
            created = client.request(
                "/api/v1/onboarding/library",
                {"name": "Development Photos"},
            )
            library = created["membership"]["library_id"]
        else:
            library = session["memberships"][0]["library_id"]
        for index, name in enumerate(FAMILY):
            write_fixture(scope, f"photos/Family/{name}", fixture_png(FIXTURE_COUNT + index))
        # The gallery can change the garden, so the browser checks begin with a new one.
        rose = fixture_png(FIXTURE_COUNT + len(FAMILY))
        for place in ("photos/Garden/Flowers", "fixtures"):
            write_fixture(scope, f"{place}/rose.png", rose)
        destinations = client.request("/api/v1/uploads/destinations")["destinations"]
        if not any(d["library"] == library and "folder" not in d for d in destinations):
            raise DevError("No authorized managed-original destination is available.")
        uploads: list[str] = []
        for index in range(FIXTURE_COUNT):
            filename = f"dev-pattern-{index + 1:02d}.png"
            image = fixture_png(index)
            write_fixture(scope, f"fixtures/{filename}", image)
            response = client.request(
                "/api/v1/uploads?" + urlencode({"library": library, "filename": filename}),
                image,
                {
                    "Content-Type": "image/png",
                    "Idempotency-Key": f"dev-pattern-v1-{index + 1:02d}",
                },
            )
            uploads.append(response["upload_id"])
        deadline = time.monotonic() + 180
        pending = set(uploads)
        assets: list[dict[str, Any]] = []
        while pending and time.monotonic() < deadline:
            for upload in list(pending):
                status = client.request("/api/v1/uploads/" + upload)
                if status["state"] == "ready":
                    assets.append(status)
                    pending.remove(upload)
                elif status["state"] in ("failed", "cancelled"):
                    raise DevError(
                        "A synthetic fixture upload failed; inspect aggregate job status."
                    )
            if pending:
                time.sleep(1)
        if pending:
            raise DevError("Fixture upload/inspection did not converge within 180 seconds.")
        # A delivered picture is stronger evidence than a queued job.
        deadline = time.monotonic() + 120
        waiting = [asset["asset_id"] for asset in assets]
        while waiting:
            photos = client.request("/api/v1/previews/requests", {"asset_ids": waiting})["photos"]
            for photo in photos:
                if photo["previews"].get("failed"):
                    raise DevError("The previews of a fixture could not be made.")
                small = photo["previews"].get("small")
                if small is None:
                    continue
                image = client.request("/api/v1/previews/" + small["id"], raw=True)
                if not image.startswith(b"\xff\xd8"):
                    raise DevError("A ready preview is not a JPEG.")
                waiting.remove(photo["asset_id"])
            if waiting:
                if time.monotonic() >= deadline:
                    raise DevError("The previews of the fixtures were not ready in time.")
                time.sleep(1)
        timeline = client.request("/api/v1/photos?sort=added&limit=25")
        fixture_ids = {a["asset_id"] for a in assets}
        if not fixture_ids.issubset({photo["id"] for photo in timeline["photos"]}):
            raise DevError("Ready fixtures are missing from the authorized Timeline.")
        elapsed = round(time.monotonic() - started, 3)
        summary = {
            "fixture_contract": "synthetic-png-v1",
            "count": FIXTURE_COUNT,
            "ready_uploads": len(assets),
            "delivered_previews": len(assets),
            "elapsed_seconds": elapsed,
            "qualification": "development-smoke-only",
        }
        (scope.directory / "seed-summary.json").write_text(json.dumps(summary, indent=2) + "\n")
        print(json.dumps(summary))
    finally:
        client.logout()


# Every invented photo gets the pictures of an uploaded pattern of the same shape. The
# checksums make sure that these are the patterns, and not photos with such a name.
# The answers are the names of two files, a new one and the one that it stands for.
BORROW_PICTURES = """
WITH pattern AS (
    SELECT preview.*, row_number() OVER (alike ORDER BY revision_id) AS place, count(*) OVER alike AS total
    FROM carlina.previews AS preview JOIN carlina.asset_revisions AS revision USING (revision_id)
    WHERE revision.sha256 IN (PATTERNS)
    WINDOW alike AS (PARTITION BY size, preview.height > preview.width)
)
UPDATE carlina.previews AS preview
SET width = pattern.width, height = pattern.height, byte_length = pattern.byte_length, sha256 = pattern.sha256
FROM pattern, carlina.asset_revisions AS revision
WHERE revision.revision_id = preview.revision_id AND revision.inspection_version = 'library'
    AND pattern.size = CASE preview.size WHEN 'large' THEN 'medium' ELSE preview.size END
    AND (pattern.height > pattern.width) = (preview.height > preview.width)
    AND pattern.place = 1 + abs(hashtext(preview.asset_id::text)) % pattern.total
RETURNING format('previews/%s/%s.jpg', left(preview.preview_id::text, 2), preview.preview_id),
    format('previews/%s/%s.jpg', left(pattern.preview_id::text, 2), pattern.preview_id)
"""
BORROW_FACES = """
WITH pattern AS (
    SELECT preview.*, row_number() OVER (ORDER BY revision_id) AS place, count(*) OVER () AS total
    FROM carlina.previews AS preview JOIN carlina.asset_revisions AS revision USING (revision_id)
    WHERE revision.sha256 IN (PATTERNS) AND size = 'small' AND preview.height = preview.width
)
UPDATE carlina.faces AS face SET byte_length = pattern.byte_length, sha256 = pattern.sha256
FROM pattern, carlina.asset_revisions AS revision
WHERE revision.revision_id = face.revision_id AND revision.inspection_version = 'library'
    AND pattern.place = 1 + abs(hashtext(face.face_id::text)) % pattern.total
RETURNING format('faces/%s/%s.jpg', left(face.face_id::text, 2), face.face_id),
    format('previews/%s/%s.jpg', left(pattern.preview_id::text, 2), pattern.preview_id)
"""


def borrow_pictures(statement: str) -> str:
    checksums = (hashlib.sha256(fixture_png(index)).hexdigest() for index in range(FIXTURE_COUNT))
    return statement.replace("PATTERNS", ", ".join(f"'{checksum}'" for checksum in checksums))


def keep_faces(scope: Scope) -> str:
    """Nobody has to look for faces in the invented photos, which have some already."""
    source = (scope.root / "internal/media/faces.go").read_text(encoding="utf-8")
    detector = re.search(r'FaceDetector = "([\w-]+)"', source)
    if not detector:
        raise DevError("The name of what looks for faces was not found.")
    return f"UPDATE carlina.face_searches SET detector = '{detector[1]}' WHERE detector = 'library'"


def link_pictures(pairs: Iterable[bytes], archive: IO[bytes]) -> int:
    """Write an archive that gives a file a second name. That takes no space."""
    count = 0
    with tarfile.open(fileobj=archive, mode="w|") as links:
        for pair in pairs:
            own, pattern = pair.decode().split()
            link = tarfile.TarInfo(own)
            link.type, link.linkname = tarfile.LNKTYPE, pattern
            links.addfile(link)
            count += 1
    return count


def add_library(scope: Scope, photos: int) -> None:
    psql = ["exec", "-T", "db", "psql", "-U", "postgres", "-d", "carlina_dev", "-qAt"]
    psql += ["-F", " ", "-v", "ON_ERROR_STOP=1"]
    options = ["-c", f"SET library.photos = {photos}", "-c", "SET library.person = 'dev.admin'"]
    started = time.monotonic()
    log = scope.directory / "logs" / "library.log"
    with log.open("wb") as output:
        for name in ("library.sql", "faces.sql"):
            with (scope.root / "internal/testlibrary" / name).open("rb") as script:
                filled = subprocess.run(
                    scope.compose_command(*psql, *options, "-f", "-", "-c", "VACUUM ANALYZE"),
                    cwd=scope.root,
                    env=scope.env,
                    stdin=script,
                    stdout=output,
                    stderr=subprocess.STDOUT,
                    check=False,
                )
            if filled.returncode:
                raise DevError(f"{name} failed; the library may be there already. See {log}.")
    borrow = [
        argument
        for statement in (BORROW_PICTURES, BORROW_FACES)
        for argument in ("-c", borrow_pictures(statement))
    ]
    with (
        subprocess.Popen(
            scope.compose_command(*psql, *borrow, "-c", keep_faces(scope)),
            cwd=scope.root,
            env=scope.env,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
        ) as pairs,
        subprocess.Popen(
            scope.compose_command(
                "exec", "-T", "api", "tar", "--extract", "--directory", "/data/previews"
            ),
            cwd=scope.root,
            env=scope.env,
            stdin=subprocess.PIPE,
        ) as store,
    ):
        assert pairs.stdout is not None and store.stdin is not None
        pictures = link_pictures(pairs.stdout, store.stdin)
        store.stdin.close()
    if pairs.returncode or store.returncode:
        raise DevError("The pictures of the library could not be linked.")
    # This finds the places of the photos.
    scope.cli("migrate", timeout=900)
    # The gallery notices at its start that these photos are missing in its list.
    scope.compose("restart", "api", label="restart")
    elapsed = round(time.monotonic() - started)
    print(json.dumps({"photos": photos, "pictures": pictures, "elapsed_seconds": elapsed}))


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--photos", type=int, default=0, help="add a library of this size, at least 1000"
    )
    photos = parser.parse_args().photos
    if photos and photos < 1000:
        parser.error("a library has at least 1000 photos")
    scope = Scope()
    try:
        scope.initialize()
        with os.fdopen(
            os.open(
                scope.directory / "operation.lock",
                os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW,
                0o600,
            ),
            "a",
        ) as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise DevError("Another development lifecycle operation is running.") from None
            seed(scope)
            if photos:
                add_library(scope, photos)
    except (DevError, OSError, ValueError) as error:
        message = str(error) if isinstance(error, DevError) else type(error).__name__
        sys.exit(f"dev-seed: {message}")


if __name__ == "__main__":
    main()
