#!/usr/bin/env bash
set -euo pipefail

version=$(buildkite-agent meta-data get github_release_version)
export AGENT_RELEASE_TAG="v$version"

# The release tag selects the binaries, not the publisher code.
umask 077
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
git clone --quiet --branch main --single-branch https://github.com/buildkite/nix.git "$scratch/nix"
cd "$scratch/nix"
scripts/propose-nix-release.sh
