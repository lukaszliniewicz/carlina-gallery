#!/usr/bin/env python3
"""Exercise Carlina's pinned OpenCLIP CPU stack without loading a checkpoint."""

from __future__ import annotations

import importlib.metadata
import io
import json
import logging
import math
import os
import re
from collections.abc import Callable
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import Any

# Fail closed if a library tries to resolve optional weights despite the
# explicit pretrained=None model construction below. Do not inherit a caller's
# weaker setting: this verification must never make a network/model request.
os.environ["HF_HUB_OFFLINE"] = "1"
os.environ["TRANSFORMERS_OFFLINE"] = "1"

LOCK_PATH = (
    Path(__file__).resolve().parents[1] / "services" / "openclip" / "requirements-ubuntu-cpu.lock"
)
LOCK_LINE = re.compile(r"^([A-Za-z0-9_.-]+)==([^\s]+)$")
EXPECTED_FORMATS = {"PNG": "PNG", "JPEG": "JPEG", "WEBP": "WEBP"}
SEED = 20260808
LOGGER = logging.getLogger(__name__)


def locked_versions() -> dict[str, str]:
    """Return every exact distribution pin from the portable runtime lock."""

    result: dict[str, str] = {}
    for line_number, raw_line in enumerate(LOCK_PATH.read_text(encoding="utf-8").splitlines(), 1):
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        match = LOCK_LINE.fullmatch(line)
        if match is None:
            raise RuntimeError(f"runtime lock line {line_number} is not an exact pin")
        name, version = match.groups()
        normalized_name = name.lower().replace("_", "-")
        if normalized_name in result:
            raise RuntimeError(f"runtime lock repeats distribution {normalized_name}")
        result[normalized_name] = version
    if not result:
        raise RuntimeError("runtime lock contains no distributions")
    return result


def verify_versions(expected: dict[str, str]) -> None:
    """Require the installed runtime to match every lock entry exactly."""

    mismatches: list[str] = []
    for name, expected_version in sorted(expected.items()):
        try:
            installed_version = importlib.metadata.version(name)
        except importlib.metadata.PackageNotFoundError:
            mismatches.append(f"{name}=missing (want {expected_version})")
            continue
        if installed_version != expected_version:
            mismatches.append(f"{name}={installed_version} (want {expected_version})")
    if mismatches:
        raise RuntimeError("runtime lock mismatch: " + "; ".join(mismatches))


def deterministic_image() -> Any:
    """Build one deterministic RGB image without reading external data."""

    from PIL import Image

    width, height = 31, 23
    pixels = bytes(
        channel
        for y in range(height)
        for x in range(width)
        for channel in (
            (x * 17 + y * 3) % 256,
            (x * 5 + y * 19) % 256,
            (x * 11 + y * 7) % 256,
        )
    )
    return Image.frombytes("RGB", (width, height), pixels)


def verify_image_paths(preprocess: Callable[[Any], Any]) -> dict[str, Any]:
    """Encode, decode, and run OpenCLIP resize/normalization for each format."""

    import torch
    from PIL import Image, features

    if not features.check("webp"):
        raise RuntimeError("Pillow was built without WebP support")
    source = deterministic_image()
    tensors: dict[str, Any] = {}
    try:
        for encoder, expected_decoder in EXPECTED_FORMATS.items():
            encoded = io.BytesIO()
            source.save(encoded, format=encoder)
            encoded.seek(0)
            with Image.open(encoded) as decoded:
                decoded.load()
                if decoded.format != expected_decoder:
                    raise RuntimeError(
                        f"{encoder} decoder reported {decoded.format!r}, want {expected_decoder!r}"
                    )
                tensor = preprocess(decoded.convert("RGB"))
            if tuple(tensor.shape) != (3, 224, 224) or not bool(torch.isfinite(tensor).all()):
                raise RuntimeError(f"{encoder} preprocessing returned an invalid tensor")
            tensors[encoder] = tensor
    finally:
        source.close()
    return tensors


def verify_torchvision_nms() -> None:
    """Execute torchvision's compiled CPU NMS operator, not a Python fallback."""

    import torch
    import torchvision

    if not torch._C._dispatch_has_kernel_for_dispatch_key("torchvision::nms", "CPU"):
        raise RuntimeError("torchvision::nms has no compiled CPU kernel")
    boxes = torch.tensor([[0, 0, 10, 10], [1, 1, 9, 9], [20, 20, 30, 30]], dtype=torch.float32)
    scores = torch.tensor([0.9, 0.8, 0.7], dtype=torch.float32)
    kept = torchvision.ops.nms(boxes, scores, 0.5)
    if kept.tolist() != [0, 2]:
        raise RuntimeError("torchvision::nms returned an unexpected result")


