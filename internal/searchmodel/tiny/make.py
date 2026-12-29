#!/usr/bin/env python3
# /// script
# requires-python = ">=3.12"
# dependencies = ["numpy==2.5.5", "onnx==1.24.0"]
# ///
"""Make two models of a few hundred bytes: uv run make.py

The tests use them, and the gallery tries whether the program works on a computer with
one of them, before it fetches the large files.

They have the inputs and outputs of the real ones, and a weight of 8 bits. For a picture,
the answer has the average of each colour in 16 x 16 squares. For a text, it has its
numbers twelve times.
"""

from pathlib import Path

import numpy as np
import onnx
from onnx import TensorProto, helper, numpy_helper

FLOAT, INT64 = TensorProto.FLOAT, TensorProto.INT64


def save(name: str, given: onnx.ValueInfoProto, *steps: onnx.NodeProto) -> None:
    weight = [
        numpy_helper.from_array(np.array([64], np.int8), "small"),
        numpy_helper.from_array(np.array(1 / 64, np.float32), "scale"),
        numpy_helper.from_array(np.array([-1, 768]), "shape"),
    ]
    nodes = [
        helper.make_node("DequantizeLinear", ["small", "scale"], ["weight"]),
        *steps,
        helper.make_node("Reshape", ["numbers", "shape"], ["list"]),
        helper.make_node("Mul", ["list", "weight"], ["pooler_output"]),
    ]
    answer = helper.make_tensor_value_info("pooler_output", FLOAT, ["n", 768])
    graph = helper.make_graph(nodes, name, [given], [answer], weight)
    model = helper.make_model(graph, opset_imports=[helper.make_opsetid("", 14)], ir_version=7)
    onnx.checker.check_model(model)
    onnx.save(model, Path(__file__).with_name(name + ".onnx"))


save(
    "pictures",
    helper.make_tensor_value_info("pixel_values", FLOAT, ["n", 3, 224, 224]),
    helper.make_node(
        "AveragePool", ["pixel_values"], ["numbers"], kernel_shape=[14, 14], strides=[14, 14]
    ),
)
save(
    "texts",
    helper.make_tensor_value_info("input_ids", INT64, ["n", 64]),
    helper.make_node("Cast", ["input_ids"], ["floats"], to=FLOAT),
    helper.make_node("Concat", ["floats"] * 12, ["numbers"], axis=1),
)
