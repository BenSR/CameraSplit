#!/usr/bin/env bash
set -euo pipefail

# CameraSplit Local Tarball / Source Installer (Bare-Metal Linux x86_64)
# Installs the native Go binary to /usr/local/bin/camerasplit and either installs
# a supplied config file or launches the interactive `camerasplit setup` wizard.

BIN_DEST="/usr/local/bin/camerasplit"
CFG_DIR="/etc/camerasplit"
CFG_FILE="${CFG_DIR}/camerasplit.yaml"
UNIT_FILE="/etc/systemd/system/camerasplit.service"

if [[ $EUID -ne 0 ]]; then
  echo "Please run as root: sudo ./scripts/install.sh [path/to/camerasplit.yaml]"
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
SRC_CFG="${1:-}"

if [[ -x "${REPO_ROOT}/bin/camerasplit" ]]; then
  echo "Installing prebuilt binary from ${REPO_ROOT}/bin/camerasplit -> ${BIN_DEST}"
  install -m 0755 "${REPO_ROOT}/bin/camerasplit" "${BIN_DEST}"
elif command -v go >/dev/null 2>&1; then
  echo "Building native Linux binary..."
  (cd "${REPO_ROOT}" && CGO_ENABLED=0 go build -ldflags="-s -w" -o "${BIN_DEST}" ./cmd/camerasplit)
  chmod 0755 "${BIN_DEST}"
else
  echo "Error: neither prebuilt bin/camerasplit nor Go toolchain found."
  exit 1
fi

mkdir -p "${CFG_DIR}"

# If user didn't pass an existing config file and none exists yet, launch the guided interactive wizard.
if [[ -z "${SRC_CFG}" && ! -f "${CFG_FILE}" && -r /dev/tty ]]; then
  echo "Launching interactive CameraSplit setup wizard..."
  exec "${BIN_DEST}" setup --config "${CFG_FILE}" </dev/tty
fi

if [[ -n "${SRC_CFG}" && -f "${SRC_CFG}" ]]; then
  echo "Installing config ${SRC_CFG} -> ${CFG_FILE}"
  install -m 0600 "${SRC_CFG}" "${CFG_FILE}"
elif [[ ! -f "${CFG_FILE}" ]]; then
  echo "Creating default 16-channel DS-7216HUHI-K2 config at ${CFG_FILE}"
  "${BIN_DEST}" init --out "${CFG_FILE}"
  chmod 0600 "${CFG_FILE}"
else
  echo "Keeping existing config at ${CFG_FILE}"
fi

echo "Validating configuration..."
"${BIN_DEST}" validate --config "${CFG_FILE}"

echo "Generating systemd service unit at ${UNIT_FILE}..."
"${BIN_DEST}" net systemd --binary "${BIN_DEST}" --config "${CFG_FILE}" > "${UNIT_FILE}"

systemctl daemon-reload
systemctl enable camerasplit.service

echo ""
echo "Installation complete!"
echo "  1. Reconfigure anytime : sudo camerasplit setup"
echo "  2. Start service       : sudo systemctl restart camerasplit"
echo "  3. View logs           : sudo journalctl -u camerasplit -f"