def verify_local_hf_tokenizer() -> None:
    """Exercise OpenCLIP's local HFTokenizer route without model files or network."""

    import open_clip
    import torch
    from tokenizers import Tokenizer
    from tokenizers.models import WordLevel
    from tokenizers.pre_tokenizers import Whitespace
    from transformers import PreTrainedTokenizerFast

    with TemporaryDirectory(prefix="carlina-openclip-tokenizer-") as temporary_directory:
        bundle = Path(temporary_directory)
        vocabulary = {"[PAD]": 0, "[UNK]": 1, "carlina": 2, "gallery": 3}
        raw_tokenizer = Tokenizer(
            WordLevel(
                vocabulary,
                unk_token="[UNK]",  # noqa: S106 -- tokenizer marker, not a password.
            )
        )
        raw_tokenizer.pre_tokenizer = Whitespace()
        tokenizer_path = bundle / "tokenizer.json"
        raw_tokenizer.save(str(tokenizer_path))
        tokenizer = PreTrainedTokenizerFast(
            tokenizer_file=str(tokenizer_path),
            pad_token="[PAD]",  # noqa: S106 -- tokenizer marker, not a password.
            unk_token="[UNK]",  # noqa: S106 -- tokenizer marker, not a password.
        )
        tokenizer.save_pretrained(str(bundle))
        model_config = {
            "model_cfg": {
                "text_cfg": {
                    "context_length": 8,
                    "hf_tokenizer_name": "offline-fixture",
                    "tokenizer_kwargs": {"local_files_only": True},
                }
            }
        }
        (bundle / "open_clip_config.json").write_text(
            json.dumps(model_config, separators=(",", ":")), encoding="utf-8"
        )

        tokenizer_wrapper = open_clip.get_tokenizer(f"local-dir:{bundle}")
        actual = tokenizer_wrapper(["carlina gallery", "gallery carlina"])
        expected = torch.tensor(
            [[2, 3, 0, 0, 0, 0, 0, 0], [3, 2, 0, 0, 0, 0, 0, 0]], dtype=torch.long
        )
        if not torch.equal(actual, expected):
            raise RuntimeError(
                "OpenCLIP HFTokenizer local offline route returned unexpected token IDs"
            )


def verify_openclip_forward() -> None:
    """Run a deterministic random-weight ViT-B-32 CPU image forward pass."""

    import open_clip
    import torch

    torch.manual_seed(SEED)
    model, _, preprocess = open_clip.create_model_and_transforms(
        "ViT-B-32",
        pretrained=None,
        device="cpu",
    )
    model.eval()
    tensors = verify_image_paths(preprocess)
    batch = tensors["PNG"].unsqueeze(0)
    with torch.inference_mode():
        first = model.encode_image(batch)
        second = model.encode_image(batch)
    if tuple(first.shape) != (1, 512):
        raise RuntimeError(f"OpenCLIP output shape is {tuple(first.shape)}, want (1, 512)")
    if not bool(torch.isfinite(first).all()) or not math.isfinite(float(first.norm())):
        raise RuntimeError("OpenCLIP returned a non-finite embedding")
    if not torch.equal(first, second):
        raise RuntimeError("OpenCLIP eval-mode CPU forward is not deterministic")


def main() -> None:
    expected = locked_versions()
    verify_versions(expected)

    import torch

    # Configure the process before executing any compiled CPU operator. This
    # keeps the smoke bounded and makes the random-weight forward reproducible.
    torch.set_num_threads(min(2, os.cpu_count() or 1))
    torch.set_num_interop_threads(1)
    verify_torchvision_nms()
    verify_local_hf_tokenizer()
    verify_openclip_forward()
    # Third-party import warnings can install the root handler before this
    # point, so force the success summary's intentionally minimal format.
    logging.basicConfig(format="%(message)s", level=logging.INFO, force=True)
    LOGGER.info(
        "openclip_stack_ok "
        f"torch={expected['torch']} torchvision={expected['torchvision']} "
        f"open_clip_torch={expected['open-clip-torch']} formats=PNG,JPEG,WEBP "
        "hf_tokenizer=local-offline output=1x512"
    )


if __name__ == "__main__":
    main()
