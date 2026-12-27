#!/usr/bin/env python3
"""Credential-safe Vertex multimodal embedding capability probe.

Only aggregate dimensions, norms, latency, alignment, and sanitized API errors
are emitted. The service-account project, identity, token, image bytes, text,
and raw vectors stay in process memory.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import io
import json
import math
import os
import re
import stat
import statistics
import struct
import time
from collections.abc import Sequence
from pathlib import Path
from typing import Any, cast

import google.auth.transport.requests
import requests
from google.oauth2 import service_account
from PIL import Image, ImageDraw

ATTESTATION_TEXT = "Carlina Gallery provider attestation v1"
ATTESTATION_PNG_BASE64 = (
    "iVBORw0KGgoAAAANSUhEUgAAAOAAAADgCAIAAACVT/22AAAC0UlEQVR4nOzUsUkkYBhF0dlhGthgYXcLUKYJMbITIyuwEWFCc9FYMB8MJjOwE0PtQP7su8I5"
    "Fbzg8nb/zy83P8Hb8XF6wpLfr3+mJyzZHg7TE5ZspwfAdwRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJ"
    "lDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ"
    "0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRK2q/N7c30hiWfH+/TE5Y8XV9MT1jycvVvesISD0qaQEkTKGkCJU2gpAmUNIGS"
    "JlDSBEqaQEkTKGkCJU2gpAmUNIGSJlDSBEqaQEkTKGkCJU2gpAmUNIGSJlDSBEqaQEkTKGkCJU2gpAmUNIGSJlDSBEqaQEkTKGkCJU2gpAmUNIGSJlDSBEqa"
    "QEkTKGkCJU2gpAmUNIGSJlDSBEqaQEkTKGkCJU2gpAmUNIGSJlDSBEqaQEkTKGkCJU2gpAmUNIGSJlDSBEqaQEkTKGkCJU2gpAmUNIGSJlDSBEqaQEnbnT2f"
    "pjesOR2nFyz5u99PT1hyd/8wPWGJByVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJ"
    "lDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiVNoKQJlDSBkiZQ"
    "0gRKmkBJEyhpAiVNoKQJlDSBkiZQ0gRKmkBJEyhpAiXtKwAA///zCxJdvQem7wAAAABJRU5ErkJggg=="
)
MIN_CREDENTIAL_BYTES = 2
MAX_CREDENTIAL_BYTES = 128 * 1024
PROJECT_PATTERN = re.compile(r"[a-z][a-z0-9-]{4,28}[a-z0-9]")


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--credential-file", required=True)
    parser.add_argument(
        "--location",
        default="global",
        help="Vertex Gemini Embedding 2 location (only global is currently supported)",
    )
    parser.add_argument("--dimension", type=int, default=768)
    parser.add_argument("--timeout", type=float, default=30.0)
    args = parser.parse_args()
    if args.location != "global":
        parser.error("--location must be global for Gemini Embedding 2")
    if args.dimension not in {128, 768, 1536}:
        parser.error("--dimension must be one of the recommended values: 128, 768, 1536")
    if not 1 <= args.timeout <= 120:
        parser.error("--timeout must be between 1 and 120 seconds")
    return args


def validate_credential_file(credential_file: str) -> None:
    """Check credential metadata without opening or disclosing its contents."""
    try:
        metadata = Path(credential_file).lstat()
    except OSError as error:
        raise ValueError("credential file is inaccessible") from error
    if stat.S_ISLNK(metadata.st_mode) or not stat.S_ISREG(metadata.st_mode):
        raise ValueError("credential file must be a direct regular file")
    if not MIN_CREDENTIAL_BYTES <= metadata.st_size <= MAX_CREDENTIAL_BYTES:
        raise ValueError("credential file must contain between 2 bytes and 128 KiB")
    # Windows exposes POSIX mode bits which do not represent its ACL. Checking
    # them there would reject ordinary private files; on POSIX they are the
    # authoritative world-accessibility boundary.
    if os.name != "nt" and metadata.st_mode & stat.S_IRWXO:
        raise ValueError("credential file must not be world-accessible")


def float32(value: object) -> float:
    """Apply Go's JSON-to-float32 decode boundary."""
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise ValueError("embedding vector contains a non-numeric value")
    converted = float(value)
    if not math.isfinite(converted):
        raise ValueError("embedding vector contains a non-finite value")
    try:
        return cast(float, struct.unpack("<f", struct.pack("<f", converted))[0])
    except OverflowError as error:
        raise ValueError("embedding vector contains a non-finite value") from error


