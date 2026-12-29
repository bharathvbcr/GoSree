#!/usr/bin/env python3
"""Resolve the target Go release candidate (or latest stable fallback) from go.dev/dl."""

from __future__ import annotations

import argparse
import json
import re
import sys
import urllib.request

DEFAULT_URL = "https://go.dev/dl/?mode=json&include=all"
VERSION_RE = re.compile(r"^go(\d+)\.(\d+)(?:\.(\d+))?(?:-?rc\.?(\d+))?$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")


def parse_version(raw: str) -> tuple[tuple[int, int, int], int | None, str] | None:
    """Parse a go.dev version string into (base_tuple, rc_num_or_none, normalized_semver)."""
    match = VERSION_RE.match(raw.strip())
    if not match:
        return None
    major = int(match.group(1))
    minor = int(match.group(2))
    patch = int(match.group(3)) if match.group(3) is not None else 0
    rc_num = int(match.group(4)) if match.group(4) is not None else None
    normalized = f"{major}.{minor}.{patch}"
    if rc_num is not None:
        normalized = f"{normalized}-rc.{rc_num}"
    return (major, minor, patch), rc_num, normalized


def select_release(releases: list[dict]) -> tuple[dict, str]:
    """Select the highest upcoming RC newer than the highest stable release, or fall back to latest stable."""
    if not isinstance(releases, list) or not releases:
        raise ValueError("release feed must be a non-empty JSON array")

    stables: list[tuple[tuple[int, int, int], str, dict]] = []
    rcs: list[tuple[tuple[int, int, int], int, str, dict]] = []

    for entry in releases:
        if not isinstance(entry, dict):
            continue
        raw_version = entry.get("version")
        if not isinstance(raw_version, str):
            continue
        parsed = parse_version(raw_version)
        if parsed is None:
            continue
        base, rc_num, normalized = parsed
        if rc_num is not None:
            rcs.append((base, rc_num, normalized, entry))
        elif entry.get("stable", True):
            stables.append((base, normalized, entry))

    highest_stable_base = max((s[0] for s in stables), default=None)
    upcoming_rcs = [
        rc for rc in rcs
        if highest_stable_base is None or rc[0] > highest_stable_base
    ]

    if upcoming_rcs:
        _, _, normalized, chosen = max(upcoming_rcs, key=lambda item: (item[0], item[1]))
        return chosen, normalized

    if stables:
        _, normalized, chosen = max(stables, key=lambda item: item[0])
        return chosen, normalized

    raise ValueError("no valid Go RC or stable release found in feed")


def extract_linux_archive(release: dict, arch: str) -> tuple[str, str]:
    """Extract and validate the linux/<arch> archive filename and SHA-256 digest."""
    files = release.get("files")
    if not isinstance(files, list):
        raise ValueError(f"release {release.get('version')!r} has no files list")

    filename_re = re.compile(rf"^go[0-9A-Za-z._-]+\.linux-{re.escape(arch)}\.tar\.gz$")
    for f in files:
        if not isinstance(f, dict):
            continue
        if f.get("os") == "linux" and f.get("arch") == arch and f.get("kind") == "archive":
            filename = str(f.get("filename", "")).strip()
            sha256 = str(f.get("sha256", "")).strip().lower()
            if not filename_re.match(filename):
                raise ValueError(f"unexpected linux/{arch} archive filename: {filename!r}")
            if not SHA256_RE.match(sha256):
                raise ValueError(f"invalid sha256 digest for {filename!r}: {sha256!r}")
            return filename, sha256

    raise ValueError(f"release {release.get('version')!r} has no linux/{arch} archive")


def load_feed(url: str, input_path: str | None) -> list[dict]:
    if input_path is not None:
        if input_path == "-":
            return json.load(sys.stdin)
        with open(input_path, encoding="utf-8") as fh:
            return json.load(fh)

    req = urllib.request.Request(
        url,
        headers={"User-Agent": "gosree-ci-resolve-go-rc/1"},
    )
    with urllib.request.urlopen(req, timeout=30) as resp:
        return json.load(resp)


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", default=DEFAULT_URL, help="Go download JSON feed URL")
    parser.add_argument("--input", dest="input_path", default=None, help="Local JSON file (or '-' for stdin)")
    args = parser.parse_args(argv)

    try:
        releases = load_feed(args.url, args.input_path)
        release, normalized_version = select_release(releases)
        amd64_filename, amd64_sha256 = extract_linux_archive(release, "amd64")
        arm64_filename, arm64_sha256 = extract_linux_archive(release, "arm64")
    except Exception as exc:  # noqa: BLE001
        print(f"resolve_go_rc.py: {exc}", file=sys.stderr)
        return 1

    print(f"go_rc_version={normalized_version}")
    print(f"go_rc_linux_amd64_file={amd64_filename}")
    print(f"go_rc_linux_amd64_sha256={amd64_sha256}")
    print(f"go_rc_linux_arm64_file={arm64_filename}")
    print(f"go_rc_linux_arm64_sha256={arm64_sha256}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
