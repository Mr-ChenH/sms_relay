#!/usr/bin/env bash
set -euo pipefail

LPAC_VERSION="v2.2.1"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL_DIR="${LPAC_INSTALL_DIR:-$ROOT/server/tools/lpac}"
TEMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TEMP_DIR"' EXIT

mkdir -p "$INSTALL_DIR"

case "$(uname -s):$(uname -m)" in
  Linux:x86_64|Linux:amd64)
    for command in curl sha256sum unzip; do
      if ! command -v "$command" >/dev/null 2>&1; then
        echo "Required command not found: $command" >&2
        exit 1
      fi
    done
    archive="lpac-linux-x86_64-without-lto.zip"
    checksum="5afdf0c3490e2d04cf4432375a296e68a6374c486c7bac1779ca75d4bb96b33b"
    url="https://github.com/estkme-group/lpac/releases/download/${LPAC_VERSION}/${archive}"
    curl --fail --location --show-error --silent --output "$TEMP_DIR/lpac.zip" "$url"
    printf '%s  %s\n' "$checksum" "$TEMP_DIR/lpac.zip" | sha256sum --check --status
    unzip -oq "$TEMP_DIR/lpac.zip" -d "$INSTALL_DIR"
    chmod 0755 "$INSTALL_DIR/lpac"
    ;;
  Linux:aarch64|Linux:arm64)
    for command in git cmake cc; do
      if ! command -v "$command" >/dev/null 2>&1; then
        echo "Required build tool for Linux arm64 not found: $command (install build-essential cmake libcurl4-openssl-dev git)" >&2
        exit 1
      fi
    done
    git clone --depth 1 --branch "${LPAC_VERSION}" https://github.com/estkme-group/lpac.git "$TEMP_DIR/lpac"
    cmake -S "$TEMP_DIR/lpac" -B "$TEMP_DIR/lpac/build" \
      -DCMAKE_BUILD_TYPE=MinSizeRel \
      -DLPAC_WITH_APDU_PCSC=OFF \
      -DLPAC_WITH_APDU_AT=OFF \
      -DLPAC_WITH_HTTP_CURL=ON
    cmake --build "$TEMP_DIR/lpac/build" --parallel --target lpac
    cp "$TEMP_DIR/lpac/build/output/lpac" "$INSTALL_DIR/lpac"
    chmod 0755 "$INSTALL_DIR/lpac"
    ;;
  *)
    echo "Unsupported platform: $(uname -s) $(uname -m). Use Docker or install lpac manually." >&2
    exit 1
    ;;
esac

printf 'Installed lpac %s at %s\n' "$LPAC_VERSION" "$INSTALL_DIR/lpac"
