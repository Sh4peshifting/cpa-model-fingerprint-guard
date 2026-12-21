"""Prepare a stable dubias SDK update against the current published tag."""
import json
from pathlib import Path
import re
import subprocess
import sys

MODULE = "github.com/Ikaleio/dubias/sdk/go"
LEGACY = "github.com/Ikaleio/lm-detector/sdk/go"
VERSION = re.compile(r"(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")


def run(*args):
    return subprocess.check_output(args, text=True).strip()


def numbers(version):
    match = VERSION.fullmatch(version)
    if not match:
        raise ValueError(f"Expected a stable numeric version, got {version!r}")
    return tuple(map(int, match.groups()))


def pin(mod, module):
    return next((line.split()[1] for line in mod.splitlines()
                 if line.split()[:1] == [module]), None)


def candidate(current, published, latest):
    # Never downgrade a pin or silently accept a pseudo-version or prerelease.
    if not all(v and v.startswith("v") for v in (current, latest)):
        raise ValueError("Missing SDK version")
    target = max(current, latest, key=lambda v: numbers(v[1:]))
    previous = pin(published, MODULE)
    if previous:
        if numbers(previous[1:]) > numbers(target[1:]):
            raise ValueError("Published SDK is newer than the candidate")
        if previous == target:
            return None
    elif not pin(published, LEGACY):
        raise ValueError("Published go.mod has no recognized SDK")
    return target


def prepare():
    version = Path("VERSION").read_text().strip()
    major, minor, patch = numbers(version)
    mod = Path("go.mod").read_text()
    current = pin(mod, MODULE)
    published = run("git", "show", f"refs/tags/v{version}:go.mod")
    latest = run("go", "list", "-m", "-f", "{{.Version}}", MODULE + "@latest")
    target = candidate(current, published, latest)
    print(f"SDK pinned: {current}, latest: {latest}", file=sys.stderr)
    if not target:
        return
    if current != target:
        run("go", "mod", "edit", f"-require={MODULE}@{target}")
        run("go", "mod", "tidy")
        expected = mod.replace(f"{MODULE} {current}", f"{MODULE} {target}")
        if Path("go.mod").read_text() != expected:
            raise ValueError("SDK requires other module changes. Review manually.")
    selected = json.loads(run("go", "list", "-m", "-json", MODULE))
    if selected["Version"] != target or "Replace" in selected:
        raise ValueError("Resolved SDK does not match the target")
    Path("VERSION").write_text(f"{major}.{minor}.{patch + 1}\n")
    print(target)


if __name__ == "__main__":
    prepare()
