#!/usr/bin/env python3
"""Bounded OpenCLIP CPU quality/performance probe.

The report deliberately contains aggregate metrics and immutable dependency
identity only. It never serializes source paths, image bytes, prompts, or raw
vectors.
"""

from __future__ import annotations

import argparse
import importlib.metadata
import json
import math
import os
import resource
import sys
import tempfile
import time
from collections import defaultdict
from contextlib import suppress
from pathlib import Path


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--model", required=True)
    parser.add_argument("--pretrained", required=True)
    parser.add_argument("--data-root", required=True)
    parser.add_argument("--output", required=True)
    parser.add_argument("--samples", type=int, default=200)
    parser.add_argument("--queries", type=int, default=30)
    parser.add_argument("--batch-size", type=int, default=8)
    parser.add_argument("--threads", type=int, default=4)
    args = parser.parse_args()
    if not 37 <= args.samples <= 2_000:
        parser.error("--samples must be between 37 and 2000")
    if not 1 <= args.queries <= 37:
        parser.error("--queries must be between 1 and 37")
    if not 1 <= args.batch_size <= 64:
        parser.error("--batch-size must be between 1 and 64")
    if not 1 <= args.threads <= 16:
        parser.error("--threads must be between 1 and 16")
    return args


def balanced_indices(labels: list[int], sample_count: int, class_count: int) -> list[int]:
    per_class = math.ceil(sample_count / class_count)
    counts: dict[int, int] = defaultdict(int)
    selected: list[int] = []
    for index, label in enumerate(labels):
        if counts[label] >= per_class:
            continue
        counts[label] += 1
        selected.append(index)
        if len(selected) == sample_count:
            break
    if len(selected) != sample_count:
        raise RuntimeError(f"balanced sample produced {len(selected)} of {sample_count} items")
    return selected


def retrieval_metrics(
    rankings: list[list[int]], labels: list[int], query_labels: list[int]
) -> dict[str, float]:
    """Compute macro metrics from query-major rankings of all candidates.

    Queries are weighted equally; a query with no relevant candidates
    contributes zero recall.
    """
    recall_at_10 = 0.0
    hit_rate_at_10 = 0
    reciprocal_rank = 0.0
    ndcg_at_10 = 0.0
    for ranking, query_label in zip(rankings, query_labels, strict=True):
        relevance = [1 if labels[index] == query_label else 0 for index in ranking]
        first = next((rank for rank, value in enumerate(relevance, start=1) if value), None)
        if first is not None:
            reciprocal_rank += 1.0 / first
        relevant_at_10 = sum(relevance[:10])
        relevant_total = sum(relevance)
        if relevant_total:
            recall_at_10 += relevant_at_10 / relevant_total
        if relevant_at_10:
            hit_rate_at_10 += 1
        dcg = sum(value / math.log2(rank + 2) for rank, value in enumerate(relevance[:10]))
        ideal = sum(1.0 / math.log2(rank + 2) for rank in range(min(10, relevant_total)))
        if ideal:
            ndcg_at_10 += dcg / ideal
    divisor = float(len(query_labels))
    return {
        "recall_at_10": recall_at_10 / divisor,
        "hit_rate_at_10": hit_rate_at_10 / divisor,
        "mean_reciprocal_rank": reciprocal_rank / divisor,
        "ndcg_at_10": ndcg_at_10 / divisor,
    }


def peak_rss_mib() -> float:
    return resource.getrusage(resource.RUSAGE_SELF).ru_maxrss / 1024.0


def atomic_json(path: Path, value: object) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    descriptor, temporary = tempfile.mkstemp(prefix=path.name + ".", dir=path.parent)
    try:
        with os.fdopen(descriptor, "w", encoding="utf-8") as handle:
            json.dump(value, handle, indent=2, sort_keys=True)
            handle.write("\n")
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(temporary, path)
    except BaseException:
        with suppress(FileNotFoundError):
            os.unlink(temporary)
        raise


