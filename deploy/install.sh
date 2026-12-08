#!/usr/bin/env bash
# Install or upgrade tabbysync on Linux with systemd.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/Skimige/tabby-sync-server/main/deploy/install.sh | sudo bash
#
# Optional environment variables:
#   VERSION=v1.0.0                     Pin a specific release tag (default: latest)
#   REPO=Skimige/tabby-sync-server     Override GitHub repository
#   GITHUB_URL=https://github.com      Override GitHub base URL (e.g., mirror)
#   VERIFY_ATTESTATION=1               Require gh build provenance verification

set -euo pipefail

REPO="${REPO:-Skimige/tabby-sync-server}"
GITHUB_URL="${GITHUB_URL:-https://github.com}"
GITHUB_URL="${GITHUB_URL%/}"
VERSION="${VERSION:-}"
VERIFY_ATTESTATION="${VERIFY_ATTESTATION:-0}"

INSTALL_DIR="/opt/tabbysync"
DATA_DIR="${INSTALL_DIR}/data"
CONFIG_DIR="/etc/tabbysync"
ENV_FILE="${CONFIG_DIR}/tabbysync.env"
SERVICE_FILE="/etc/systemd/system/tabbysync.service"
SERVICE_USER="tabbysync"

if [[ $EUID -ne 0 ]]; then
  echo "error: run this script as root (e.g., with sudo)" >&2
  exit 1
fi

for cmd in curl tar sha256sum awk install systemctl; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "error: required command not found: $cmd" >&2
    exit 1
  fi
done

case "$(uname -s)" in
  Linux) ;;
  *)
    echo "error: this installer only supports Linux" >&2
    exit 1
    ;;
esac

case "$(uname -m)" in
  x86_64|amd64)  ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "error: unsupported architecture: $(uname -m)" >&2
    exit 1
    ;;
esac

if [[ -z "$VERSION" ]]; then
  VERSION="$(curl -fsSL -o /dev/null -w '%{url_effective}' "${GITHUB_URL}/${REPO}/releases/latest")"
  VERSION="${VERSION##*/}"
  if [[ -z "$VERSION" || "$VERSION" == "latest" || "$VERSION" == "releases" ]]; then
    echo "error: failed to resolve latest release tag from ${GITHUB_URL}/${REPO}" >&2
    exit 1
  fi
fi

ARCHIVE="tabbysync_${VERSION}_linux_${ARCH}.tar.gz"
BASE_URL="${GITHUB_URL}/${REPO}/releases/download/${VERSION}"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Downloading ${ARCHIVE} (${VERSION})..."
curl -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMPDIR}/${ARCHIVE}"
curl -fsSL "${BASE_URL}/SHA256SUMS.txt" -o "${TMPDIR}/SHA256SUMS.txt"

echo "Verifying SHA-256 checksum..."
(
  cd "$TMPDIR"
  awk -v f="${ARCHIVE}" '$2 == f { print; found = 1 } END { exit !found }' SHA256SUMS.txt > expected.sha256
  sha256sum -c expected.sha256
)

if [[ "$VERIFY_ATTESTATION" == "1" ]]; then
  if ! command -v gh >/dev/null 2>&1; then
    echo "error: VERIFY_ATTESTATION=1 requires the GitHub CLI (gh)" >&2
    exit 1
  fi
  echo "Verifying build provenance attestation..."
  gh attestation verify "${TMPDIR}/${ARCHIVE}" --repo "$REPO"
fi

mkdir -p "${TMPDIR}/extract"
tar -xzf "${TMPDIR}/${ARCHIVE}" -C "${TMPDIR}/extract"

id -u "$SERVICE_USER" >/dev/null 2>&1 || \
  useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$SERVICE_USER"

install -d -o root -g root -m 0755 "$INSTALL_DIR"
install -d -o "$SERVICE_USER" -g "$SERVICE_USER" -m 0700 "$DATA_DIR"
install -d -o root -g "$SERVICE_USER" -m 0750 "$CONFIG_DIR"

was_active=0
if systemctl is-active --quiet tabbysync.service; then
  was_active=1
fi

install -o root -g root -m 0755 "${TMPDIR}/extract/tabbysync" "${INSTALL_DIR}/tabbysync"
install -o root -g root -m 0644 "${TMPDIR}/extract/deploy/tabbysync.service" "$SERVICE_FILE"

created_env=0
if [[ ! -f "$ENV_FILE" ]]; then
  install -o root -g "$SERVICE_USER" -m 0640 "${TMPDIR}/extract/.env.example" "$ENV_FILE"
  created_env=1
fi

systemctl daemon-reload

if [[ "$was_active" == "1" ]]; then
  systemctl restart tabbysync.service
  echo "Upgraded tabbysync to ${VERSION} and restarted tabbysync.service."
else
  echo "Installed tabbysync ${VERSION}."
  echo
  echo "Next steps:"
  if [[ "$created_env" == "1" ]]; then
    echo "  1. Review ${ENV_FILE} (created from .env.example)"
  else
    echo "  1. Review existing ${ENV_FILE}"
  fi
  echo "  2. Create a user and save the printed sync token:"
  echo "     sudo -u ${SERVICE_USER} ${INSTALL_DIR}/tabbysync user add <name> -db ${DATA_DIR}/tabbysync.db"
  echo "  3. Enable and start the service:"
  echo "     sudo systemctl enable --now tabbysync.service"
fi
