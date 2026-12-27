#!/usr/bin/env python3
"""Aggregate-only probe for Qwen3-VL embeddings served by llama.cpp.

The report contains capability, dimensions, norms, repeatability, latency, and
synthetic alignment measurements. Endpoint URLs, prompts, image bytes, API
keys, and raw vectors are deliberately never serialized or printed.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import io
import json
import math
import statistics
import struct
import time
from collections.abc import Sequence
from typing import Any, cast
from urllib.parse import urlparse

import requests
from PIL import Image, ImageDraw

DEFAULT_INSTRUCTION = "Represent the user's input."
QUERY_INSTRUCTION = "Retrieve images relevant to the user's query."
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


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--endpoint", required=True)
    parser.add_argument("--api-key-file")
    parser.add_argument("--target-dimension", type=int, default=768)
    parser.add_argument("--timeout", type=float, default=60.0)
    args = parser.parse_args()
    parsed = urlparse(args.endpoint)
    if (
        parsed.scheme not in {"http", "https"}
        or not parsed.hostname
        or parsed.username
        or parsed.password
    ):
        parser.error("--endpoint must be an HTTP(S) origin without embedded credentials")
    if parsed.path not in {"", "/"} or parsed.query or parsed.fragment:
        parser.error("--endpoint must not include a path, query, or fragment")
    if not 128 <= args.target_dimension <= 4_096:
        parser.error("--target-dimension must be between 128 and 4096")
    if not 1 <= args.timeout <= 180:
        parser.error("--timeout must be between 1 and 180 seconds")
    args.endpoint = args.endpoint.rstrip("/")
    return args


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


def attestation_png() -> bytes:
    """Return the byte-exact PNG emitted by the Go registry's fixed canary."""
    return base64.b64decode(ATTESTATION_PNG_BASE64, validate=True)


def prompt(instruction: str, content: str) -> str:
    return (
        f"<|im_start|>system\n{instruction}<|im_end|>\n"
        f"<|im_start|>user\n{content}<|im_end|>\n"
        "<|im_start|>assistant\n"
    )


def float32(value: object) -> float:
    """Apply Go's JSON decode/float32 rounding boundary exactly."""
    if isinstance(value, bool) or not isinstance(value, int | float):
        raise TypeError("provider returned a non-numeric embedding coordinate")
    converted = float(value)
    if not math.isfinite(converted):
        raise ValueError("embedding vector contains a non-finite value")
    try:
        rounded = cast(float, struct.unpack("<f", struct.pack("<f", converted))[0])
    except OverflowError as error:
        raise ValueError("embedding vector contains a non-finite float32 value") from error
    if not math.isfinite(rounded):
        raise ValueError("embedding vector contains a non-finite float32 value")
    return rounded


def finite_vector(value: Any) -> list[object]:
    # llama.cpp's non-OAI endpoint preserves a prompt axis even for pooled
    # output; token-level output would have more than one nested vector.
    if isinstance(value, list) and len(value) == 1 and isinstance(value[0], list):
        value = value[0]
    elif isinstance(value, list) and value and isinstance(value[0], list):
        raise ValueError(
            f"provider returned {len(value)} token-level embeddings instead of one pooled vector"
        )
    if not isinstance(value, list) or not value or len(value) > 8_192:
        raise ValueError("embedding vector shape is invalid")
    vector = list(value)
    for item in vector:
        float32(item)
    return vector


def normalize_provider_vector(vector: Sequence[object], dimension: int) -> list[float]:
    """Mirror Registry.normalizeProviderVector including every float32 boundary."""
    if len(vector) < dimension:
        raise ValueError("target dimension exceeds provider output")
    values = [float32(value) for value in vector[:dimension]]
    squared = sum(float(value) * float(value) for value in values)
    if squared == 0:
        raise ValueError("embedding vector has zero norm")
    length = float32(math.sqrt(squared))
    return [float32(value / length) for value in values]


def truncate(vector: Sequence[object], dimension: int) -> list[float]:
    return normalize_provider_vector(vector, dimension)


def norm(vector: Sequence[object]) -> float:
    values = [float32(value) for value in vector]
    return math.sqrt(sum(value * value for value in values))


def cosine(left: Sequence[object], right: Sequence[object]) -> float:
    if len(left) != len(right):
        raise ValueError("embedding dimensions differ")
    left_normalized = normalize_provider_vector(left, len(left))
    right_normalized = normalize_provider_vector(right, len(right))
    return sum(a * b for a, b in zip(left_normalized, right_normalized, strict=True))


