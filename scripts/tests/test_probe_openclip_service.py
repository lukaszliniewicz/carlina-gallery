"""Contract tests for the standalone OpenCLIP operator probe."""

# Pytest assertions are the contract checks in this module.
# ruff: noqa: S101

from __future__ import annotations

import hashlib
import importlib.util
import io
import struct
import urllib.request
from pathlib import Path
from typing import Protocol, Self, cast

import pytest
from PIL import Image


class ProbeContract(Protocol):
    """Typed surface exercised from the dynamically loaded operator script."""

    def attestation_png(self) -> bytes: ...

    def float32(self, value: object) -> float: ...

    def vector_fingerprint(self, vector: list[object]) -> str: ...

    def validate_loopback_endpoint(self, endpoint: str) -> None: ...

    def request(
        self, endpoint: str, api_key: str, payload: dict[str, object]
    ) -> tuple[dict[str, object], float]: ...


class ProxyHandlerContract(Protocol):
    """Runtime attribute exposed by urllib but omitted from typeshed."""

    proxies: dict[str, str]


def load_probe() -> ProbeContract:
    path = Path(__file__).parents[1] / "probe-openclip-service.py"
    spec = importlib.util.spec_from_file_location("probe_openclip_service", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return cast(ProbeContract, module)


probe = load_probe()


def test_attestation_png_is_the_go_registry_byte_contract() -> None:
    encoded = probe.attestation_png()
    assert hashlib.sha256(encoded).hexdigest() == (
        "257cb80dc4b54cbe0a9f8e165d1f3036fc21e0710825d16a01ea3af8ee2cfbae"
    )
    with Image.open(io.BytesIO(encoded)) as image:
        assert image.mode == "RGB"
        assert image.size == (224, 224)
        assert image.getpixel((0, 0)) == (26, 39, 64)
        assert image.getpixel((223, 223)) == (0, 188, 212)


def test_vector_fingerprint_matches_go_float32_normalization() -> None:
    # This is the Registry's existing stable vector-fingerprint fixture.  The
    # input is normalized again because Registry.Probe does that after JSON
    # decoding []float32 values from the sidecar.
    assert probe.vector_fingerprint([0.6, -0.8]) == (
        "e567cd55241bdee33dc27a66786fe0b5f62c40a7889d7d3ce66052b7465316d2"
    )
    assert probe.float32(1.0 / 3.0) == struct.unpack("<f", struct.pack("<f", 1.0 / 3.0))[0]


@pytest.mark.parametrize(
    "endpoint",
    [
        "https://127.0.0.1:18096",
        "http://example.test:18096",
        "http://127.0.0.1:18096/path",
        "http://127.0.0.1:18096/?query=1",
        "http://127.0.0.1:18096/#fragment",
        "http://user@127.0.0.1:18096",
    ],
)
def test_endpoint_validation_rejects_ambiguous_or_nonloopback_origins(
    endpoint: str,
) -> None:
    with pytest.raises(ValueError, match="loopback HTTP origin"):
        probe.validate_loopback_endpoint(endpoint)


@pytest.mark.parametrize("endpoint", ["http://127.0.0.1:18096", "http://[::1]:18096/"])
def test_endpoint_validation_accepts_loopback_origins(endpoint: str) -> None:
    probe.validate_loopback_endpoint(endpoint)


def test_request_explicitly_disables_proxy_environment(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    class Response(io.BytesIO):
        status = 200

        def __enter__(self) -> Self:
            return self

        def __exit__(self, *_: object) -> None:
            self.close()

    class Opener:
        def open(self, *_: object, **__: object) -> Response:
            return Response(b'{"data":[]}')

    def build_opener(handler: object) -> Opener:
        assert isinstance(handler, urllib.request.ProxyHandler)
        assert cast(ProxyHandlerContract, handler).proxies == {}
        return Opener()

    monkeypatch.setattr(urllib.request, "build_opener", build_opener)
    document, _ = probe.request("http://127.0.0.1:18096", "test-key", {})
    assert document == {"data": []}
