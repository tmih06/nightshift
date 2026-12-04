#!/usr/bin/env bash
# Installs ompig-slim $VERSION with its release installer, which checks the
# release checksum, plus the ompig-nightshift-worker archive the same exact
# release publishes, verified against its published SHA-256. Nightshift's
# resident workers need the worker binary: it carries the pinned
# nightshift-worker@1 durable extension and the controller link, which plain
# ompig-slim no longer ships. A missing or corrupt worker archive fails the
# image build; there is no fallback to the retired built-in link.
set -euo pipefail
bin=${BIN_DIR:-/usr/local/bin}
curl -fsSL https://raw.githubusercontent.com/tmih06/ompig-slim/main/scripts/install.sh |
  OMPIG_SLIM_INSTALL_DIR="$bin" bash -s -- --version "v${VERSION}" --dir "$bin"

case "${TARGETARCH:-}" in
  amd64) arch=x64 ;;
  arm64) arch=arm64 ;;
  *) echo "ompig-slim: unsupported TARGETARCH '${TARGETARCH:-}'" >&2; exit 1 ;;
esac
base="https://github.com/tmih06/ompig-slim/releases/download/v${VERSION}"
archive="ompig-nightshift-worker-linux-${arch}.tar.gz"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
curl -fsSL "$base/$archive" -o "$work/$archive"
curl -fsSL "$base/$archive.sha256" -o "$work/$archive.sha256"
(cd "$work" && sha256sum -c "$archive.sha256")
mkdir -p "$bin"
tar -xzf "$work/$archive" -C "$bin" \
  --strip-components=1 --no-same-owner \
  ompig-nightshift-worker/ompig-nightshift-worker
chmod 755 "$bin/ompig-nightshift-worker"
