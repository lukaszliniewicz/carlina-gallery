"""Loopback-only OpenCLIP image/text embedding service.

The protocol intentionally supports only Carlina's narrow, versioned adapter
contract. It never logs text, image bytes, authorization values, or vectors.
Heavy ML dependencies are imported only while constructing :class:`Runtime`,
which keeps validation, health-server, and packaging tests lightweight.
"""

from __future__ import annotations

import argparse
import base64
import binascii
import hashlib
import hmac
import io
import ipaddress
import json
import logging
import math
import os
import re
import socket
import stat
import sys
import threading
import time
import warnings
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, BinaryIO, Protocol

CONTRACT = "carlina-openclip-v1"
ALLOWED_MEDIA_TYPES = frozenset({"image/jpeg", "image/png", "image/webp"})
MEDIA_TYPE_FORMATS = {
    "image/jpeg": "JPEG",
    "image/png": "PNG",
    "image/webp": "WEBP",
}
SHA256_PATTERN = re.compile(r"^[0-9a-f]{64}$")
SAFE_IDENTIFIER_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._/@:+-]*$")
CONTENT_LENGTH_PATTERN = re.compile(r"^[0-9]{1,12}$")
MAX_TEXT_BYTES = 32_768
MAX_API_KEY_BYTES = 512
MODEL_CONFIG_FILES = (
    "open_clip_config.json",
    "special_tokens_map.json",
    "tokenizer.json",
    "tokenizer_config.json",
)
MAX_MODEL_CONFIG_BUNDLE_BYTES = 64 << 20
MODEL_CONFIG_DIGEST_DOMAIN = b"carlina-openclip-model-config-bundle-v1\x00"
RUNTIME_REVISION_DOMAIN = b"carlina-openclip-runtime-revision-v2\x00"
LOGGER = logging.getLogger("carlina_openclip")


class RequestError(Exception):
    """A client-safe request failure with a stable machine-readable code."""

    def __init__(self, code: str, status: HTTPStatus = HTTPStatus.BAD_REQUEST) -> None:
        super().__init__(code)
        self.code = code
        self.status = status


class EmbeddingRuntime(Protocol):
    """The narrow runtime surface used by the HTTP server."""

    model_id: str
    revision: str
    checkpoint_sha256: str
    model_config_sha256: str
    architecture: str
    preprocess_tag: str
    dimension: int

    def authorize(self, value: str) -> bool: ...

    def embed(self, document: Any) -> dict[str, Any]: ...


@dataclass(frozen=True)
class ModelConfigBundle:
    """Validated, content-addressed OpenCLIP configuration and tokenizer files."""

    directory: Path
    digest: str
    model_config: dict[str, Any]
    preprocess_config: dict[str, Any]


