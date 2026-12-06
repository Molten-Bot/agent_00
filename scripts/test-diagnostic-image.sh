#!/bin/sh
# Run against a local build of this checkout with AGENT_00_IMAGE=<image>.
set -eu
: "${AGENT_00_IMAGE:?set AGENT_00_IMAGE to the locally built image}"
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
mkdir "$root/config"
export AGENT_00_CONFIG_DIR="$root/config"
for pkg in internal/agentruntime cmd/harness; do
    CGO_ENABLED=0 GOOS=linux go test -c "./$pkg" -o "$root/check"
    docker compose run --no-deps --rm --pull never \
        -e AGENT00_DIAGNOSTIC_IMAGE_TEST=1 -e OPENAI_API_KEY= -e GITHUB_TOKEN= \
        -e HARNESS_COMMIT_SIGNING_PRIVATE_KEY= -e HARNESS_COMMIT_SIGNING_PASSPHRASE= \
        -e HARNESS_COMMIT_SIGNING_PRIVATE_KEY_FILE= \
        -v "$root/check:/tmp/check:ro" --entrypoint /tmp/check agent_00 \
        -test.run '^TestDiagnosticImage' -test.v
done
