#!/usr/bin/env python3
"""Own one disposable local Carlina Compose project; never load personal .env."""

from __future__ import annotations

import argparse
import fcntl
import hashlib
import http.cookiejar
import json
import os
import secrets
import socket
import stat
import subprocess
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

from build_provenance import read_source_provenance

ROOT = Path(__file__).resolve().parents[1]
MEDIA_BIN = "/opt/carlina-media-stack/prefix/vips-8.18.5-jxl-0.12.0-libraw-0.22.2-tiff-deepzoom-raw-exif-v1-header-v1-render-v1/bin/"
USERNAME = "dev.admin"
MAX_RAM_CACHE_BYTES = 4 * 1024**3
DEFAULT_RAM_CACHE_MAX_ENTRY_BYTES = 32 * 1024**2
MAX_SOURCE_INPUT_OBJECT_LIMIT = 256
MAX_SOURCE_ORIGINAL_MAX_BYTES = 1024**4


class DevError(Exception):
    """A safe operator-facing failure."""


def parse_ram_cache_bytes(value: str) -> int:
    try:
        parsed = int(value)
    except ValueError:
        raise argparse.ArgumentTypeError("must be an integer") from None
    if not 0 <= parsed <= MAX_RAM_CACHE_BYTES:
        raise argparse.ArgumentTypeError("must be between 0 and 4294967296")
    return parsed


def parse_input_object_limit(value: str) -> int:
    try:
        parsed = int(value)
    except ValueError:
        raise argparse.ArgumentTypeError("must be an integer") from None
    if not 1 <= parsed <= MAX_SOURCE_INPUT_OBJECT_LIMIT:
        raise argparse.ArgumentTypeError(f"must be between 1 and {MAX_SOURCE_INPUT_OBJECT_LIMIT}")
    return parsed


def parse_input_max_bytes(value: str) -> int:
    try:
        parsed = int(value)
    except ValueError:
        raise argparse.ArgumentTypeError("must be an integer") from None
    if not 1 <= parsed <= MAX_SOURCE_ORIGINAL_MAX_BYTES:
        raise argparse.ArgumentTypeError(f"must be between 1 and {MAX_SOURCE_ORIGINAL_MAX_BYTES}")
    return parsed


def clean_environment() -> dict[str, str]:
    environment = {
        k: v for k, v in os.environ.items() if not k.startswith(("CARLINA_", "COMPOSE_", "DOCKER_"))
    }
    # This Linux harness deliberately uses the local Engine socket. A remote
    # context must never receive a checkout's reset or read-only bind mounts.
    environment["DOCKER_HOST"] = "unix:///var/run/docker.sock"
    return environment


def private_write(path: Path, data: bytes) -> None:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, "wb") as stream:
        stream.write(data)


def read_private(path: Path) -> bytes:
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise DevError("Development secret must be an owned private regular file.")
        data = stream.read(4097)
        if len(data) > 4096:
            raise DevError("Development secret exceeds its size limit.")
        return data


