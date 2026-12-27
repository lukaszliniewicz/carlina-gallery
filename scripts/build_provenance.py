"""Read fail-closed source provenance from one exact local Git worktree."""

from __future__ import annotations

import argparse
import os
import re
import subprocess
from pathlib import Path

UNKNOWN_PROVENANCE = ("unknown", "unknown")
GIT_TIMEOUT_SECONDS = 5
_REVISION = re.compile(r"[0-9a-f]{40}(?:[0-9a-f]{24})?\n?")
_STATUS = re.compile(r"(?:[ MADRCUT]{2}|\?\?|!!) .+\n")


def read_source_provenance(root: Path) -> tuple[str, str]:
    """Return safe revision/state tokens, never infer clean after a failed read."""
    try:
        exact_root = root.resolve(strict=True)
        environment = {
            key: value for key, value in os.environ.items() if not key.startswith("GIT_")
        }

        def git(*arguments: str) -> str:
            result = subprocess.run(
                ["git", *arguments],
                cwd=exact_root,
                env=environment,
                stdin=subprocess.DEVNULL,
                capture_output=True,
                text=True,
                encoding="utf-8",
                timeout=GIT_TIMEOUT_SECONDS,
                check=False,
            )
            if result.returncode != 0 or not isinstance(result.stdout, str):
                raise ValueError("Git metadata is unavailable")
            return result.stdout

        top_level = git("rev-parse", "--show-toplevel").removesuffix("\n")
        if not top_level or "\x00" in top_level:
            return UNKNOWN_PROVENANCE
        git_root = Path(top_level)
        if not git_root.is_absolute() or git_root.resolve(strict=True) != exact_root:
            return UNKNOWN_PROVENANCE
        revision = git("rev-parse", "--verify", "HEAD")
        if _REVISION.fullmatch(revision) is None:
            return UNKNOWN_PROVENANCE
        status = git("status", "--porcelain=v1", "--untracked-files=all")
        if status:
            for entry in status.splitlines(keepends=True):
                if _STATUS.fullmatch(entry) is None or entry.startswith("   ") or "\x00" in entry:
                    return UNKNOWN_PROVENANCE
        return revision.removesuffix("\n"), "true" if status else "false"
    except (OSError, ValueError, RuntimeError, UnicodeError, subprocess.SubprocessError):
        return UNKNOWN_PROVENANCE


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path.cwd())
    parser.add_argument("--fields", action="store_true", help="Print revision and state tokens.")
    arguments = parser.parse_args()
    revision, modified = read_source_provenance(arguments.root)
    print(f"{revision} {modified}")


if __name__ == "__main__":
    main()
