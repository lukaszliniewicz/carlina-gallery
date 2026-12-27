"""Exact-worktree provenance and development build publication guards."""

from __future__ import annotations

import json
import os
import shlex
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path
from typing import Any
from unittest.mock import patch

from build_provenance import read_source_provenance

from dev import DevError, Scope

REVISION = "a" * 40
OTHER_REVISION = "b" * 40
UNKNOWN = ("unknown", "unknown")


class SourceProvenanceTests(unittest.TestCase):
    def setUp(self) -> None:
        if shutil.which("git") is None:
            self.skipTest("Git is required for isolated worktree fixtures")
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.outer = Path(self.temporary.name) / "outer"
        self.outer.mkdir()
        self.git("init", "--quiet")
        self.git("config", "user.name", "Provenance Fixture")
        self.git("config", "user.email", "provenance@example.invalid")
        (self.outer / ".gitignore").write_text("var/\n")
        (self.outer / "source.txt").write_text("inner revision\n")
        self.git("add", ".")
        self.git("commit", "--quiet", "-m", "inner fixture")
        self.inner_revision = self.git("rev-parse", "HEAD").strip()
        (self.outer / "source.txt").write_text("different outer revision\n")
        self.git("commit", "--quiet", "-am", "outer fixture")
        self.outer_revision = self.git("rev-parse", "HEAD").strip()
        self.inner = self.outer / "var" / "nested"
        self.git("worktree", "add", "--quiet", "--detach", str(self.inner), self.inner_revision)

    def git(self, *arguments: str) -> str:
        environment = {
            key: value for key, value in os.environ.items() if not key.startswith("GIT_")
        }
        return subprocess.run(
            ["git", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", *arguments],
            cwd=self.outer,
            env=environment,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=5,
            check=True,
        ).stdout

    def test_nested_linked_worktree_reports_its_own_clean_revision(self) -> None:
        self.assertTrue((self.inner / ".git").is_file())
        self.assertNotEqual(self.inner_revision, self.outer_revision)
        self.assertEqual(read_source_provenance(self.inner), (self.inner_revision, "false"))
        self.assertEqual(read_source_provenance(self.outer), (self.outer_revision, "false"))

    def test_dirty_and_untracked_inner_files_do_not_make_outer_dirty(self) -> None:
        (self.inner / "source.txt").write_text("modified inner source\n")
        self.assertEqual(read_source_provenance(self.inner), (self.inner_revision, "true"))
        self.assertEqual(read_source_provenance(self.outer), (self.outer_revision, "false"))
        (self.inner / "source.txt").write_text("inner revision\n")
        (self.inner / "untracked.txt").write_text("untracked inner source\n")
        self.assertEqual(read_source_provenance(self.inner), (self.inner_revision, "true"))
        self.assertEqual(self.git("status", "--porcelain=v1"), "")

    def test_inherited_git_overrides_are_ignored_without_mutating_environment(self) -> None:
        overrides = {
            "GIT_DIR": str(self.outer / ".git"),
            "GIT_WORK_TREE": str(self.outer),
            "GIT_INDEX_FILE": str(self.outer / ".git" / "index"),
            "GIT_COMMON_DIR": str(self.outer / ".git"),
        }
        with patch.dict(os.environ, overrides):
            self.assertEqual(read_source_provenance(self.inner), (self.inner_revision, "false"))
            for key, value in overrides.items():
                self.assertEqual(os.environ[key], value)

    def test_subdirectory_is_not_accepted_as_exact_worktree_root(self) -> None:
        subdirectory = self.inner / "subdirectory"
        subdirectory.mkdir()
        self.assertEqual(read_source_provenance(subdirectory), UNKNOWN)

    def test_cli_prints_only_safe_tokens_for_current_or_missing_root(self) -> None:
        helper = Path(__file__).with_name("build_provenance.py").resolve()
        for arguments, expected in (
            (["--fields"], f"{self.inner_revision} false\n"),
            (["--root", str(self.inner / "missing"), "--fields"], "unknown unknown\n"),
        ):
            with self.subTest(arguments=arguments):
                result = subprocess.run(
                    [sys.executable, str(helper), *arguments],
                    cwd=self.inner,
                    capture_output=True,
                    text=True,
                    timeout=20,
                    check=True,
                )
                self.assertEqual(result.stdout, expected)
                self.assertEqual(result.stderr, "")

    def install_make_fixture(self) -> str:
        if shutil.which("make") is None:
            self.skipTest("Make is required for bounded build recipe fixtures")
        repository = Path(__file__).resolve().parents[1]
        shutil.copyfile(repository / "Makefile", self.inner / "Makefile")
        (self.inner / "scripts").mkdir()
        shutil.copyfile(
            repository / "scripts" / "build_provenance.py",
            self.inner / "scripts" / "build_provenance.py",
        )
        (self.inner / "web").mkdir()
        with (self.inner / ".gitignore").open("a") as ignored:
            ignored.write("bin/\ndist/\nweb/build/\n")
        (self.inner / "fake_go.py").write_text(
            textwrap.dedent(
                """\
                import json
                import os
                import sys
                from pathlib import Path

                arguments = sys.argv[1:]
                output = Path(arguments[arguments.index("-o") + 1])
                output.write_text(json.dumps({
                    "arguments": arguments,
                    "environment": {name: os.environ.get(name) for name in ("CGO_ENABLED", "GOOS", "GOARCH")},
                }))
                if os.environ.get("FAKE_GO_MUTATE") == "1":
                    Path("source.txt").write_text("Go changed tracked source\\n")
                """
            )
        )
        (self.inner / "fake_npm.py").write_text(
            textwrap.dedent(
                """\
                import os
                import sys
                from pathlib import Path

                if sys.argv[1:] != ["run", "build"]:
                    raise SystemExit(1)
                Path("build").mkdir(exist_ok=True)
                Path("build/fixture.txt").write_text("synthetic copy fixture\\n")
                if os.environ.get("FAKE_NPM_MUTATE") == "1":
                    Path("../source.txt").write_text("npm changed tracked source\\n")
                """
            )
        )
        self.git("-C", str(self.inner), "add", ".")
        self.git("-C", str(self.inner), "commit", "--quiet", "-m", "build recipe fixture")
        revision = self.git("-C", str(self.inner), "rev-parse", "HEAD").strip()
        self.assertEqual(read_source_provenance(self.inner), (revision, "false"))
        return revision

    def run_make_fixture(
        self, *goals: str, npm_mutates: bool = False, go_mutates: bool = False
    ) -> subprocess.CompletedProcess[str]:
        environment = dict(os.environ)
        for name in ("CGO_ENABLED", "GOOS", "GOARCH"):
            environment.pop(name, None)
        environment["FAKE_NPM_MUTATE"] = str(int(npm_mutates))
        environment["FAKE_GO_MUTATE"] = str(int(go_mutates))
        python = shlex.quote(sys.executable)
        return subprocess.run(
            [
                "make",
                "--no-print-directory",
                *goals,
                f"PYTHON={python}",
                f"GO={python} {shlex.quote(str(self.inner / 'fake_go.py'))}",
                f"NPM={python} {shlex.quote(str(self.inner / 'fake_npm.py'))}",
                "VERSION=fixture",
                "BUILD_TIME=fixture-time",
                f"COMMIT={OTHER_REVISION}",
                "SOURCE_MODIFIED=true",
            ],
            cwd=self.inner,
            env=environment,
            capture_output=True,
            text=True,
            timeout=40,
            check=False,
        )

    def assert_make_stamp(self, target: Path, revision: str, modified: str) -> dict[str, Any]:
        payload: dict[str, Any] = json.loads(target.read_text())
        arguments = payload["arguments"]
        self.assertEqual(arguments[0], "build")
        self.assertIn("-trimpath", arguments)
        self.assertIn("-buildvcs=false", arguments)
        self.assertRegex(
            Path(arguments[arguments.index("-o") + 1]).name, r"^galleryd\.next\.[0-9]+$"
        )
        fields = shlex.split(arguments[arguments.index("-ldflags") + 1])
        identity = dict(field.split("=", 1) for field in fields if field.startswith("main."))
        self.assertEqual(identity["main.commit"], revision)
        self.assertEqual(identity["main.sourceModified"], modified)
        self.assertEqual(identity["main.version"], "fixture")
        self.assertEqual(identity["main.buildTime"], "fixture-time")
        self.assertIn("-s", fields)
        self.assertIn("-w", fields)
        return payload

    def test_make_both_recipes_stamp_current_clean_source_and_scope_cross_environment(self) -> None:
        revision = self.install_make_fixture()
        result = self.run_make_fixture("build", "linux-amd64")
        self.assertEqual(result.returncode, 0)
        normal = self.assert_make_stamp(self.inner / "bin/galleryd", revision, "false")
        cross = self.assert_make_stamp(self.inner / "dist/linux-amd64/galleryd", revision, "false")
        self.assertEqual(normal["environment"], dict.fromkeys(("CGO_ENABLED", "GOOS", "GOARCH")))
        self.assertEqual(
            cross["environment"], {"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64"}
        )
        self.assertEqual(
            (self.inner / "dist/linux-amd64/web/fixture.txt").read_text(),
            "synthetic copy fixture\n",
        )
        self.assertEqual(read_source_provenance(self.inner), (revision, "false"))

    def test_make_captures_source_changes_from_web_prerequisite(self) -> None:
        revision = self.install_make_fixture()
        result = self.run_make_fixture("build", npm_mutates=True)
        self.assertEqual(result.returncode, 0)
        self.assert_make_stamp(self.inner / "bin/galleryd", revision, "true")
        self.assertEqual(read_source_provenance(self.inner), (revision, "true"))

    def test_make_compile_drift_preserves_each_target_and_cleans_only_its_pending_file(
        self,
    ) -> None:
        revision = self.install_make_fixture()
        for goal, relative in (
            ("build", "bin/galleryd"),
            ("linux-amd64", "dist/linux-amd64/galleryd"),
        ):
            with self.subTest(goal=goal):
                (self.inner / "source.txt").write_text("inner revision\n")
                self.assertEqual(read_source_provenance(self.inner), (revision, "false"))
                target = self.inner / relative
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(b"previous executable")
                sibling = target.with_name("galleryd.next.retained")
                sibling.write_bytes(b"preserve unrelated pending file")
                result = self.run_make_fixture(goal, go_mutates=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Source provenance changed during build.", result.stderr)
                self.assertNotIn(str(self.inner), result.stderr)
                self.assertEqual(target.read_bytes(), b"previous executable")
                self.assertEqual(sibling.read_bytes(), b"preserve unrelated pending file")
                self.assertEqual(
                    {entry.name for entry in target.parent.iterdir()},
                    {"galleryd", "galleryd.next.retained"},
                )

    def test_make_unknown_metadata_builds_only_with_unknown_identity(self) -> None:
        self.install_make_fixture()
        pointer = self.inner / ".git"
        unavailable = self.inner / "unavailable_git_pointer"
        pointer.rename(unavailable)
        try:
            result = self.run_make_fixture("build")
            self.assertEqual(result.returncode, 0)
            self.assert_make_stamp(self.inner / "bin/galleryd", "unknown", "unknown")
        finally:
            unavailable.rename(pointer)


class FailedProvenanceTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)

    def result(self, stdout: str, code: int = 0) -> subprocess.CompletedProcess[str]:
        return subprocess.CompletedProcess([], code, stdout, "protected command detail")

    def test_missing_git_timeout_or_failed_metadata_never_means_clean(self) -> None:
        failures: list[list[subprocess.CompletedProcess[str] | Exception]] = [
            [FileNotFoundError("protected executable path")],
            [subprocess.TimeoutExpired(["git"], 5, output="protected timeout output")],
            [self.result(str(self.root) + "\n", 1)],
            [self.result(str(self.root) + "\n"), self.result(REVISION + "\n", 1)],
            [self.result(str(self.root) + "\n"), self.result(REVISION + "\n"), self.result("", 1)],
        ]
        for failure in failures:
            with self.subTest(failure=failure):
                with patch("build_provenance.subprocess.run", side_effect=failure) as run:
                    self.assertEqual(read_source_provenance(self.root), UNKNOWN)
                for call in run.call_args_list:
                    self.assertEqual(call.kwargs["cwd"], self.root.resolve())
                    self.assertLessEqual(call.kwargs["timeout"], 5)
                    self.assertFalse(any(key.startswith("GIT_") for key in call.kwargs["env"]))

    def test_empty_relative_or_different_git_root_is_unknown(self) -> None:
        # Empty/relative output must not accidentally resolve to the process cwd.
        root = Path.cwd()
        for top_level in ("", ".\n", str(root.parent) + "\n"):
            with (
                self.subTest(top_level=top_level),
                patch(
                    "build_provenance.subprocess.run",
                    side_effect=[
                        self.result(top_level),
                        self.result(REVISION + "\n"),
                        self.result(""),
                    ],
                ),
            ):
                self.assertEqual(read_source_provenance(root), UNKNOWN)

    def test_invalid_head_or_status_is_unknown(self) -> None:
        for revision, status in (
            ("short\n", ""),
            (REVISION.upper() + "\n", ""),
            (REVISION + "\nextra", ""),
            (REVISION + "\n", "invalid status\n"),
            (REVISION + "\n", " M incomplete"),
            (REVISION + "\n", " M bad\x00path\n"),
        ):
            with (
                self.subTest(revision=revision, status=status),
                patch(
                    "build_provenance.subprocess.run",
                    side_effect=[
                        self.result(str(self.root) + "\n"),
                        self.result(revision),
                        self.result(status),
                    ],
                ),
            ):
                self.assertEqual(read_source_provenance(self.root), UNKNOWN)

    def test_sha256_revision_is_supported_by_existing_buildinfo_contract(self) -> None:
        with patch(
            "build_provenance.subprocess.run",
            side_effect=[
                self.result(str(self.root) + "\n"),
                self.result("c" * 64 + "\n"),
                self.result(""),
            ],
        ):
            self.assertEqual(read_source_provenance(self.root), ("c" * 64, "false"))


class DevelopmentBuildProvenanceTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.scope = Scope(self.root)
        (self.root / "web" / "node_modules").mkdir(parents=True)
        (self.scope.directory / "bin").mkdir(parents=True)
        self.executable = self.scope.directory / "bin" / "galleryd"
        self.pending = self.executable.with_name("galleryd.next")
        self.calls: list[tuple[list[str], dict[str, Any]]] = []

    def run_build(self, arguments: list[str], **keywords: Any) -> str:
        self.calls.append((arguments, keywords))
        if keywords["label"] == "go-build":
            self.pending.write_bytes(b"new executable")
        return ""

    def test_build_explicitly_stamps_clean_dirty_and_unknown_source(self) -> None:
        for provenance in ((REVISION, "false"), (REVISION, "true"), UNKNOWN):
            with self.subTest(provenance=provenance):
                self.calls.clear()
                self.executable.write_bytes(b"old executable")
                with (
                    patch(
                        "dev.read_source_provenance", side_effect=[provenance, provenance]
                    ) as read,
                    patch.object(self.scope, "run", side_effect=self.run_build),
                ):
                    self.scope.build_application()
                self.assertEqual(read.call_count, 2)
                self.assertTrue(all(call.args == (self.root,) for call in read.call_args_list))
                self.assertEqual(self.calls[0][0], ["npm", "--prefix", "web", "run", "build"])
                arguments, keywords = self.calls[1]
                self.assertEqual(arguments[:4], ["go", "build", "-buildvcs=false", "-trimpath"])
                self.assertEqual(
                    arguments[arguments.index("-ldflags") + 1],
                    f"-X main.commit={provenance[0]} -X main.sourceModified={provenance[1]}",
                )
                self.assertEqual(keywords["extra_env"], {"CGO_ENABLED": "0"})
                self.assertEqual(self.executable.read_bytes(), b"new executable")
                self.assertFalse(self.pending.exists())

    def test_post_build_drift_removes_only_pending_artifact_and_preserves_existing_binary(
        self,
    ) -> None:
        sibling = self.pending.with_name("unrelated.next")
        sibling.write_bytes(b"preserve sibling")
        for changed in ((OTHER_REVISION, "false"), (REVISION, "true"), UNKNOWN):
            with self.subTest(changed=changed):
                self.executable.write_bytes(b"old executable")
                with (
                    patch("dev.read_source_provenance", side_effect=[(REVISION, "false"), changed]),
                    patch.object(self.scope, "run", side_effect=self.run_build),
                    self.assertRaises(DevError) as raised,
                ):
                    self.scope.build_application()
                self.assertNotIn(str(self.root), str(raised.exception))
                self.assertIn("provenance changed", str(raised.exception))
                self.assertEqual(self.executable.read_bytes(), b"old executable")
                self.assertFalse(self.pending.exists())
                self.assertEqual(sibling.read_bytes(), b"preserve sibling")


if __name__ == "__main__":
    unittest.main()