def max_abs_delta(left: Sequence[object], right: Sequence[object]) -> float:
    if len(left) != len(right):
        raise ValueError("embedding dimensions differ")
    return max(abs(float32(a) - float32(b)) for a, b in zip(left, right, strict=True))


def vector_fingerprint(vector: Sequence[object], dimension: int | None = None) -> str:
    """Match the Registry's float32 normalization and signed-int32 fingerprint."""
    values = normalize_provider_vector(vector, len(vector) if dimension is None else dimension)
    encoded = bytearray()
    for value in values:
        scaled = value * 100_000
        quantized = math.floor(scaled + 0.5) if scaled >= 0 else math.ceil(scaled - 0.5)
        encoded.extend(struct.pack("<i", quantized))
    return hashlib.sha256(encoded).hexdigest()


class LlamaProbe:
    def __init__(self, endpoint: str, api_key_file: str | None, timeout: float):
        self.endpoint = endpoint
        self.timeout = timeout
        self.session = requests.Session()
        self.session.headers.update(
            {
                "Content-Type": "application/json",
                "User-Agent": "carlina-qwen-probe/1",
            }
        )
        if api_key_file:
            with open(api_key_file, encoding="utf-8") as handle:
                api_key = handle.readline().strip()
            if not api_key:
                raise ValueError("API key file is empty")
            self.session.headers["Authorization"] = f"Bearer {api_key}"

    def get_document(self, path: str) -> tuple[dict[str, Any], float]:
        started = time.perf_counter()
        response = self.session.get(f"{self.endpoint}{path}", timeout=self.timeout)
        latency_ms = (time.perf_counter() - started) * 1_000
        response.raise_for_status()
        document = response.json()
        if not isinstance(document, dict):
            raise TypeError("provider metadata response is not an object")
        return document, latency_ms

    def embed(self, entries: list[dict[str, Any]]) -> tuple[list[list[object]], float]:
        started = time.perf_counter()
        response = self.session.post(
            f"{self.endpoint}/embeddings",
            data=json.dumps(
                {"content": entries, "embd_normalize": 2, "cache_prompt": False},
                separators=(",", ":"),
            ),
            timeout=self.timeout,
        )
        latency_ms = (time.perf_counter() - started) * 1_000
        response.raise_for_status()
        document = response.json()
        if not isinstance(document, list) or len(document) != len(entries):
            raise ValueError("embedding response cardinality is invalid")
        vectors: list[list[object]] = []
        for result in document:
            if not isinstance(result, dict):
                raise TypeError("embedding response item is invalid")
            vectors.append(finite_vector(result.get("embedding")))
        return vectors, latency_ms


def model_summary(document: dict[str, Any]) -> dict[str, Any]:
    models = document.get("models")
    data = document.get("data")
    first_model: dict[str, Any] = {}
    first_data: dict[str, Any] = {}
    if isinstance(models, list) and models and isinstance(models[0], dict):
        first_model = models[0]
    if isinstance(data, list) and data and isinstance(data[0], dict):
        first_data = data[0]
    raw_meta = first_data.get("meta")
    meta = raw_meta if isinstance(raw_meta, dict) else {}
    capabilities = first_model.get("capabilities")
    return {
        "advertised": bool(first_model or first_data),
        "multimodal": isinstance(capabilities, list) and "multimodal" in capabilities,
        "embedding_dimension": meta.get("n_embd"),
        "context_size": meta.get("n_ctx"),
        "parameter_count": meta.get("n_params"),
        "file_type": meta.get("ftype"),
    }


def provider_summary(document: dict[str, Any]) -> dict[str, Any]:
    modalities = document.get("modalities")
    if not isinstance(modalities, dict):
        modalities = {}
    marker = document.get("media_marker")
    return {
        "build_info": str(document.get("build_info", ""))[:80],
        "media_marker_discovered": isinstance(marker, str) and bool(marker),
        "vision": modalities.get("vision") is True,
        "video": modalities.get("video") is True,
        "audio": modalities.get("audio") is True,
    }


def alignment(
    image_vectors: Sequence[Sequence[object]], text_vectors: Sequence[Sequence[object]]
) -> dict[str, Any]:
    similarities = [[cosine(image, text) for text in text_vectors] for image in image_vectors]
    matched = (similarities[0][0], similarities[1][1])
    mismatched = (similarities[0][1], similarities[1][0])
    return {
        "passed": similarities[0][0] > similarities[0][1]
        and similarities[1][1] > similarities[1][0],
        "matched_similarity_mean": statistics.mean(matched),
        "mismatched_similarity_mean": statistics.mean(mismatched),
        "margin_mean": statistics.mean(matched) - statistics.mean(mismatched),
    }


