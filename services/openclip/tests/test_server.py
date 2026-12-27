"""Boundary tests for the OpenCLIP sidecar that never load an ML model."""

from __future__ import annotations

import base64
import hashlib
import http.client
import io
import json
import os
import socket
import sys
import threading
import tomllib
import types
from collections.abc import Iterator
from contextlib import nullcontext, redirect_stderr
from pathlib import Path
from typing import Any

import pytest
from PIL import Image

from carlina_openclip import server as service


class FakeTensor:
    ndim = 3


class FakeRuntime:
    model_id = "ViT-B-32/laion2b_s34b_b79k"
    revision = "sha256:" + ("a" * 64)
    checkpoint_sha256 = "a" * 64
    model_config_sha256 = "b" * 64
    architecture = "ViT-B-32"
    preprocess_tag = "laion2b_s34b_b79k"
    dimension = 3

    def __init__(self) -> None:
        self.documents: list[Any] = []

    def authorize(self, value: str) -> bool:
        return value == "Bearer test-secret"

    def embed(self, document: Any) -> dict[str, Any]:
        self.documents.append(document)
        if document == {"explode": True}:
            raise RuntimeError("sensitive provider detail")
        return {
            "model": self.model_id,
            "revision": self.revision,
            "dimension": self.dimension,
            "data": [{"index": 0, "embedding": [1.0, 0.0, 0.0]}],
        }


class FakeEncoded:
    def __init__(self, vectors: list[list[float]]) -> None:
        self.vectors = vectors
        self.ndim = 2
        self.shape = (len(vectors), len(vectors[0]) if vectors else 0)

    def cpu(self) -> FakeEncoded:
        return self

    def tolist(self) -> list[list[float]]:
        return self.vectors


class FakeModel:
    def eval(self) -> None:
        return

    def encode_text(self, _tokens: list[str]) -> FakeEncoded:
        return FakeEncoded([[1.0, 0.0]])


class FakeFunctional:
    @staticmethod
    def normalize(encoded: FakeEncoded, *, dim: int) -> FakeEncoded:
        assert dim == -1
        return encoded


class FakeNN:
    functional = FakeFunctional()


class FakeTorch:
    nn = FakeNN()

    @staticmethod
    def set_num_threads(_threads: int) -> None:
        return

    @staticmethod
    def set_num_interop_threads(_threads: int) -> None:
        return

    @staticmethod
    def manual_seed(_seed: int) -> None:
        return

    @staticmethod
    def inference_mode() -> Any:
        return nullcontext()


@pytest.fixture
def running_server() -> Iterator[tuple[service.Server, FakeRuntime]]:
    runtime = FakeRuntime()
    server = service.Server(("127.0.0.1", 0), runtime, 4096, 1)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server, runtime
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)


def request_json(
    server: service.Server,
    method: str,
    path: str,
    document: Any | None = None,
    headers: dict[str, str] | None = None,
) -> tuple[int, dict[str, Any], http.client.HTTPMessage]:
    body = None if document is None else json.dumps(document, separators=(",", ":"))
    request_headers = dict(headers or {})
    if body is not None:
        request_headers.setdefault("Content-Type", "application/json")
    connection = http.client.HTTPConnection("127.0.0.1", server.server_port, timeout=5)
    try:
        connection.request(method, path, body=body, headers=request_headers)
        response = connection.getresponse()
        raw_body = response.read()
        parsed = json.loads(raw_body) if raw_body else {}
        return response.status, parsed, response.headers
    finally:
        connection.close()


def raw_request(server: service.Server, request: bytes) -> bytes:
    with socket.create_connection(("127.0.0.1", server.server_port), timeout=5) as client:
        client.sendall(request)
        client.shutdown(socket.SHUT_WR)
        chunks: list[bytes] = []
        while chunk := client.recv(4096):
            chunks.append(chunk)
    return b"".join(chunks)


def image_bytes(image_format: str = "PNG", size: tuple[int, int] = (2, 2)) -> bytes:
    buffer = io.BytesIO()
    with Image.new("RGB", size, (25, 50, 75)) as image:
        image.save(buffer, format=image_format)
    return buffer.getvalue()