class Runtime:
    """Loaded OpenCLIP model and its immutable preprocessing configuration."""

    def __init__(self, args: argparse.Namespace) -> None:
        self.model_id = args.model_id
        self.architecture = args.model
        self.preprocess_tag = args.preprocess_tag
        self.checkpoint = Path(args.checkpoint)
        if not self.checkpoint.is_absolute() or self.checkpoint.suffix != ".safetensors":
            raise RuntimeError("checkpoint must be an absolute .safetensors path")
        self.checkpoint_sha256 = sha256_file(self.checkpoint)
        if not hmac.compare_digest(self.checkpoint_sha256, args.expected_sha256):
            raise RuntimeError("checkpoint SHA-256 does not match --expected-sha256")

        bundle = load_model_config_bundle(Path(args.model_config_dir))
        self.model_config_sha256 = bundle.digest
        if not hmac.compare_digest(self.model_config_sha256, args.expected_model_config_sha256):
            raise RuntimeError(
                "model configuration bundle SHA-256 does not match --expected-model-config-sha256"
            )
        self.revision = runtime_revision(
            checkpoint_sha256=self.checkpoint_sha256,
            model_config_sha256=self.model_config_sha256,
            architecture=self.architecture,
            model_id=self.model_id,
            preprocess_tag=self.preprocess_tag,
        )

        # Importing torch can take seconds and initializes native libraries. Keeping
        # it here makes --help and the boundary tests independent of the model stack.
        try:
            import open_clip
            import torch
        except ImportError as error:
            raise RuntimeError("OpenCLIP runtime dependencies are unavailable") from error
        self._torch = torch
        self.maximum_batch = args.max_batch
        self.maximum_image_bytes = args.max_image_bytes
        self.maximum_total_image_bytes = args.max_total_image_bytes
        self.maximum_pixels = args.max_pixels
        self.api_key = load_api_key(args.api_key_file) if args.api_key_file else ""
        self.inference_lock = threading.Lock()

        torch.set_num_threads(args.threads)
        torch.set_num_interop_threads(1)
        torch.manual_seed(0)
        installed_model_config = open_clip.get_model_config(args.model)
        if installed_model_config != bundle.model_config:
            raise RuntimeError(
                "attested model configuration does not match the installed OpenCLIP architecture"
            )
        pretrained = open_clip.get_pretrained_cfg(args.model, args.preprocess_tag)
        if not pretrained:
            raise RuntimeError("OpenCLIP preprocessing tag is unavailable")
        required = ("mean", "std", "interpolation", "resize_mode")
        if any(key not in pretrained or key not in bundle.preprocess_config for key in required):
            raise RuntimeError("OpenCLIP preprocessing config is incomplete")
        local_preprocess = {
            "mean": tuple(bundle.preprocess_config["mean"]),
            "std": tuple(bundle.preprocess_config["std"]),
            "interpolation": str(bundle.preprocess_config["interpolation"]),
            "resize_mode": str(bundle.preprocess_config["resize_mode"]),
        }
        installed_preprocess = {
            "mean": tuple(pretrained["mean"]),
            "std": tuple(pretrained["std"]),
            "interpolation": str(pretrained["interpolation"]),
            "resize_mode": str(pretrained["resize_mode"]),
        }
        if local_preprocess != installed_preprocess:
            raise RuntimeError(
                "attested preprocessing configuration does not match the installed profile"
            )
        self.model, _, self.preprocess = open_clip.create_model_and_transforms(
            args.model,
            pretrained=str(self.checkpoint),
            device="cpu",
            image_mean=local_preprocess["mean"],
            image_std=local_preprocess["std"],
            image_interpolation=local_preprocess["interpolation"],
            image_resize_mode=local_preprocess["resize_mode"],
        )
        self.model.eval()
        self.tokenizer = open_clip.get_tokenizer(
            f"local-dir:{bundle.directory}",
            local_files_only=True,
            trust_remote_code=False,
        )
        with torch.inference_mode():
            warm = self.model.encode_text(self.tokenizer(["Carlina Gallery readiness check"]))
        if warm.ndim != 2 or warm.shape[0] != 1 or warm.shape[1] < 128:
            raise RuntimeError("OpenCLIP returned an invalid warm-up embedding")
        self.dimension = int(warm.shape[1])
        del warm

    def authorize(self, value: str) -> bool:
        if not self.api_key:
            return True
        prefix = "Bearer "
        if not value.startswith(prefix):
            return False
        return hmac.compare_digest(value[len(prefix) :], self.api_key)

    def embed(self, document: Any) -> dict[str, Any]:
        if not isinstance(document, dict) or set(document) != {
            "model",
            "revision",
            "input",
        }:
            raise RequestError("invalid_request")
        if document["model"] != self.model_id or document["revision"] != self.revision:
            raise RequestError("model_mismatch", HTTPStatus.CONFLICT)
        inputs = document["input"]
        if not isinstance(inputs, list) or not 1 <= len(inputs) <= self.maximum_batch:
            raise RequestError("invalid_batch")

        # Decode and inference are serialized together. Without this, many concurrent
        # requests could each expand a compressed panorama while waiting for the one
        # model that is deliberately serialized on CPU.
        with self.inference_lock:
            prepared: list[tuple[str, Any]] = []
            remaining_image_bytes = self.maximum_total_image_bytes
            for item in inputs:
                kind, value, byte_length = self._prepare_input(item, remaining_image_bytes)
                remaining_image_bytes -= byte_length
                prepared.append((kind, value))

            vectors: list[list[float] | None] = [None] * len(prepared)
            image_positions = [index for index, item in enumerate(prepared) if item[0] == "image"]
            text_positions = [index for index, item in enumerate(prepared) if item[0] == "text"]
            with self._torch.inference_mode():
                if image_positions:
                    batch = self._torch.stack([prepared[index][1] for index in image_positions])
                    encoded = self._torch.nn.functional.normalize(
                        self.model.encode_image(batch), dim=-1
                    )
                    for position, vector in zip(
                        image_positions, encoded.cpu().tolist(), strict=True
                    ):
                        vectors[position] = vector
                    del batch, encoded
                if text_positions:
                    tokens = self.tokenizer([prepared[index][1] for index in text_positions])
                    encoded = self._torch.nn.functional.normalize(
                        self.model.encode_text(tokens), dim=-1
                    )
                    for position, vector in zip(
                        text_positions, encoded.cpu().tolist(), strict=True
                    ):
                        vectors[position] = vector
                    del tokens, encoded

        checked_vectors = validate_vectors(vectors, self.dimension)
        return {
            "model": self.model_id,
            "revision": self.revision,
            "dimension": self.dimension,
            "data": [
                {"index": index, "embedding": vector}
                for index, vector in enumerate(checked_vectors)
            ],
        }

    def _prepare_input(self, item: Any, remaining_image_bytes: int) -> tuple[str, Any, int]:
        if not isinstance(item, dict) or item.get("type") not in {"text", "image"}:
            raise RequestError("invalid_input")
        if item["type"] == "text":
            if set(item) != {"type", "text"} or not isinstance(item["text"], str):
                raise RequestError("invalid_text")
            text = item["text"].strip()
            if not text or len(text.encode("utf-8")) > MAX_TEXT_BYTES:
                raise RequestError("invalid_text")
            return "text", text, 0

        if (
            set(item) != {"type", "media_type", "data"}
            or item["media_type"] not in ALLOWED_MEDIA_TYPES
            or not isinstance(item["data"], str)
        ):
            raise RequestError("invalid_image")
        try:
            data = base64.b64decode(item["data"], validate=True)
        except (ValueError, binascii.Error) as error:
            raise RequestError("invalid_image") from error
        if not data:
            raise RequestError("invalid_image")
        if len(data) > self.maximum_image_bytes:
            raise RequestError("image_too_large", HTTPStatus.REQUEST_ENTITY_TOO_LARGE)
        if len(data) > remaining_image_bytes:
            # Check this before Pillow expands the next image.
            raise RequestError("image_batch_too_large", HTTPStatus.REQUEST_ENTITY_TOO_LARGE)
        byte_length = len(data)
        try:
            tensor = decode_image(
                data,
                self.maximum_pixels,
                self.preprocess,
                item["media_type"],
            )
        finally:
            del data
        return "image", tensor, byte_length


