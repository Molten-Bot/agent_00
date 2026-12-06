#!/bin/sh
# Run from the build context, after compiling the harness.
set -eu
dest=$1
mkdir -p "$dest"
{
    find cmd internal -type f -name '*.go' ! -name '*_test.go'
    printf '%s\n' go.mod go.sum Dockerfile docker-compose.yml docker/entrypoint.sh docker/with-config.sh docker/diagnostic-source.sh
} | LC_ALL=C sort > "$dest/files"
while IFS= read -r path; do
    install -D -m 0444 "$path" "$dest/$path"
done < "$dest/files"
cd "$dest"
xargs -d '\n' sha256sum < files > SHA256SUMS
sha256sum SHA256SUMS > DIGEST
chmod -R a-w .
