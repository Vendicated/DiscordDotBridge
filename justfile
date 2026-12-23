default:
    @just --list

# Update production from GHCR
update:
    ssh oracle podman auto-update

# Run the working tree on Oracle until you press Ctrl+C
[continue]
preview:
    @scripts/preview.sh
