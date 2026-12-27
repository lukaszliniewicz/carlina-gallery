#!/usr/bin/env python3
"""Evaluate a private, labeled gallery manifest through the loopback OpenCLIP sidecar."""

from __future__ import annotations

import argparse
import base64
import hashlib
import ipaddress
import json
import math
import os
import re
import stat
import struct
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from typing import Any, cast

MANIFEST_CONTRACT = "carlina-gallery-evaluation-input-v1"
REPORT_CONTRACT = "carlina-gallery-evaluation-report-v1"
IMAGE_COUNT = 200
QUERY_COUNT = 30
MAX_MANIFEST = 2 * 1024**2
MAX_KEY = 4 * 1024
MAX_IMAGE = 16 * 1024**2
MAX_BATCH_BYTES = 32 * 1024**2
MAX_BATCH_IMAGES = 8
MAX_REQUEST_BODY = 48 * 1024**2
MAX_RESPONSE_BODY = 8 * 1024**2
DEADLINE_SECONDS = 1800.0
API_TIMEOUT_SECONDS = 120.0
ALIAS = re.compile(r"[a-z0-9][a-z0-9_-]{0,63}\Z", re.ASCII)
SHA256 = re.compile(r"[0-9a-f]{64}\Z", re.ASCII)
REVISION = re.compile(r"sha256:[0-9a-f]{64}\Z", re.ASCII)
IMAGE_FILENAME = re.compile(r"[a-z0-9][a-z0-9_-]{0,63}\.(?:jpg|jpeg)\Z", re.ASCII)


class EvaluationError(Exception):
    """Safe internal failure; callers must not print its message."""


@dataclass(frozen=True)
class ImageInput:
    alias: str
    filename: str
    sha256: str
    size: int


@dataclass(frozen=True)
class QueryInput:
    alias: str
    text: str
    relevant: tuple[int, ...]


RequestFunction = Callable[[str, str, dict[str, object], float], dict[str, object]]


def _unique_object(pairs: list[tuple[str, object]]) -> dict[str, object]:
    result: dict[str, object] = {}
    for key, value in pairs:
        if key in result:
            raise EvaluationError("duplicate JSON key")
        result[key] = value
    return result


def _private_stat(info: os.stat_result, *, directory: bool = False) -> None:
    expected = stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode)
    if not expected or stat.S_IMODE(info.st_mode) & 0o077:
        raise EvaluationError("unprotected input")


def _read_fd(descriptor: int, limit: int) -> bytes:
    info = os.fstat(descriptor)
    _private_stat(info)
    if info.st_size > limit:
        raise EvaluationError("input exceeds its size limit")
    chunks = bytearray()
    while len(chunks) <= limit:
        part = os.read(descriptor, min(64 * 1024, limit + 1 - len(chunks)))
        if not part:
            break
        chunks.extend(part)
    if len(chunks) > limit or len(chunks) != info.st_size:
        raise EvaluationError("input changed or exceeds its size limit")
    return bytes(chunks)


def _read_protected(path: Path, limit: int) -> bytes:
    # Nonblocking open lets fstat reject a FIFO without waiting for its writer.
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | os.O_NONBLOCK
    descriptor = os.open(path, flags)
    try:
        return _read_fd(descriptor, limit)
    finally:
        os.close(descriptor)


def _private_directory(path: Path) -> None:
    _private_stat(path.stat(follow_symlinks=False), directory=True)


def _validate_alias(value: object) -> str:
    if not isinstance(value, str) or not value.isascii() or ALIAS.fullmatch(value) is None:
        raise EvaluationError("invalid alias")
    return value


def _image_filename(value: object) -> str:
    if not isinstance(value, str) or IMAGE_FILENAME.fullmatch(value) is None:
        raise EvaluationError("invalid image filename")
    return value


def _read_image(root: Path, image: ImageInput) -> bytes:
    data = _read_protected(root / image.filename, MAX_IMAGE)
    if not 0 < len(data) <= MAX_IMAGE:
        raise EvaluationError("image size is outside the limit")
    if not data.startswith(b"\xff\xd8\xff") or hashlib.sha256(data).hexdigest() != image.sha256:
        raise EvaluationError("image changed after validation")
    if image.size and len(data) != image.size:
        raise EvaluationError("image changed after validation")
    return data


