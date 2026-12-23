#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
image="localhost/discorddotbridge:preview-${tmp##*.}"

cleanup() {
    rm -rf "$tmp"
    podman image rm --ignore "$image" >/dev/null
}
trap cleanup EXIT

# Supply the build stage locally so repeated previews use Go's build cache.
echo "Building the ARM64 preview..."
mkdir -p "$tmp/build/data" "$tmp/build/etc/ssl/certs"
cp /etc/ssl/certs/ca-certificates.crt "$tmp/build/etc/ssl/certs/"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$tmp/build/discorddotbridge" .
podman build --quiet --platform linux/arm64 --pull=never \
    --build-context "build=$tmp/build" -t "$image" .
podman save --quiet --format oci-archive -o "$tmp/image.tar" "$image"

echo "Uploading $image to Oracle..."
size=$(stat -c %s "$tmp/image.tar")
remote=$(printf '%q' "$(<scripts/preview-remote.sh)")

# Send heartbeats after the archive. On Ctrl+C, close stdin and wait for rollback.
(
    cat "$tmp/image.tar"
    trap 'exit 0' INT
    while kill -0 "$$" 2>/dev/null; do
        echo
        sleep 2
    done
) | (
    trap '' INT
    exec ssh -T -o ServerAliveInterval=5 -o ServerAliveCountMax=3 oracle \
        "bash -c $remote -- $image $size"
)
