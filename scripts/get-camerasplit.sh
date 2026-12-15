#!/usr/bin/env bash
set -euo pipefail

# CameraSplit One-Line Bare-Metal Linux Installer
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/BenSR/CameraSplit/main/scripts/get-camerasplit.sh | sudo bash
#
# Environment overrides:
#   CAMERASPLIT_VERSION=v1.1.0   Pin a specific release tag (default: latest)
#   CAMERASPLIT_CONFIG=/etc/camerasplit/camerasplit.yaml
#   NO_SETUP=1                   Install binary only without launching interactive setup wizard

REPO="BenSR/CameraSplit"
BIN_DEST="/usr/local/bin/camerasplit"
CFG_FILE="${CAMERASPLIT_CONFIG:-/etc/camerasplit/camerasplit.yaml}"
VERSION="${CAMERASPLIT_VERSION:-latest}"

if [[ $EUID -ne 0 ]]; then
  echo "This installer needs root privileges. Run with sudo:"
  echo "  curl -fsSL https://raw.githubusercontent.com/${REPO}/main/scripts/get-camerasplit.sh | sudo bash"
  exit 1
fi

ARCH_RAW="$(uname -m)"
case "${ARCH_RAW}" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "Unsupported CPU architecture: ${ARCH_RAW} (supported: x86_64, arm64)"
    exit 1
    ;;
esac

if ! command -v curl >/dev/null 2>&1; then
  echo "curl is required. Install it with: apt-get update && apt-get install -y curl"
  exit 1
fi

ASSET="camerasplit-linux-${ARCH}"
if [[ "${VERSION}" == "latest" ]]; then
  BASE_URL="https://github.com/${REPO}/releases/latest/download"
else
  BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

echo "================================================================"
echo "  CameraSplit Bare-Metal Linux Installer (${ARCH})"
echo "================================================================"
echo "Downloading ${ASSET} from ${REPO} (${VERSION})..."
curl -fL --progress-bar "${BASE_URL}/${ASSET}" -o "${TMP_DIR}/${ASSET}"

if curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt" 2>/dev/null; then
  if command -v sha256sum >/dev/null 2>&1; then
    echo "Verifying SHA-256 checksum..."
    (cd "${TMP_DIR}" && grep "  ${ASSET}$" checksums.txt | sha256sum -c -)
  fi
fi

install -m 0755 "${TMP_DIR}/${ASSET}" "${BIN_DEST}"
mkdir -p "$(dirname "${CFG_FILE}")"

echo ""
echo "Installed $("${BIN_DEST}" version) to ${BIN_DEST}"

if [[ "${NO_SETUP:-0}" == "1" ]]; then
  echo "NO_SETUP=1 set — skipping interactive setup."
  echo "Run \`sudo camerasplit setup --config ${CFG_FILE}\` whenever you're ready."
  exit 0
fi

# Reattach stdin to /dev/tty so interactive menus work seamlessly even when invoked via `curl ... | sudo bash`.
if [[ -r /dev/tty ]]; then
  echo ""
  echo "Launching interactive CameraSplit setup wizard..."
  "${BIN_DEST}" setup --config "${CFG_FILE}" </dev/tty
else
  echo ""
  echo "No interactive TTY detected. Complete setup by running:"
  echo "  sudo camerasplit setup --config ${CFG_FILE}"
fi
