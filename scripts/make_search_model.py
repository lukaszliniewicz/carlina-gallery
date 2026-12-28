#!/usr/bin/env python3
# /// script
# requires-python = ">=3.12"
# dependencies = ["numpy==2.5.5", "onnx==1.24.0"]
# ///
"""Make the two files of the model for search by meaning, and its vocabulary.

    uv run scripts/make_search_model.py

It downloads 1.5 GB to var/models/export, unless that is there already: SigLIP2 ViT-B/16
by Google, in the ONNX format as onnx-community publishes it. The weights become 8-bit
numbers, each row or column with a scale of its own, and ONNX Runtime turns them back
into floats before it uses them. That makes the files a quarter as large and changes the
results hardly at all. The files with 8-bit arithmetic from the same source are as small,
but find other photos.

The result is in var/models. LICENSE and NOTICE have to be published with the two files.
The vocabulary becomes a part of the program.
"""

from __future__ import annotations

import gzip
import hashlib
import json
import shutil
import urllib.request
from pathlib import Path

import numpy as np
import onnx
from onnx import TensorProto, helper, numpy_helper

SOURCE = "https://huggingface.co/onnx-community/siglip2-base-patch16-224-ONNX"
REVISION = "ba1f3b0843f24bc5417d38e19c37b287d719b2f4"
EXPORT = f"{SOURCE}/resolve/{REVISION}/"
MODELS = {"vision_model.onnx": "siglip2-pictures.onnx", "text_model.onnx": "siglip2-texts.onnx"}
CHECKSUMS = {
    "vision_model.onnx": "c0573e3f4140c3a7c4e9cc5912bd6b26a033b46a6a8e8af26cbea262b163bcad",
    "text_model.onnx": "baf12d941beabafafb14f7b4adb38dc15be18681b964a84410ec53d9d65e6293",
    "LICENSE-2.0.txt": "cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30",
    "tokenizer.json": "cb9140fae3ac5122c972d37adf83e1248471a38147ad76f8215c8872c6fd8322",
    "siglip2-pictures.onnx": "cd94ee06366fcf086ad514dfdc152ee85eac7a4bca7d776a6e4432c3722b3723",
    "siglip2-texts.onnx": "303a2ccf656ee570cbc6c81fdfc649f57c44e2771985dbbbfb156e5788a7a319",
    "vocabulary": "c1f0e61c7d91188ed0143f02166e519bedc78f8f39f3956f1c33d7fe22329b07",
}

ROOT = Path(__file__).resolve().parent.parent
TARGET = ROOT / "var" / "models"
PACKAGE = ROOT / "internal" / "searchmodel"

# Smaller tables stay as they are. The one with the positions in a picture has some
# values that are a hundred times as large as the others, which 8 bits cannot hold.
SMALLEST_TABLE = 1_000_000


def expect(name: str, contents: bytes) -> None:
    if (found := hashlib.sha256(contents).hexdigest()) != CHECKSUMS[name]:
        raise SystemExit(f"{name} has the checksum {found}, not {CHECKSUMS[name]}")


def fetch(folder: str, name: str) -> Path:
    path = TARGET / "export" / name
    if not path.exists():
        path.parent.mkdir(parents=True, exist_ok=True)
        part = path.with_suffix(".part")
        with urllib.request.urlopen(folder + name) as answer, part.open("wb") as file:
            shutil.copyfileobj(answer, file)
        part.replace(path)
    expect(name, path.read_bytes())
    return path


def with_small_weights(model: onnx.ModelProto) -> onnx.ModelProto:
    graph = model.graph
    users = {name: node.op_type for node in graph.node for name in node.input}
    tensors, before, table = [], [], ""
    for tensor in graph.initializer:
        user, size = users.get(tensor.name), int(np.prod(tensor.dims))
        if (
            tensor.data_type != TensorProto.FLOAT
            or size < 4096
            or (user != "MatMul" and size < SMALLEST_TABLE)
        ):
            tensors.append(tensor)
            continue
        weights = numpy_helper.to_array(tensor)
        axis = 1 if user == "MatMul" else 0
        largest = np.abs(weights).max(axis=1 - axis, keepdims=True)
        scale = np.where(largest == 0, 1, largest / 127).astype(np.float32)
        small, scales = tensor.name + "_small", tensor.name + "_scale"
        rounded = np.clip(np.rint(weights / scale), -127, 127).astype(np.int8)
        tensors.append(numpy_helper.from_array(rounded, small))
        if user == "Gather":  # The words. A text needs only a few rows, which are turned back then.
            table = tensor.name
            tensors.append(numpy_helper.from_array(scale, scales))
            continue
        tensors.append(numpy_helper.from_array(scale.reshape(-1), scales))
        before.append(
            helper.make_node("DequantizeLinear", [small, scales], [tensor.name], axis=axis)
        )
    after = []
    for node in graph.node:
        if not table or node.input[:1] != [table]:
            after.append(node)
            continue
        rows = [f"{table}_{part}" for part in ("rows", "numbers", "scales")]
        after += [
            helper.make_node("Gather", [table + "_small", node.input[1]], rows[:1]),
            helper.make_node("Cast", rows[:1], rows[1:2], to=TensorProto.FLOAT),
            helper.make_node("Gather", [table + "_scale", node.input[1]], rows[2:]),
            helper.make_node("Mul", rows[1:], node.output),
        ]
    del graph.initializer[:], graph.node[:]
    graph.initializer.extend(tensors)
    graph.node.extend(before + after)
    # The licence asks for a note in every file that was changed.
    model.doc_string = (PACKAGE / "NOTICE").read_text(encoding="utf-8")
    onnx.checker.check_model(model)
    return model


def make_vocabulary() -> None:
    tokenizer = json.loads(fetch(EXPORT, "tokenizer.json").read_text(encoding="utf-8"))
    numbers = tokenizer["model"]["vocab"]
    pieces = [piece.encode() for piece in sorted(numbers, key=numbers.__getitem__)]
    if sorted(numbers.values()) != list(range(len(pieces))):
        raise SystemExit("a number is missing in the vocabulary")
    contents = b"".join(bytes([len(piece)]) + piece for piece in pieces)
    expect("vocabulary", contents)
    (PACKAGE / "vocabulary.gz").write_bytes(gzip.compress(contents, mtime=0))


def main() -> None:
    for name, target in MODELS.items():
        model = with_small_weights(onnx.load(fetch(EXPORT + "onnx/", name)))
        onnx.save(model, TARGET / target)
        expect(target, (TARGET / target).read_bytes())
    make_vocabulary()
    shutil.copy(fetch("https://www.apache.org/licenses/", "LICENSE-2.0.txt"), TARGET / "LICENSE")
    shutil.copy(PACKAGE / "NOTICE", TARGET)


if __name__ == "__main__":
    main()