def validate_vectors(vectors: Sequence[list[float] | None], dimension: int) -> list[list[float]]:
    """Reject malformed, non-finite, zero, or unexpectedly unnormalized vectors."""

    checked: list[list[float]] = []
    for vector in vectors:
        if vector is None or len(vector) != dimension or not all(map(math.isfinite, vector)):
            raise RuntimeError("OpenCLIP returned an invalid embedding batch")
        squared_norm = math.fsum(value * value for value in vector)
        if not 0.998 <= squared_norm <= 1.002:
            raise RuntimeError("OpenCLIP returned an unnormalized embedding")
        checked.append(vector)
    return checked


def decode_image(
    data: bytes,
    maximum_pixels: int,
    preprocess: Callable[[Any], Any],
    expected_media_type: str,
) -> Any:
    """Verify an image completely, enforce its declared type, and preprocess it."""

    try:
        from PIL import Image, ImageOps
    except ImportError as error:
        raise RuntimeError("Pillow is unavailable") from error

    expected_format = MEDIA_TYPE_FORMATS[expected_media_type]
    try:
        with warnings.catch_warnings():
            # Our explicit, configurable pixel limit is the source of truth. Pillow's
            # lower warning threshold is global and otherwise conflicts with it.
            warnings.simplefilter("ignore", Image.DecompressionBombWarning)
            with Image.open(io.BytesIO(data)) as candidate:
                if candidate.format != expected_format:
                    raise RequestError("image_media_type_mismatch")
                if (
                    candidate.width < 1
                    or candidate.height < 1
                    or candidate.width * candidate.height > maximum_pixels
                ):
                    raise RequestError("image_dimensions", HTTPStatus.REQUEST_ENTITY_TOO_LARGE)
                candidate.verify()
            with Image.open(io.BytesIO(data)) as candidate:
                if candidate.format != expected_format:
                    raise RequestError("image_media_type_mismatch")
                oriented = ImageOps.exif_transpose(candidate)
                try:
                    image = oriented.convert("RGB")
                finally:
                    if oriented is not candidate:
                        oriented.close()
                try:
                    tensor = preprocess(image)
                finally:
                    image.close()
    except RequestError:
        raise
    except (
        OSError,
        ValueError,
        SyntaxError,
        Image.DecompressionBombError,
        Image.DecompressionBombWarning,
    ) as error:
        raise RequestError("invalid_image") from error
    if getattr(tensor, "ndim", None) != 3:
        raise RequestError("invalid_image")
    return tensor


