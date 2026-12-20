#!/usr/bin/env bash
# Update the changelog and install docs for a published release.
#
#   hack/release-docs.sh <version> [date]
#
# <version> has no leading "v" (0.5.2). [date] defaults to today (UTC).
#
# CHANGELOG.md: moves the [Unreleased] entries under a new "## [<version>] - <date>"
# heading and adds its compare link. Skipped if that heading already exists.
# Docs: rewrites the versions in install, upgrade and verify commands.
# Safe to run twice.
set -euo pipefail

version="${1:?usage: hack/release-docs.sh <version> [date]}"
version="${version#v}"
date="${2:-$(date -u +%F)}"
repo_url="https://github.com/sarataha/warmrunners"

if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "version must look like 1.2.3, got: $version" >&2
  exit 1
fi

if grep -qF "## [$version]" CHANGELOG.md; then
  echo "CHANGELOG.md already has a $version entry; leaving it unchanged."
else
  # The [Unreleased] link compares the previous release with HEAD.
  prev=$(sed -n 's|^\[Unreleased\]: .*/compare/v\(.*\)\.\.\.HEAD$|\1|p' CHANGELOG.md)
  if [[ -z "$prev" ]]; then
    echo "CHANGELOG.md has no [Unreleased] compare link" >&2
    exit 1
  fi
  V="$version" D="$date" P="$prev" U="$repo_url" perl -0pi -e '
    s/^## \[Unreleased\]\n/## [Unreleased]\n\n## [$ENV{V}] - $ENV{D}\n/m or die "no [Unreleased] heading\n";
    s/^\[Unreleased\]: .*\n/[Unreleased]: $ENV{U}\/compare\/v$ENV{V}...HEAD\n[$ENV{V}]: $ENV{U}\/compare\/v$ENV{P}...v$ENV{V}\n/m;
  ' CHANGELOG.md
  echo "CHANGELOG.md: added $version ($date), previous v$prev."
fi

# Only the version inside each command changes; prose such as
# "added in v0.3.0" is left alone.
V="$version" perl -pi -e '
  s/(--version )\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/(releases\/download\/v)\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/(warmrunners\/v)\d+\.\d+\.\d+(\/examples)/${1}$ENV{V}${2}/g;
  s/(git checkout v)\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/(ghcr\.io\/sarataha\/warmrunners:v)\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/(ghcr\.io\/sarataha\/charts\/warmrunners:)\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/((?:version|targetRevision): ")\d+\.\d+\.\d+(")/${1}$ENV{V}${2}/g;
' README.md docs/installation.md docs/security.md
