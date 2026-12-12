# RaspSMS Go Modem Agent (`rasp-sms-agent`)

Standalone, zero-CGo **Go 1.27** daemon that replaces `libGammu` and `udev` for USB GSM/SIM800/LTE modems. Discovers attached serial modems natively, extracts `IMSI` / `IMEI` / `ICCID` / `MSISDN` + RF telemetry, and connects **outbound** to a central RaspSMS backend server (cloud or local) over WebSocket (`/api/agents/ws`) with HTTP fallback.

## Companion Repositories

| Repository | Role |
|---|---|
| [`rasp-sms-backend`](https://github.com/antonatosn/rasp-sms-backend) | Hardware-free FastAPI + PostgreSQL central server & REST/WS/SSE API |
| [`rasp-sms-frontend`](https://github.com/antonatosn/rasp-sms-frontend) | Angular v22 zoneless signals Web Console SPA |
| **[`rasp-sms-agent`](https://github.com/antonatosn/rasp-sms-agent)** *(this repo)* | Standalone Go 1.27 serial/AT/PDU modem agent for Raspberry Pi & Linux edge hosts |
| [`rasp-sms-esp32`](https://github.com/antonatosn/rasp-sms-esp32) | LILYGO TTGO T-Call ESP32 + SIM800L/C remote Wi-Fi relay firmware |

---

## Features

- **Zero `libGammu` & Zero `udev`**: Scans `/dev/ttyUSB*` and `/dev/ttyACM*` + `/sys/class/tty` USB metadata directly (using traversal-safe `os.Root`), acquires exclusive Linux `flock`, auto-detects baud rate, and identifies every modem by `IMSI`/`IMEI`.
- **Native 3GPP TS 23.038 / 23.040 PDU Engine**: GSM-7 (with `0x1B` extension table & UDH septet fill-bits), UCS-2 (UTF-16BE), multipart UDH split/reassembly, SMS-SUBMIT (`TP-SRR=1`), SMS-DELIVER (including alphanumeric senders), and carrier delivery reports (`+CDS`).
- **SIM-Backed Durability**: Incoming SMS and status reports remain in SIM storage until the backend confirms PostgreSQL commit with `event_ack`, preventing message loss across outages or restarts.
- **Enrollment Bootstrap**: Registers once with a short-lived `agt_enroll_*` token (`POST /api/agents/register`) and atomically persists its issued per-agent API key (`agt_*`) to `/var/lib/rasp-sms-agent/credentials.json` (`0600`).
- **Interactive Controls**: Supports remote USSD (`AT+CUSD`), raw AT commands, SIM flush (`AT+CMGD`), modem re-init (`ATZ`), hard reset (`AT+CFUN=1,1`), incoming call `+CLIP` capture + auto-`ATH`, and instant hotplug rescan.
- **Modern Go 1.27 Architecture**: Uses `encoding/json/v2` + `omitzero`, structured `log/slog` logging, `os.Root` safe file/sysfs I/O, `sync.WaitGroup.Go`, `new(expr)`, `testing/synctest`, and zero-diff `go fix` compliance.

---

## Requirements

- **Go 1.27+** (zero CGo required; compiles static binaries for `linux/amd64`, `linux/arm64`, and `linux/arm` `GOARM=7`).

---

## Quick Start

### 1. Generate an Enrollment Token
In the RaspSMS Web UI, open **System → Go Agents → Enroll agent** and copy the token (`agt_enroll_...`).

### 2. Install on a Raspberry Pi or Linux Edge Host
```bash
sudo ./install.sh \
  --server=https://sms.example.com \
  --enroll-token=agt_enroll_xxxxxxxxxxxxxxxx
```

### 3. Cross-Compile Static Binaries (Zero CGo)
```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-arm64 ./cmd/rasp-sms-agent
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-armv7 ./cmd/rasp-sms-agent
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o rasp-sms-agent-amd64 ./cmd/rasp-sms-agent
```

### 4. Run Directly via CLI
```bash
./rasp-sms-agent \
  --server https://sms.example.com \
  --enroll-token agt_enroll_xxxxxxxxxxxxxxxx \
  --state-dir /var/lib/rasp-sms-agent
```

---

## Testing & Verification
```bash
gofmt -s -l .
go fix -diff ./...
go vet ./...
go test -v -race -cover ./...
go test -run='^$' -bench=. ./internal/pdu
```

---

## License

MIT — see [LICENSE](LICENSE).
