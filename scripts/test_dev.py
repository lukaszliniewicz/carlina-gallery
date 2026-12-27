"""Scope/secret guards for development lifecycle; Docker is mocked here."""

import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from collections.abc import Iterator
from contextlib import contextmanager
from pathlib import Path
from typing import Any
from unittest.mock import patch

from dev import (
    MEDIA_BIN,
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

    def test_native_header_preflight_checks_exact_contracts_in_bounded_image(self) -> None:
        probes = (
            ("--version", "vips-8.18.5"),
            ("--inspection-contract", "libvips-inspection-header-v1"),
            ("--image-facts-contract", "libvips-image-facts-v1"),
            ("--jpeg-crop-render-contract", "libvips-jpeg-crop-render-v1"),
        )
        with patch.object(self.scope, "run", side_effect=[output for _, output in probes]) as run:
            self.scope.verify_native_headers()

        self.assertEqual(len(run.call_args_list), 4)
        for call, (flag, _expected) in zip(run.call_args_list, probes, strict=True):
            self.assertEqual(
                call.args[0],
                [
                    "docker",
                    "run",
                    "--rm",
                    "--network",
                    "none",
                    "--read-only",
                    "--cpus",
                    "1",
                    "--memory",
                    "256m",
                    "--memory-swap",
                    "256m",
                    "--pids-limit",
                    "64",
                    "--user",
                    f"{os.getuid()}:{os.getgid()}",
                    "--cap-drop",
                    "ALL",
                    "--security-opt",
                    "no-new-privileges",
                    "--entrypoint",
                    MEDIA_BIN + "carlina-vipsheader",
                    self.scope.project + "-media:local",
                    flag,
                ],
            )
            self.assertEqual(
                call.kwargs,
                {
                    "label": "native-header-" + flag.removeprefix("--"),
                    "timeout": 30,
                    "capture": True,
                },
            )

    def test_native_header_preflight_rejects_missing_jpeg_crop_contract(self) -> None:
        outputs = [
            "vips-8.18.5\n",
            "libvips-inspection-header-v1\n",
            "libvips-image-facts-v1\n",
        ]

        def run(_command: list[str], **_kwargs: Any) -> str:
            if outputs:
                return outputs.pop(0)
            raise DevError("docker run failed; arbitrary command output")

        with (
            patch.object(self.scope, "run", side_effect=run) as mocked_run,
            self.assertRaises(DevError) as raised,
        ):
            self.scope.verify_native_headers()

        self.assertEqual(mocked_run.call_count, 4)
        self.assertEqual(
            str(raised.exception),
            "Current native media image is incompatible; rebuild it without --skip-images.",
        )
        self.assertNotIn("arbitrary command output", str(raised.exception))

    def test_native_header_preflight_refuses_timeout_without_disclosing_output(self) -> None:
        outputs = [
            "vips-8.18.5\n",
            "libvips-inspection-header-v1\n",
            "libvips-image-facts-v1\n",
        ]

        def run(command: list[str], **_kwargs: Any) -> str:
            if outputs:
                return outputs.pop(0)
            raise subprocess.TimeoutExpired(command, 30, output="private output")

        with (
            patch.object(self.scope, "run", side_effect=run) as mocked_run,
            self.assertRaises(DevError) as raised,
        ):
            self.scope.verify_native_headers()

        self.assertEqual(mocked_run.call_count, 4)
        self.assertEqual(
            str(raised.exception),
            "Current native media image is incompatible; rebuild it without --skip-images.",
        )
        self.assertNotIn("private output", str(raised.exception))

    def test_native_header_mismatch_stops_up_before_app_stop_or_activation(self) -> None:
        expected = (
            "vips-8.18.5\n",
            "libvips-inspection-header-v1\n",
            "libvips-image-facts-v1\n",
        )
        events: list[str] = []

        def run(command: list[str], **_kwargs: Any) -> str:
            events.append(command[-1])
            if len(events) <= len(expected):
                return expected[len(events) - 1]
            return "unexpected private output"

        with (
            patch.object(self.scope, "initialize"),
            patch.object(self.scope, "verify_resources"),
            patch.object(self.scope, "run", side_effect=run),
            patch.object(self.scope, "compose") as compose,
            patch.object(self.scope, "build_application") as build_application,
            patch.object(self.scope, "cli") as cli,
            self.assertRaises(DevError) as raised,
        ):
            self.scope.up(skip_images=True)

        self.assertEqual(
            events,
            [
                "--version",
                "--inspection-contract",
                "--image-facts-contract",
                "--jpeg-crop-render-contract",
            ],
        )
        compose.assert_not_called()
        build_application.assert_not_called()
        cli.assert_not_called()
        self.assertEqual(
            str(raised.exception),
            "Current native media image is incompatible; rebuild it without --skip-images.",
        )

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
                "CARLINA_DEV_DERIVATIVE_RAM_CACHE_BYTES": "1",
                "CARLINA_DEV_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES": "2",
                "CARLINA_DEV_DERIVATIVE_RAM_CACHE_WARMING": "false",
                "COMPOSE_FILE": "/other",
                "DOCKER_CONTEXT": "shared-remote",
                "DOCKER_HOST": "ssh://other-host",
                "DOCKER_TLS_VERIFY": "1",
                "PATH": "/bin",
            },
        ):
            env = clean_environment()
        self.assertNotIn("CARLINA_DATABASE_URL", env)
        self.assertNotIn("CARLINA_DEV_DERIVATIVE_RAM_CACHE_BYTES", env)
        self.assertNotIn("CARLINA_DEV_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES", env)
        self.assertNotIn("CARLINA_DEV_DERIVATIVE_RAM_CACHE_WARMING", env)
        self.assertNotIn("COMPOSE_FILE", env)
        self.assertNotIn("DOCKER_CONTEXT", env)
        self.assertNotIn("DOCKER_TLS_VERIFY", env)
        self.assertEqual(env["DOCKER_HOST"], "unix:///var/run/docker.sock")
        self.assertEqual(env["PATH"], "/bin")

    def capture_compose_environment(self, scope: Scope) -> dict[str, str]:
        with patch(
            "dev.subprocess.run",
            return_value=subprocess.CompletedProcess([], 0, "", ""),
        ) as run:
            scope.compose("config", capture=True)
        return dict(run.call_args.kwargs["env"])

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

    def test_explicit_zero_capacity_and_disabled_warming_reach_compose(self) -> None:
        with patch.dict(
            os.environ,
            {
                "CARLINA_DEV_DERIVATIVE_RAM_CACHE_BYTES": "999",
                "CARLINA_DEV_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES": "999",
                "CARLINA_DEV_DERIVATIVE_RAM_CACHE_WARMING": "true",
            },
        ):
            scope = Scope(self.root, cache_bytes=0, warming=False)
        env = self.capture_compose_environment(scope)
        self.assertEqual(env["CARLINA_DEV_DERIVATIVE_RAM_CACHE_BYTES"], "0")
        self.assertEqual(env["CARLINA_DEV_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES"], "33554432")
        self.assertEqual(env["CARLINA_DEV_DERIVATIVE_RAM_CACHE_WARMING"], "false")
        compose_file = Path(__file__).resolve().parents[1] / "dev" / "compose.yaml"
        compose = compose_file.read_text()
        self.assertIn(
            "CARLINA_DERIVATIVE_RAM_CACHE_WARMING: "
            "${CARLINA_DEV_DERIVATIVE_RAM_CACHE_WARMING:-true}",
            compose,
        )

    def test_small_positive_capacity_caps_entry_size(self) -> None:
        scope = Scope(self.root, cache_bytes=1024)
        env = self.capture_compose_environment(scope)
        self.assertEqual(env["CARLINA_DEV_DERIVATIVE_RAM_CACHE_BYTES"], "1024")
        self.assertEqual(env["CARLINA_DEV_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES"], "1024")

    def test_omitted_cache_controls_leave_compose_defaults_unset(self) -> None:
        env = self.capture_compose_environment(Scope(self.root))
        self.assertNotIn("CARLINA_DEV_DERIVATIVE_RAM_CACHE_BYTES", env)
        self.assertNotIn("CARLINA_DEV_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES", env)
        self.assertNotIn("CARLINA_DEV_DERIVATIVE_RAM_CACHE_WARMING", env)

    def test_source_input_limits_reach_compose_and_apply_to_all_workers(self) -> None:
        poison = {
            "CARLINA_DEV_SOURCE_INPUT_OBJECT_LIMIT": "poison",
            "CARLINA_DEV_SOURCE_ORIGINAL_MAX_BYTES": "poison",
        }
        with patch.dict(os.environ, poison):
            explicit = self.capture_compose_environment(
                Scope(self.root, input_object_limit=128, input_max_bytes=64 * 1024**2)
            )
            omitted = self.capture_compose_environment(Scope(self.root))
        for key, value in {
            "CARLINA_DEV_SOURCE_INPUT_OBJECT_LIMIT": "128",
            "CARLINA_DEV_SOURCE_ORIGINAL_MAX_BYTES": "67108864",
        }.items():
            self.assertEqual(explicit[key], value)
            self.assertNotIn(key, omitted)
        compose = (Path(__file__).resolve().parents[1] / "dev" / "compose.yaml").read_text()
        for mapping in (
            "CARLINA_SOURCE_INPUT_OBJECT_LIMIT: ${CARLINA_DEV_SOURCE_INPUT_OBJECT_LIMIT:-16}",
            "CARLINA_SOURCE_ORIGINAL_MAX_BYTES: ${CARLINA_DEV_SOURCE_ORIGINAL_MAX_BYTES:-2147483648}",
        ):
            self.assertEqual(compose.count(mapping), 3)

    def test_source_input_limit_constructor_rejects_invalid_values_before_directories(self) -> None:
        invalid_values: list[tuple[str, Any]] = [
            ("input_object_limit", True),
            ("input_object_limit", "128"),
            ("input_object_limit", 0),
            ("input_object_limit", 257),
            ("input_max_bytes", False),
            ("input_max_bytes", "67108864"),
            ("input_max_bytes", 0),
            ("input_max_bytes", 1024**4 + 1),
        ]
        for name, value in invalid_values:
            with self.subTest(parameter=name, value=value):
                with self.assertRaises(DevError):
                    Scope(self.root, **{name: value})
                self.assertFalse((self.root / "var").exists())

    def assert_cli_rejected_before_scope_creation(self, arguments: list[str]) -> None:
        with (
            patch.object(sys, "argv", ["dev.py", *arguments]),
            patch("sys.stderr", new_callable=io.StringIO),
            patch("dev.Scope") as scope_class,
            self.assertRaises(SystemExit) as raised,
        ):
            main()
        self.assertEqual(raised.exception.code, 2)
        scope_class.assert_not_called()

    def test_cache_controls_are_rejected_for_non_up_commands(self) -> None:
        for arguments in (
            ["status", "--ram-cache-bytes", "0"],
            ["url", "--ram-warming"],
            ["stop", "--no-ram-warming"],
            ["status", "--input-object-limit", "128"],
            ["reset", "--input-max-bytes", "67108864"],
        ):
            with self.subTest(arguments=arguments):
                self.assert_cli_rejected_before_scope_creation(arguments)

    def test_source_input_limit_cli_rejects_out_of_range_values_before_scope_creation(self) -> None:
        for arguments in (
            ["up", "--input-object-limit", "0"],
            ["up", "--input-object-limit", "257"],
            ["up", "--input-max-bytes", "0"],
            ["up", "--input-max-bytes", str(1024**4 + 1)],
        ):
            with self.subTest(arguments=arguments):
                self.assert_cli_rejected_before_scope_creation(arguments)

    def test_cache_capacity_rejects_negative_and_over_four_gib(self) -> None:
        for capacity in ("-1", "4294967297"):
            with self.subTest(capacity=capacity):
                self.assert_cli_rejected_before_scope_creation(
                    ["up", "--ram-cache-bytes", capacity]
                )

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


if __name__ == "__main__":
    unittest.main()
