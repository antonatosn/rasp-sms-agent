# RaspSMS Agent (`rasp-sms-agent`)

A lightweight, single-binary Go daemon that connects USB GSM/LTE modems on a Linux host (such as a Raspberry Pi or mini PC) to a central **[RaspSMS](https://github.com/antonatosn/rasp-sms-backend)** server.

The agent runs directly on the machine with the physical modems attached, handles all serial AT communication and 3GPP SMS PDU encoding/decoding locally, and connects **outbound** to your RaspSMS backend over WebSocket (with automatic HTTP fallback). No inbound ports, port forwarding, or VPN are required on the edge host.

---

## How It Works

```text
┌───────────────────────────┐        Outbound WSS / HTTPS        ┌────────────────────────────┐
│   Linux / Raspberry Pi    │  ───────────────────────────────►  │      RaspSMS Backend       │
│                           │     Enrollment & Auth (API Key)    │   (Cloud VPS or Local)     │
│  USB Modems               │     Live Telemetry & Inbound SMS   │                            │
│   /dev/ttyUSB0 (SIM 1)    │  ◄───────────────────────────────  │  • Web UI & REST API       │
│   /dev/ttyUSB1 (SIM 2)    │     Send SMS / USSD / Raw AT /     │  • PostgreSQL Storage      │
│   /dev/ttyACM0 (SIM 3)    │     SIM Flush / Reset Commands     │  • Event ACKs              │
│                           │                                    └────────────────────────────┘
│  [ rasp-sms-agent ]       │
└───────────────────────────┘
```

1. **Enrollment**: On first startup, the agent registers with the RaspSMS server using a short-lived enrollment token (`agt_enroll_...`), receives a dedicated agent API key (`agt_...`), and saves it to `/var/lib/rasp-sms-agent/credentials.json` (`0600`). Subsequent restarts authenticate automatically without the token.
2. **Modem Discovery & Hotplug**: The agent continuously scans serial ports matching `--device-globs` (`/dev/ttyUSB*`, `/dev/ttyACM*`), reads USB metadata from `/sys/class/tty`, acquires an exclusive file lock (`flock`) on each port, auto-detects the baud rate, and identifies every modem by its SIM `IMSI` (falling back to `IMEI` if no SIM is ready). Multi-interface USB modems that expose several `/dev/ttyUSB*` ports are automatically deduplicated.
3. **Reliable SMS Delivery (SIM-Backed Durability)**: Incoming SMS messages and carrier delivery reports stay stored on the SIM card until the central server confirms database persistence with an `event_ack`. Only after acknowledgment does the agent delete the SIM slot (`AT+CMGD`), preventing message loss during internet outages or reboots.
4. **Resilient Outbound Transport**: Maintains an outbound WebSocket connection (`/api/agents/ws`) with exponential reconnect backoff. If WebSockets are blocked by a proxy or firewall, the agent automatically falls back to HTTP heartbeats (`/api/agents/heartbeat`) and event uploads (`/api/agents/events`).

---

## Features

- **Native 3GPP SMS PDU Engine**: Full support for GSM-7 (including extended characters such as `€`, `^`, `{`, `}`), UCS-2 (Unicode / non-Latin scripts / emoji), concatenated multipart SMS splitting and crash-safe reassembly, alphanumeric sender IDs, and carrier delivery reports (`+CDS` / Status Report).
- **Live RF & SIM Telemetry**: Reports signal strength (`CSQ` / dBm / %), network registration status, operator name, `IMSI`, `IMEI`, `ICCID`, `MSISDN`, and SIM storage usage.
- **Remote Modem Control**: Execute outbound SMS, interactive USSD (`AT+CUSD`), diagnostic raw AT commands, SIM storage flush (`AT+CMGD`), soft/hard modem resets (`ATZ` / `AT+CFUN=1,1`), and manual USB hotplug rescans from the central server.
- **Incoming Call Handling**: Captures caller ID (`+CLIP`) on incoming voice rings, reports the call event to the server, and automatically hangs up (`ATH`) so the modem stays free for SMS traffic.
- **Zero Runtime Dependencies**: Compiles to a single static binary (`CGO_ENABLED=0`) for Linux `amd64`, `arm64`, and `armv7`.

---

## Supported Hardware & Platforms

- **Modems**: Standard AT-command GSM / 3G / 4G USB serial modems exposing `/dev/ttyUSB*` or `/dev/ttyACM*` (for example SIM800C/SIM800L USB dongles, Quectel EC25/EG25, Huawei serial-mode sticks, and Wavecom modems).
- **Edge Hosts**: Linux on `arm64` (Raspberry Pi 3/4/5 64-bit OS), `armv7` (Raspberry Pi 32-bit OS), or `amd64` (x86_64 servers and mini PCs).

---

## Quick Start

### Prerequisites

- A running **[RaspSMS Backend](https://github.com/antonatosn/rasp-sms-backend)** reachable over HTTP(S) from the host running this agent.
- An **enrollment token** (`agt_enroll_...`) created in the RaspSMS web console under **System → Go Agents → Enroll agent** (or via the backend enrollment API).

### Option 1: Install as a `systemd` Service (Recommended for Linux / Raspberry Pi)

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

### Option 2: Build and Run Directly

Requires **Go 1.27+**.

```bash
go build -trimpath -ldflags="-s -w" -o rasp-sms-agent ./cmd/rasp-sms-agent

./rasp-sms-agent \
  --server https://sms.example.com \
  --enroll-token agt_enroll_xxxxxxxxxxxxxxxx \
  --state-dir ./state
```

> **Note:** Running without `systemd` requires your user to have read/write permission on `/dev/ttyUSB*` / `/dev/ttyACM*` (typically by belonging to the `dialout` group on Debian/Ubuntu/Raspberry Pi OS).

### Option 3: Cross-Compile Static Binaries

Build on any workstation and copy the resulting single binary to your edge device (or pass it to `./install.sh --agent-binary=...`):

```bash
# Raspberry Pi 3/4/5 (64-bit) / ARM64 Linux
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-arm64 ./cmd/rasp-sms-agent

# Raspberry Pi (32-bit ARMv7)
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-armv7 ./cmd/rasp-sms-agent

# Standard x86_64 Linux
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-amd64 ./cmd/rasp-sms-agent
```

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
| `--poll-interval` | `AGENT_POLL_INTERVAL` | `2s` | Interval between SIM SMS storage (`AT+CMGL`) polls |
| `--telemetry-interval` | `AGENT_TELEMETRY_INTERVAL` | `15s` | Interval between signal/network/SIM telemetry refreshes |
| `--heartbeat-interval` | `AGENT_HEARTBEAT_INTERVAL` | `10s` | Heartbeat interval when operating in HTTP fallback mode |
| `--tls-insecure` | `AGENT_TLS_INSECURE` | `false` | Skip TLS certificate verification (development/self-signed certs only) |
| `--verbose` | `AGENT_VERBOSE` | `false` | Enable debug logging and verbose AT serial command traces |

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
│   ├── config/           # Flag/env parsing, endpoint derivation, atomic credentials storage
│   ├── discovery/        # Serial glob scanning & /sys/class/tty USB metadata lookup
│   ├── serial/           # Serial port abstraction, Linux flock locking, in-memory mock modem
│   ├── pdu/              # 3GPP TS 23.038/23.040 GSM-7, UCS-2, UDH, SMS-SUBMIT/DELIVER/CDS
│   ├── modem/            # AT command framing, URC parsing, per-modem worker & hotplug manager
│   └── transport/        # Enrollment, WebSocket session, HTTP fallback, ACK correlation
├── deploy/               # Hardened systemd service unit (sms-agent.service)
└── install.sh            # Standalone Linux / Raspberry Pi installer script
```

---

## Development & Testing

Requires **Go 1.27+**. All unit tests run against an in-memory mock AT/PDU modem and mock HTTP/WebSocket server, so no physical USB hardware is required to develop or test.

```bash
# Formatting & static checks
gofmt -s -l .
go fix -diff ./...
go vet ./...

# Unit tests with race detector and coverage
go test -v -race -cover ./...

# PDU encoder/decoder benchmarks
go test -run='^$' -bench=. ./internal/pdu
```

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
