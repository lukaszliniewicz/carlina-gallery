#!/usr/bin/env python3
"""Measure a configured HTTP endpoint without printing its URL or response."""

from __future__ import annotations

import argparse
import json
import math
import os
import time
import urllib.parse
import urllib.request


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--url-env", required=True)
    parser.add_argument("--suffix", default="")
    parser.add_argument("--samples", type=int, default=40)
    parser.add_argument("--timeout", type=float, default=10.0)
    args = parser.parse_args()
    if not 5 <= args.samples <= 1_000:
        parser.error("--samples must be between 5 and 1000")
    if not 0.1 <= args.timeout <= 60:
        parser.error("--timeout must be between 0.1 and 60 seconds")
    base = os.environ.get(args.url_env, "").strip()
    if not base:
        parser.error(f"{args.url_env} is not configured")
    parsed = urllib.parse.urlsplit(base)
    if parsed.scheme not in {"http", "https"} or not parsed.hostname:
        parser.error(f"{args.url_env} must contain an HTTP(S) URL")
    url = base.rstrip("/") + "/" + args.suffix.lstrip("/")

    durations: list[float] = []
    statuses: dict[int, int] = {}
    for _ in range(args.samples):
        started = time.perf_counter()
        request = urllib.request.Request(
            url, method="GET", headers={"User-Agent": "carlina-latency-probe/1"}
        )
        with urllib.request.urlopen(request, timeout=args.timeout) as response:
            response.read(1)
            status = int(response.status)
        durations.append((time.perf_counter() - started) * 1_000)
        statuses[status] = statuses.get(status, 0) + 1
    durations.sort()

    def percentile(value: float) -> float:
        index = max(0, min(len(durations) - 1, math.ceil(value * len(durations)) - 1))
        return durations[index]

    print(
        json.dumps(
            {
                "contract": "carlina-http-latency-v1",
                "samples": len(durations),
                "statuses": statuses,
                "p50_ms": percentile(0.50),
                "p95_ms": percentile(0.95),
                "p99_ms": percentile(0.99),
                "maximum_ms": durations[-1],
            },
            sort_keys=True,
        )
    )


if __name__ == "__main__":
    main()
