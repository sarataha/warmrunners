#!/usr/bin/env bash
# Prepare the changelog and install docs for a release. Run before tagging,
# usually through `make release-prep VERSION=x.y.z`.
#
#   hack/release-docs.sh <version> [date]
#
# <version> is x.y.z (a leading "v" is dropped). [date] is YYYY-MM-DD and
# defaults to today (UTC).
#
# CHANGELOG.md: moves the [Unreleased] entries under "## [<version>] - <date>"
# and adds its compare link. Skipped if that heading already exists.
# Docs: rewrites the warmrunners version in install, upgrade and verify
# commands. Safe to run twice.
set -euo pipefail

version="${1:?usage: hack/release-docs.sh <version> [date]}"
version="${version#v}"
date="${2:-$(date -u +%F)}"
repo_url="https://github.com/sarataha/warmrunners"

if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "version must look like 1.2.3, got: $version" >&2
  exit 1
fi
if [[ ! "$date" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
  echo "date must look like 2026-12-31, got: $date" >&2
  exit 1
fi

# Refuse to move the docs backwards: the version must be at least the
# newest one in the changelog (equal when its entry was written by hand).
if ! V="$version" perl -ne '
  push @r, [$1, $2, $3] if /^## \[(\d+)\.(\d+)\.(\d+)\]/;
  END {
    my @v = split /\./, $ENV{V};
    for my $r (@r) { for (0..2) { last if $v[$_] > $r->[$_]; exit 1 if $v[$_] < $r->[$_] } }
  }
' CHANGELOG.md; then
  echo "version $version is older than a release already in CHANGELOG.md" >&2
  exit 1
fi

if grep -qF "## [$version]" CHANGELOG.md; then
  echo "CHANGELOG.md already has a $version entry; leaving it unchanged."
else
  # The [Unreleased] link compares the latest release with HEAD.
  prev=$(sed -n 's|^\[Unreleased\]: .*/compare/v\(.*\)\.\.\.HEAD$|\1|p' CHANGELOG.md)
  if [[ -z "$prev" ]]; then
    echo "CHANGELOG.md has no [Unreleased] compare link" >&2
    exit 1
  fi
  V="$version" D="$date" P="$prev" U="$repo_url" perl -0pi -e '
    s/^## \[Unreleased\]\n/## [Unreleased]\n\n## [$ENV{V}] - $ENV{D}\n/m or die "no [Unreleased] heading\n";
    s/^\[Unreleased\]: .*\n/[Unreleased]: $ENV{U}\/compare\/v$ENV{V}...HEAD\n[$ENV{V}]: $ENV{U}\/compare\/v$ENV{P}...v$ENV{V}\n/m;
  ' CHANGELOG.md
  echo "CHANGELOG.md: added $version ($date) after $prev."
fi

# Each pattern is tied to the warmrunners chart, image or release, so other
# versions in the docs and prose such as "added in v0.3.0" stay as they are.
V="$version" perl -0pi -e '
  s/(charts\/warmrunners \\\n\s+--version )\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/(chart: warmrunners\n\s+(?:version|targetRevision): ")\d+\.\d+\.\d+(")/${1}$ENV{V}${2}/g;
  s/(sarataha\/warmrunners\/releases\/download\/v)\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/(sarataha\/warmrunners\/v)\d+\.\d+\.\d+(\/examples)/${1}$ENV{V}${2}/g;
  s/(cd warmrunners\ngit checkout v)\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/(ghcr\.io\/sarataha\/warmrunners:v)\d+\.\d+\.\d+/${1}$ENV{V}/g;
  s/(ghcr\.io\/sarataha\/charts\/warmrunners:)\d+\.\d+\.\d+/${1}$ENV{V}/g;
' README.md docs/installation.md docs/security.md