def _load_manifest(path_arg: str) -> tuple[Path, list[ImageInput], list[QueryInput], str]:
    path = Path(path_arg).absolute()
    root = path.parent
    _private_directory(root)
    raw = _read_protected(path, MAX_MANIFEST)
    try:
        document = json.loads(raw, object_pairs_hook=_unique_object)
    except (UnicodeDecodeError, json.JSONDecodeError, RecursionError, ValueError) as error:
        raise EvaluationError("invalid manifest") from error
    if not isinstance(document, dict) or set(document) != {"contract", "images", "queries"}:
        raise EvaluationError("invalid manifest shape")
    if document["contract"] != MANIFEST_CONTRACT:
        raise EvaluationError("unsupported manifest contract")
    image_rows, query_rows = document["images"], document["queries"]
    if not isinstance(image_rows, list) or len(image_rows) != IMAGE_COUNT:
        raise EvaluationError("invalid image count")
    if not isinstance(query_rows, list) or len(query_rows) != QUERY_COUNT:
        raise EvaluationError("invalid query count")

    images: list[ImageInput] = []
    image_indexes: dict[str, int] = {}
    filenames: set[str] = set()
    image_hashes: set[str] = set()
    for row in image_rows:
        if not isinstance(row, dict) or set(row) != {"id", "path", "sha256"}:
            raise EvaluationError("invalid image record")
        alias = _validate_alias(row["id"])
        digest = row["sha256"]
        if (
            alias in image_indexes
            or not isinstance(digest, str)
            or SHA256.fullmatch(digest) is None
            or digest in image_hashes
        ):
            raise EvaluationError("invalid image identity")
        filename = _image_filename(row["path"])
        if filename in filenames:
            raise EvaluationError("duplicate image filename")
        filenames.add(filename)
        image_hashes.add(digest)
        image = ImageInput(alias, filename, digest, 0)
        images.append(image)
        image_indexes[alias] = len(images) - 1

    queries: list[QueryInput] = []
    query_ids: set[str] = set()
    for row in query_rows:
        if not isinstance(row, dict) or set(row) != {"id", "text", "relevant"}:
            raise EvaluationError("invalid query record")
        alias = _validate_alias(row["id"])
        text = row["text"]
        relevant = row["relevant"]
        if alias in query_ids or not isinstance(text, str) or not text.strip():
            raise EvaluationError("invalid query")
        if (
            not isinstance(relevant, list)
            or not relevant
            or not all(isinstance(value, str) for value in relevant)
            or len(set(relevant)) != len(relevant)
        ):
            raise EvaluationError("invalid relevance set")
        try:
            text_size = len(text.encode("utf-8"))
        except UnicodeEncodeError as error:
            raise EvaluationError("invalid query text") from error
        if text_size > 32_768 or any(value not in image_indexes for value in relevant):
            raise EvaluationError("invalid query labels")
        queries.append(QueryInput(alias, text, tuple(image_indexes[value] for value in relevant)))
        query_ids.add(alias)

    for index, image in enumerate(images):
        data = _read_image(root, image)
        images[index] = ImageInput(image.alias, image.filename, image.sha256, len(data))
        del data
    return root, images, queries, hashlib.sha256(raw).hexdigest()


def validate_endpoint(value: str) -> str:
    try:
        parsed = urllib.parse.urlsplit(value)
        address = ipaddress.ip_address(parsed.hostname or "")
        port = parsed.port
    except ValueError as error:
        raise EvaluationError("invalid loopback endpoint") from error
    if (
        parsed.scheme != "http"
        or not address.is_loopback
        or port is None
        or not 1 <= port <= 65535
        or parsed.path not in {"", "/"}
        or parsed.query
        or parsed.fragment
        or parsed.username is not None
        or parsed.password is not None
    ):
        raise EvaluationError("invalid loopback endpoint")
    host = f"[{address.compressed}]" if address.version == 6 else address.compressed
    return f"http://{host}:{port}"


def validate_arguments(model: str, revision: str, dimension: int) -> None:
    if not model or len(model.encode("utf-8")) > 256 or any(ord(char) < 32 for char in model):
        raise EvaluationError("invalid model id")
    if not isinstance(revision, str) or REVISION.fullmatch(revision) is None:
        raise EvaluationError("invalid model revision")
    if isinstance(dimension, bool) or not isinstance(dimension, int) or not 1 <= dimension <= 4096:
        raise EvaluationError("invalid vector dimension")


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(
        self, request: Any, fp: Any, code: int, message: str, headers: Any, newurl: str
    ) -> None:
        return None