class Scope:
    def __init__(
        self,
        root: Path = ROOT,
        port: int | None = None,
        *,
        cache_bytes: int | None = None,
        warming: bool | None = None,
        input_object_limit: int | None = None,
        input_max_bytes: int | None = None,
    ) -> None:
        if cache_bytes is not None and (
            isinstance(cache_bytes, bool)
            or not isinstance(cache_bytes, int)
            or not 0 <= cache_bytes <= MAX_RAM_CACHE_BYTES
        ):
            raise DevError("RAM cache bytes must be between 0 and 4294967296.")
        if warming is not None and not isinstance(warming, bool):
            raise DevError("RAM warming must be true or false.")
        if input_object_limit is not None and (
            isinstance(input_object_limit, bool)
            or not isinstance(input_object_limit, int)
            or not 1 <= input_object_limit <= MAX_SOURCE_INPUT_OBJECT_LIMIT
        ):
            raise DevError(
                f"Source input object limit must be between 1 and {MAX_SOURCE_INPUT_OBJECT_LIMIT}."
            )
        if input_max_bytes is not None and (
            isinstance(input_max_bytes, bool)
            or not isinstance(input_max_bytes, int)
            or not 1 <= input_max_bytes <= MAX_SOURCE_ORIGINAL_MAX_BYTES
        ):
            raise DevError(
                f"Source original max bytes must be between 1 and {MAX_SOURCE_ORIGINAL_MAX_BYTES}."
            )
        self.root = root.resolve()
        self.directory = self.root / "var" / "dev"
        self.project = "carlina-dev-" + hashlib.sha256(str(self.root).encode()).hexdigest()[:12]
        self.requested_port = port
        self.port = 8088 if port is None else port
        if not 1024 <= self.port <= 65535:
            raise DevError("Port must be between 1024 and 65535.")
        for path in (self.root / "var", self.directory):
            if path.is_symlink():
                raise DevError("Development state directory must not be a symlink.")
        self.marker = self.directory / "owner.json"
        self.env = clean_environment()
        self.env.update(CARLINA_DEV_UID=str(os.getuid()), CARLINA_DEV_GID=str(os.getgid()))
        if cache_bytes is not None:
            self.env["CARLINA_DEV_DERIVATIVE_RAM_CACHE_BYTES"] = str(cache_bytes)
            max_entry_bytes = (
                min(cache_bytes, DEFAULT_RAM_CACHE_MAX_ENTRY_BYTES)
                if cache_bytes > 0
                else DEFAULT_RAM_CACHE_MAX_ENTRY_BYTES
            )
            self.env["CARLINA_DEV_DERIVATIVE_RAM_CACHE_MAX_ENTRY_BYTES"] = str(max_entry_bytes)
        if warming is not None:
            self.env["CARLINA_DEV_DERIVATIVE_RAM_CACHE_WARMING"] = str(warming).lower()
        if input_object_limit is not None:
            self.env["CARLINA_DEV_SOURCE_INPUT_OBJECT_LIMIT"] = str(input_object_limit)
        if input_max_bytes is not None:
            self.env["CARLINA_DEV_SOURCE_ORIGINAL_MAX_BYTES"] = str(input_max_bytes)

    def run(
        self,
        args: list[str],
        *,
        label: str,
        timeout: int = 300,
        capture: bool = False,
        extra_env: dict[str, str] | None = None,
    ) -> str:
        env = self.env | (extra_env or {})
        started = time.monotonic()
        # Keep piped SSH/script input caller-owned; child commands are noninteractive.
        if capture:
            result = subprocess.run(
                args,
                cwd=self.root,
                env=env,
                stdin=subprocess.DEVNULL,
                capture_output=True,
                text=True,
                timeout=timeout,
                check=False,
            )
            if result.returncode:
                raise DevError(
                    f"{label} failed (exit {result.returncode}); no private output printed."
                )
            if len(result.stdout) > 1024 * 1024:
                raise DevError(f"{label} returned too much data.")
            return result.stdout
        log = self.directory / "logs" / f"{label}.log"
        with log.open("w") as output:
            result = subprocess.run(
                args,
                cwd=self.root,
                env=env,
                stdin=subprocess.DEVNULL,
                stdout=output,
                stderr=subprocess.STDOUT,
                text=True,
                timeout=timeout,
                check=False,
            )
        elapsed = time.monotonic() - started
        print(f"{label}: {elapsed:.1f}s, exit {result.returncode}", flush=True)
        if result.returncode:
            raise DevError(f"{label} failed; inspect local log {log}.")
        return ""

    def compose(
        self,
        *args: str,
        label: str = "compose",
        timeout: int = 300,
        capture: bool = False,
    ) -> str:
        self.env["CARLINA_DEV_PORT"] = str(self.port)
        return self.run(
            [
                "docker",
                "compose",
                "--env-file",
                "/dev/null",
                "--project-name",
                self.project,
                "--file",
                str(self.root / "dev" / "compose.yaml"),
                *args,
            ],
            label=label,
            timeout=timeout,
            capture=capture,
        )

    def initialize(self, create: bool = False) -> None:
        is_new = False
        if self.marker.exists() or self.marker.is_symlink():
            data = json.loads(read_private(self.marker))
            if data != {
                "version": 1,
                "root": str(self.root),
                "project": self.project,
                "uid": os.getuid(),
                "port": data.get("port"),
            }:
                raise DevError("Development ownership marker does not match this checkout/user.")
            self.port = int(data["port"])
            if self.requested_port is not None and self.requested_port != self.port:
                raise DevError(
                    "This checkout already owns a different port; --port applies only to initial setup."
                )
            if not 1024 <= self.port <= 65535:
                raise DevError("Invalid port in development ownership marker.")
        elif create:
            if self.directory.exists() and any(self.directory.iterdir()):
                raise DevError("Unowned var/dev is nonempty; inspect it before creating a scope.")
            # A missing marker must never adopt an existing project or volume.
            for command in (["docker", "ps", "-aq"], ["docker", "volume", "ls", "-q"]):
                result = subprocess.run(
                    command + ["--filter", f"label=com.docker.compose.project={self.project}"],
                    capture_output=True,
                    text=True,
                    check=True,
                    env=self.env,
                )
                if result.stdout.strip():
                    raise DevError(
                        "Existing Compose resources have no matching local ownership marker."
                    )
            self.directory.mkdir(mode=0o700, parents=True, exist_ok=True)
            is_new = True
            private_write(
                self.marker,
                json.dumps(
                    {
                        "version": 1,
                        "root": str(self.root),
                        "project": self.project,
                        "uid": os.getuid(),
                        "port": self.port,
                    }
                ).encode(),
            )
        else:
            raise DevError("Environment not initialized; run make dev-up.")
        for name in ("bin", "logs", "secrets", "fixtures"):
            path = self.directory / name
            if path.is_symlink():
                raise DevError("Development child directory must not be a symlink.")
            path.mkdir(mode=0o700, exist_ok=True)
        if is_new:
            private_write(self.directory / "secrets" / "credential.key", secrets.token_bytes(32))
            private_write(
                self.directory / "secrets" / "admin.password",
                (secrets.token_urlsafe(30) + "\n").encode(),
            )
        for name in ("credential.key", "admin.password"):
            read_private(self.directory / "secrets" / name)

    def verify_resources(self, *, for_reset: bool = False) -> None:
        ids = self.run(
            [
                "docker",
                "ps",
                "-aq",
                "--filter",
                f"label=com.docker.compose.project={self.project}",
            ],
            label="scope-containers",
            capture=True,
        ).split()
        if ids:
            resources = json.loads(
                self.run(["docker", "inspect", *ids], label="scope-inspect", capture=True)
            )
            expected = str(self.root / "dev" / "compose.yaml")
            for item in resources:
                labels = item["Config"]["Labels"]
                if labels.get("com.docker.compose.project.config_files") != expected:
                    raise DevError("A project container belongs to a different Compose file.")
        for name in ("state", "database"):
            # Compose owns names under the exact checkout-derived project.
            result = subprocess.run(
                [
                    "docker",
                    "volume",
                    "ls",
                    "-q",
                    "--filter",
                    f"name=^{self.project}_{name}$",
                ],
                capture_output=True,
                text=True,
                check=True,
                env=self.env,
            )
            if result.stdout.strip():
                volumes = json.loads(
                    self.run(
                        ["docker", "volume", "inspect", self.project + "_" + name],
                        label="scope-volume",
                        capture=True,
                    )
                )
                if volumes[0].get("Labels", {}).get("com.docker.compose.project") != self.project:
                    raise DevError("A named volume does not belong to this development project.")
                if for_reset and (
                    volumes[0].get("Driver") != "local"
                    or volumes[0].get("Options") not in (None, {})
                ):
                    raise DevError(
                        "Reset cannot erase externally backed storage; stop this scope and use explicit backing cleanup."
                    )

    def cli(self, *args: str, capture: bool = True, timeout: int = 360) -> str:
        return self.compose(
            "run",
            "--rm",
            "--no-deps",
            "-T",
            "api",
            *args,
            label="galleryd-" + "-".join(args[:2]),
            capture=capture,
            timeout=timeout,
        )

    def build_application(self) -> None:
        provenance = read_source_provenance(self.root)
        revision, source_modified = provenance
        if not (self.root / "web/node_modules").is_dir():
            self.run(["npm", "--prefix", "web", "ci"], label="web-install", timeout=600)
        self.run(["npm", "--prefix", "web", "run", "build"], label="web-build", timeout=300)
        target = self.directory / "bin" / "galleryd.next"
        self.run(
            [
                "go",
                "build",
                "-buildvcs=false",
                "-trimpath",
                "-ldflags",
                f"-X main.commit={revision} -X main.sourceModified={source_modified}",
                "-o",
                str(target),
                "./cmd/galleryd",
            ],
            label="go-build",
            timeout=600,
            extra_env={"CGO_ENABLED": "0"},
        )
        if read_source_provenance(self.root) != provenance:
            try:
                target.unlink(missing_ok=True)
            except OSError:
                raise DevError(
                    "Development source provenance changed; pending build cleanup failed."
                ) from None
            raise DevError(
                "Development source provenance changed during build; executable was not replaced."
            )
        target.replace(self.directory / "bin" / "galleryd")

    def verify_native_headers(self) -> None:
        image = self.project + "-media:local"
        probes = (
            ("--version", "vips-8.18.5"),
            ("--inspection-contract", "libvips-inspection-header-v1"),
            ("--image-facts-contract", "libvips-image-facts-v1"),
            ("--jpeg-crop-render-contract", "libvips-jpeg-crop-render-v1"),
        )
        try:
            for flag, expected in probes:
                output = self.run(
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
                        image,
                        flag,
                    ],
                    label="native-header-" + flag.removeprefix("--"),
                    timeout=30,
                    capture=True,
                )
                if output.strip() != expected:
                    raise DevError("Native header output did not match the current contract.")
        except (DevError, OSError, subprocess.SubprocessError):
            raise DevError(
                "Current native media image is incompatible; rebuild it without --skip-images."
            ) from None

    def up(self, skip_images: bool = False) -> None:
        self.initialize(create=True)
        self.verify_resources()
        if not skip_images:
            self.compose("build", "db", "api", label="images-build", timeout=2400)
        self.verify_native_headers()
        self.compose("--profile", "media", "stop", "api", "media", "source", label="app-stop")
        self.build_application()
        self.compose("up", "-d", "--wait", "db", label="database-up", timeout=120)
        self.compose("run", "--rm", "-T", "state-init", label="state-init")
        self.cli("migrate", capture=False)
        self.cli("doctor", "database", capture=False)
        exists = self.compose(
            "exec",
            "-T",
            "db",
            "psql",
            "-U",
            "carlina",
            "-d",
            "carlina_dev",
            "-At",
            "-c",
            "SELECT count(*) FROM carlina.users WHERE username='dev.admin'",
            label="admin-exists",
            capture=True,
        ).strip()
        if exists == "0":
            self.cli(
                "admin",
                "bootstrap",
                "--username",
                USERNAME,
                "--display-name",
                "Development Administrator",
                "--password-file",
                "/run/carlina-dev/admin.password",
                capture=False,
            )
        self.compose(
            "up",
            "-d",
            "--no-deps",
            "--force-recreate",
            "--wait",
            "api",
            label="api-up",
            timeout=120,
        )
        client = Client(self)
        session = client.login()
        actor = str(session["user"]["id"])
        status = json.loads(self.cli("media-runtime", "status", "--json"))
        if status["state"] != "active":
            print(
                "Validating the actual pinned media runtime before activation…",
                flush=True,
            )
            validation_started = time.monotonic()
            profile = json.loads(
                self.cli(
                    "media-runtime",
                    "stage",
                    "--actor-user-id",
                    actor,
                    "--maximum-active-media-jobs",
                    "4",
                    "--maximum-native-threads-per-job",
                    "1",
                    "--json",
                )
            )
            validation = json.loads(
                self.cli(
                    "media-runtime",
                    "validate",
                    "--actor-user-id",
                    actor,
                    "--profile-id",
                    profile["profile_id"],
                    "--vips-command",
                    MEDIA_BIN + "carlina-vips",
                    "--libraw-capabilities-command",
                    MEDIA_BIN + "carlina-libraw-capabilities",
                    "--json",
                )
            )
            if validation["status"] != "ok":
                raise DevError("Actual media release validation did not succeed.")
            print(
                f"media-release-validation: {time.monotonic() - validation_started:.1f}s, qualified",
                flush=True,
            )
            self.cli(
                "media-runtime",
                "activate",
                "--actor-user-id",
                actor,
                "--profile-id",
                profile["profile_id"],
                "--validation-id",
                str(validation["validation_id"]),
                "--expected-generation",
                str(status.get("activation_generation", 0)),
                capture=False,
            )
        self.compose(
            "--profile",
            "media",
            "up",
            "-d",
            "--no-deps",
            "--force-recreate",
            "media",
            "source",
            label="media-up",
        )
        client.logout()
        print(
            f"Development application: http://127.0.0.1:{self.port}\n"
            f"Test username: {USERNAME}; password stays in var/dev/secrets/admin.password."
        )


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(
        self, req: Any, fp: Any, code: int, msg: str, headers: Any, newurl: str
    ) -> None:
        raise DevError("Development HTTP requests must not redirect.")


