"""Pure synthetic tests for the OpenCLIP retrieval quality metrics."""

from __future__ import annotations

import importlib.util
import math
import unittest
from pathlib import Path
from typing import Protocol, cast


class BenchmarkContract(Protocol):
    """Typed surface exercised from the benchmark module."""

    def retrieval_metrics(
        self, rankings: list[list[int]], labels: list[int], query_labels: list[int]
    ) -> dict[str, float]: ...


def load_benchmark() -> BenchmarkContract:
    path = Path(__file__).parents[1] / "benchmark-openclip.py"
    spec = importlib.util.spec_from_file_location("benchmark_openclip", path)
    if spec is None or spec.loader is None:
        raise ImportError("Could not load the OpenCLIP benchmark module")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return cast(BenchmarkContract, module)


benchmark = load_benchmark()


class RetrievalMetricTests(unittest.TestCase):
    def test_recall_counts_relevant_candidates_and_preserves_mrr_ndcg(self) -> None:
        labels = [7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 7, 7]
        ranking = list(range(len(labels)))

        metrics = benchmark.retrieval_metrics([ranking], labels, [7])
        ideal_dcg = 1.0 + 1.0 / math.log2(3) + 1.0 / math.log2(4)

        self.assertAlmostEqual(metrics["recall_at_10"], 1 / 3)
        self.assertAlmostEqual(metrics["hit_rate_at_10"], 1.0)
        self.assertAlmostEqual(metrics["mean_reciprocal_rank"], 1.0)
        self.assertAlmostEqual(metrics["ndcg_at_10"], 1.0 / ideal_dcg)

    def test_recall_macro_averages_different_relevant_set_sizes(self) -> None:
        labels = [7, 7, 7, 8, 0, 0, 0, 0, 0, 0, 0, 0]
        rankings = [
            [0, 3, 4, 5, 6, 7, 8, 9, 10, 11, 1, 2],
            [3, 0, 1, 2, 4, 5, 6, 7, 8, 9, 10, 11],
        ]

        metrics = benchmark.retrieval_metrics(rankings, labels, [7, 8])

        self.assertAlmostEqual(metrics["recall_at_10"], (1 / 3 + 1.0) / 2)
        self.assertAlmostEqual(metrics["hit_rate_at_10"], 1.0)

    def test_relevant_candidate_beyond_top_ten_has_zero_recall_and_ndcg(self) -> None:
        labels = [0] * 11 + [1]
        ranking = list(range(len(labels)))

        metrics = benchmark.retrieval_metrics([ranking], labels, [1])

        self.assertAlmostEqual(metrics["recall_at_10"], 0.0)
        self.assertAlmostEqual(metrics["hit_rate_at_10"], 0.0)
        self.assertAlmostEqual(metrics["mean_reciprocal_rank"], 1 / 12)
        self.assertAlmostEqual(metrics["ndcg_at_10"], 0.0)

    def test_fewer_than_ten_all_relevant_candidates_yield_full_recall(self) -> None:
        metrics = benchmark.retrieval_metrics([[2, 0, 1]], [6, 6, 6], [6])

        self.assertAlmostEqual(metrics["recall_at_10"], 1.0)
        self.assertAlmostEqual(metrics["hit_rate_at_10"], 1.0)

    def test_no_relevant_candidates_contribute_zero_to_all_metrics(self) -> None:
        metrics = benchmark.retrieval_metrics([[0, 1]], [0, 0], [1])

        self.assertEqual(
            metrics,
            {
                "recall_at_10": 0.0,
                "hit_rate_at_10": 0.0,
                "mean_reciprocal_rank": 0.0,
                "ndcg_at_10": 0.0,
            },
        )

    def test_query_and_ranking_counts_must_match(self) -> None:
        with self.assertRaises(ValueError):
            benchmark.retrieval_metrics([[0]], [1], [1, 2])


if __name__ == "__main__":
    unittest.main()