def request_embeddings(
    endpoint: str, api_key: str, payload: dict[str, object], timeout: float
) -> dict[str, object]:
    body = json.dumps(payload, separators=(",", ":"), ensure_ascii=False).encode("utf-8")
    if len(body) > MAX_REQUEST_BODY:
        raise EvaluationError("request is too large")
    request = urllib.request.Request(  # noqa: S310 - endpoint is literal loopback HTTP.
        endpoint + "/v1/embeddings",
        data=body,
        method="POST",
        headers={
            "Authorization": "Bearer " + api_key,
            "Content-Type": "application/json",
            "Accept": "application/json",
            "Accept-Encoding": "identity",
        },
    )
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect())
    with opener.open(request, timeout=timeout) as response:
        if response.status != 200:
            raise EvaluationError("sidecar returned a non-success status")
        raw = response.read(MAX_RESPONSE_BODY + 1)
    if len(raw) > MAX_RESPONSE_BODY:
        raise EvaluationError("sidecar response is too large")
    try:
        result = json.loads(raw, object_pairs_hook=_unique_object, parse_constant=lambda _: None)
    except (UnicodeDecodeError, json.JSONDecodeError, RecursionError, ValueError) as error:
        raise EvaluationError("invalid sidecar response") from error
    if not isinstance(result, dict):
        raise EvaluationError("invalid sidecar response")
    return result


def _float32(value: object) -> float:
    if isinstance(value, bool) or not isinstance(value, int | float) or not math.isfinite(value):
        raise EvaluationError("invalid vector element")
    try:
        result = cast(float, struct.unpack("<f", struct.pack("<f", float(value)))[0])
    except (OverflowError, struct.error) as error:
        raise EvaluationError("invalid vector element") from error
    if not math.isfinite(result):
        raise EvaluationError("invalid vector element")
    return result


def validate_response(
    document: dict[str, object], model: str, revision: str, dimension: int, count: int
) -> tuple[list[list[float]], float]:
    if set(document) != {"model", "revision", "dimension", "data"}:
        raise EvaluationError("invalid sidecar identity")
    if (
        document["model"] != model
        or document["revision"] != revision
        or type(document["dimension"]) is not int
        or document["dimension"] != dimension
    ):
        raise EvaluationError("sidecar identity mismatch")
    data = document["data"]
    if not isinstance(data, list) or len(data) != count:
        raise EvaluationError("sidecar count mismatch")
    vectors: list[list[float]] = []
    max_deviation = 0.0
    for index, item in enumerate(data):
        if not isinstance(item, dict) or set(item) != {"index", "embedding"}:
            raise EvaluationError("invalid sidecar vector record")
        if type(item["index"]) is not int or item["index"] != index:
            raise EvaluationError("sidecar index mismatch")
        values = item["embedding"]
        if not isinstance(values, list) or len(values) != dimension:
            raise EvaluationError("sidecar dimension mismatch")
        rounded = [_float32(value) for value in values]
        norm = math.sqrt(math.fsum(value * value for value in rounded))
        if norm == 0 or not math.isfinite(norm) or abs(norm - 1.0) > 0.001:
            raise EvaluationError("sidecar vector is not normalized")
        divisor = _float32(norm)
        normalized = [_float32(value / divisor) for value in rounded]
        vectors.append(normalized)
        max_deviation = max(max_deviation, abs(norm - 1.0))
    return vectors, max_deviation


def retrieval_metrics(
    rankings: list[list[int]], relevance: list[tuple[int, ...]], image_count: int
) -> dict[str, float]:
    if not rankings or len(rankings) != len(relevance) or image_count < 1:
        raise EvaluationError("invalid ranking dimensions")
    recall = hit = reciprocal = ndcg = 0.0
    expected = set(range(image_count))
    for ranking, relevant_items in zip(rankings, relevance, strict=True):
        if len(ranking) != image_count or set(ranking) != expected:
            raise EvaluationError("ranking is not a full candidate permutation")
        relevant = set(relevant_items)
        if not relevant or len(relevant) != len(relevant_items) or not relevant <= expected:
            raise EvaluationError("invalid relevance set")
        positions = [index for index, candidate in enumerate(ranking) if candidate in relevant]
        top = sum(index < 10 for index in positions)
        recall += top / len(relevant)
        hit += float(top > 0)
        reciprocal += 1.0 / (positions[0] + 1)
        dcg = math.fsum(1.0 / math.log2(index + 2) for index in positions if index < 10)
        ideal = math.fsum(1.0 / math.log2(index + 2) for index in range(min(10, len(relevant))))
        ndcg += dcg / ideal
    divisor = float(len(rankings))
    return {
        "recall_at_10": recall / divisor,
        "hit_rate_at_10": hit / divisor,
        "mean_reciprocal_rank": reciprocal / divisor,
        "ndcg_at_10": ndcg / divisor,
    }