def main() -> None:
    args = parse_args()
    probe = LlamaProbe(args.endpoint, args.api_key_file, args.timeout)
    models, models_latency = probe.get_document("/v1/models")
    props, props_latency = probe.get_document("/props")
    media_marker = props.get("media_marker")
    if not isinstance(media_marker, str) or not media_marker:
        raise ValueError("provider did not advertise a media marker")

    image_entries = [
        {
            "prompt_string": prompt(DEFAULT_INSTRUCTION, media_marker),
            "multimodal_data": [generated_png(kind)],
        }
        for kind in ("red-square", "blue-circle")
    ]
    text_entries = [
        {"prompt_string": prompt(QUERY_INSTRUCTION, query)}
        for query in ("a red square", "a blue circle")
    ]

    image_vectors, image_latency = probe.embed(image_entries)
    text_vectors, text_latency = probe.embed(text_entries)
    repeated_vectors, repeat_latency = probe.embed([image_entries[0], text_entries[0]])

    attestation_vectors, attestation_latency = probe.embed(
        [{"prompt_string": prompt(QUERY_INSTRUCTION, ATTESTATION_TEXT)}]
    )
    attestation_image_vectors, attestation_image_latency = probe.embed(
        [
            {
                "prompt_string": prompt(DEFAULT_INSTRUCTION, media_marker),
                "multimodal_data": [base64.b64encode(attestation_png()).decode("ascii")],
            }
        ]
    )

    dimensions = {
        len(vector)
        for vector in image_vectors
        + text_vectors
        + repeated_vectors
        + attestation_vectors
        + attestation_image_vectors
    }
    if len(dimensions) != 1:
        raise ValueError("provider returned inconsistent dimensions")
    output_dimension = next(iter(dimensions))
    image_prefixes = [truncate(vector, args.target_dimension) for vector in image_vectors]
    text_prefixes = [truncate(vector, args.target_dimension) for vector in text_vectors]
    report = {
        "contract": "carlina-qwen-embedding-probe-v1",
        "transport": "llama.cpp-non-oai-multimodal",
        "models": model_summary(models),
        "provider": provider_summary(props),
        "output": {
            "dimension": output_dimension,
            "finite": True,
            "image_norm_min": min(norm(vector) for vector in image_vectors),
            "image_norm_max": max(norm(vector) for vector in image_vectors),
            "text_norm_min": min(norm(vector) for vector in text_vectors),
            "text_norm_max": max(norm(vector) for vector in text_vectors),
        },
        "full_dimension_alignment": alignment(image_vectors, text_vectors),
        "matryoshka_prefix": {
            "dimension": args.target_dimension,
            "renormalized": True,
            "image_norm_min": min(norm(vector) for vector in image_prefixes),
            "image_norm_max": max(norm(vector) for vector in image_prefixes),
            "text_norm_min": min(norm(vector) for vector in text_prefixes),
            "text_norm_max": max(norm(vector) for vector in text_prefixes),
            "alignment": alignment(image_prefixes, text_prefixes),
        },
        "repeatability": {
            "image_max_abs_delta": max_abs_delta(image_vectors[0], repeated_vectors[0]),
            "text_max_abs_delta": max_abs_delta(text_vectors[0], repeated_vectors[1]),
        },
        "attestation": {
            "text": ATTESTATION_TEXT,
            "sha256": vector_fingerprint(attestation_vectors[0], args.target_dimension),
            "image_sha256": vector_fingerprint(attestation_image_vectors[0], args.target_dimension),
            "fingerprint_contract": "go-float32-prefix-normalized-int32-le-1e-5-sha256-v1",
        },
        "latency_ms": {
            "models": models_latency,
            "props": props_latency,
            "image_batch": image_latency,
            "text_batch": text_latency,
            "repeat_batch": repeat_latency,
            "attestation": attestation_latency,
            "attestation_image": attestation_image_latency,
            "mean_embedding_batch": statistics.mean((image_latency, text_latency, repeat_latency)),
            "max_embedding_batch": max(image_latency, text_latency, repeat_latency),
            "batch_size": 2,
            "embedding_requests": 5,
        },
    }
    print(json.dumps(report, indent=2, sort_keys=True))  # noqa: T201 -- CLI report


if __name__ == "__main__":
    main()