def main() -> None:
    args = parse_args()
    import open_clip
    import torch
    import torchvision
    from torchvision.datasets import OxfordIIITPet

    torch.set_num_threads(args.threads)
    torch.set_num_interop_threads(1)
    torch.manual_seed(0)

    started = time.perf_counter()
    model, _, preprocess = open_clip.create_model_and_transforms(
        args.model,
        pretrained=args.pretrained,
        device="cpu",
    )
    model.eval()
    tokenizer = open_clip.get_tokenizer(args.model)
    load_seconds = time.perf_counter() - started
    rss_after_load = peak_rss_mib()

    dataset = OxfordIIITPet(root=args.data_root, split="test", download=True)
    labels = [int(value) for value in dataset._labels]
    class_names = getattr(dataset, "classes", None)
    if class_names is None:
        raise RuntimeError("OxfordIIITPet did not expose its class names")
    classes = list(class_names)
    indices = balanced_indices(labels, args.samples, len(classes))
    selected_labels = [labels[index] for index in indices]

    batches: list[torch.Tensor] = []
    image_encode_started = time.perf_counter()
    with torch.inference_mode():
        for offset in range(0, len(indices), args.batch_size):
            images = torch.stack(
                [
                    preprocess(dataset[index][0])
                    for index in indices[offset : offset + args.batch_size]
                ]
            )
            encoded = model.encode_image(images)
            encoded = encoded / encoded.norm(dim=-1, keepdim=True)
            batches.append(encoded.cpu())
    image_features = torch.cat(batches, dim=0)
    image_encode_seconds = time.perf_counter() - image_encode_started

    prompts = [f"a photo of a {name.replace('_', ' ')}" for name in classes]
    text_started = time.perf_counter()
    with torch.inference_mode():
        text_features = model.encode_text(tokenizer(prompts))
        text_features = (text_features / text_features.norm(dim=-1, keepdim=True)).cpu()
    text_encode_seconds = time.perf_counter() - text_started

    query_labels = list(range(min(args.queries, len(classes))))
    scores = image_features @ text_features[query_labels].T
    rankings = [
        torch.argsort(scores[:, column], descending=True).tolist()
        for column in range(len(query_labels))
    ]
    metrics = retrieval_metrics(rankings, selected_labels, query_labels)
    predicted = torch.argmax(image_features @ text_features.T, dim=1).tolist()
    top1 = sum(
        int(want == got) for want, got in zip(selected_labels, predicted, strict=True)
    ) / len(selected_labels)

    first_image = preprocess(dataset[indices[0]][0]).unsqueeze(0)
    first_text = tokenizer([prompts[0]])
    with torch.inference_mode():
        repeat_image_a = model.encode_image(first_image)
        repeat_image_b = model.encode_image(first_image)
        repeat_text_a = model.encode_text(first_text)
        repeat_text_b = model.encode_text(first_text)
    image_repeat_delta = torch.max(torch.abs(repeat_image_a - repeat_image_b)).item()
    text_repeat_delta = torch.max(torch.abs(repeat_text_a - repeat_text_b)).item()

    image_norms = torch.linalg.vector_norm(image_features, dim=1)
    text_norms = torch.linalg.vector_norm(text_features, dim=1)
    report = {
        "contract": "carlina-openclip-benchmark-v2",
        "dataset": {
            "id": "torchvision/OxfordIIITPet",
            "split": "test",
            "samples": len(indices),
            "classes": len(classes),
            "queries": len(query_labels),
        },
        "runtime": {
            "python": sys.version.split()[0],
            "torch": torch.__version__,
            "torchvision": torchvision.__version__,
            "open_clip_torch": importlib.metadata.version("open_clip_torch"),
            "device": "cpu",
            "threads": args.threads,
        },
        "model": {
            "name": args.model,
            "pretrained": args.pretrained,
            "parameters": sum(parameter.numel() for parameter in model.parameters()),
            "dimension": int(image_features.shape[1]),
            "normalized": True,
            "distance": "cosine",
        },
        "quality": {
            **metrics,
            "zero_shot_top1": top1,
        },
        "performance": {
            "load_seconds": load_seconds,
            "image_encode_seconds": image_encode_seconds,
            "images_per_second": len(indices) / image_encode_seconds,
            "text_encode_seconds": text_encode_seconds,
            "peak_rss_mib_after_load": rss_after_load,
            "peak_rss_mib": peak_rss_mib(),
            "batch_size": args.batch_size,
        },
        "validation": {
            "image_norm_min": torch.min(image_norms).item(),
            "image_norm_max": torch.max(image_norms).item(),
            "text_norm_min": torch.min(text_norms).item(),
            "text_norm_max": torch.max(text_norms).item(),
            "image_repeat_max_abs_delta": image_repeat_delta,
            "text_repeat_max_abs_delta": text_repeat_delta,
            "finite": bool(
                torch.isfinite(image_features).all() and torch.isfinite(text_features).all()
            ),
        },
    }
    atomic_json(Path(args.output), report)
    # Preserve the CLI's aggregate operator report after the private output write.
    print(json.dumps(report, indent=2, sort_keys=True))  # noqa: T201


if __name__ == "__main__":
    main()
