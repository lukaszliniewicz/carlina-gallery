"""Synthetic contract tests for the private gallery evaluation client."""

from __future__ import annotations

import base64
import contextlib
import hashlib
import importlib.util
import io
import json
import math
import os
import sys
import tempfile
import unittest
from pathlib import Path
from typing import Any, cast
from unittest.mock import patch

SCRIPT = Path(__file__).resolve().parents[3] / "scripts" / "evaluate-gallery-embeddings.py"
SPEC = importlib.util.spec_from_file_location("gallery_evaluation", SCRIPT)
if SPEC is None or SPEC.loader is None:
    raise RuntimeError("evaluation script not found")
EVALUATION: Any = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = EVALUATION
SPEC.loader.exec_module(EVALUATION)

MODEL = "synthetic-model"
REVISION = "sha256:" + "a" * 64
DIMENSION = 200


class FakeClock:
    def __init__(self) -> None:
        self.value = 0.0

    def __call__(self) -> float:
        self.value += 0.01
        return self.value


class EvaluationFixture(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.root = Path(self.temporary.name)
        self.root.chmod(0o700)
        self.manifest = self.root / "manifest.json"
        self.key_file = self.root / "api-key"
        self.output = self.root / "report.json"
        self.key_file.write_text("synthetic-secret\n", encoding="utf-8")
        self.key_file.chmod(0o600)
        self.document = self.make_document()
        self.write_manifest()
        self.requests: list[tuple[str, str, dict[str, object], float]] = []

    def tearDown(self) -> None:
        self.temporary.cleanup()

    def make_document(self) -> dict[str, object]:
        images: list[dict[str, str]] = []
        for index in range(200):
            data = b"\xff\xd8\xff" + index.to_bytes(2, "big") + b"\xff\xd9"
            filename = f"image-{index:03}.jpg"
            path = self.root / filename
            path.write_bytes(data)
            path.chmod(0o600)
            images.append(
                {
                    "id": f"img-{index:03}",
                    "path": filename,
                    "sha256": hashlib.sha256(data).hexdigest(),
                }
            )
        queries = [
            {
                "id": f"query-{index:03}",
                "text": f"private query text {index:03}",
                "relevant": [f"img-{index:03}"],
            }
            for index in range(30)
        ]
        return {"contract": EVALUATION.MANIFEST_CONTRACT, "images": images, "queries": queries}

    def write_manifest(self) -> None:
        self.manifest.write_text(json.dumps(self.document), encoding="utf-8")
        self.manifest.chmod(0o600)

    def request(
        self, endpoint: str, key: str, payload: dict[str, object], timeout: float
    ) -> dict[str, object]:
        self.requests.append((endpoint, key, payload, timeout))
        inputs = payload["input"]
        if not isinstance(inputs, list):
            raise RuntimeError("invalid synthetic request")
        data: list[dict[str, object]] = []
        for index, item in enumerate(inputs):
            if not isinstance(item, dict):
                raise RuntimeError("invalid synthetic request item")
            if item["type"] == "image":
                image = base64.b64decode(str(item["data"]), validate=True)
                candidate = int.from_bytes(image[3:5], "big")
            else:
                candidate = int(str(item["text"]).rsplit(" ", maxsplit=1)[1])
            vector = [0.0] * DIMENSION
            vector[candidate] = 1.0
            data.append({"index": index, "embedding": vector})
        return {"model": MODEL, "revision": REVISION, "dimension": DIMENSION, "data": data}

    def run_evaluation(self) -> dict[str, object]:
        return cast(
            dict[str, object],
            EVALUATION.evaluate(
                str(self.manifest),
                "http://127.0.0.1:12345",
                str(self.key_file),
                MODEL,
                REVISION,
                DIMENSION,
                str(self.output),
                request_fn=self.request,
                clock=FakeClock(),
            ),
        )


class RetrievalMetricTests(unittest.TestCase):
    def test_macro_recall_differs_from_hit_rate_and_ndcg_is_independent(self) -> None:
        rankings = [list(range(12))]
        metrics = EVALUATION.retrieval_metrics(rankings, [(0, 10, 11)], 12)
        ideal = sum(1 / math.log2(rank + 2) for rank in range(3))
        self.assertAlmostEqual(metrics["recall_at_10"], 1 / 3)
        self.assertEqual(metrics["hit_rate_at_10"], 1.0)
        self.assertEqual(metrics["mean_reciprocal_rank"], 1.0)
        self.assertAlmostEqual(metrics["ndcg_at_10"], 1 / ideal)

    def test_macro_averages_queries_with_different_relevance_counts(self) -> None:
        metrics = EVALUATION.retrieval_metrics(
            [list(range(12)), list(range(12))], [(0, 10, 11), (0,)], 12
        )
        self.assertAlmostEqual(metrics["recall_at_10"], 2 / 3)
        self.assertEqual(metrics["hit_rate_at_10"], 1.0)

    def test_relevant_only_beyond_ten_and_small_complete_corpus(self) -> None:
        beyond = EVALUATION.retrieval_metrics([list(range(12))], [(11,)], 12)
        self.assertEqual(beyond["recall_at_10"], 0.0)
        self.assertEqual(beyond["hit_rate_at_10"], 0.0)
        self.assertAlmostEqual(beyond["mean_reciprocal_rank"], 1 / 12)
        self.assertEqual(beyond["ndcg_at_10"], 0.0)
        small = EVALUATION.retrieval_metrics([list(range(5))], [(0, 1, 2, 3, 4)], 5)
        self.assertEqual(
            small,
            {
                "recall_at_10": 1.0,
                "hit_rate_at_10": 1.0,
                "mean_reciprocal_rank": 1.0,
                "ndcg_at_10": 1.0,
            },
        )

    def test_equal_cosine_scores_break_ties_by_manifest_order(self) -> None:
        self.assertEqual(
            EVALUATION.rank_images([1.0, 0.0], [[0.0, 1.0], [1.0, 0.0], [1.0, 0.0]]), [1, 2, 0]
        )

    def test_metric_rejects_invalid_ranking_or_empty_labels(self) -> None:
        with self.assertRaises(EVALUATION.EvaluationError):
            EVALUATION.retrieval_metrics([[0, 0]], [(0,)], 2)
        with self.assertRaises(EVALUATION.EvaluationError):
            EVALUATION.retrieval_metrics([[0]], [()], 1)


class InputAndResponseTests(EvaluationFixture):
    def test_flat_filename_traversal_and_duplicate_content_fail_before_http(self) -> None:
        for invalid in (
            "../image-000.jpg",
            "sub/image-000.jpg",
            "bad\\name.jpeg",
            "/absolute/image.jpg",
        ):
            self.document["images"][0]["path"] = invalid  # type: ignore[index]
            self.write_manifest()
            with self.assertRaises(EVALUATION.EvaluationError):
                self.run_evaluation()
            self.assertEqual(self.requests, [])
            self.output.unlink(missing_ok=True)
        self.document["images"][0]["path"] = "image-000.jpg"  # type: ignore[index]
        self.document["images"][1]["sha256"] = self.document["images"][0]["sha256"]  # type: ignore[index]
        self.write_manifest()
        with self.assertRaises(EVALUATION.EvaluationError):
            self.run_evaluation()
        self.assertEqual(self.requests, [])
        self.document["images"][1]["sha256"] = hashlib.sha256(  # type: ignore[index]
            (self.root / "image-001.jpg").read_bytes()
        ).hexdigest()
        self.document["queries"][0]["relevant"] = [[]]  # type: ignore[index]
        self.write_manifest()
        with self.assertRaises(EVALUATION.EvaluationError):
            self.run_evaluation()
        self.assertEqual(self.requests, [])

    def test_image_symlink_is_rejected_before_http(self) -> None:
        target = self.root / "image-000.jpg"
        target.unlink()
        target.symlink_to("image-001.jpg")
        with self.assertRaises(OSError):
            self.run_evaluation()
        self.assertEqual(self.requests, [])

    def test_last_image_hash_is_checked_before_first_request(self) -> None:
        changed = self.root / "image-199.jpg"
        changed.write_bytes(b"\xff\xd8\xffchanged\xff\xd9")
        changed.chmod(0o600)
        with self.assertRaises(EVALUATION.EvaluationError):
            self.run_evaluation()
        self.assertEqual(self.requests, [])

    def test_output_collision_is_rejected_without_overwrite_or_request(self) -> None:
        self.output.write_text("keep", encoding="utf-8")
        self.output.chmod(0o600)
        with self.assertRaises(EVALUATION.EvaluationError):
            self.run_evaluation()
        self.assertEqual(self.output.read_text(encoding="utf-8"), "keep")
        self.assertEqual(self.requests, [])

    def test_nonregular_input_is_rejected_without_waiting_for_a_writer(self) -> None:
        target = self.root / "image-000.jpg"
        target.unlink()
        os.mkfifo(target, 0o600)
        with self.assertRaises(EVALUATION.EvaluationError):
            self.run_evaluation()
        self.assertEqual(self.requests, [])

    def test_expired_budget_sends_no_request_or_report(self) -> None:
        ticks = iter((0.0, 1801.0, 1802.0))
        with self.assertRaises(EVALUATION.EvaluationError):
            EVALUATION.evaluate(
                str(self.manifest),
                "http://127.0.0.1:12345",
                str(self.key_file),
                MODEL,
                REVISION,
                DIMENSION,
                str(self.output),
                request_fn=self.request,
                clock=lambda: next(ticks),
            )
        self.assertEqual(self.requests, [])
        self.assertFalse(self.output.exists())

    def test_response_requires_integer_identity_and_finite_normalized_vectors(self) -> None:
        valid: dict[str, object] = {
            "model": MODEL,
            "revision": REVISION,
            "dimension": 2,
            "data": [{"index": 0, "embedding": [1.0, 0.0]}],
        }
        vectors, deviation = EVALUATION.validate_response(valid, MODEL, REVISION, 2, 1)
        self.assertEqual(vectors, [[1.0, 0.0]])
        self.assertEqual(deviation, 0.0)
        for change in (
            {"dimension": 2.0},
            {"data": [{"index": 0.0, "embedding": [1.0, 0.0]}]},
            {"data": [{"index": 0, "embedding": [math.nan, 0.0]}]},
            {"data": [{"index": 0, "embedding": [0.0, 0.0]}]},
        ):
            invalid = dict(valid)
            invalid.update(change)
            with self.assertRaises(EVALUATION.EvaluationError):
                EVALUATION.validate_response(invalid, MODEL, REVISION, 2, 1)


class RequestSafetyTests(unittest.TestCase):
    def test_endpoint_is_literal_loopback_only(self) -> None:
        self.assertEqual(
            EVALUATION.validate_endpoint("http://127.0.0.1:9000/"), "http://127.0.0.1:9000"
        )
        for endpoint in (
            "http://example.test:9000",
            "https://127.0.0.1:9000",
            "http://user@127.0.0.1:9000",
            "http://127.0.0.1:9000/private",
        ):
            with self.assertRaises(EVALUATION.EvaluationError):
                EVALUATION.validate_endpoint(endpoint)

    def test_request_disables_proxies_refuses_redirects_and_bounds_response(self) -> None:
        class Response:
            status = 200

            def __init__(self, body: bytes) -> None:
                self.body = body
                self.read_limit = 0

            def __enter__(self) -> Response:
                return self

            def __exit__(self, *args: object) -> None:
                return None

            def read(self, limit: int) -> bytes:
                self.read_limit = limit
                return self.body

        class Opener:
            def __init__(self, response: Response) -> None:
                self.response = response
                self.request: Any = None
                self.timeout = 0.0

            def open(self, request: Any, timeout: float) -> Response:
                self.request = request
                self.timeout = timeout
                return self.response

        response = Response(b"{}")
        opener = Opener(response)
        handlers: list[Any] = []

        def build_opener(*items: Any) -> Opener:
            handlers.extend(items)
            return opener

        with patch.object(
            EVALUATION.urllib.request,
            "build_opener",
            side_effect=build_opener,
        ):
            self.assertEqual(EVALUATION.request_embeddings("http://127.0.0.1:1", "key", {}, 3), {})
        self.assertEqual(handlers[0].proxies, {})
        self.assertIsInstance(handlers[1], EVALUATION._NoRedirect)
        self.assertIsNone(
            handlers[1].redirect_request(None, None, 302, "", {}, "http://127.0.0.1/next")
        )
        self.assertEqual(response.read_limit, EVALUATION.MAX_RESPONSE_BODY + 1)
        self.assertEqual(opener.request.get_method(), "POST")

        response = Response(b"x" * (EVALUATION.MAX_RESPONSE_BODY + 1))
        opener = Opener(response)
        with (
            patch.object(EVALUATION.urllib.request, "build_opener", return_value=opener),
            self.assertRaises(EVALUATION.EvaluationError),
        ):
            EVALUATION.request_embeddings("http://127.0.0.1:1", "key", {}, 3)
        self.assertEqual(response.read_limit, EVALUATION.MAX_RESPONSE_BODY + 1)

    def test_oversized_request_is_rejected_before_opener_creation(self) -> None:
        with (
            patch.object(EVALUATION, "MAX_REQUEST_BODY", 1),
            patch.object(EVALUATION.urllib.request, "build_opener") as build_opener,
            self.assertRaises(EVALUATION.EvaluationError),
        ):
            EVALUATION.request_embeddings("http://127.0.0.1:1", "key", {"x": "too large"}, 3)
        build_opener.assert_not_called()


class FullSyntheticClientTests(EvaluationFixture):
    def test_cli_error_does_not_disclose_exception_material(self) -> None:
        stdout, stderr = io.StringIO(), io.StringIO()
        with (
            patch.object(
                EVALUATION, "evaluate", side_effect=RuntimeError("private/path token prompt")
            ),
            contextlib.redirect_stdout(stdout),
            contextlib.redirect_stderr(stderr),
        ):
            status = EVALUATION.main(
                [
                    "--manifest",
                    "synthetic.json",
                    "--endpoint",
                    "http://127.0.0.1:12345",
                    "--api-key-file",
                    "synthetic-key",
                    "--model",
                    MODEL,
                    "--revision",
                    REVISION,
                    "--dimension",
                    str(DIMENSION),
                    "--output",
                    "synthetic-report.json",
                ]
            )
        self.assertEqual(status, 1)
        self.assertEqual(stdout.getvalue(), "")
        self.assertEqual(stderr.getvalue(), "evaluation failed (RuntimeError)\n")

    def test_batches_respect_bytes_as_well_as_count(self) -> None:
        images = [
            EVALUATION.ImageInput(f"i-{i}", f"i-{i}.jpg", "a" * 64, 16 << 20) for i in range(5)
        ]
        batches = EVALUATION._batches(images)
        self.assertEqual([len(batch) for batch in batches], [2, 2, 1])
        self.assertTrue(all(sum(image.size for image in batch) <= 32 << 20 for batch in batches))

    def test_full_200_by_30_run_writes_private_aggregate_only(self) -> None:
        report = self.run_evaluation()
        self.assertEqual(len(self.requests), 59)
        self.assertEqual([len(call[2]["input"]) for call in self.requests[:25]], [8] * 25)  # type: ignore[arg-type]
        self.assertEqual([len(call[2]["input"]) for call in self.requests[-4:]], [1, 1, 1, 1])  # type: ignore[arg-type]
        self.assertEqual(
            [call[2]["input"][0]["type"] for call in self.requests[-4:]],  # type: ignore[index]
            ["image", "image", "text", "text"],
        )
        self.assertTrue(
            all(
                call[0] == "http://127.0.0.1:12345" and call[1] == "synthetic-secret"
                for call in self.requests
            )
        )
        self.assertTrue(report["quality_screen"])
        self.assertTrue(report["performance_screen"])
        self.assertTrue(report["repeat_screen"])
        self.assertEqual(report["metrics"]["hit_rate_at_10"], 1.0)  # type: ignore[index]
        self.assertEqual(report["validation"]["repeat_max_abs_delta"], 0.0)  # type: ignore[index]
        self.assertEqual(self.output.stat().st_mode & 0o777, 0o600)
        saved = self.output.read_bytes()
        for private_value in (
            "img-000",
            "image-000.jpg",
            "private query text",
            "synthetic-secret",
            "embedding",
        ):
            self.assertNotIn(private_value.encode(), saved)

    def test_failed_quality_screen_keeps_report_and_returns_cli_failure(self) -> None:
        def poor_rankings(
            endpoint: str, key: str, payload: dict[str, object], timeout: float
        ) -> dict[str, object]:
            inputs = payload["input"]
            if isinstance(inputs, list) and inputs[0]["type"] == "text":
                altered = dict(payload)
                altered["input"] = [{"type": "text", "text": "private query text 199"}]
                payload = altered
            return self.request(endpoint, key, payload, timeout)

        report = EVALUATION.evaluate(
            str(self.manifest),
            "http://127.0.0.1:12345",
            str(self.key_file),
            MODEL,
            REVISION,
            DIMENSION,
            str(self.output),
            request_fn=poor_rankings,
            clock=FakeClock(),
        )
        self.assertFalse(report["quality_screen"])
        self.assertTrue(self.output.is_file())
        stdout = io.StringIO()
        with (
            patch.object(EVALUATION, "evaluate", return_value=report),
            contextlib.redirect_stdout(stdout),
        ):
            result = EVALUATION.main(
                [
                    "--manifest",
                    "synthetic.json",
                    "--endpoint",
                    "http://127.0.0.1:12345",
                    "--api-key-file",
                    "synthetic-key",
                    "--model",
                    MODEL,
                    "--revision",
                    REVISION,
                    "--dimension",
                    str(DIMENSION),
                    "--output",
                    "synthetic-report.json",
                ]
            )
        self.assertEqual(result, 1)
        self.assertNotIn("private query text", stdout.getvalue())


if __name__ == "__main__":
    unittest.main()