def normalize_provider_vector(vector: Sequence[object]) -> list[float]:
    """Mirror Registry.normalizeProviderVector after Vertex JSON decoding."""
    values = [float32(value) for value in vector]
    if not values:
        raise ValueError("embedding has zero norm")
    squared = sum(float(value) * float(value) for value in values)
    if squared == 0:
        raise ValueError("embedding has zero norm")
    norm = float32(math.sqrt(squared))
    return [float32(value / norm) for value in values]


def endpoint(project: str, location: str, model: str, action: str) -> str:
    if not PROJECT_PATTERN.fullmatch(project):
        raise ValueError("project identifier is invalid")
    if location != "global":
        raise ValueError("location must be global")
    authority = "aiplatform.googleapis.com"
    return (
        f"https://{authority}/v1/projects/{project}/locations/{location}/"
        f"publishers/google/models/{model}:{action}"
    )


def sanitize_error(response: requests.Response, project: str) -> dict[str, Any]:
    status = ""
    message = response.reason or "request failed"
    try:
        document = response.json()
        error = document.get("error", {}) if isinstance(document, dict) else {}
        if isinstance(error, dict):
            status = str(error.get("status", ""))[:80]
            message = str(error.get("message", message))
    except (ValueError, TypeError):
        pass
    message = message.replace(project, "<project>")
    message = re.sub(r"[\w.+-]+@[\w.-]+", "<identity>", message)
    return {
        "http_status": response.status_code,
        "status": status,
        "message": message[:300],
    }


def finite_vector(value: Any) -> list[float]:
    if not isinstance(value, list) or not value or len(value) > 4_096:
        raise ValueError("embedding vector shape is invalid")
    return [float32(item) for item in value]


def vector_summary(vector: list[float]) -> dict[str, Any]:
    norm = math.sqrt(sum(value * value for value in vector))
    return {"dimension": len(vector), "finite": True, "norm": norm}


def normalized(vector: Sequence[object]) -> list[float]:
    return normalize_provider_vector(vector)


def vector_fingerprint(vector: Sequence[object]) -> str:
    encoded = bytearray()
    for value in normalized(vector):
        scaled = value * 100_000
        quantized = math.floor(scaled + 0.5) if scaled >= 0 else math.ceil(scaled - 0.5)
        encoded.extend(struct.pack("<i", quantized))
    return hashlib.sha256(encoded).hexdigest()


def cosine(left: list[float], right: list[float]) -> float:
    if len(left) != len(right):
        raise ValueError("embedding dimensions differ")
    left_norm = math.sqrt(sum(value * value for value in left))
    right_norm = math.sqrt(sum(value * value for value in right))
    if left_norm == 0 or right_norm == 0:
        raise ValueError("embedding has zero norm")
    return sum(a * b for a, b in zip(left, right, strict=True)) / (left_norm * right_norm)


def generated_png(kind: str) -> str:
    image = Image.new("RGB", (224, 224), "white")
    drawing = ImageDraw.Draw(image)
    if kind == "red-square":
        drawing.rectangle((40, 40, 184, 184), fill=(220, 20, 30))
    elif kind == "blue-circle":
        drawing.ellipse((40, 40, 184, 184), fill=(20, 70, 220))
    else:
        raise ValueError("unknown probe image")
    buffer = io.BytesIO()
    image.save(buffer, format="PNG", optimize=True)
    return base64.b64encode(buffer.getvalue()).decode("ascii")


def attestation_png() -> str:
    """Return the byte-exact PNG emitted by the Go registry's fixed canary."""
    return ATTESTATION_PNG_BASE64