def bare_runtime(preprocess: Any) -> service.Runtime:
    runtime = object.__new__(service.Runtime)
    runtime.maximum_image_bytes = 1 << 20
    runtime.maximum_total_image_bytes = 2 << 20
    runtime.maximum_pixels = 100
    runtime.preprocess = preprocess
    return runtime


def text_runtime() -> service.Runtime:
    runtime = bare_runtime(lambda _image: FakeTensor())
    runtime._torch = FakeTorch()
    runtime.model_id = "test-model"
    runtime.revision = "sha256:" + ("a" * 64)
    runtime.dimension = 2
    runtime.maximum_batch = 2
    runtime.inference_lock = threading.Lock()
    runtime.model = FakeModel()
    runtime.tokenizer = lambda values: values
    return runtime


def base_args() -> list[str]:
    return [
        "--model",
        "ViT-B-32",
        "--model-id",
        "ViT-B-32/laion2b_s34b_b79k",
        "--preprocess-tag",
        "laion2b_s34b_b79k",
        "--checkpoint",
        str(Path.cwd() / "model.safetensors"),
        "--expected-sha256",
        "A" * 64,
        "--model-config-dir",
        str(Path.cwd() / "model-config"),
        "--expected-model-config-sha256",
        "B" * 64,
    ]


def bundle_files() -> dict[str, bytes]:
    documents: dict[str, dict[str, Any]] = {
        "open_clip_config.json": {
            "model_cfg": {
                "embed_dim": 768,
                "text_cfg": {
                    "context_length": 64,
                    "hf_tokenizer_name": "timm/ViT-B-16-SigLIP2",
                },
                "vision_cfg": {"image_size": 256},
            },
            "preprocess_cfg": {
                "interpolation": "bicubic",
                "mean": [0.5, 0.5, 0.5],
                "resize_mode": "squash",
                "std": [0.5, 0.5, 0.5],
            },
        },
        "special_tokens_map.json": {"eos_token": "</s>", "pad_token": "<pad>"},
        "tokenizer.json": {"model": {"type": "Unigram", "vocab": [["<pad>", 0.0]]}},
        "tokenizer_config.json": {
            "model_max_length": 64,
            "tokenizer_class": "GemmaTokenizerFast",
        },
    }
    return {
        name: json.dumps(document, sort_keys=True, separators=(",", ":")).encode("utf-8")
        for name, document in documents.items()
    }


def write_bundle(
    directory: Path, files: dict[str, bytes] | None = None
) -> service.ModelConfigBundle:
    directory.mkdir()
    for name, contents in (files or bundle_files()).items():
        (directory / name).write_bytes(contents)
    return service.load_model_config_bundle(directory)


def test_health_and_model_metadata_are_small_uncached_json(
    running_server: tuple[service.Server, FakeRuntime],
) -> None:
    server, _runtime = running_server
    status, document, headers = request_json(server, "GET", "/health/ready")
    assert status == 200
    assert document == {"status": "ok", "dimension": 3}
    assert headers["Cache-Control"] == "no-store"
    assert headers["X-Content-Type-Options"] == "nosniff"

    status, document, _headers = request_json(server, "GET", "/v1/models")
    assert status == 200
    assert document["models"][0]["contract"] == service.CONTRACT
    assert document["models"][0]["revision"].startswith("sha256:")
    assert document["models"][0]["checkpoint_sha256"] == "a" * 64
    assert document["models"][0]["model_config_sha256"] == "b" * 64
    assert document["models"][0]["architecture"] == "ViT-B-32"


def test_embedding_requires_auth_and_forwards_only_parsed_json(
    running_server: tuple[service.Server, FakeRuntime],
) -> None:
    server, runtime = running_server
    payload = {"model": runtime.model_id, "revision": runtime.revision, "input": []}

    status, document, headers = request_json(server, "POST", "/v1/embeddings", payload)
    assert status == 401
    assert document["error"]["code"] == "unauthorized"
    assert headers["Connection"] == "close"
    assert runtime.documents == []

    status, document, _headers = request_json(
        server,
        "POST",
        "/v1/embeddings",
        payload,
        {"Authorization": "Bearer test-secret"},
    )
    assert status == 200
    assert document["data"][0]["embedding"] == [1.0, 0.0, 0.0]
    assert runtime.documents == [payload]


