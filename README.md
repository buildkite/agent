# Bazel remote execution on Buildkite Hosted Agents

This preview runs one Bazel action and checks that it actually ran remotely. It does not report success for local execution or a cache hit. The preview command is not part of a released Buildkite Agent.

## Prerequisites

- A Linux Buildkite Hosted Agents queue with Bazel remote execution access and the hosted runtime CLI. Run directly on the agent, not inside a Docker plugin container.
- An **already-optimized** Linux worker image in that cluster's [internal container registry](https://buildkite.com/docs/agent/buildkite-hosted/internal-container-registry). Image optimization is not automatic in this preview. The worker needs `/bin/bash` and `cat` for this example.
- Bazel 8.5.1 (or Bazelisk to select that version), Bash, and `jq` on the job agent.
- A `buildkite-agent` binary built from the [preview branch](https://github.com/buildkite/agent/tree/quinn/hosted-bazel-rbe), on `PATH` or selected with `AGENT_BIN`. To build it, run `go build -o /absolute/path/to/buildkite-agent .` in a separate checkout of that branch with its required Go version.

## Run it

Set up a Buildkite pipeline to check out this branch on your hosted queue. In a command step, run `bash run.sh` if the step or pipeline `image` is the already-optimized, digest-pinned registry image. Otherwise run:

```sh
bash run.sh "$RBE_WORKER_IMAGE"
```

Set `RBE_WORKER_IMAGE` to the full `registry/repository@sha256:…` reference. Get the digest from the image push, for example `containerimage.digest` in the `docker buildx build --push --metadata-file` output. A tag or an image selected only as the queue default does not supply a pinned `BUILDKITE_IMAGE` value.

The script uses a fresh input, disables remote cache acceptance and local fallback, and checks the Bazel execution log for a non-cache-hit `Genrule` with runner `remote`. It prints a short confirmation only after comparing the downloaded output with the input. The generated configuration and raw logs stay in a temporary directory and are removed on exit. Do not print them or upload them as artifacts.
