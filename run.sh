#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "$0")"
umask 077
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"; rm -f -- .rbe-nonce' EXIT

if [[ $# -gt 1 ]]; then
    echo 'Usage: bash run.sh [worker-image@sha256:digest]' >&2
    exit 2
fi
image=()
if [[ $# == 1 ]]; then
    image=(--image "$1")
fi

"${AGENT_BIN:-buildkite-agent}" bazel setup --bazelrc "$scratch/.buildkite.bazelrc" "${image[@]}"
cat /proc/sys/kernel/random/uuid > .rbe-nonce

if ! "${BAZEL_BIN:-bazel}" --nosystem_rc --nohome_rc --noworkspace_rc \
    --bazelrc="$scratch/.buildkite.bazelrc" build //:demo --lockfile_mode=off \
    --spawn_strategy=remote --noremote_local_fallback --noremote_accept_cached \
    --remote_download_outputs=all \
    --execution_log_json_file="$scratch/execution.json" >"$scratch/bazel.log" 2>&1; then
    echo 'Bazel failed before remote execution could be verified; raw output was suppressed because it can contain credentials.' >&2
    exit 1
fi

if ! jq -es 'any(.[]; .mnemonic == "Genrule" and .runner == "remote" and (.cacheHit != true))' \
    "$scratch/execution.json" >/dev/null 2>&1; then
    echo 'Bazel built the target but did not record a remotely executed Genrule.' >&2
    exit 1
fi
cmp -s .rbe-nonce bazel-bin/demo.txt
echo 'Verified: Bazel ran the Genrule remotely, without a cache hit, and returned the expected output.'