def test_admission_limit_rejects_before_reading_body(
    running_server: tuple[service.Server, FakeRuntime],
) -> None:
    server, runtime = running_server
    assert server.request_slots.acquire(blocking=False)
    try:
        status, document, headers = request_json(
            server,
            "POST",
            "/v1/embeddings",
            {"model": runtime.model_id, "revision": runtime.revision, "input": []},
            {"Authorization": "Bearer test-secret"},
        )
    finally:
        server.request_slots.release()
    assert status == 503
    assert document["error"]["code"] == "busy"
    assert headers["Retry-After"] == "1"
    assert runtime.documents == []


@pytest.mark.parametrize(
    "ambiguous_headers",
    [
        b"Content-Length: 2\r\nContent-Length: 2\r\n",
        b"Content-Length: 2\r\nTransfer-Encoding: chunked\r\n",
        b"Content-Length: 2\r\nContent-Encoding: gzip\r\n",
    ],
)
def test_ambiguous_body_framing_is_rejected(
    running_server: tuple[service.Server, FakeRuntime], ambiguous_headers: bytes
) -> None:
    server, runtime = running_server
    response = raw_request(
        server,
        b"POST /v1/embeddings HTTP/1.1\r\n"
        b"Host: localhost\r\n"
        b"Authorization: Bearer test-secret\r\n"
        b"Content-Type: application/json\r\n" + ambiguous_headers + b"\r\n{}",
    )
    assert response.startswith(b"HTTP/1.1 400 Bad Request\r\n")
    assert b'"code":"invalid_request"' in response
    assert runtime.documents == []


def test_expect_continue_is_rejected_without_accepting_a_body(
    running_server: tuple[service.Server, FakeRuntime],
) -> None:
    server, runtime = running_server
    response = raw_request(
        server,
        b"POST /v1/embeddings HTTP/1.1\r\n"
        b"Host: localhost\r\n"
        b"Authorization: Bearer test-secret\r\n"
        b"Content-Type: application/json\r\n"
        b"Content-Length: 1000\r\n"
        b"Expect: 100-continue\r\n\r\n",
    )
    assert response.startswith(b"HTTP/1.1 417 Expectation Failed\r\n")
    assert b"100 Continue" not in response
    assert runtime.documents == []


def test_nonstandard_json_and_internal_details_do_not_escape(
    running_server: tuple[service.Server, FakeRuntime],
) -> None:
    server, runtime = running_server
    response = raw_request(
        server,
        b"POST /v1/embeddings HTTP/1.1\r\n"
        b"Host: localhost\r\n"
        b"Authorization: Bearer test-secret\r\n"
        b"Content-Type: application/json\r\n"
        b"Content-Length: 3\r\n\r\nNaN",
    )
    assert response.startswith(b"HTTP/1.1 400 Bad Request\r\n")
    assert b'"code":"invalid_json"' in response

    status, document, _headers = request_json(
        server,
        "POST",
        "/v1/embeddings",
        {"explode": True},
        {"Authorization": "Bearer test-secret"},
    )
    assert status == 500
    assert document["error"]["code"] == "internal_error"
    assert "sensitive" not in json.dumps(document)
    assert runtime.documents[-1] == {"explode": True}


def test_method_errors_are_json_and_head_has_no_body(
    running_server: tuple[service.Server, FakeRuntime],
) -> None:
    server, _runtime = running_server
    status, document, headers = request_json(server, "HEAD", "/health/live")
    assert status == 405
    assert document == {}
    assert int(headers["Content-Length"]) > 0
    assert headers["Allow"] == "GET, POST"


def test_runtime_contract_is_strict_without_loading_the_model() -> None:
    runtime = text_runtime()
    response = runtime.embed(
        {
            "model": runtime.model_id,
            "revision": runtime.revision,
            "input": [{"type": "text", "text": "panda"}],
        }
    )
    assert response["dimension"] == 2
    assert response["data"] == [{"index": 0, "embedding": [1.0, 0.0]}]

    with pytest.raises(service.RequestError, match="invalid_request"):
        runtime.embed({"model": runtime.model_id, "revision": runtime.revision})
    with pytest.raises(service.RequestError, match="model_mismatch"):
        runtime.embed(
            {
                "model": "another-model",
                "revision": runtime.revision,
                "input": [{"type": "text", "text": "panda"}],
            }
        )
    with pytest.raises(service.RequestError, match="model_mismatch"):
        runtime.embed(
            {
                "model": runtime.model_id,
                "revision": "sha256:" + ("f" * 64),
                "input": [{"type": "text", "text": "panda"}],
            }
        )
    with pytest.raises(service.RequestError, match="invalid_batch"):
        runtime.embed(
            {
                "model": runtime.model_id,
                "revision": runtime.revision,
                "input": [],
            }
        )