def _batches(images: list[ImageInput]) -> list[list[ImageInput]]:
    result: list[list[ImageInput]] = []
    batch: list[ImageInput] = []
    total = 0
    for image in images:
        if batch and (len(batch) == MAX_BATCH_IMAGES or total + image.size > MAX_BATCH_BYTES):
            result.append(batch)
            batch, total = [], 0
        batch.append(image)
        total += image.size
    if batch:
        result.append(batch)
    return result


def rank_images(query: list[float], images: list[list[float]]) -> list[int]:
    return sorted(
        range(len(images)),
        key=lambda index: (
            -math.fsum(left * right for left, right in zip(query, images[index], strict=True)),
            index,
        ),
    )


def _read_key(path: str) -> str:
    key_path = Path(path).absolute()
    raw = _read_protected(key_path, MAX_KEY)
    try:
        lines = raw.decode("utf-8").splitlines()
    except UnicodeDecodeError as error:
        raise EvaluationError("invalid API key file") from error
    if len(lines) != 1 or not lines[0] or not lines[0].isascii() or lines[0].strip() != lines[0]:
        raise EvaluationError("invalid API key file")
    return lines[0]


def _prepare_output(path_arg: str) -> Path:
    path = Path(path_arg).absolute()
    if path.name in {"", ".", ".."}:
        raise EvaluationError("invalid report path")
    _private_directory(path.parent)
    if os.path.lexists(path):
        raise EvaluationError("report already exists")
    return path


def _write_report(path: Path, report: dict[str, object]) -> None:
    descriptor = os.open(
        path,
        os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0),
        0o600,
    )
    with os.fdopen(descriptor, "w", encoding="utf-8") as stream:
        json.dump(report, stream, sort_keys=True, separators=(",", ":"))
        stream.write("\n")
        stream.flush()
        os.fsync(stream.fileno())


def _latency_percentile(values: list[float], percentile: float) -> float:
    ordered = sorted(values)
    return ordered[max(0, math.ceil(percentile * len(ordered)) - 1)]


