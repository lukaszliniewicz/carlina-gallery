"""Contract tests for the standalone Vertex operator probe."""

# Pytest assertions are the contract checks in this module.
# ruff: noqa: S101

from __future__ import annotations

import argparse
import base64
import hashlib
import importlib.util
import io
import json
import os
import struct
import sys
from pathlib import Path
from typing import Any, Protocol, cast

import pytest
from PIL import Image


class SessionContract(Protocol):
    """Small requests.Session surface used by the probe."""

    headers: dict[str, str]
    proxies: dict[str, str]
    trust_env: bool

    def close(self) -> None: ...


class ProbeContract(Protocol):
    """Typed surface exercised from the dynamically loaded operator script."""

    MAX_CREDENTIAL_BYTES: int

    def attestation_png(self) -> str: ...

    def endpoint(self, project: str, location: str, model: str, action: str) -> str: ...

    def float32(self, value: object) -> float: ...

    def parse_args(self) -> argparse.Namespace: ...

    def validate_credential_file(self, credential_file: str) -> None: ...

    def vector_fingerprint(self, vector: list[object]) -> str: ...


def load_probe() -> ProbeContract:
    path = Path(__file__).parents[1] / "probe-vertex-embeddings.py"
    spec = importlib.util.spec_from_file_location("probe_vertex_embeddings", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return cast(ProbeContract, module)


probe = load_probe()


def test_attestation_png_is_the_go_registry_byte_contract() -> None:
    encoded = base64.b64decode(probe.attestation_png(), validate=True)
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


def test_endpoint_uses_vertex_global_authority() -> None:
    assert probe.endpoint("carlina-gallery", "global", "model", "predict") == (
        "https://aiplatform.googleapis.com/v1/projects/carlina-gallery/locations/global/"
        "publishers/google/models/model:predict"
    )


@pytest.mark.parametrize("location", ["us-central1", "europe-west4", "GLOBAL", ""])
def test_endpoint_rejects_non_global_locations(location: str) -> None:
    with pytest.raises(ValueError, match="location must be global"):
        probe.endpoint("carlina-gallery", location, "model", "predict")


def test_cli_defaults_to_global_and_recommended_dimensions(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(sys, "argv", ["probe", "--credential-file", "credential.json"])
    defaults = probe.parse_args()
    assert defaults.location == "global"
    assert defaults.dimension == 768

    monkeypatch.setattr(
        sys,
        "argv",
        ["probe", "--credential-file", "credential.json", "--dimension", "512"],
    )
    with pytest.raises(SystemExit):
        probe.parse_args()


def test_credential_path_rejections_are_metadata_only(tmp_path: Path) -> None:
    missing = tmp_path / "missing.json"
    with pytest.raises(ValueError, match="inaccessible"):
        probe.validate_credential_file(str(missing))

    directory = tmp_path / "directory"
    directory.mkdir()
    with pytest.raises(ValueError, match="direct regular"):
        probe.validate_credential_file(str(directory))

    oversized = tmp_path / "oversized.json"
    oversized.write_bytes(b"x" * (probe.MAX_CREDENTIAL_BYTES + 1))
    with pytest.raises(ValueError, match="between 2 bytes and 128 KiB"):
        probe.validate_credential_file(str(oversized))

    undersized = tmp_path / "undersized.json"
    undersized.write_bytes(b"x")
    with pytest.raises(ValueError, match="between 2 bytes and 128 KiB"):
        probe.validate_credential_file(str(undersized))


def test_credential_path_rejects_symlinks_when_supported(tmp_path: Path) -> None:
    target = tmp_path / "target.json"
    target.write_text("{}", encoding="utf-8")
    alias = tmp_path / "alias.json"
    try:
        alias.symlink_to(target)
    except OSError:
        pytest.skip("symlink creation is unavailable in this test environment")
    with pytest.raises(ValueError, match="direct regular"):
        probe.validate_credential_file(str(alias))


@pytest.mark.skipif(os.name == "nt", reason="Windows mode bits do not represent ACLs")
def test_credential_path_rejects_world_accessible_file(tmp_path: Path) -> None:
    credential = tmp_path / "public.json"
    credential.write_text("{}", encoding="utf-8")
    credential.chmod(0o644)
    with pytest.raises(ValueError, match="world-accessible"):
        probe.validate_credential_file(str(credential))


def test_vertex_probe_disables_environment_proxy_for_auth_and_api(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    class Session:
        def __init__(self) -> None:
            self.headers: dict[str, str] = {}
            self.proxies: dict[str, str] = {"https": "should-be-cleared"}
            self.trust_env = True

        def close(self) -> None:
            pass

    class Credentials:
        project_id = "carlina-gallery"
        token = "test-token"  # noqa: S105 -- inert test fixture

        def refresh(self, _: object) -> None:
            pass

    sessions: list[SessionContract] = []

    def make_session() -> Session:
        session = Session()
        sessions.append(session)
        return session

    credential = tmp_path / "credential.json"
    credential.write_text("{}", encoding="utf-8")
    if os.name != "nt":
        credential.chmod(0o600)
    monkeypatch.setattr("requests.Session", make_session)
    monkeypatch.setattr(
        "google.oauth2.service_account.Credentials.from_service_account_file",
        lambda *_args, **_kwargs: Credentials(),
    )
    module = cast(Any, probe)
    vertex_probe = module.VertexProbe(str(credential), timeout=1.0)

    assert vertex_probe.session is sessions[1]
    assert len(sessions) == 2
    assert all(not session.trust_env and session.proxies == {} for session in sessions)


def test_gemini_requests_use_nested_output_dimension_config() -> None:
    class RecordingProbe:
        def __init__(self) -> None:
            self.payloads: list[dict[str, Any]] = []

        def post(
            self,
            _location: str,
            _model: str,
            _action: str,
            payload: dict[str, Any],
        ) -> tuple[dict[str, object], float]:
            self.payloads.append(payload)
            return {"embedding": {"values": [3.0, 4.0]}}, 1.0

    recording_probe = RecordingProbe()
    module = cast(Any, probe)
    capability = module.probe_gemini(recording_probe, ["global"], 128)
    multimodal = module.probe_gemini_multimodal(recording_probe, "global", 128)
    attestation = module.probe_gemini_attestation(recording_probe, "global", 128)

    assert len(recording_probe.payloads) == 7
    assert capability[0]["truncated"] is False
    assert multimodal["truncated"] is False
    assert attestation["truncated"] is False
    for payload in recording_probe.payloads:
        assert "outputDimensionality" not in payload
        assert payload["embedContentConfig"] == {
            "outputDimensionality": 128,
            "autoTruncate": False,
        }


def test_gemini_summaries_reject_truncated_vectors() -> None:
    class TruncatedProbe:
        def post(
            self,
            _location: str,
            _model: str,
            _action: str,
            _payload: dict[str, Any],
        ) -> tuple[dict[str, object], float]:
            return {"embedding": {"values": [3.0, 4.0]}, "truncated": True}, 1.0

    truncated_probe = TruncatedProbe()
    module = cast(Any, probe)
    capability = module.probe_gemini(truncated_probe, ["global"], 128)[0]
    multimodal = module.probe_gemini_multimodal(truncated_probe, "global", 128)
    attestation = module.probe_gemini_attestation(truncated_probe, "global", 128)

    assert capability["location"] == "global"
    assert capability["action"] == "embedContent"
    for summary in (capability, multimodal, attestation):
        assert summary["available"] is False
        assert summary["status"] == "TRUNCATED"
        assert summary["truncated"] is True
        assert summary["latency_ms"] == 1.0


def test_default_main_reports_only_gemini(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    module = cast(Any, probe)
    monkeypatch.setattr(
        module,
        "parse_args",
        lambda: argparse.Namespace(
            credential_file="unused.json",
            location="global",
            dimension=768,
            timeout=1.0,
        ),
    )
    monkeypatch.setattr(module, "VertexProbe", lambda *_args: object())
    monkeypatch.setattr(
        module,
        "probe_gemini",
        lambda *_args: [{"available": False, "location": "global"}],
    )
    module.main()

    report = json.loads(capsys.readouterr().out)
    assert report["gemini_embedding_2"][0]["available"] is False
    assert "vertex_multimodal" not in report