def test_server_uses_ipv6_socket_for_ipv6_loopback() -> None:
    try:
        server = service.Server(("::1", 0), FakeRuntime(), 4096)
    except OSError as error:
        pytest.skip(f"IPv6 loopback unavailable: {error}")
    try:
        assert server.address_family == socket.AF_INET6
    finally:
        server.server_close()


def test_image_validation_checks_declared_type_dimensions_and_batch_before_preprocess() -> None:
    png = image_bytes()
    calls: list[tuple[int, int]] = []

    def preprocess(image: Image.Image) -> FakeTensor:
        calls.append(image.size)
        return FakeTensor()

    runtime = bare_runtime(preprocess)
    encoded = base64.b64encode(png).decode("ascii")
    kind, tensor, byte_length = runtime._prepare_input(
        {"type": "image", "media_type": "image/png", "data": encoded}, len(png)
    )
    assert (kind, tensor.ndim, byte_length) == ("image", 3, len(png))
    assert calls == [(2, 2)]

    with pytest.raises(service.RequestError, match="image_media_type_mismatch"):
        runtime._prepare_input(
            {"type": "image", "media_type": "image/jpeg", "data": encoded}, len(png)
        )

    calls.clear()
    with pytest.raises(service.RequestError, match="image_batch_too_large"):
        runtime._prepare_input(
            {"type": "image", "media_type": "image/png", "data": encoded}, len(png) - 1
        )
    assert calls == []

    with pytest.raises(service.RequestError) as dimensions:
        service.decode_image(png, 3, preprocess, "image/png")
    assert dimensions.value.code == "image_dimensions"
    assert dimensions.value.status == 413


def test_text_and_vector_validation_reject_bad_semantics() -> None:
    runtime = bare_runtime(lambda _image: FakeTensor())
    assert runtime._prepare_input({"type": "text", "text": "  panda  "}, 0) == (
        "text",
        "panda",
        0,
    )
    with pytest.raises(service.RequestError, match="invalid_text"):
        runtime._prepare_input({"type": "text", "text": "x" * (service.MAX_TEXT_BYTES + 1)}, 0)

    assert service.validate_vectors([[1.0, 0.0], [0.0, -1.0]], 2) == [
        [1.0, 0.0],
        [0.0, -1.0],
    ]
    for invalid in ([0.0, 0.0], [float("nan"), 0.0], [1.0]):
        with pytest.raises(RuntimeError):
            service.validate_vectors([invalid], 2)


def test_model_config_bundle_digest_is_stable_path_independent_and_golden(
    tmp_path: Path,
) -> None:
    first = write_bundle(tmp_path / "first")
    second = write_bundle(tmp_path / "second")
    assert first.digest == second.digest
    assert first.digest == "1fb89999f6435daa665920814e30f0a71f4942e94bb0fd519dbfd5c164960f3f"
    assert first.model_config["embed_dim"] == 768
    assert first.preprocess_config["resize_mode"] == "squash"

    changed_files = bundle_files()
    changed_files["special_tokens_map.json"] = b'{"eos_token":"<changed>"}'
    changed = write_bundle(tmp_path / "changed", changed_files)
    assert changed.digest != first.digest


