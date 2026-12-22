# SMS Hub Server

Go API (`CGO_ENABLED=0`) + Vue 3 management console for the USB-bridged multi-modem SMS & eSIM hub.

## Structure

```text
server/
  api/       Go HTTP API, SerialMux USB bridge driver, AT modem manager, pure-Go PDU/eSIM & SQLite
  web/       Vue 3 + TypeScript + Vite management console
  apprise/   optional configuration files for a separately deployed Apprise API
  data/      bind-mounted SQLite database directory
```

## Run With Docker Compose (Linux)

Uncomment `devices:` in `docker-compose.yml` (or `docker-compose.build.yml`) to pass your ESP32-C3 USB CDC device(s) into the container (for example `/dev/ttyACM0:/dev/ttyACM0`). The container defaults to `TZ=Asia/Shanghai` (copy `.env.example` to `.env` or set `TZ` / `SMS_HUB_TIMEZONE` to change IANA timezone, or mount `/etc/localtime:/etc/localtime:ro` with `TZ=localtime`), and the entrypoint automatically syncs `/etc/localtime` and grants serial device group permissions before dropping privileges to UID `10001`.

```bash
cd server
docker compose pull
docker compose up -d
```

Or build from local source:

```bash
cd server
docker compose -f docker-compose.build.yml up -d --build
```

Services:

- SMS Hub Web and API: `http://localhost:8080`

## Run Natively (Windows or Linux)

Start the Go API (automatically scans `COM*` on Windows and `/dev/serial/by-id/*` + `/dev/ttyACM*` on Linux):

```bash
cd server/api
go run ./cmd/smshub
```

Useful serial environment overrides:

```bash
# Scan only specific serial ports
SMS_HUB_SERIAL_PORTS=COM4,COM5 go run ./cmd/smshub

# Disable serial scanning (pure UI / API testing)
SMS_HUB_SERIAL_PORTS=off go run ./cmd/smshub
```

Run the Vite dev server (`http://localhost:5173`, proxying `/api` to `http://localhost:8080`):

```bash
cd server/web
npm install
npm run dev
```

### Optional `lpac` for eSIM Profile Download

Daily eSIM operations (`GetEID`, `GetInfo`, `ListProfiles`, `SwitchProfile`, `DeleteProfile`) are implemented in pure Go and work out of the box on both Windows and Linux.

To enable downloading new eSIM Profiles via SM-DP+:

- **Linux**: run `mise run lpac:install` inside `server/` (or install `lpac` and set `LPAC_PATH`).
- **Windows**: place `lpac.exe` (with `apdu_stdio` + `http_winhttp` plugins) in `server/tools/lpac/lpac.exe` or set `LPAC_PATH`.

## Bidirectional OpeniLink Hub Integration

SMS Hub supports both directions without a separate Apprise deployment:

- SMS Hub -> OpeniLink: routed SMS notifications are sent through `POST /bot/v1/apprise`.
- OpeniLink -> SMS Hub: signed App command webhooks invoke explicitly enabled SMS Hub tools (`/api/integrations/openilink/webhook`).

## Key Admin Endpoints

- `GET /api/health`
- `GET /api/auth/status`, `POST /api/auth/login`, `POST /api/auth/logout` (active when `SMS_HUB_ADMIN_TOKEN` is set)
- `WS /api/ws/events` (real-time server push bus for SMS, devices, commands, eSIM tasks, calls, VoWiFi & logs)
- `GET /api/admin/dashboard`
- `GET /api/admin/bridges` & `POST /api/admin/bridges/rescan`
- `GET /api/admin/devices`, `PUT /api/admin/devices/{id}`, `DELETE /api/admin/devices/{id}`
- `GET /api/admin/sms`, `DELETE /api/admin/sms/{id}`, `POST /api/admin/outbound-sms`
- `GET /api/admin/commands` & `POST /api/admin/commands`
- `GET /api/admin/esim/capabilities`
- `GET /api/admin/esim/profiles` & `PUT /api/admin/esim/profiles/{id}` (country, phoneNumber, custom SMSC)
- `GET /api/admin/esim/tasks` & `POST /api/admin/esim/tasks`
- `GET /api/admin/esim/subscriptions`, `POST /api/admin/esim/subscriptions`, `PUT /api/admin/esim/subscriptions/{id}`, `DELETE /api/admin/esim/subscriptions/{id}`
- `GET /api/admin/vowifi`, `PUT /api/admin/vowifi/{deviceId}`, `POST /api/admin/vowifi/{deviceId}/connect`, `POST /api/admin/vowifi/{deviceId}/disconnect`
- `GET /api/admin/calls`, `POST /api/admin/calls/dial`, `POST /api/admin/calls/{id}/answer`, `POST /api/admin/calls/{id}/hangup`, `POST /api/admin/calls/{id}/mute`, `POST /api/admin/calls/{id}/dtmf`, `DELETE /api/admin/calls/{id}`, `WS /api/admin/calls/audio`, `POST /api/admin/ussd`
- `GET /api/admin/apprise-services`, `GET /api/admin/apprise-targets`, `GET /api/admin/routing-rules`
- `GET /api/admin/logs`, `DELETE /api/admin/logs` & `GET /api/admin/audit`

## Flash ESP32-C3 USB Bridge Firmware

The firmware in `../code` has zero third-party library dependencies. Compile and upload with USB CDC enabled:

```bash
arduino-cli compile --fqbn esp32:esp32:esp32c3:CDCOnBoot=cdc --build-path build/firmware code
arduino-cli upload --fqbn esp32:esp32:esp32c3:CDCOnBoot=cdc --port COM4 --input-dir build/firmware code
```
