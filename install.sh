#!/usr/bin/env bash
# ==============================================================================
# RaspSMS Go Modem Agent — Standalone Edge Host Installer
# ==============================================================================
# Installs `rasp-sms-agent` and `sms-agent.service` on any Linux host
# (Raspberry Pi, mini PC, USB modem server) with zero Gammu, udev, Python,
# Node.js, Nginx, or PostgreSQL dependencies.
#
# Usage:
#   sudo ./install.sh \
#     --server=https://sms.example.com \
#     --enroll-token=agt_enroll_xxxxxxxxxxxxxxxx
#
# Optional flags:
#   --agent-id=<id>          Explicit agent_id (defaults to sanitized hostname)
#   --label=<label>          Human-friendly label
#   --agent-binary=<path>    Install a prebuilt binary instead of building Go
# ==============================================================================

set -euo pipefail

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
NC='\033[0m'

log_info()  { echo -e "${BLUE}[INFO]${NC} $*"; }
log_ok()    { echo -e "${GREEN}[OK]${NC} $*"; }
log_warn()  { echo -e "${YELLOW}[WARN]${NC} $*"; }
log_error() { echo -e "${RED}[ERROR]${NC} $*" >&2; }

if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
  log_error "This script must be run as root (use: sudo ./install.sh ...)"
  exit 1
fi

AGENT_SERVER="${AGENT_SERVER:-}"
AGENT_ENROLL_TOKEN="${AGENT_ENROLL_TOKEN:-}"
AGENT_ID="${AGENT_ID:-}"
AGENT_LABEL="${AGENT_LABEL:-}"
AGENT_BINARY="${AGENT_BINARY:-}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --server=*)        AGENT_SERVER="${1#*=}"; shift ;;
    --server)          AGENT_SERVER="${2:-}"; shift 2 ;;
    --enroll-token=*)  AGENT_ENROLL_TOKEN="${1#*=}"; shift ;;
    --enroll-token)    AGENT_ENROLL_TOKEN="${2:-}"; shift 2 ;;
    --agent-id=*)      AGENT_ID="${1#*=}"; shift ;;
    --agent-id)        AGENT_ID="${2:-}"; shift 2 ;;
    --label=*)         AGENT_LABEL="${1#*=}"; shift ;;
    --label)           AGENT_LABEL="${2:-}"; shift 2 ;;
    --agent-binary=*)  AGENT_BINARY="${1#*=}"; shift ;;
    --agent-binary)    AGENT_BINARY="${2:-}"; shift 2 ;;
    -h|--help)
      sed -n '2,18p' "${BASH_SOURCE[0]}"
      exit 0
      ;;
    *)
      log_error "Unknown argument: $1"
      exit 1
      ;;
  esac
done

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
AGENT_ENV_DIR="/etc/sms-agent"
AGENT_ENV_FILE="${AGENT_ENV_DIR}/env"
AGENT_BIN_DEST="/usr/local/bin/rasp-sms-agent"
GO_VERSION="${GO_VERSION:-1.27.5}"

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y --no-install-recommends ca-certificates curl usbutils

# Remove legacy udev rules & gammu-smsd units if upgrading from an older host
if [[ -f /etc/udev/rules.d/99-sim800.rules ]]; then
  log_info "Removing legacy /etc/udev/rules.d/99-sim800.rules..."
  rm -f /etc/udev/rules.d/99-sim800.rules
  udevadm control --reload-rules 2>/dev/null || true
fi
for unit in $(systemctl list-units --full --all --plain --no-legend "gammu-smsd*" 2>/dev/null | awk '{print $1}'); do
  systemctl stop "${unit}" 2>/dev/null || true
  systemctl disable "${unit}" 2>/dev/null || true
done

ensure_go() {
  export PATH="/usr/local/go/bin:${PATH}"
  if command -v go >/dev/null 2>&1; then
    log_ok "Using existing $(go version)."
    return
  fi
  local machine go_arch url
  machine="$(uname -m)"
  case "${machine}" in
    x86_64|amd64)   go_arch="amd64" ;;
    aarch64|arm64)  go_arch="arm64" ;;
    armv7l|armv6l)  go_arch="armv6l" ;;
    *)
      log_error "Unsupported CPU architecture '${machine}'. Supply --agent-binary=/path/to/rasp-sms-agent."
      exit 1
      ;;
  esac
  url="https://go.dev/dl/go${GO_VERSION}.linux-${go_arch}.tar.gz"
  log_info "Downloading Go ${GO_VERSION} (${go_arch}) from ${url}..."
  curl -fsSL "${url}" -o /tmp/go.tar.gz
  rm -rf /usr/local/go
  tar -C /usr/local -xzf /tmp/go.tar.gz
  rm -f /tmp/go.tar.gz
  log_ok "Installed $(/usr/local/go/bin/go version)."
}

