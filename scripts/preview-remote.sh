#!/usr/bin/env bash
set -euo pipefail
export SUPPRESS_BOLTDB_WARNING=1

image=$1
size=$2
service=discorddotbridge
dropins="$XDG_RUNTIME_DIR/containers/systemd/$service.container.d"
override="$dropins/preview.conf"

exec 9>"$XDG_RUNTIME_DIR/$service-preview.lock"
if ! flock -n 9; then
    echo "Another preview is running." >&2
    exit 1
fi

restart_bridge() {
    systemctl --user daemon-reload
    systemctl --user restart "$service"
    for ((attempt = 0; attempt < 30; attempt++)); do
        if curl -fs --max-time 2 http://127.0.0.1:8787/.well-known/oauth-protected-resource/mcp >/dev/null; then
            return
        fi
        if ! systemctl --user is-active --quiet "$service"; then
            break
        fi
        sleep 1
    done
    echo "The bridge didn't start. Check journalctl --user -u $service." >&2
    return 1
}

cleanup() {
    trap '' HUP INT TERM PIPE
    if [[ -n ${logs:-} ]]; then
        kill "$logs" 2>/dev/null || true
    fi
    if [[ -f $override ]]; then
        rm "$override"
        echo "Restoring production..." || true
        restart_bridge
        echo "Production is back." || true
    fi
    podman image rm --ignore "$image" >/dev/null
}

systemctl --user is-active --quiet "$service"
mkdir -p "$dropins"
trap cleanup EXIT
trap 'exit 1' HUP TERM INT
head -c "$size" | podman load --quiet
podman image exists "$image"
read -r -t 10

cat > "$override" <<UNIT
[Container]
Image=$image
Pull=never
AutoUpdate=

[Service]
Restart=no
UNIT
restart_bridge
if [[ $(podman inspect --format '{{.ImageName}}' "$service") != "$image" ]]; then
    echo "Quadlet didn't start the preview image." >&2
    exit 1
fi

echo "Preview is live. Press Ctrl+C to restore production."
podman logs -f "$service" 9>&- &
logs=$!
while read -r -t 10; do
    if ! kill -0 "$logs" 2>/dev/null; then
        echo "Preview stopped." >&2
        exit 1
    fi
done