class VertexProbe:
    def __init__(self, credential_file: str, timeout: float):
        validate_credential_file(credential_file)
        try:
            credentials = service_account.Credentials.from_service_account_file(  # type: ignore[no-untyped-call]
                credential_file,
                scopes=["https://www.googleapis.com/auth/cloud-platform"],
            )
        except (OSError, TypeError, ValueError) as error:
            raise ValueError("credential file is not a valid service-account credential") from error
        if not credentials.project_id:
            raise ValueError("service-account credential has no project")
        auth_session = requests.Session()
        auth_session.trust_env = False
        auth_session.proxies = {}
        try:
            credentials.refresh(google.auth.transport.requests.Request(session=auth_session))
        finally:
            auth_session.close()
        self.project = credentials.project_id
        self.timeout = timeout
        self.session = requests.Session()
        self.session.trust_env = False
        self.session.proxies = {}
        self.session.headers.update(
            {
                "Authorization": f"Bearer {credentials.token}",
                "Content-Type": "application/json",
                "User-Agent": "carlina-vertex-probe/1",
            }
        )

    def post(
        self, location: str, model: str, action: str, payload: dict[str, Any]
    ) -> tuple[Any, float]:
        started = time.perf_counter()
        response = self.session.post(
            endpoint(self.project, location, model, action),
            data=json.dumps(payload, separators=(",", ":")),
            timeout=self.timeout,
        )
        latency_ms = (time.perf_counter() - started) * 1_000
        if not response.ok:
            return {
                "available": False,
                **sanitize_error(response, self.project),
            }, latency_ms
        return response.json(), latency_ms


def gemini_vector(document: Any) -> list[float]:
    if not isinstance(document, dict):
        raise TypeError("Gemini response is not an object")
    embedding = document.get("embedding")
    if isinstance(embedding, dict):
        return finite_vector(embedding.get("values"))
    predictions = document.get("predictions")
    if isinstance(predictions, list) and len(predictions) == 1 and isinstance(predictions[0], dict):
        candidate = predictions[0].get("embeddings") or predictions[0].get("embedding")
        if isinstance(candidate, dict):
            return finite_vector(candidate.get("values"))
    raise ValueError("Gemini response has no embedding")


def is_truncated_response(document: Any) -> bool:
    """Identify the stable API's boolean truncation signal without exposing input."""
    return isinstance(document, dict) and document.get("truncated") is True


def truncated_result(latency_ms: float) -> dict[str, Any]:
    return {
        "available": False,
        "status": "TRUNCATED",
        "truncated": True,
        "latency_ms": latency_ms,
    }


def probe_gemini(probe: VertexProbe, locations: list[str], dimension: int) -> list[dict[str, Any]]:
    attempts: list[dict[str, Any]] = []
    payloads: list[tuple[str, dict[str, Any]]] = [
        (
            "embedContent",
            {
                "content": {
                    "role": "user",
                    "parts": [{"text": "carlina capability probe"}],
                },
                "embedContentConfig": {
                    "outputDimensionality": dimension,
                    "autoTruncate": False,
                },
            },
        ),
    ]
    for location in locations:
        for action, payload in payloads:
            document, latency_ms = probe.post(location, "gemini-embedding-2", action, payload)
            attempt: dict[str, Any] = {
                "location": location,
                "action": action,
                "latency_ms": latency_ms,
            }
            if isinstance(document, dict) and document.get("available") is False:
                attempt.update(document)
            elif is_truncated_response(document):
                attempt.update(truncated_result(latency_ms))
            else:
                try:
                    attempt.update(
                        {
                            "available": True,
                            "truncated": False,
                            **vector_summary(gemini_vector(document)),
                        }
                    )
                except (TypeError, ValueError) as error:
                    attempt.update(
                        {
                            "available": False,
                            "status": "INVALID_RESPONSE",
                            "message": str(error),
                        }
                    )
            attempts.append(attempt)
            if attempt.get("available"):
                return attempts
    return attempts


