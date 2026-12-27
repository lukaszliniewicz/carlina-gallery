#!/usr/bin/env python3
"""Seed deterministic nonprivate images through real authenticated upload APIs."""

from __future__ import annotations

import fcntl
import json
import os
import struct
import sys
import time
import zlib
from typing import Any
from urllib.parse import urlencode

from dev import Client, DevError, Scope

FIXTURE_COUNT = 12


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


def seed(scope: Scope) -> None:
    scope.verify_resources()
    client = Client(scope)
    session = client.login()
    started = time.monotonic()
    try:
        if not session["memberships"]:
            created = client.request(
                "/api/v1/onboarding/library",
                {
                    "name": "Development Photos",
                    "derivative_policy": {"mode": "recommended"},
                },
            )
            library = created["membership"]["library_id"]
        else:
            library = session["memberships"][0]["library_id"]
        client.request("/api/v1/onboarding/ai/skip", {})
        policy_path = f"/api/v1/libraries/{library}/derivative-policy"
        policy = client.request(policy_path)
        if policy["state"] != "active":
            client.request(
                policy_path + "/activations",
                {
                    "expected_generation": policy["generation"],
                    "derivative_policy": policy.get("selection", {"mode": "recommended"}),
                },
                {"Idempotency-Key": f"dev-policy-{policy['generation']}"},
            )
        destinations = client.request("/api/v1/uploads/destinations")["destinations"]
        destination = next(
            (
                d
                for d in destinations
                if d["kind"] == "managed_originals" and d["library_id"] == library
            ),
            None,
        )
        if destination is None:
            raise DevError("No authorized managed-original destination is available.")
        uploads: list[str] = []
        for index in range(FIXTURE_COUNT):
            filename = f"dev-pattern-{index + 1:02d}.png"
            image = fixture_png(index)
            path = scope.directory / "fixtures" / filename
            if path.is_symlink():
                raise DevError("Fixture path must not be a symlink.")
            path.write_bytes(image)
            response = client.request(
                "/api/v1/uploads?"
                + urlencode({"destination_id": destination["id"], "filename": filename}),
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
        # An actual ready thumbnail delivery is stronger evidence than a queued job.
        for asset in assets:
            api_path = f"/api/v1/gallery/assets/{asset['asset_id']}/derivatives"
            deadline = time.monotonic() + 120
            while True:
                result = client.request(api_path, {"recipe": "micro", "formats": ["jpeg"]})
                item = result["items"][0]
                if item["state"] == "ready":
                    image = client.request(
                        "/api/v1/gallery/derivatives/" + item["derivative"]["id"],
                        raw=True,
                    )
                    if not image.startswith(b"\xff\xd8"):
                        raise DevError("Ready thumbnail did not deliver actual JPEG bytes.")
                    break
                if item["state"] == "failed" or time.monotonic() >= deadline:
                    raise DevError("Fixture thumbnail did not converge within its bound.")
                time.sleep(1)
        timeline = client.request("/api/v1/gallery/timeline?limit=25")
        fixture_ids = {a["asset_id"] for a in assets}
        if not fixture_ids.issubset({a["asset_id"] for a in timeline["items"]}):
            raise DevError("Ready fixtures are missing from the authorized Timeline.")
        elapsed = round(time.monotonic() - started, 3)
        summary = {
            "fixture_contract": "synthetic-png-v1",
            "count": FIXTURE_COUNT,
            "ready_uploads": len(assets),
            "delivered_micro_jpeg": len(assets),
            "elapsed_seconds": elapsed,
            "qualification": "development-smoke-only",
        }
        (scope.directory / "seed-summary.json").write_text(json.dumps(summary, indent=2) + "\n")
        print(json.dumps(summary))
    finally:
        client.logout()


def main() -> None:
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
    except (DevError, OSError, ValueError) as error:
        message = str(error) if isinstance(error, DevError) else type(error).__name__
        sys.exit(f"dev-seed: {message}")


if __name__ == "__main__":
    main()