def test_model_config_bundle_rejects_missing_extra_symlink_and_oversize(tmp_path: Path) -> None:
    missing_files = bundle_files()
    missing_files.pop("tokenizer_config.json")
    missing = tmp_path / "missing"
    missing.mkdir()
    for name, contents in missing_files.items():
        (missing / name).write_bytes(contents)
    with pytest.raises(RuntimeError, match="missing or unexpected"):
        service.load_model_config_bundle(missing)

    extra = tmp_path / "extra"
    write_bundle(extra)
    (extra / "config.json").write_text("{}", encoding="utf-8")
    with pytest.raises(RuntimeError, match="missing or unexpected"):
        service.load_model_config_bundle(extra)

    oversize = tmp_path / "oversize"
    oversize.mkdir()
    for name, contents in bundle_files().items():
        path = oversize / name
        path.write_bytes(contents)
        if name == "tokenizer.json":
            path.write_bytes(b"{}")
            with path.open("r+b") as handle:
                handle.truncate(service.MAX_MODEL_CONFIG_BUNDLE_BYTES)
    with pytest.raises(RuntimeError, match="bounded size"):
        service.load_model_config_bundle(oversize)

    if hasattr(os, "symlink"):
        linked = tmp_path / "linked"
        linked.mkdir()
        source_files = bundle_files()
        for name, contents in source_files.items():
            if name != "tokenizer.json":
                (linked / name).write_bytes(contents)
        external = tmp_path / "external-tokenizer.json"
        external.write_bytes(source_files["tokenizer.json"])
        try:
            (linked / "tokenizer.json").symlink_to(external)
        except OSError:
            pass
        else:
            with pytest.raises(RuntimeError):
                service.load_model_config_bundle(linked)

        directory_target = tmp_path / "directory-target"
        write_bundle(directory_target)
        directory_link = tmp_path / "directory-link"
        try:
            directory_link.symlink_to(directory_target, target_is_directory=True)
        except OSError:
            pass
        else:
            with pytest.raises(RuntimeError, match="direct directory"):
                service.load_model_config_bundle(directory_link)


def test_model_config_bundle_rejects_invalid_or_ambiguous_json(tmp_path: Path) -> None:
    invalid = bundle_files()
    invalid["tokenizer_config.json"] = b'{"tokenizer_class":"A","tokenizer_class":"B"}'
    with pytest.raises(RuntimeError, match="strict UTF-8 JSON"):
        write_bundle(tmp_path / "duplicates", invalid)

    no_hf_tokenizer = bundle_files()
    open_config = json.loads(no_hf_tokenizer["open_clip_config.json"])
    del open_config["model_cfg"]["text_cfg"]["hf_tokenizer_name"]
    no_hf_tokenizer["open_clip_config.json"] = json.dumps(open_config).encode("utf-8")
    with pytest.raises(RuntimeError, match="explicit Hugging Face tokenizer"):
        write_bundle(tmp_path / "no-hf-tokenizer", no_hf_tokenizer)


def test_bundle_digest_cli_prints_canonical_value(tmp_path: Path, capsys: Any) -> None:
    bundle = write_bundle(tmp_path / "bundle")
    service.bundle_digest_main([str(bundle.directory)])
    assert capsys.readouterr().out == bundle.digest + "\n"


@pytest.mark.parametrize(
    ("field", "replacement"),
    [
        ("checkpoint_sha256", "c" * 64),
        ("model_config_sha256", "d" * 64),
        ("architecture", "ViT-L-16-SigLIP2"),
        ("model_id", "timm/ViT-L-16-SigLIP2"),
        ("preprocess_tag", "another-profile"),
    ],
)
def test_runtime_revision_drifts_for_every_model_space_component(
    field: str, replacement: str
) -> None:
    values = {
        "checkpoint_sha256": "a" * 64,
        "model_config_sha256": "b" * 64,
        "architecture": "ViT-B-16-SigLIP2",
        "model_id": "timm/ViT-B-16-SigLIP2",
        "preprocess_tag": "webli",
    }
    baseline = service.runtime_revision(**values)
    assert baseline == "sha256:5e152d670c3255037ca67af44dfdcba0e9f38d7c0117a1542763d8d940487c3d"
    values[field] = replacement
    assert service.runtime_revision(**values) != baseline