def evaluate(
    manifest_path: str,
    endpoint_arg: str,
    key_path: str,
    model: str,
    revision: str,
    dimension: int,
    output_path: str,
    *,
    request_fn: RequestFunction = request_embeddings,
    clock: Callable[[], float] = time.monotonic,
) -> dict[str, object]:
    started = clock()
    deadline = started + DEADLINE_SECONDS
    report_path = _prepare_output(output_path)
    endpoint = validate_endpoint(endpoint_arg)
    validate_arguments(model, revision, dimension)
    root, images, queries, manifest_sha256 = _load_manifest(manifest_path)
    api_key = _read_key(key_path)
    max_norm_deviation = 0.0

    def send(payload: dict[str, object], count: int) -> tuple[list[list[float]], float]:
        nonlocal max_norm_deviation
        before = clock()
        remaining = deadline - before
        if remaining <= 0:
            raise EvaluationError("evaluation deadline exceeded")
        document = request_fn(endpoint, api_key, payload, min(API_TIMEOUT_SECONDS, remaining))
        after = clock()
        if after > deadline:
            raise EvaluationError("evaluation deadline exceeded")
        vectors, deviation = validate_response(document, model, revision, dimension, count)
        max_norm_deviation = max(max_norm_deviation, deviation)
        return vectors, after - before

    batches = _batches(images)
    image_start = clock()
    image_vectors: list[list[float]] = []
    for batch in batches:
        raw = [_read_image(root, image) for image in batch]
        inputs = [
            {
                "type": "image",
                "media_type": "image/jpeg",
                "data": base64.b64encode(data).decode("ascii"),
            }
            for data in raw
        ]
        vectors, _ = send({"model": model, "revision": revision, "input": inputs}, len(batch))
        image_vectors.extend(vectors)
        del raw, inputs, vectors
    image_seconds = clock() - image_start

    query_vectors, query_latencies = [], []
    for query in queries:
        vectors, latency = send(
            {"model": model, "revision": revision, "input": [{"type": "text", "text": query.text}]},
            1,
        )
        query_vectors.append(vectors[0])
        query_latencies.append(latency * 1000)

    image_repeats, text_repeats = [], []
    for _ in range(2):
        data = _read_image(root, images[0])
        vectors, _ = send(
            {
                "model": model,
                "revision": revision,
                "input": [
                    {
                        "type": "image",
                        "media_type": "image/jpeg",
                        "data": base64.b64encode(data).decode("ascii"),
                    }
                ],
            },
            1,
        )
        image_repeats.append(vectors[0])
    for _ in range(2):
        vectors, _ = send(
            {
                "model": model,
                "revision": revision,
                "input": [{"type": "text", "text": queries[0].text}],
            },
            1,
        )
        text_repeats.append(vectors[0])
    repeat_delta = max(
        abs(left - right)
        for pair in (image_repeats, text_repeats)
        for left, right in zip(pair[0], pair[1], strict=True)
    )
    metrics = retrieval_metrics(
        [rank_images(query, image_vectors) for query in query_vectors],
        [query.relevant for query in queries],
        IMAGE_COUNT,
    )
    total_seconds = clock() - started
    if total_seconds > DEADLINE_SECONDS or image_seconds <= 0:
        raise EvaluationError("evaluation time limit exceeded")
    text_p50, text_p95 = (
        _latency_percentile(query_latencies, 0.5),
        _latency_percentile(query_latencies, 0.95),
    )
    report: dict[str, object] = {
        "contract": REPORT_CONTRACT,
        "manifest_sha256": manifest_sha256,
        "images": IMAGE_COUNT,
        "queries": QUERY_COUNT,
        "model": model,
        "revision": revision,
        "dimension": dimension,
        "similarity": "normalized_cosine",
        "metrics": metrics,
        "timing": {
            "image_seconds": image_seconds,
            "images_per_second": IMAGE_COUNT / image_seconds,
            "text_latency_ms": {"p50": text_p50, "p95": text_p95},
            "total_seconds": total_seconds,
        },
        "validation": {
            "finite_norms": True,
            "max_norm_deviation": max_norm_deviation,
            "repeat_max_abs_delta": repeat_delta,
        },
        "quality_screen": metrics["hit_rate_at_10"] >= 0.8
        and metrics["ndcg_at_10"] >= 0.6
        and metrics["mean_reciprocal_rank"] >= 0.5,
        "performance_screen": image_seconds <= 900 and text_p95 <= 1750,
        "repeat_screen": repeat_delta <= 1e-6,
        "limitations": [
            "Input derivative provenance and EXIF stripping are not verified by this client.",
            "These timings do not measure sidecar process RSS.",
        ],
    }
    _write_report(report_path, report)
    return report


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", required=True)
    parser.add_argument("--endpoint", required=True)
    parser.add_argument("--api-key-file", required=True)
    parser.add_argument("--model", required=True)
    parser.add_argument("--revision", required=True)
    parser.add_argument("--dimension", required=True, type=int)
    parser.add_argument("--output", required=True)
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    try:
        report = evaluate(
            args.manifest,
            args.endpoint,
            args.api_key_file,
            args.model,
            args.revision,
            args.dimension,
            args.output,
        )
    except urllib.error.HTTPError as error:
        print(f"evaluation failed (HTTP status {error.code})", file=sys.stderr)  # noqa: T201 - sanitized CLI status.
        return 1
    except Exception as error:  # noqa: BLE001 - sanitize all CLI failures without exception text.
        print(f"evaluation failed ({type(error).__name__})", file=sys.stderr)  # noqa: T201 - sanitized CLI status.
        return 1
    print(  # noqa: T201 - required aggregate CLI result.
        json.dumps(
            {
                "contract": REPORT_CONTRACT,
                "quality_screen": report["quality_screen"],
                "performance_screen": report["performance_screen"],
                "repeat_screen": report["repeat_screen"],
                "metrics": report["metrics"],
            },
            sort_keys=True,
        )
    )
    return (
        0
        if all(report[key] for key in ("quality_screen", "performance_screen", "repeat_screen"))
        else 1
    )


if __name__ == "__main__":
    raise SystemExit(main())