class Client:
    def __init__(self, scope: Scope) -> None:
        running = scope.compose(
            "ps",
            "--status",
            "running",
            "--services",
            label="verify-api-running",
            capture=True,
        ).split()
        if "api" not in running:
            raise DevError("The owned development API is not running.")
        mapping = scope.compose(
            "port", "api", str(scope.port), label="verify-api-port", capture=True
        ).strip()
        if mapping != f"127.0.0.1:{scope.port}":
            raise DevError("The owned API is not published on the expected loopback port.")
        self.scope = scope
        self.base = "http://" + mapping
        self.csrf = ""
        self.opener = urllib.request.build_opener(
            urllib.request.ProxyHandler({}),
            NoRedirect(),
            urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()),
        )

    def request(
        self,
        path: str,
        payload: dict[str, Any] | bytes | None = None,
        headers: dict[str, str] | None = None,
        raw: bool = False,
    ) -> Any:
        if not path.startswith("/api/") or ".." in path or "://" in path:
            raise DevError("Only local application API paths are allowed.")
        data = (
            payload
            if isinstance(payload, bytes)
            else (None if payload is None else json.dumps(payload).encode())
        )
        request = urllib.request.Request(
            self.base + path,
            data=data,
            headers={
                "Accept": "application/json",
                "Content-Type": "application/json",
                "Origin": self.base,
                "Sec-Fetch-Site": "same-origin",
                "X-CSRF-Token": self.csrf,
                **(headers or {}),
            },
        )
        try:
            with self.opener.open(request, timeout=30) as response:
                body = response.read(4 * 1024 * 1024 + 1)
                if len(body) > 4 * 1024 * 1024:
                    raise DevError("API response exceeds the smoke-test bound.")
                return body if raw else (json.loads(body) if body else None)
        except urllib.error.HTTPError as error:
            raise DevError(f"Development API request failed: HTTP {error.code}.") from None

    def login(self) -> Any:
        password = (
            read_private(self.scope.directory / "secrets" / "admin.password").decode().strip()
        )
        result = self.request("/api/v1/auth/login", {"username": USERNAME, "password": password})
        if not result.get("authenticated") or result.get("user", {}).get("username") != USERNAME:
            raise DevError("Development login did not authenticate the generated test account.")
        self.csrf = result["csrf_token"]
        return result

    def logout(self) -> None:
        self.request("/api/v1/auth/logout", {})
        self.csrf = ""


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["up", "status", "url", "stop", "reset"])
    parser.add_argument(
        "--port", type=int, help="loopback port chosen on first creation (default 8088)"
    )
    parser.add_argument(
        "--skip-images", action="store_true", help="use already-built container images"
    )
    parser.add_argument(
        "--ram-cache-bytes",
        type=parse_ram_cache_bytes,
        help="API derivative RAM cache capacity in bytes (0 to 4294967296)",
    )
    parser.add_argument(
        "--ram-warming",
        action=argparse.BooleanOptionalAction,
        default=None,
        help="enable or disable API derivative RAM cache warming",
    )
    parser.add_argument(
        "--input-object-limit",
        type=parse_input_object_limit,
        help="maximum source input objects (1 to 256)",
    )
    parser.add_argument(
        "--input-max-bytes",
        type=parse_input_max_bytes,
        help="maximum source original size in bytes (1 to 1099511627776)",
    )
    parser.add_argument(
        "--yes",
        action="store_true",
        help="confirm destruction of this disposable database/media",
    )
    args = parser.parse_args()
    if args.action != "up" and (
        args.ram_cache_bytes is not None
        or args.ram_warming is not None
        or args.input_object_limit is not None
        or args.input_max_bytes is not None
    ):
        parser.error(
            "--ram-cache-bytes, --ram-warming, --input-object-limit, and "
            "--input-max-bytes are only valid with up"
        )
    try:
        scope = Scope(
            port=args.port,
            cache_bytes=args.ram_cache_bytes,
            warming=args.ram_warming,
            input_object_limit=args.input_object_limit,
            input_max_bytes=args.input_max_bytes,
        )
        if args.action == "up" and not scope.marker.exists():
            with socket.socket() as listener:
                try:
                    listener.bind(("127.0.0.1", scope.port))
                except OSError:
                    raise DevError(
                        "Loopback port is occupied; choose a free port with --port before setup."
                    ) from None
        scope.initialize(create=args.action == "up")
        lock_fd = os.open(
            scope.directory / "operation.lock",
            os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW,
            0o600,
        )
        # The descriptor remains open until this command exits. A competing up/reset
        # must not stop services or remove volumes while another operation runs.
        try:
            fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            os.close(lock_fd)
            raise DevError("Another development lifecycle operation is running.") from None
        if args.action == "up":
            scope.up(args.skip_images)
            return
        scope.initialize()
        scope.verify_resources(for_reset=args.action == "reset")
        if args.action == "status":
            print(scope.compose("--profile", "media", "ps", "--all", capture=True))
        elif args.action == "url":
            print(Client(scope).base)
        elif args.action == "stop":
            scope.compose("--profile", "media", "stop", label="stop")
        elif args.action == "reset":
            if not args.yes:
                raise DevError(
                    "Reset removes only this project database and generated media. Repeat with --yes."
                )
            scope.compose("--profile", "media", "down", "--volumes", label="reset")
            print(
                "Removed this project database/generated-media volumes; no in-place recovery. Secrets/builds retained."
            )
            scope.up(args.skip_images)
    except (DevError, OSError, ValueError, subprocess.SubprocessError) as error:
        # Exceptions must not include HTTP bodies, credentials or subprocess output.
        message = str(error) if isinstance(error, DevError) else type(error).__name__
        parser.exit(1, f"dev: {message}\n")


if __name__ == "__main__":
    main()