if [[ -n "${AGENT_BINARY}" && -f "${AGENT_BINARY}" ]]; then
  log_info "Installing prebuilt binary from ${AGENT_BINARY}..."
  install -m 0755 "${AGENT_BINARY}" "${AGENT_BIN_DEST}"
else
  ensure_go
  log_info "Building production static rasp-sms-agent binary from ${REPO_ROOT}..."
  pushd "${REPO_ROOT}" >/dev/null
  BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  BUILD_COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
  CGO_ENABLED=0 go build -trimpath -tags=netgo,osusergo -buildvcs=false -pgo=auto \
    -ldflags="-s -w -X github.com/antonatosn/rasp-sms-agent/internal/config.Commit=${BUILD_COMMIT} -X github.com/antonatosn/rasp-sms-agent/internal/config.BuildDate=${BUILD_DATE}" \
    -o "${AGENT_BIN_DEST}" ./cmd/rasp-sms-agent
  popd >/dev/null
  chmod 0755 "${AGENT_BIN_DEST}"
fi
log_ok "Installed ${AGENT_BIN_DEST}."

if ! id -u smsagent >/dev/null 2>&1; then
  useradd --system --gid dialout --home-dir /var/lib/rasp-sms-agent --shell /usr/sbin/nologin smsagent
else
  usermod -aG dialout smsagent
fi

mkdir -p "${AGENT_ENV_DIR}" /var/lib/rasp-sms-agent
chown smsagent:dialout /var/lib/rasp-sms-agent
chmod 700 /var/lib/rasp-sms-agent

if [[ ! -f "${AGENT_ENV_FILE}" || -n "${AGENT_SERVER}" || -n "${AGENT_ENROLL_TOKEN}" ]]; then
  log_info "Writing ${AGENT_ENV_FILE}..."
  {
    echo "AGENT_SERVER=${AGENT_SERVER}"
    if [[ -n "${AGENT_ENROLL_TOKEN}" ]]; then
      echo "AGENT_ENROLL_TOKEN=${AGENT_ENROLL_TOKEN}"
    fi
    if [[ -n "${AGENT_ID}" ]]; then
      echo "AGENT_ID=${AGENT_ID}"
    fi
    if [[ -n "${AGENT_LABEL}" ]]; then
      echo "AGENT_LABEL=${AGENT_LABEL}"
    fi
  } > "${AGENT_ENV_FILE}"
else
  log_info "Preserving existing ${AGENT_ENV_FILE}."
fi

chown root:dialout "${AGENT_ENV_DIR}" "${AGENT_ENV_FILE}"
chmod 750 "${AGENT_ENV_DIR}"
chmod 640 "${AGENT_ENV_FILE}"

cp "${REPO_ROOT}/deploy/sms-agent.service" /etc/systemd/system/sms-agent.service
systemctl daemon-reload
systemctl enable sms-agent.service

if [[ -n "${AGENT_SERVER}" ]]; then
  systemctl restart sms-agent.service
else
  log_warn "AGENT_SERVER not set yet. Edit ${AGENT_ENV_FILE} and run: sudo systemctl start sms-agent.service"
fi

AGENT_STATUS="$(systemctl is-active sms-agent.service || true)"
echo ""
echo -e "${GREEN}======================================================================${NC}"
echo -e "${GREEN} RaspSMS Go Modem Agent Installation Complete!${NC}"
echo -e "${GREEN}======================================================================${NC}"
echo -e "  Binary  : ${AGENT_BIN_DEST}"
echo -e "  Config  : ${AGENT_ENV_FILE}"
echo -e "  Service : ${AGENT_STATUS} (sms-agent.service)"
echo -e "  Logs    : journalctl -u sms-agent.service -f"
echo -e "${GREEN}======================================================================${NC}"
