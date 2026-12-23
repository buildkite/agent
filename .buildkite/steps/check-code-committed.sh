#!/usr/bin/env sh

set -euf

echo --- :go: Checking v3 toolchain compatibility
# Go 1.27 drops macOS 12 support. Allow patch updates within 1.26.
if ! grep -Eq '^go 1\.26(\.[0-9]+)?$' go.mod; then
  echo 'Keep v3 on Go 1.26 in go.mod. Check whether a dependency requires a newer Go version.'
  exit 1
fi

for image in .buildkite/Dockerfile-compile .buildkite/Dockerfile-e2e; do
  if ! grep -Eq '^FROM .*/golang:1\.26\.[0-9]+@sha256:' "$image"; then
    echo "Keep $image on Go 1.26 for macOS 12 support."
    exit 1
  fi
done

echo --- :go: Checking go mod tidyness
go mod tidy
if ! git diff --no-ext-diff --exit-code; then
  echo ^^^ +++
  echo "The go.mod or go.sum files are out of sync with the source code"
  echo "Please run \`go mod tidy\` locally, and commit the result."

  exit 1
fi

echo +++ :go: Checking go formatting

fumpt_out=$(go tool gofumpt -extra -l .)
if ! [ -z "${fumpt_out}" ]; then
  echo ^^^ +++
  echo "Files have not been formatted with gofumpt:"
  echo "${fumpt_out}"
  echo "Fix this by running \`gofumpt -extra -w .\` locally, and committing the result."

  exit 1
fi

echo --- :go: Generating code
go generate ./...
if ! git diff --no-ext-diff --exit-code; then
  echo ^^^ +++
  echo :x: Generated code was not commited.
  echo "Run"
  echo "  go generate ./..."
  echo "and make a commit."

  exit 1
fi

echo --- :go: Running assertzapper...
if ! lint_out="$(go tool assertzapper ./...)" ; then
  echo ^^^ +++
  echo "assertzapper found uses of an assert library:"
  echo ""
  echo "${lint_out}"
  echo "Run"
  echo "  go tool assertzapper -fix ./..."
  echo "then refine any changes it makes, and make a commit."
  exit 1
fi

echo +++ :go: Running golangci-lint...
if ! lint_out="$(golangci-lint run --color=always)" ; then
  echo ^^^ +++
  echo "golangci-lint found the following issues:"
  echo ""
  echo "${lint_out}"
  buildkite-agent annotate --style=warning <<EOF
golangci-lint found the following issues:

\`\`\`term
${lint_out}
\`\`\`
EOF
  exit 1
fi

echo +++ Everything is clean and tidy! 🎉
