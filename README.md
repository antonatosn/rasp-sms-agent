# RaspSMS Agent (`rasp-sms-agent`)

[![Build & Test](https://img.shields.io/github/actions/workflow/status/antonatosn/rasp-sms-agent/ci.yml?branch=main&label=build%20%26%20test&logo=githubactions&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/actions/workflows/ci.yml)
[![Release Build](https://img.shields.io/github/actions/workflow/status/antonatosn/rasp-sms-agent/release.yml?label=release%20build&logo=githubactions&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/actions/workflows/release.yml)
[![Linux amd64](https://img.shields.io/badge/build-linux%2Famd64-blue?logo=linux&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/releases/latest)
[![Linux arm64](https://img.shields.io/badge/build-linux%2Farm64-blue?logo=raspberrypi&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/releases/latest)
[![Linux armv7](https://img.shields.io/badge/build-linux%2Farmv7-blue?logo=raspberrypi&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/releases/latest)
[![Linux armv6](https://img.shields.io/badge/build-linux%2Farmv6-blue?logo=raspberrypi&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/releases/latest)
[![Windows amd64](https://img.shields.io/badge/build-windows%2Famd64-blue?logo=windows&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/releases/latest)
[![Debian Packages](https://img.shields.io/badge/packages-.deb-A81D33?logo=debian&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/releases/latest)
[![Static Build](https://img.shields.io/badge/CGO__ENABLED-0%20(static)-00ADD8?logo=go&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/actions/workflows/ci.yml)
[![SLSA Attested](https://img.shields.io/badge/SLSA-attested%20builds-brightgreen?logo=github&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/attestations)

[![CodeQL](https://img.shields.io/github/actions/workflow/status/antonatosn/rasp-sms-agent/codeql.yml?branch=main&label=CodeQL&logo=github&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/actions/workflows/codeql.yml)
[![Security Scan](https://img.shields.io/github/actions/workflow/status/antonatosn/rasp-sms-agent/security.yml?branch=main&label=security%20scan&logo=githubactions&logoColor=white)](https://github.com/antonatosn/rasp-sms-agent/actions/workflows/security.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/antonatosn/rasp-sms-agent/badge)](https://scorecard.dev/viewer/?uri=github.com/antonatosn/rasp-sms-agent)
[![Go Report Card](https://goreportcard.com/badge/github.com/antonatosn/rasp-sms-agent)](https://goreportcard.com/report/github.com/antonatosn/rasp-sms-agent)
[![Coverage](https://img.shields.io/badge/coverage-%3E80%25%20enforced-brightgreen)](https://github.com/antonatosn/rasp-sms-agent/actions/workflows/ci.yml)

[![Latest Release](https://img.shields.io/github/v/release/antonatosn/rasp-sms-agent?sort=semver&logo=github)](https://github.com/antonatosn/rasp-sms-agent/releases/latest)
[![Downloads](https://img.shields.io/github/downloads/antonatosn/rasp-sms-agent/total?logo=github)](https://github.com/antonatosn/rasp-sms-agent/releases)
[![Go Version](https://img.shields.io/github/go-mod/go-version/antonatosn/rasp-sms-agent?logo=go)](https://github.com/antonatosn/rasp-sms-agent/blob/main/go.mod)
[![Stars](https://img.shields.io/github/stars/antonatosn/rasp-sms-agent?logo=github)](https://github.com/antonatosn/rasp-sms-agent/stargazers)
[![Issues](https://img.shields.io/github/issues/antonatosn/rasp-sms-agent?logo=github)](https://github.com/antonatosn/rasp-sms-agent/issues)
[![Last Commit](https://img.shields.io/github/last-commit/antonatosn/rasp-sms-agent?logo=github)](https://github.com/antonatosn/rasp-sms-agent/commits/main)
[![License: MIT](https://img.shields.io/github/license/antonatosn/rasp-sms-agent)](LICENSE)

A lightweight, single-binary Go daemon that connects USB GSM/LTE modems on a Linux host (such as a Raspberry Pi or mini PC) to a central **[RaspSMS](https://github.com/antonatosn/rasp-sms-backend)** server.

The agent runs directly on the machine with the physical modems attached, handles all serial AT communication and 3GPP SMS PDU encoding/decoding locally, and connects **outbound** to your RaspSMS backend over WebSocket (with automatic HTTP fallback). No inbound ports, port forwarding, or VPN are required on the edge host.

---

## How It Works

```mermaid
flowchart LR
    subgraph Edge["Edge Host (Raspberry Pi / Linux)"]
        M1["USB Modem 1 (/dev/ttyUSB0)"]
        M2["USB Modem 2 (/dev/ttyUSB1)"]
        M3["USB Modem 3 (/dev/ttyACM0)"]
        Agent["rasp-sms-agent (AT / PDU / Hotplug / SIM Queue)"]
        M1 <-->|"Serial AT + flock"| Agent
        M2 <-->|"Serial AT + flock"| Agent
        M3 <-->|"Serial AT + flock"| Agent
    end

    subgraph Server["RaspSMS Backend (Cloud or Local)"]
        API["REST & WebSocket API (/api/agents/*)"]
        DB[("PostgreSQL")]
        UI["RaspSMS Web Console"]
        API <--> DB
        UI <--> API
    end

    Agent -->|"Outbound WSS / HTTPS (Telemetry, SMS, Delivery Reports)"| API
    API -->|"Commands (Send SMS, USSD, Raw AT, Flush, Reset)"| Agent
```

1. **Enrollment**: On first startup, the agent registers with the RaspSMS server using a short-lived enrollment token (`agt_enroll_...`), receives a dedicated agent API key (`agt_...`), and saves it to `/var/lib/rasp-sms-agent/credentials.json` (`0600`). Subsequent restarts authenticate automatically without the token.
2. **Modem Discovery & Hotplug**: The agent continuously scans serial ports matching `--device-globs` (`/dev/ttyUSB*`, `/dev/ttyACM*`), reads USB metadata from `/sys/class/tty`, acquires an exclusive file lock (`flock`) on each port, auto-detects the baud rate, and identifies every modem by its SIM `IMSI` (falling back to `IMEI` if no SIM is ready). Multi-interface USB modems that expose several `/dev/ttyUSB*` ports are automatically deduplicated.
3. **Reliable SMS Delivery (SIM-Backed Durability)**: Incoming SMS messages and carrier delivery reports stay stored on the SIM card until the central server confirms database persistence with an `event_ack`. Only after acknowledgment does the agent delete the SIM slot (`AT+CMGD`), preventing message loss during internet outages or reboots.
4. **Resilient Outbound Transport**: Maintains an outbound WebSocket connection (`/api/agents/ws`) with exponential reconnect backoff. If WebSockets are blocked by a proxy or firewall, the agent automatically falls back to HTTP heartbeats (`/api/agents/heartbeat`) and event uploads (`/api/agents/events`).

### Zero-Loss Inbound SMS Flow

```mermaid
sequenceDiagram
    participant SIM as USB Modem / SIM Storage
    participant Agent as rasp-sms-agent
    participant Server as RaspSMS Backend

    SIM-->>Agent: +CMTI alert (or periodic AT+CMGL=4 poll)
    Agent->>SIM: AT+CMGL=4 (read PDU slots)
    SIM-->>Agent: Raw SMS-DELIVER PDUs
    Agent->>Agent: Decode GSM-7 / UCS-2 & reassemble multipart UDH
    Agent->>Server: sms_received (deterministic event_id)
    Server->>Server: Persist message to PostgreSQL
    Server-->>Agent: event_ack (ok: true)
    Agent->>SIM: AT+CMGD=<slot> (delete only after ACK)
```

---

## Features

- **Native 3GPP SMS PDU Engine**: Full support for GSM-7 (including extended characters such as `€`, `^`, `{`, `}`), UCS-2 (Unicode / non-Latin scripts / emoji), concatenated multipart SMS splitting and crash-safe reassembly, alphanumeric sender IDs, and carrier delivery reports (`+CDS` / Status Report).
- **Live RF & SIM Telemetry**: Reports signal strength (`CSQ` / dBm / %), network registration status, operator name, `IMSI`, `IMEI`, `ICCID`, `MSISDN`, and SIM storage usage.
- **Remote Modem Control**: Execute outbound SMS, interactive USSD (`AT+CUSD`), diagnostic raw AT commands, SIM storage flush (`AT+CMGD`), soft/hard modem resets (`ATZ` / `AT+CFUN=1,1`), and manual USB hotplug rescans from the central server.
- **Incoming Call Handling**: Captures caller ID (`+CLIP`) on incoming voice rings, reports the call event to the server, and automatically hangs up (`ATH`) so the modem stays free for SMS traffic.
- **Zero Runtime Dependencies**: Compiles to a single static binary (`CGO_ENABLED=0`) for Linux `amd64`, `arm64`, `armv7`, and `armv6`.

---

## Supported Hardware & Platforms

- **Modems**: Standard AT-command GSM / 3G / 4G USB serial modems exposing `/dev/ttyUSB*` or `/dev/ttyACM*` on Linux, or `COM*` ports on Windows (for example SIM800C/SIM800L USB dongles, Quectel EC25/EG25, Huawei serial-mode sticks, and Wavecom modems).
- **Edge Hosts**:
  - **Linux (Primary Production Target)**: `arm64` (Raspberry Pi 3/4/5 64-bit OS), `armv7` (Raspberry Pi 32-bit OS), `armv6` (Raspberry Pi Zero / Pi 1), and `amd64` (x86_64 servers/mini PCs) — available as `.deb` packages, `.tar.gz` bundles, and standalone static binaries with `systemd` `sd_notify` watchdog integration.
  - **Windows (`windows/amd64`)**: Zero-CGo static `.exe` with automatic `COM*` serial port discovery and `C:\ProgramData\rasp-sms-agent` default credential storage. Runs directly from PowerShell/Terminal or under a Windows service wrapper (e.g. NSSM / WinSW).

---

## Quick Start

### Prerequisites

- A running **[RaspSMS Backend](https://github.com/antonatosn/rasp-sms-backend)** reachable over HTTP(S) from the host running this agent.
- An **enrollment token** (`agt_enroll_...`) created in the RaspSMS web console under **System → Go Agents → Enroll agent** (or via the backend enrollment API).

### Option 1: Install from a Prebuilt Release (`.deb` or `.tar.gz`)

**Debian / Ubuntu / Raspberry Pi OS (`.deb`):**

```bash
VERSION="1.1.0"
DEB_ARCH="arm64" # amd64, arm64, armhf (Pi 32-bit), or armel (Pi Zero/1)

curl -fsSLO "https://github.com/antonatosn/rasp-sms-agent/releases/download/v${VERSION}/rasp-sms-agent_${VERSION}_${DEB_ARCH}.deb"
sudo apt-get install -y "./rasp-sms-agent_${VERSION}_${DEB_ARCH}.deb"

sudo cp /etc/sms-agent/env.example /etc/sms-agent/env
sudo nano /etc/sms-agent/env   # set AGENT_SERVER and AGENT_ENROLL_TOKEN
sudo systemctl restart sms-agent.service
```

**Generic Linux (`.tar.gz` + checksum & SLSA attestation verification):**

Download the archive for your architecture from **[GitHub Releases](https://github.com/antonatosn/rasp-sms-agent/releases/latest)** (`linux_arm64`, `linux_armv7`, `linux_armv6`, or `linux_amd64`), verify its checksum and SLSA build provenance, and run the bundled installer:

```bash
# Example for 64-bit Raspberry Pi / ARM64 Linux (replace v1.1.0 with the latest release tag)
VERSION="v1.1.0"
ARCH="arm64"

curl -fsSLO "https://github.com/antonatosn/rasp-sms-agent/releases/download/${VERSION}/rasp-sms-agent_${VERSION}_linux_${ARCH}.tar.gz"
curl -fsSLO "https://github.com/antonatosn/rasp-sms-agent/releases/download/${VERSION}/SHA256SUMS.txt"

sha256sum --ignore-missing -c SHA256SUMS.txt
# Optional: verify signed GitHub SLSA build provenance attestation
gh attestation verify "rasp-sms-agent_${VERSION}_linux_${ARCH}.tar.gz" -R antonatosn/rasp-sms-agent

tar -xzf "rasp-sms-agent_${VERSION}_linux_${ARCH}.tar.gz"
cd "rasp-sms-agent_${VERSION}_linux_${ARCH}"

sudo ./install.sh \
  --agent-binary=./rasp-sms-agent \
  --server=https://sms.example.com \
  --enroll-token=agt_enroll_xxxxxxxxxxxxxxxx \
  --label="Office Raspberry Pi"
```

### Option 2: Build & Install from Source (`systemd`)

Clone the repository on the machine with the USB modems attached and run the installer:

```bash
git clone https://github.com/antonatosn/rasp-sms-agent.git
cd rasp-sms-agent

sudo ./install.sh \
  --server=https://sms.example.com \
  --enroll-token=agt_enroll_xxxxxxxxxxxxxxxx \
  --label="Office Raspberry Pi"
```

What `install.sh` sets up:
- Builds (or installs via `--agent-binary=<path>`) the static binary to `/usr/local/bin/rasp-sms-agent`
- Creates a dedicated unprivileged `smsagent` system user in the `dialout` group for serial port access
- Writes configuration to `/etc/sms-agent/env` (`0640`) and creates `/var/lib/rasp-sms-agent` (`0700`) for persisted credentials
- Installs, enables, and starts the hardened `sms-agent.service` `systemd` unit

Check status and live logs:

```bash
sudo systemctl status sms-agent.service
journalctl -u sms-agent.service -f
```

### Option 3: Build & Run Directly (Manual / Cross-Compile)

Requires **Go 1.27+**.

```bash
go build -trimpath -ldflags="-s -w" -o rasp-sms-agent ./cmd/rasp-sms-agent

./rasp-sms-agent \
  --server https://sms.example.com \
  --enroll-token agt_enroll_xxxxxxxxxxxxxxxx \
  --state-dir ./state
```

Cross-compile static binaries from any OS:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-linux-arm64 ./cmd/rasp-sms-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-linux-armv7 ./cmd/rasp-sms-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-linux-armv6 ./cmd/rasp-sms-agent
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-linux-amd64 ./cmd/rasp-sms-agent
```

> **Note:** Running without `systemd` requires your user to have read/write permission on `/dev/ttyUSB*` / `/dev/ttyACM*` (typically by belonging to the `dialout` group on Debian/Ubuntu/Raspberry Pi OS).

---

## Configuration

Every setting can be passed as a CLI flag or set via an environment variable (such as in `/etc/sms-agent/env`). CLI flags override environment variables.

| CLI Flag | Environment Variable | Default | Description |
|---|---|---|---|
| `--server` | `AGENT_SERVER` | *(required on first run)* | Base URL of the RaspSMS server (e.g. `https://sms.example.com`) |
| `--enroll-token` | `AGENT_ENROLL_TOKEN` | — | Enrollment token (`agt_enroll_...`) used on initial registration |
| `--api-key` | `AGENT_API_KEY` | — | Pre-issued agent API key (`agt_...`) to skip token enrollment |
| `--agent-id` | `AGENT_ID` | Sanitized hostname | Explicit unique identifier for this agent host |
| `--label` | `AGENT_LABEL` | — | Human-friendly display label shown in the RaspSMS console |
| `--state-dir` | `AGENT_STATE_DIR` | `/var/lib/rasp-sms-agent` | Directory where `credentials.json` is stored (`0600`) |
| `--device-globs` | `AGENT_DEVICE_GLOBS` | `/dev/ttyUSB*,/dev/ttyACM*` | Comma-separated serial device globs to scan for modems |
| `--baud` | `AGENT_BAUD` | `115200` | Preferred serial baud rate (falls back through `115200, 9600, 57600, 38400, 19200`) |
| `--sim-pin` | `AGENT_SIM_PIN` | — | Optional SIM PIN code to unlock PIN-protected SIM cards |
| `--scan-interval` | `AGENT_SCAN_INTERVAL` | `3s` | Interval between USB serial hotplug scans |
| `--poll-interval` | `AGENT_POLL_INTERVAL` | `2s` | Active SIM SMS polling interval when pending messages exist |
| `--idle-poll-interval` | `AGENT_IDLE_POLL_INTERVAL` | `15s` | Idle SIM SMS safety-net polling interval (`+CMTI` still wakes immediately) |
| `--telemetry-interval` | `AGENT_TELEMETRY_INTERVAL` | `15s` | Interval between signal/network/SIM telemetry refreshes |
| `--heartbeat-interval` | `AGENT_HEARTBEAT_INTERVAL` | `10s` | Heartbeat interval when operating in HTTP fallback mode |
| `--log-format` | `AGENT_LOG_FORMAT` | `text` (`json` in systemd) | Log format: `text` or structured `json` |
| `--metrics-addr` | `AGENT_METRICS_ADDR` | *(disabled)* | Optional bind address for `/healthz`, `/readyz`, and Prometheus `/metrics` (e.g. `127.0.0.1:9108`) |
| `--pprof` | `AGENT_PPROF` | `false` | Expose `/debug/pprof/` on `--metrics-addr` (for profiling & PGO) |
| `--tls-insecure` | `AGENT_TLS_INSECURE` | `false` | Skip TLS certificate verification (development/self-signed certs only) |
| `--verbose` | `AGENT_VERBOSE` | `false` | Enable debug logging and verbose AT serial command traces |
| `--version` | — | `false` | Print version, commit, and build timestamp and exit |

### Re-Enrolling an Agent

To re-register an agent against a different server or with a new token, remove its saved credentials and restart the service:

```bash
sudo rm -f /var/lib/rasp-sms-agent/credentials.json
sudo nano /etc/sms-agent/env   # update AGENT_SERVER / AGENT_ENROLL_TOKEN
sudo systemctl restart sms-agent.service
```

---

## Project Structure

```text
├── cmd/rasp-sms-agent/   # Daemon entrypoint, signal handling, lifecycle wiring
├── internal/
│   ├── admin/            # Optional /healthz, /readyz, Prometheus /metrics, and /debug/pprof server
│   ├── config/           # Flag/env parsing, endpoint derivation, atomic credentials storage
│   ├── discovery/        # Serial glob/COM* scanning & cached /sys/class/tty USB metadata lookup
│   ├── modem/            # Zero-alloc AT framing, URC parsing, adaptive-poll worker & hotplug manager
│   ├── pdu/              # 3GPP TS 23.038/23.040 GSM-7, UCS-2, UDH, SMS-SUBMIT/DELIVER/CDS
│   ├── serial/           # Serial port abstraction, Linux flock locking, in-memory mock modem
│   ├── systemd/          # Dependency-free Linux sd_notify readiness & watchdog client
│   └── transport/        # Enrollment, WebSocket session, bounded async queue, HTTP fallback, ACKs
├── deploy/               # Hardened systemd service unit (sms-agent.service)
├── install.sh            # Standalone Linux / Raspberry Pi installer script
└── SECURITY.md           # Vulnerability reporting & release provenance verification
```

---

## Development & Testing

Requires **Go 1.27+**. All unit tests run against an in-memory mock AT/PDU modem and mock HTTP/WebSocket server, so no physical USB hardware is required to develop or test.

```bash
# Formatting & static checks
gofmt -s -l .
go fix -diff ./...
go vet ./...

# Unit tests with race detector and coverage report (CI enforces >=80%)
go test -v -race -coverprofile=coverage.out -covermode=atomic ./...
go tool cover -func=coverage.out

# PDU encoder/decoder benchmarks & fuzzer
go test -run='^$' -bench=. ./internal/pdu
go test -fuzz='^FuzzDecodePDU$' -fuzztime=10s ./internal/pdu
```

---

## Security

- Automated **CodeQL** (`go` + `actions`), **govulncheck**, **gosec**, **Dependency Review**, **OpenSSF Scorecard**, **Dependabot** security/version updates, and **Secret Scanning** with push protection run continuously.
- Every release publishes `SHA256SUMS.txt`, an SPDX SBOM (`.spdx.json`), and signed **GitHub SLSA Build Provenance** attestations.
- See [SECURITY.md](SECURITY.md) for private vulnerability reporting and artifact verification steps.

---

## RaspSMS Ecosystem

This agent is part of the open-source **RaspSMS** platform:

| Repository | Description |
|---|---|
| [`rasp-sms-backend`](https://github.com/antonatosn/rasp-sms-backend) | Central FastAPI + PostgreSQL server managing agents, modems, inbox/outbox, webhooks, and APIs |
| [`rasp-sms-frontend`](https://github.com/antonatosn/rasp-sms-frontend) | Web console (Angular) for reading/sending SMS, managing modems, USSD, and monitoring agents |
| **[`rasp-sms-agent`](https://github.com/antonatosn/rasp-sms-agent)** *(this repo)* | Linux / Raspberry Pi Go daemon for USB GSM/LTE modems |
| [`rasp-sms-esp32`](https://github.com/antonatosn/rasp-sms-esp32) | Firmware for LILYGO TTGO T-Call ESP32 + SIM800L/C standalone Wi-Fi modem nodes |

---

## License

MIT — see [LICENSE](LICENSE).