class Server(ThreadingHTTPServer):
    """Threaded loopback HTTP server with bounded embedding request admission."""

    daemon_threads = True

    def __init__(
        self,
        address: tuple[str, int],
        runtime: EmbeddingRuntime,
        maximum_request_bytes: int,
        maximum_concurrent_requests: int = 2,
    ) -> None:
        self.runtime = runtime
        self.maximum_request_bytes = maximum_request_bytes
        self.request_slots = threading.BoundedSemaphore(maximum_concurrent_requests)
        self.address_family = (
            socket.AF_INET6 if ipaddress.ip_address(address[0]).version == 6 else socket.AF_INET
        )
        super().__init__(address, Handler)


class Handler(BaseHTTPRequestHandler):
    """Minimal JSON-only protocol handler."""

    server: Server
    protocol_version = "HTTP/1.1"
    server_version = "CarlinaOpenCLIP/1"
    sys_version = ""

    def setup(self) -> None:
        super().setup()
        self.connection.settimeout(75)

    def handle_expect_100(self) -> bool:
        started = time.monotonic()
        self._error(HTTPStatus.EXPECTATION_FAILED, "expectation_failed")
        self._log_request(HTTPStatus.EXPECTATION_FAILED, started)
        return False

    def do_GET(self) -> None:
        started = time.monotonic()
        status = HTTPStatus.OK
        try:
            if self.path == "/health/live":
                self._json(status, {"status": "ok"})
            elif self.path == "/health/ready":
                self._json(status, {"status": "ok", "dimension": self.server.runtime.dimension})
            elif self.path == "/v1/models":
                runtime = self.server.runtime
                self._json(
                    status,
                    {
                        "models": [
                            {
                                "id": runtime.model_id,
                                "revision": runtime.revision,
                                "architecture": runtime.architecture,
                                "preprocess_tag": runtime.preprocess_tag,
                                "checkpoint_sha256": runtime.checkpoint_sha256,
                                "model_config_sha256": runtime.model_config_sha256,
                                "dimension": runtime.dimension,
                                "contract": CONTRACT,
                            }
                        ]
                    },
                )
            else:
                status = HTTPStatus.NOT_FOUND
                self._error(status, "not_found")
        finally:
            self._log_request(status, started)

    def do_POST(self) -> None:
        started = time.monotonic()
        status = HTTPStatus.OK
        slot_acquired = False
        try:
            if self.path != "/v1/embeddings":
                status = HTTPStatus.NOT_FOUND
                self._error(status, "not_found")
                return
            if not self.server.runtime.authorize(self.headers.get("Authorization", "")):
                status = HTTPStatus.UNAUTHORIZED
                self._error(status, "unauthorized")
                return
            length = self._content_length()
            if not self.server.request_slots.acquire(blocking=False):
                status = HTTPStatus.SERVICE_UNAVAILABLE
                self._error(status, "busy", {"Retry-After": "1"})
                return
            slot_acquired = True
            body = self.rfile.read(length)
            if len(body) != length:
                raise RequestError("invalid_request")
            try:
                document = json.loads(body.decode("utf-8"), parse_constant=reject_json_constant)
            except (
                UnicodeDecodeError,
                json.JSONDecodeError,
                RecursionError,
                ValueError,
            ) as error:
                raise RequestError("invalid_json") from error
            finally:
                del body
            response = self.server.runtime.embed(document)
            self._json(status, response)
        except RequestError as error:
            status = error.status
            self._error(status, error.code)
        except TimeoutError:
            status = HTTPStatus.REQUEST_TIMEOUT
            self._error(status, "request_timeout")
        except Exception as error:  # noqa: BLE001 - model failures must not escape or leak details
            LOGGER.error("embedding_request_failed error_type=%s", type(error).__name__)
            status = HTTPStatus.INTERNAL_SERVER_ERROR
            self._error(status, "internal_error")
        finally:
            if slot_acquired:
                self.server.request_slots.release()
            self._log_request(status, started)

    def do_HEAD(self) -> None:
        self._method_not_allowed()

    def do_OPTIONS(self) -> None:
        self._method_not_allowed()

    def do_PUT(self) -> None:
        self._method_not_allowed()

    def do_PATCH(self) -> None:
        self._method_not_allowed()

    def do_DELETE(self) -> None:
        self._method_not_allowed()

    def _method_not_allowed(self) -> None:
        started = time.monotonic()
        status = HTTPStatus.METHOD_NOT_ALLOWED
        self._error(status, "method_not_allowed", {"Allow": "GET, POST"})
        self._log_request(status, started)

    def _content_length(self) -> int:
        content_types = self.headers.get_all("Content-Type", [])
        lengths = self.headers.get_all("Content-Length", [])
        if (
            self.headers.get("Transfer-Encoding") is not None
            or self.headers.get("Content-Encoding") is not None
            or len(content_types) != 1
            or self.headers.get_content_type() != "application/json"
            or len(lengths) != 1
            or CONTENT_LENGTH_PATTERN.fullmatch(lengths[0]) is None
        ):
            raise RequestError("invalid_request")
        length = int(lengths[0])
        if not 2 <= length <= self.server.maximum_request_bytes:
            raise RequestError("request_too_large", HTTPStatus.REQUEST_ENTITY_TOO_LARGE)
        return length

    def _json(
        self,
        status: HTTPStatus,
        document: Any,
        extra_headers: Mapping[str, str] | None = None,
    ) -> None:
        body = json.dumps(document, separators=(",", ":"), allow_nan=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        if self.close_connection:
            self.send_header("Connection", "close")
        if extra_headers:
            for name, value in extra_headers.items():
                self.send_header(name, value)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def _error(
        self,
        status: HTTPStatus,
        code: str,
        extra_headers: Mapping[str, str] | None = None,
    ) -> None:
        # Closing after an error prevents an unread request body from being parsed as
        # a second request on the same persistent connection.
        self.close_connection = True
        self._json(
            status,
            {"error": {"code": code, "message": "request could not be completed"}},
            extra_headers,
        )

    def _log_request(self, status: HTTPStatus, started: float) -> None:
        LOGGER.info(
            "http_request method=%s path=%s status=%d duration_ms=%.1f",
            self.command,
            safe_log_path(self.path),
            int(status),
            (time.monotonic() - started) * 1000,
        )

    def log_message(self, _format: str, *_args: Any) -> None:
        return


def safe_log_path(path: str) -> str:
    """Bound and strip control characters from the only request field we log."""

    path_without_query = path.split("?", 1)[0][:256]
    return "".join(
        character if " " <= character <= "~" else "?" for character in path_without_query
    )


def reject_json_constant(value: str) -> None:
    """Reject JSON's non-standard NaN and infinity spellings."""

    raise ValueError(f"non-standard JSON constant: {value}")


def open_regular_file(path: Path) -> tuple[BinaryIO, os.stat_result]:
    """Open a direct regular file and resist symlink replacement where supported."""

    if not path.is_absolute():
        raise RuntimeError("file path must be absolute")
    if not hasattr(os, "O_NOFOLLOW") and stat.S_ISLNK(path.lstat().st_mode):
        raise RuntimeError("file must not be a symbolic link")
    flags = os.O_RDONLY | getattr(os, "O_CLOEXEC", 0) | getattr(os, "O_NOFOLLOW", 0)
    try:
        descriptor = os.open(path, flags)
    except OSError as error:
        raise RuntimeError("could not securely open regular file") from error
    try:
        info = os.fstat(descriptor)
        if not stat.S_ISREG(info.st_mode):
            raise RuntimeError("file must be a direct regular file")
        return os.fdopen(descriptor, "rb"), info
    except BaseException:
        os.close(descriptor)
        raise


def _unique_json_object(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    document: dict[str, Any] = {}
    for key, value in pairs:
        if key in document:
            raise ValueError("JSON object contains a duplicate key")
        document[key] = value
    return document


def _load_json_object(data: bytes, file_name: str) -> dict[str, Any]:
    try:
        document = json.loads(
            data.decode("utf-8"),
            object_pairs_hook=_unique_json_object,
            parse_constant=reject_json_constant,
        )
    except (UnicodeDecodeError, json.JSONDecodeError, RecursionError, ValueError) as error:
        raise RuntimeError(f"{file_name} must contain strict UTF-8 JSON") from error
    if not isinstance(document, dict):
        raise RuntimeError(f"{file_name} must contain a JSON object")
    return document


def load_model_config_bundle(directory: Path) -> ModelConfigBundle:
    """Validate and hash the exact local OpenCLIP config/tokenizer bundle.

    The digest framing is stable and deliberately independent of directory paths:
    a versioned domain, a two-byte big-endian file count, then for each lexically
    ordered file a two-byte name length, name bytes, eight-byte content length,
    and exact content bytes.
    """

    if not directory.is_absolute():
        raise RuntimeError("model configuration directory must be absolute")
    try:
        directory_info = directory.lstat()
    except OSError as error:
        raise RuntimeError("could not inspect model configuration directory") from error
    if stat.S_ISLNK(directory_info.st_mode) or not stat.S_ISDIR(directory_info.st_mode):
        raise RuntimeError("model configuration path must be a direct directory")
    try:
        with os.scandir(directory) as entries:
            names = {entry.name for entry in entries}
    except OSError as error:
        raise RuntimeError("could not enumerate model configuration directory") from error
    if names != set(MODEL_CONFIG_FILES):
        raise RuntimeError("model configuration directory has missing or unexpected entries")

    digest = hashlib.sha256()
    digest.update(MODEL_CONFIG_DIGEST_DOMAIN)
    digest.update(len(MODEL_CONFIG_FILES).to_bytes(2, "big"))
    documents: dict[str, dict[str, Any]] = {}
    total_bytes = 0
    for file_name in MODEL_CONFIG_FILES:
        handle, info = open_regular_file(directory / file_name)
        with handle:
            if info.st_size < 2 or total_bytes + info.st_size > MAX_MODEL_CONFIG_BUNDLE_BYTES:
                raise RuntimeError("model configuration bundle exceeds its bounded size")
            contents = handle.read(info.st_size + 1)
        if len(contents) != info.st_size:
            raise RuntimeError("model configuration file changed while it was read")
        total_bytes += len(contents)
        name = file_name.encode("utf-8")
        digest.update(len(name).to_bytes(2, "big"))
        digest.update(name)
        digest.update(len(contents).to_bytes(8, "big"))
        digest.update(contents)
        documents[file_name] = _load_json_object(contents, file_name)

    open_clip_config = documents["open_clip_config.json"]
    model_config = open_clip_config.get("model_cfg")
    preprocess_config = open_clip_config.get("preprocess_cfg")
    if not isinstance(model_config, dict) or not isinstance(preprocess_config, dict):
        raise RuntimeError("open_clip_config.json must define model_cfg and preprocess_cfg")
    text_config = model_config.get("text_cfg")
    tokenizer_name = text_config.get("hf_tokenizer_name") if isinstance(text_config, dict) else None
    if not isinstance(tokenizer_name, str) or not tokenizer_name.strip():
        raise RuntimeError("model_cfg.text_cfg must select an explicit Hugging Face tokenizer")
    return ModelConfigBundle(
        directory=directory,
        digest=digest.hexdigest(),
        model_config=model_config,
        preprocess_config=preprocess_config,
    )


def runtime_revision(
    *,
    checkpoint_sha256: str,
    model_config_sha256: str,
    architecture: str,
    model_id: str,
    preprocess_tag: str,
) -> str:
    """Bind every model-space component to one deterministic runtime revision."""

    fields = (
        ("contract", CONTRACT),
        ("checkpoint_sha256", checkpoint_sha256),
        ("model_config_sha256", model_config_sha256),
        ("architecture", architecture),
        ("model_id", model_id),
        ("preprocess_tag", preprocess_tag),
    )
    digest = hashlib.sha256()
    digest.update(RUNTIME_REVISION_DOMAIN)
    digest.update(len(fields).to_bytes(2, "big"))
    for name_text, value_text in fields:
        name = name_text.encode("utf-8")
        value = value_text.encode("utf-8")
        digest.update(len(name).to_bytes(2, "big"))
        digest.update(name)
        digest.update(len(value).to_bytes(4, "big"))
        digest.update(value)
    return "sha256:" + digest.hexdigest()


def sha256_file(path: Path) -> str:
    handle, info = open_regular_file(path)
    with handle:
        if not 1_000_000 <= info.st_size <= 2_000_000_000:
            raise RuntimeError("checkpoint must be a regular file between 1 MB and 2 GB")
        digest = hashlib.sha256()
        while block := handle.read(4 << 20):
            digest.update(block)
    return digest.hexdigest()


def load_api_key(path_text: str) -> str:
    path = Path(path_text)
    handle, info = open_regular_file(path)
    with handle:
        # 0640 is supported for root-owned files read by the service group. Reject
        # owner execute, group write/execute, and every permission for other users.
        # Windows' stat mode is synthesized from a read-only flag; production runs
        # on Linux, and its POSIX policy is kept separately testable on every host.
        if not 1 <= info.st_size <= 4096 or not api_key_mode_is_secure(info.st_mode):
            raise RuntimeError("API key file must be bounded and mode 0640 or stricter")
        data = handle.read(4097)
    try:
        value = data.decode("utf-8")
    except UnicodeDecodeError as error:
        raise RuntimeError("API key file must contain UTF-8") from error
    if value.endswith("\r\n"):
        value = value[:-2]
    elif value.endswith("\n"):
        value = value[:-1]
    if (
        not value
        or len(value.encode("utf-8")) > MAX_API_KEY_BYTES
        or any(ord(character) <= 0x20 or ord(character) == 0x7F for character in value)
    ):
        raise RuntimeError("API key file must contain one bounded, non-empty token")
    return value


def api_key_mode_is_secure(mode: int, platform_name: str = os.name) -> bool:
    """Return whether a key-file mode meets the POSIX 0640-or-stricter policy."""

    return platform_name != "posix" or not mode & 0o137


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=18096)
    parser.add_argument("--model", required=True)
    parser.add_argument("--model-id", required=True)
    parser.add_argument("--preprocess-tag", required=True)
    parser.add_argument("--checkpoint", required=True)
    parser.add_argument("--expected-sha256", required=True)
    parser.add_argument("--model-config-dir", required=True)
    parser.add_argument("--expected-model-config-sha256", required=True)
    parser.add_argument("--api-key-file", default="")
    parser.add_argument("--threads", type=int, default=4)
    parser.add_argument("--max-batch", type=int, default=8)
    parser.add_argument("--max-image-bytes", type=int, default=16 << 20)
    parser.add_argument("--max-total-image-bytes", type=int, default=32 << 20)
    parser.add_argument("--max-request-bytes", type=int, default=48 << 20)
    parser.add_argument("--max-pixels", type=int, default=100_000_000)
    parser.add_argument("--max-concurrent-requests", type=int, default=2)
    args = parser.parse_args(argv)
    try:
        address = ipaddress.ip_address(args.host)
    except ValueError as error:
        parser.error(f"--host must be a literal loopback address: {error}")
    if not address.is_loopback:
        parser.error("--host must be a loopback address")
    if not 1 <= args.port <= 65_535:
        parser.error("--port must be between 1 and 65535")
    for option, value, maximum_length in (
        ("--model", args.model, 128),
        ("--model-id", args.model_id, 300),
        ("--preprocess-tag", args.preprocess_tag, 128),
    ):
        if (
            not isinstance(value, str)
            or len(value) > maximum_length
            or SAFE_IDENTIFIER_PATTERN.fullmatch(value) is None
        ):
            parser.error(f"{option} contains unsupported characters or is too long")
    args.expected_sha256 = args.expected_sha256.lower().strip()
    if not SHA256_PATTERN.fullmatch(args.expected_sha256):
        parser.error("--expected-sha256 must be 64 hexadecimal characters")
    args.expected_model_config_sha256 = args.expected_model_config_sha256.lower().strip()
    if not SHA256_PATTERN.fullmatch(args.expected_model_config_sha256):
        parser.error("--expected-model-config-sha256 must be 64 hexadecimal characters")
    if not Path(args.checkpoint).is_absolute():
        parser.error("--checkpoint must be an absolute path")
    if not Path(args.model_config_dir).is_absolute():
        parser.error("--model-config-dir must be an absolute path")
    if not 1 <= args.threads <= 32 or not 1 <= args.max_batch <= 64:
        parser.error("thread and batch bounds are invalid")
    if not 1 <= args.max_concurrent_requests <= 16:
        parser.error("--max-concurrent-requests must be between 1 and 16")
    if not 64 << 10 <= args.max_image_bytes <= 64 << 20:
        parser.error("--max-image-bytes must be between 64 KiB and 64 MiB")
    if not args.max_image_bytes <= args.max_total_image_bytes <= 256 << 20:
        parser.error("--max-total-image-bytes is invalid")
    minimum_encoded_request = ((args.max_total_image_bytes + 2) // 3) * 4 + (64 << 10)
    if not minimum_encoded_request <= args.max_request_bytes <= 384 << 20:
        parser.error("--max-request-bytes cannot contain the configured image batch")
    if not 1_000_000 <= args.max_pixels <= 100_000_000:
        parser.error("--max-pixels must be between 1 and 100 million")
    return args


def bundle_digest_main(argv: Sequence[str] | None = None) -> None:
    """Print the canonical digest for one validated local model-config bundle."""

    parser = argparse.ArgumentParser()
    parser.add_argument("model_config_dir")
    args = parser.parse_args(argv)
    try:
        bundle = load_model_config_bundle(Path(args.model_config_dir))
    except RuntimeError as error:
        parser.error(str(error))
    sys.stdout.write(bundle.digest + "\n")


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    args = parse_args()
    runtime = Runtime(args)
    server = Server(
        (args.host, args.port),
        runtime,
        args.max_request_bytes,
        args.max_concurrent_requests,
    )
    LOGGER.info(
        "openclip_ready address=%s:%d model=%s revision=%s dimension=%d threads=%d",
        args.host,
        args.port,
        runtime.model_id,
        runtime.revision,
        runtime.dimension,
        args.threads,
    )
    try:
        server.serve_forever(poll_interval=0.5)
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
