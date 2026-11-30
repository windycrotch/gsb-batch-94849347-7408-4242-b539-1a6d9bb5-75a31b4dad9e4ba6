#!/usr/bin/env python3
"""Validate release branches and calculate mutable tags without publishing."""

import argparse
import json
import re
import sys
from pathlib import Path


VERSION = re.compile(
    r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-(alpha|beta|rc)\.([1-9][0-9]*))?"
)


def parse_version(value):
    match = VERSION.fullmatch(value)
    if match is None:
        raise ValueError("Use vMAJOR.MINOR.PATCH or a numbered alpha, beta, or rc release")
    return tuple(map(int, match.group(1, 2, 3))), match.group(4) is not None


def published_stable_versions(releases):
    versions = []
    for release in releases:
        if release.get("draft") or release.get("prerelease"):
            continue
        try:
            number, preview = parse_version(release["tag_name"])
        except ValueError:
            continue  # Historical tags outside the naming policy.
        if not preview:
            versions.append(number)
    return versions


def latest_published(releases):
    versions = published_stable_versions(releases)
    if not versions:
        raise ValueError("No published stable release")
    return "v" + ".".join(map(str, max(versions)))


def plan(version, ref, line, releases, promote=False):
    number, prerelease = parse_version(version)
    if line != f"{number[0]}.{number[1]}":
        raise ValueError("Release version must match RELEASE_LINE")
    if ref not in ("refs/heads/main", f"refs/heads/release/{line}"):
        raise ValueError("Publish only from main or the matching maintenance branch")
    if prerelease and ref != "refs/heads/main":
        raise ValueError("Prereleases are published from main")
    if prerelease and promote:
        raise ValueError("A prerelease cannot become latest")

    if any(not r.get("draft") and r["tag_name"] == version for r in releases):
        raise ValueError("Published versions are immutable")
    stable = published_stable_versions(releases)
    newest = not prerelease and (not stable or number > max(stable))
    if not prerelease:
        if any(old[:2] == number[:2] and old >= number for old in stable):
            raise ValueError("A stable release must advance its minor release line")
        if promote and not newest:
            raise ValueError("Cannot move latest back to an older stable version")
    return {
        "version": version,
        "prerelease": prerelease,
        "native_apps": line == "1.1" and (not prerelease or "-beta." in version),
        "minor_tag": "" if prerelease else line,
        "promote_latest": newest,
    }


def verify_source(version, root):
    # The release label must agree with the executable and the embedded UI.
    for name, pattern in (
        ("cmd/antennarr/main.go", r'slog.Info\("tuner starting", "version", "([^"]+)"'),
        ("internal/admin/index.html", r'<footer class="build-footer">([^ ]+) '),
        ("Dockerfile", r'^ARG VERSION=(\S+)$'),
    ):
        matches = re.findall(pattern, (root / name).read_text(), re.MULTILINE)
        if matches != [version]:
            raise ValueError(f"Update {name} to {version} before releasing")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("version", help="Version to publish, or 'latest' to find the highest published stable tag")
    parser.add_argument("ref", nargs="?", help="Branch ref for a new release")
    parser.add_argument("--promote-latest", action="store_true")
    args = parser.parse_args()
    # The workflow supplies release metadata on stdin; paths always belong to
    # this checkout rather than caller-selected files or directories.
    root = Path(__file__).resolve().parent.parent
    pages = json.load(sys.stdin)
    releases = [release for page in pages for release in page]
    try:
        if args.version == "latest" and args.ref is None and not args.promote_latest:
            print(latest_published(releases))
            return
        if not args.ref:
            parser.error("A branch ref is required to publish a new release")
        result = plan(args.version, args.ref, (root / "RELEASE_LINE").read_text().strip(), releases, args.promote_latest)
        verify_source(args.version, root)
    except ValueError as error:
        parser.error(str(error))
    print(json.dumps(result))


if __name__ == "__main__":
    main()
