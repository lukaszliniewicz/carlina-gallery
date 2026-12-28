"""Scope/secret guards for development lifecycle; Docker is mocked here."""

import io
import json
import os
import subprocess
import sys
import tarfile
import tempfile
import unittest
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path
from typing import Any
from unittest.mock import patch

from dev_seed import link_pictures, write_fixture

from dev import (
    Client,
    DevError,
    Scope,
    clean_environment,
    main,
    private_write,
    read_private,
)


class DevelopmentScopeTests(unittest.TestCase):
    def setUp(self) -> None:
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.scope = Scope(self.root)

    def initialize(self) -> None:
        with patch("subprocess.run", return_value=subprocess.CompletedProcess([], 0, "", "")):
            self.scope.initialize(create=True)

    def test_fixtures_do_not_follow_links(self) -> None:
        self.initialize()
        photos = self.scope.directory / "photos"
        write_fixture(self.scope, "photos/Family/Holidays/Hel/beach.png", b"new")
        self.assertEqual((photos / "Family/Holidays/Hel/beach.png").read_bytes(), b"new")
        mine = self.root / "mine"
        mine.mkdir()
        (mine / "beach.png").write_bytes(b"mine")
        (photos / "Family/Linked").symlink_to(mine)
        (photos / "Family/linked.png").symlink_to(mine / "beach.png")
        for place in ("photos/Family/Linked/beach.png", "photos/Family/linked.png"):
            with self.assertRaises(DevError):
                write_fixture(self.scope, place, b"new")
        self.assertEqual((mine / "beach.png").read_bytes(), b"mine")

    @contextmanager
    def mocked_owned_volume(
        self,
        name: str,
        *,
        driver: str,
        options: Any,
    ) -> Iterator[list[str]]:
        inspected: list[str] = []
        volume_name = f"{self.scope.project}_{name}"

        def run(command: list[str], **_kwargs: Any) -> str:
            if command[:3] == ["docker", "ps", "-aq"]:
                return ""
            if command[:3] == ["docker", "volume", "inspect"]:
                inspected.append(command[3])
                return json.dumps(
                    [
                        {
                            "Driver": driver,
                            "Options": options,
                            "Labels": {"com.docker.compose.project": self.scope.project},
                        }
                    ]
                )
            raise AssertionError(f"Unexpected mocked Docker command: {command!r}")

        def volume_list(command: list[str], **_kwargs: Any) -> subprocess.CompletedProcess[str]:
            volume_filter = command[command.index("--filter") + 1]
            stdout = volume_name + "\n" if volume_filter == f"name=^{volume_name}$" else ""
            return subprocess.CompletedProcess(command, 0, stdout, "")

        with (
            patch.object(self.scope, "run", side_effect=run),
            patch("dev.subprocess.run", side_effect=volume_list),
        ):
            yield inspected

    def test_new_scope_creates_private_credentials_and_reuses_them(self) -> None:
        self.initialize()
        secret = self.scope.directory / "secrets" / "credential.key"
        before = read_private(secret)
        self.assertEqual(len(before), 32)
        self.scope.initialize(create=True)
        self.assertEqual(before, read_private(secret))
        self.assertEqual(secret.stat().st_mode & 0o777, 0o600)

    def test_missing_key_is_never_regenerated_for_owned_state(self) -> None:
        self.initialize()
        secret = self.scope.directory / "secrets" / "credential.key"
        secret.unlink()
        with self.assertRaises(FileNotFoundError):
            self.scope.initialize(create=True)
        self.assertFalse(secret.exists())

    def test_foreign_marker_is_rejected(self) -> None:
        self.initialize()
        marker = json.loads(self.scope.marker.read_text())
        marker["root"] = "/unrelated"
        self.scope.marker.write_text(json.dumps(marker))
        with self.assertRaises(DevError):
            self.scope.initialize()

    def test_unowned_nonempty_directory_is_not_adopted(self) -> None:
        self.scope.directory.mkdir(parents=True)
        (self.scope.directory / "unrelated").write_text("keep")
        with self.assertRaises(DevError):
            self.scope.initialize(create=True)
        self.assertEqual((self.scope.directory / "unrelated").read_text(), "keep")

    def test_existing_docker_resources_are_not_adopted_without_marker(self) -> None:
        with (
            patch(
                "subprocess.run",
                return_value=subprocess.CompletedProcess([], 0, "existing\n", ""),
            ),
            self.assertRaises(DevError),
        ):
            self.scope.initialize(create=True)
        self.assertFalse(self.scope.marker.exists())

    def test_symlinked_state_or_secret_is_rejected(self) -> None:
        (self.root / "var").symlink_to(self.root)
        with self.assertRaises(DevError):
            Scope(self.root)
        (self.root / "var").unlink()
        self.initialize()
        secret = self.scope.directory / "secrets" / "admin.password"
        secret.unlink()
        secret.symlink_to(self.scope.marker)
        with self.assertRaises(OSError):
            read_private(secret)

    def test_public_secret_is_rejected(self) -> None:
        secret = self.root / "secret"
        private_write(secret, b"not-private-after-chmod")
        secret.chmod(0o644)
        with self.assertRaises(DevError):
            read_private(secret)

    def test_inherited_application_and_compose_settings_are_removed(self) -> None:
        with patch.dict(
            os.environ,
            {
                "CARLINA_DATABASE_URL": "unrelated",
                "COMPOSE_FILE": "/other",
                "DOCKER_CONTEXT": "shared-remote",
                "DOCKER_HOST": "ssh://other-host",
                "DOCKER_TLS_VERIFY": "1",
                "PATH": "/bin",
            },
        ):
            env = clean_environment()
        self.assertNotIn("CARLINA_DATABASE_URL", env)
        self.assertNotIn("COMPOSE_FILE", env)
        self.assertNotIn("DOCKER_CONTEXT", env)
        self.assertNotIn("DOCKER_TLS_VERIFY", env)
        self.assertEqual(env["DOCKER_HOST"], "unix:///var/run/docker.sock")
        self.assertEqual(env["PATH"], "/bin")

    def test_run_keeps_piped_stdin_for_caller(self) -> None:
        wrapper = """\
import sys
from pathlib import Path

sys.path.insert(0, sys.argv[1])
from dev import Scope

scope = Scope(Path(sys.argv[2]))
child = [
    sys.executable,
    "-c",
    "import sys; print('child-eof' if not sys.stdin.read() else 'child-input')",
]
output = scope.run(child, label="stdin", capture=sys.argv[3] == "capture")
print(output, end="")
print("outer:" + sys.stdin.read(), end="")
"""
        sentinel = "parent sentinel\n"
        for capture in (True, False):
            with self.subTest(capture=capture), tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                logs = root / "var" / "dev" / "logs"
                logs.mkdir(parents=True)
                result = subprocess.run(
                    [
                        sys.executable,
                        "-c",
                        wrapper,
                        str(Path(__file__).resolve().parent),
                        str(root),
                        "capture" if capture else "log",
                    ],
                    input=sentinel,
                    text=True,
                    capture_output=True,
                    check=True,
                )
                self.assertIn(f"outer:{sentinel}", result.stdout)
                child_output = result.stdout if capture else (logs / "stdin.log").read_text()
                self.assertTrue(child_output.startswith("child-eof\n"))

    def test_invalid_port_fails_before_resources(self) -> None:
        for port in [0, 80, -1, 65536]:
            with self.assertRaises(DevError):
                Scope(self.root, port)

    def test_existing_port_cannot_be_silently_changed(self) -> None:
        self.initialize()
        with self.assertRaises(DevError):
            Scope(self.root, 8189).initialize()

    def test_client_rejects_stopped_api_before_reading_password(self) -> None:
        with patch.object(self.scope, "compose", return_value="db\n"), self.assertRaises(DevError):
            Client(self.scope)

    def test_client_rejects_unexpected_port_before_reading_password(self) -> None:
        with (
            patch.object(self.scope, "compose", side_effect=["api\ndb\n", "0.0.0.0:8088\n"]),
            self.assertRaises(DevError),
        ):
            Client(self.scope)

    def test_client_resolves_the_owned_nondefault_container_port(self) -> None:
        self.scope.port = 8188
        with patch.object(
            self.scope, "compose", side_effect=["api\ndb\n", "127.0.0.1:8188\n"]
        ) as compose:
            client = Client(self.scope)
        self.assertEqual(client.base, "http://127.0.0.1:8188")
        self.assertEqual(compose.call_args_list[1].args, ("port", "api", "8188"))

    def test_container_from_other_compose_file_blocks_effects(self) -> None:
        self.initialize()
        data = [
            {
                "Config": {
                    "Labels": {"com.docker.compose.project.config_files": "/other/compose.yaml"}
                }
            }
        ]
        with (
            patch.object(self.scope, "run", side_effect=["id\n", json.dumps(data)]),
            self.assertRaises(DevError),
        ):
            self.scope.verify_resources()

    def test_reset_allows_owned_local_volumes_without_options(self) -> None:
        options: dict[str, str] | None
        for name in ("state", "database"):
            for options in (None, {}):
                with self.subTest(volume=name, options=options):
                    with self.mocked_owned_volume(
                        name, driver="local", options=options
                    ) as inspected:
                        self.scope.verify_resources(for_reset=True)
                    self.assertEqual(inspected, [f"{self.scope.project}_{name}"])

    def test_reset_rejects_local_bind_volumes_without_disclosing_options(self) -> None:
        private_device = "/private/backing/storage"
        options = {"type": "none", "o": "bind", "device": private_device}
        for name in ("state", "database"):
            with self.subTest(volume=name):
                with (
                    self.mocked_owned_volume(name, driver="local", options=options),
                    self.assertRaises(DevError) as raised,
                ):
                    self.scope.verify_resources(for_reset=True)
                message = str(raised.exception)
                self.assertEqual(
                    message,
                    "Reset cannot erase externally backed storage; stop this scope and use explicit backing cleanup.",
                )
                self.assertNotIn(private_device, message)
                self.assertNotIn("device", message)

    def test_reset_rejects_nonlocal_volumes(self) -> None:
        for name in ("state", "database"):
            with self.subTest(volume=name):
                with (
                    self.mocked_owned_volume(name, driver="nfs", options=None),
                    self.assertRaises(DevError) as raised,
                ):
                    self.scope.verify_resources(for_reset=True)
                self.assertEqual(
                    str(raised.exception),
                    "Reset cannot erase externally backed storage; stop this scope and use explicit backing cleanup.",
                )

    def test_normal_lifecycle_allows_local_bind_volumes(self) -> None:
        options = {"type": "none", "o": "bind", "device": "/private/backing/storage"}
        for name in ("state", "database"):
            with self.subTest(volume=name):
                with self.mocked_owned_volume(name, driver="local", options=options) as inspected:
                    self.scope.verify_resources()
                self.assertEqual(inspected, [f"{self.scope.project}_{name}"])

    def test_reset_main_guard_runs_before_compose_mutation_and_hides_options(self) -> None:
        self.initialize()
        private_device = "/private/backing/storage"
        options = {"type": "none", "o": "bind", "device": private_device}
        with (
            self.mocked_owned_volume("state", driver="local", options=options),
            patch("dev.Scope", return_value=self.scope),
            patch.object(
                self.scope, "verify_resources", wraps=self.scope.verify_resources
            ) as verify,
            patch.object(self.scope, "compose") as compose,
            patch.object(self.scope, "up") as up,
            patch.object(sys, "argv", ["dev.py", "reset", "--yes"]),
            patch("sys.stderr", new_callable=io.StringIO) as stderr,
            self.assertRaises(SystemExit) as raised,
        ):
            main()

        self.assertEqual(raised.exception.code, 1)
        verify.assert_called_once_with(for_reset=True)
        compose.assert_not_called()
        up.assert_not_called()
        message = stderr.getvalue()
        self.assertIn("Reset cannot erase externally backed storage", message)
        self.assertNotIn(private_device, message)
        self.assertNotIn("device", message)

    def test_a_picture_gets_the_name_of_an_invented_photo(self) -> None:
        archive = io.BytesIO()
        self.assertEqual(
            link_pictures([b"previews/ab/ab12.jpg previews/cd/cd34.jpg\n"], archive), 1
        )
        archive.seek(0)
        folder = self.root / "store"
        (folder / "previews/cd").mkdir(parents=True)
        (folder / "previews/cd/cd34.jpg").write_bytes(b"picture")
        with tarfile.open(fileobj=archive) as links:
            links.extractall(folder, filter="data")
        self.assertEqual((folder / "previews/ab/ab12.jpg").read_bytes(), b"picture")


if __name__ == "__main__":
    unittest.main()