def probe_gemini_multimodal(probe: VertexProbe, location: str, dimension: int) -> dict[str, Any]:
    model = "gemini-embedding-2"
    image_vectors: list[list[float]] = []
    text_vectors: list[list[float]] = []
    latencies: list[float] = []
    for image_kind in ("red-square", "blue-circle"):
        document, latency = probe.post(
            location,
            model,
            "embedContent",
            {
                "content": {
                    "role": "user",
                    "parts": [
                        {
                            "inlineData": {
                                "mimeType": "image/png",
                                "data": generated_png(image_kind),
                            }
                        }
                    ],
                },
                "embedContentConfig": {
                    "outputDimensionality": dimension,
                    "autoTruncate": False,
                },
            },
        )
        latencies.append(latency)
        if isinstance(document, dict) and document.get("available") is False:
            return {"available": False, **document, "latency_ms": latency}
        if is_truncated_response(document):
            return truncated_result(latency)
        image_vectors.append(gemini_vector(document))
    for query in ("a red square", "a blue circle"):
        document, latency = probe.post(
            location,
            model,
            "embedContent",
            {
                "content": {"role": "user", "parts": [{"text": query}]},
                "embedContentConfig": {
                    "outputDimensionality": dimension,
                    "autoTruncate": False,
                },
            },
        )
        latencies.append(latency)
        if isinstance(document, dict) and document.get("available") is False:
            return {"available": False, **document, "latency_ms": latency}
        if is_truncated_response(document):
            return truncated_result(latency)
        text_vectors.append(gemini_vector(document))
    similarities = [[cosine(image, text) for text in text_vectors] for image in image_vectors]
    aligned = similarities[0][0] > similarities[0][1] and similarities[1][1] > similarities[1][0]
    return {
        "available": True,
        "truncated": False,
        "model": model,
        "location": location,
        "image": vector_summary(image_vectors[0]),
        "text": vector_summary(text_vectors[0]),
        "same_space_alignment_passed": aligned,
        "matched_similarity_mean": statistics.mean((similarities[0][0], similarities[1][1])),
        "mismatched_similarity_mean": statistics.mean((similarities[0][1], similarities[1][0])),
        "latency_ms_mean": statistics.mean(latencies),
        "latency_ms_max": max(latencies),
        "requests": len(latencies),
    }


def probe_gemini_attestation(probe: VertexProbe, location: str, dimension: int) -> dict[str, Any]:
    document, text_latency = probe.post(
        location,
        "gemini-embedding-2",
        "embedContent",
        {
            "content": {"role": "user", "parts": [{"text": ATTESTATION_TEXT}]},
            "embedContentConfig": {
                "outputDimensionality": dimension,
                "autoTruncate": False,
            },
        },
    )
    if isinstance(document, dict) and document.get("available") is False:
        return {"available": False, **document, "latency_ms": text_latency}
    if is_truncated_response(document):
        return truncated_result(text_latency)
    text_vector = gemini_vector(document)
    image_document, image_latency = probe.post(
        location,
        "gemini-embedding-2",
        "embedContent",
        {
            "content": {
                "role": "user",
                "parts": [
                    {
                        "inlineData": {
                            "mimeType": "image/png",
                            "data": attestation_png(),
                        }
                    }
                ],
            },
            "embedContentConfig": {
                "outputDimensionality": dimension,
                "autoTruncate": False,
            },
        },
    )
    if isinstance(image_document, dict) and image_document.get("available") is False:
        return {"available": False, **image_document, "latency_ms": image_latency}
    if is_truncated_response(image_document):
        return truncated_result(image_latency)
    image_vector = gemini_vector(image_document)
    return {
        "available": True,
        "truncated": False,
        "text": ATTESTATION_TEXT,
        "sha256": vector_fingerprint(text_vector),
        "image_sha256": vector_fingerprint(image_vector),
        "fingerprint_contract": "normalized-int32-le-1e-5-sha256-v1",
        "dimension": len(text_vector),
        "latency_ms": {"text": text_latency, "image": image_latency},
    }


def main() -> None:
    args = parse_args()
    probe = VertexProbe(args.credential_file, args.timeout)
    gemini_attempts = probe_gemini(probe, [args.location], args.dimension)
    report: dict[str, Any] = {
        "contract": "carlina-vertex-embedding-probe-v1",
        "credential_type": "service_account",
        "requested_dimension": args.dimension,
        "gemini_embedding_2": gemini_attempts,
    }
    available_gemini = next(
        (attempt for attempt in gemini_attempts if attempt.get("available")), None
    )
    if available_gemini is not None:
        try:
            report["gemini_embedding_2_attestation"] = probe_gemini_attestation(
                probe, str(available_gemini["location"]), args.dimension
            )
            report["gemini_embedding_2_multimodal"] = probe_gemini_multimodal(
                probe, str(available_gemini["location"]), args.dimension
            )
        except (TypeError, ValueError) as error:
            report["gemini_embedding_2_multimodal"] = {
                "available": False,
                "status": "INVALID_RESPONSE",
                "message": str(error),
            }
    print(json.dumps(report, indent=2, sort_keys=True))  # noqa: T201 -- CLI report


if __name__ == "__main__":
    main()