def test_runtime_rejects_bundle_digest_mismatch_before_ml_import(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    checkpoint = tmp_path / "model.safetensors"
    checkpoint.write_bytes(b"x" * 1_000_000)
    bundle = write_bundle(tmp_path / "bundle")
    monkeypatch.setitem(sys.modules, "open_clip", None)
    monkeypatch.setitem(sys.modules, "torch", None)
    args = service.parse_args(
        [
            "--model",
            "ViT-B-16-SigLIP2",
            "--model-id",
            "timm/ViT-B-16-SigLIP2",
            "--preprocess-tag",
            "webli",
            "--checkpoint",
            str(checkpoint),
            "--expected-sha256",
            hashlib.sha256(b"x" * 1_000_000).hexdigest(),
            "--model-config-dir",
            str(bundle.directory),
            "--expected-model-config-sha256",
            "f" * 64,
        ]
    )
    with pytest.raises(RuntimeError, match="bundle SHA-256 does not match"):
        service.Runtime(args)


def test_runtime_uses_attested_local_tokenizer_and_direct_checkpoint_offline(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    checkpoint = tmp_path / "model.safetensors"
    checkpoint.write_bytes(b"x" * 1_000_000)
    checkpoint_digest = hashlib.sha256(b"x" * 1_000_000).hexdigest()
    bundle = write_bundle(tmp_path / "bundle")
    calls: dict[str, Any] = {}

    class WarmModel:
        def eval(self) -> None:
            calls["eval"] = True

        def encode_text(self, _tokens: list[str]) -> FakeEncoded:
            return FakeEncoded([[1.0] + ([0.0] * 767)])

    def get_tokenizer(model_name: str, **kwargs: Any) -> Any:
        calls["tokenizer"] = (model_name, kwargs)
        assert model_name == f"local-dir:{bundle.directory}"
        assert kwargs == {"local_files_only": True, "trust_remote_code": False}
        return lambda values: values

    fake_open_clip = types.SimpleNamespace(
        get_model_config=lambda _model: bundle.model_config,
        get_pretrained_cfg=lambda _model, _tag: {
            "mean": (0.5, 0.5, 0.5),
            "std": (0.5, 0.5, 0.5),
            "interpolation": "bicubic",
            "resize_mode": "squash",
        },
        create_model_and_transforms=lambda *args, **kwargs: (
            calls.update({"model": (args, kwargs)}) or WarmModel(),
            None,
            lambda image: image,
        ),
        get_tokenizer=get_tokenizer,
    )
    monkeypatch.setitem(sys.modules, "open_clip", fake_open_clip)
    monkeypatch.setitem(sys.modules, "torch", FakeTorch())
    args = service.parse_args(
        [
            "--model",
            "ViT-B-16-SigLIP2",
            "--model-id",
            "timm/ViT-B-16-SigLIP2",
            "--preprocess-tag",
            "webli",
            "--checkpoint",
            str(checkpoint),
            "--expected-sha256",
            checkpoint_digest,
            "--model-config-dir",
            str(bundle.directory),
            "--expected-model-config-sha256",
            bundle.digest,
        ]
    )

    runtime = service.Runtime(args)

    assert runtime.dimension == 768
    assert runtime.model_config_sha256 == bundle.digest
    assert calls["model"][0] == ("ViT-B-16-SigLIP2",)
    assert calls["model"][1]["pretrained"] == str(checkpoint)
    assert calls["model"][1]["image_mean"] == (0.5, 0.5, 0.5)
    assert calls["tokenizer"][0] == f"local-dir:{bundle.directory}"


def test_runtime_dependency_policy_pins_patched_transformers_5x_closure() -> None:
    root = Path(__file__).resolve().parents[1]
    project = tomllib.loads((root / "pyproject.toml").read_text(encoding="utf-8"))
    assert "transformers==5.14.1" in project["project"]["dependencies"]
    assert "huggingface_hub==1.27.0" in project["project"]["dependencies"]
    assert "tokenizers==0.22.2" in project["project"]["dependencies"]
    pins = {
        line.partition("==")[0]: line.partition("==")[2]
        for line in (root / "requirements-ubuntu-cpu.lock").read_text(encoding="utf-8").splitlines()
        if line and not line.startswith("#")
    }
    assert pins["transformers"] == "5.14.1"
    assert pins["tokenizers"] == "0.22.2"
    assert pins["huggingface_hub"] == "1.27.0"
    assert pins["httpx"] == "0.28.1"
    assert pins["typer"] == "0.27.1"
    assert "requests" not in pins
    assert "charset-normalizer" not in pins
    assert "urllib3" not in pins


def test_managed_wheel_versions_match_runtime_and_project_requirements() -> None:
    root = Path(__file__).resolve().parents[1]
    pins = {
        name.lower().replace("_", "-"): version
        for line in (root / "requirements-ubuntu-cpu.lock").read_text(encoding="utf-8").splitlines()
        if line and not line.startswith("#")
        for name, separator, version in [line.partition("==")]
        if separator
    }
    manifest = json.loads((root / "ubuntu-cpu-artifacts.json").read_text(encoding="utf-8"))
    wheels = manifest["wheels"]
    actual = {item["package"].lower().replace("_", "-"): item["version"] for item in wheels}
    assert len(wheels) == len(actual)
    assert actual == pins

    project = tomllib.loads((root / "pyproject.toml").read_text(encoding="utf-8"))
    requirements = project["project"]["dependencies"] + project["build-system"]["requires"]
    for requirement in requirements:
        name, separator, version = requirement.partition("==")
        assert separator
        name = name.lower().replace("_", "-")
        installed = pins[name]
        if name in {"torch", "torchvision"}:
            assert installed == version + "+cpu"
        else:
            assert installed == version


def test_checkpoint_hash_uses_bounded_direct_regular_file(tmp_path: Path) -> None:
    checkpoint = tmp_path / "model.safetensors"
    checkpoint.write_bytes(b"x" * 1_000_000)
    assert service.sha256_file(checkpoint) == hashlib.sha256(b"x" * 1_000_000).hexdigest()

    too_small = tmp_path / "tiny.safetensors"
    too_small.write_bytes(b"x")
    with pytest.raises(RuntimeError, match="between 1 MB and 2 GB"):
        service.sha256_file(too_small)

    if hasattr(os, "symlink"):
        link = tmp_path / "linked.safetensors"
        try:
            link.symlink_to(checkpoint)
        except OSError:
            pass
        else:
            with pytest.raises(RuntimeError):
                service.sha256_file(link)


def test_api_key_requires_absolute_protected_single_token_file(tmp_path: Path) -> None:
    key = tmp_path / "api.key"
    key.write_text("correct-horse-battery-staple\n", encoding="utf-8")
    key.chmod(0o640)
    assert service.load_api_key(str(key)) == "correct-horse-battery-staple"

    key.write_text("first\nsecond\n", encoding="utf-8")
    key.chmod(0o640)
    with pytest.raises(RuntimeError, match="one bounded"):
        service.load_api_key(str(key))

    key.write_text("secret\n", encoding="utf-8")
    key.chmod(0o644)
    if os.name == "posix":
        with pytest.raises(RuntimeError, match="0640"):
            service.load_api_key(str(key))

    assert service.api_key_mode_is_secure(0o100640, "posix")
    assert not service.api_key_mode_is_secure(0o100644, "posix")

    with pytest.raises(RuntimeError, match="absolute"):
        service.load_api_key("relative.key")


def test_argument_validation_accepts_deployment_defaults_and_normalizes_hash() -> None:
    args = service.parse_args(base_args())
    assert args.host == "127.0.0.1"
    assert args.expected_sha256 == "a" * 64
    assert args.expected_model_config_sha256 == "b" * 64
    assert args.max_concurrent_requests == 2


@pytest.mark.parametrize(
    "extra_args",
    [
        ["--host", "0.0.0.0"],
        ["--model-id", "model\nlog-injection"],
        ["--max-concurrent-requests", "0"],
        ["--model-config-dir", "relative/config"],
        ["--expected-model-config-sha256", "not-a-sha256"],
        ["--max-pixels", "100000001"],
        ["--max-total-image-bytes", str(64 << 20), "--max-request-bytes", str(64 << 20)],
    ],
)
def test_argument_validation_rejects_unsafe_or_incoherent_bounds(extra_args: list[str]) -> None:
    with redirect_stderr(io.StringIO()), pytest.raises(SystemExit):
        service.parse_args([*base_args(), *extra_args])


def test_log_path_is_bounded_and_control_safe() -> None:
    assert service.safe_log_path("/safe/path?secret=yes") == "/safe/path"
    assert service.safe_log_path("/bad\npath") == "/bad?path"
    assert len(service.safe_log_path("/" + ("x" * 1000))) == 256
