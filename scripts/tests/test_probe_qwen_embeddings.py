"""Offline contracts for the Qwen operator probe."""

# Pytest assertions are the contract checks in this module.
# ruff: noqa: S101

from __future__ import annotations

import base64
import hashlib
import importlib.util
import io
import json
import struct
from pathlib import Path
from typing import Any, Protocol, cast

import pytest
from PIL import Image


class ProbeContract(Protocol):
    """Typed surface exercised from the dynamically loaded operator script."""

    def attestation_png(self) -> bytes: ...

    def float32(self, value: object) -> float: ...

    def finite_vector(self, value: object) -> list[object]: ...

    def vector_fingerprint(self, vector: list[object], dimension: int | None = None) -> str: ...


def load_probe() -> ProbeContract:
    path = Path(__file__).parents[1] / "probe-qwen-embeddings.py"
    spec = importlib.util.spec_from_file_location("probe_qwen_embeddings", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return cast(ProbeContract, module)


probe = load_probe()


def test_attestation_png_is_the_go_registry_byte_contract() -> None:
    encoded = probe.attestation_png()
    assert base64.b64encode(encoded)
    assert hashlib.sha256(encoded).hexdigest() == (
        "257cb80dc4b54cbe0a9f8e165d1f3036fc21e0710825d16a01ea3af8ee2cfbae"
    )
    with Image.open(io.BytesIO(encoded)) as image:
        assert image.mode == "RGB"
        assert image.size == (224, 224)
        assert image.getpixel((0, 0)) == (26, 39, 64)
        assert image.getpixel((223, 223)) == (0, 188, 212)


def test_vector_fingerprint_matches_go_float32_normalization() -> None:
    assert probe.vector_fingerprint([0.6, -0.8]) == (
        "e567cd55241bdee33dc27a66786fe0b5f62c40a7889d7d3ce66052b7465316d2"
    )
    assert probe.float32(1.0 / 3.0) == struct.unpack("<f", struct.pack("<f", 1.0 / 3.0))[0]


def test_fingerprint_selects_prefix_before_float32_normalization() -> None:
    assert probe.vector_fingerprint([3.0, 4.0, 99.0], 2) == probe.vector_fingerprint([3.0, 4.0])


@pytest.mark.parametrize(
    ("value", "message"),
    [
        ([float("nan")], "non-finite"),
        ([float("inf")], "non-finite"),
        ([True], "non-numeric"),
        (["1"], "non-numeric"),
        ([], "shape is invalid"),
    ],
)
def test_malformed_or_nonfinite_vectors_are_rejected(value: object, message: str) -> None:
    with pytest.raises((TypeError, ValueError), match=message):
        probe.finite_vector(value)


def test_zero_vector_is_rejected_before_fingerprinting() -> None:
    with pytest.raises(ValueError, match="zero norm"):
        probe.vector_fingerprint([0.0, 0.0])


def test_embedding_requests_disable_prompt_cache() -> None:
    class Response:
        def raise_for_status(self) -> None:
            pass

        @staticmethod
        def json() -> list[dict[str, list[float]]]:
            return [{"embedding": [0.6, -0.8]}]

    class Session:
        request_data = ""

        def post(self, _: str, *, data: str, timeout: float) -> Response:
            assert timeout == 1.0
            self.request_data = data
            return Response()

    module = cast(Any, probe)
    llama_probe = object.__new__(module.LlamaProbe)
    llama_probe.endpoint = "http://127.0.0.1:18098"
    llama_probe.timeout = 1.0
    llama_probe.session = Session()
    vectors, _ = llama_probe.embed([{"prompt_string": "attestation"}])
    assert vectors == [[0.6, -0.8]]
    assert json.loads(llama_probe.session.request_data)["cache_prompt"] is False
