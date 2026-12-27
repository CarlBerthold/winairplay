# WinAirPlay REST API (v1)

WinAirPlay includes an optional lightweight HTTP JSON API for Smart Home systems (Home Assistant, Node-RED, n8n, scripts, or custom frontends).

Enable it via CLI flag or `config.json`:

```bash
# Localhost only (recommended default)
winairplay --api 127.0.0.1:8765

# Expose on LAN (e.g. for Home Assistant on another host)
winairplay --api 0.0.0.0:8765
```

Or in `config.json`:
```json
{
  "api_listen": "127.0.0.1:8765"
}
```

> **Security note:** The API has no built-in authentication. Keep it bound to `127.0.0.1` unless it runs inside a trusted private LAN / VPN (e.g. Tailscale) or behind a reverse proxy.

---

## Endpoints

### `GET /api/v1/status`
Returns live streaming state, active target, audio source, volume, buffer, and RTP diagnostics.

```json
{
  "state": "streaming",
  "profile": "wohnzimmer",
  "target_name": "Wohnzimmer AirPort Express",
  "target_host": "192.168.1.50",
  "target_port": 7000,
  "source": { "mode": "all" },
  "source_label": "Lautsprecher (Realtek Audio)",
  "volume": 80,
  "buffer_ms": 1000,
  "packets_sent": 14205,
  "timing_replies": 38,
  "retransmits": 0
}
```

### `GET /api/v1/devices`
Scans the local network via mDNS + LAN fallback and returns discovered AirPlay receivers.

### `GET /api/v1/sources`
Lists selectable audio output devices (`devices`) and running applications (`apps`) for `mode: "device"` and `mode: "app"`.

### `GET /api/v1/profiles`
Returns the loaded `config.json` profiles.

### `POST /api/v1/start`
Starts (or switches) the stream. All fields are optional; omitted fields inherit the current settings or chosen profile.

```bash
# Start a named profile from config.json
curl -X POST http://127.0.0.1:8765/api/v1/start \
  -H "Content-Type: application/json" \
  -d '{"profile":"wohnzimmer"}'

# Stream only Spotify to a specific AirPort Express
curl -X POST http://127.0.0.1:8765/api/v1/start \
  -H "Content-Type: application/json" \
  -d '{"host":"192.168.1.50","port":7000,"mode":"app","app":"spotify.exe","volume":90}'
```

### `POST /api/v1/stop`
Stops the active stream gracefully (`FLUSH` + `TEARDOWN`).

```bash
curl -X POST http://127.0.0.1:8765/api/v1/stop
```

### `POST /api/v1/volume`
Adjusts volume live (`0`..`100`) without interrupting playback.

```bash
curl -X POST http://127.0.0.1:8765/api/v1/volume \
  -H "Content-Type: application/json" \
  -d '{"volume":75}'
```

---

## Home Assistant Example (`configuration.yaml`)

```yaml
rest_command:
  winairplay_start_wohnzimmer:
    url: "http://192.168.1.20:8765/api/v1/start"
    method: POST
    content_type: "application/json"
    payload: '{"profile": "wohnzimmer"}'

  winairplay_stop:
    url: "http://192.168.1.20:8765/api/v1/stop"
    method: POST

  winairplay_volume:
    url: "http://192.168.1.20:8765/api/v1/volume"
    method: POST
    content_type: "application/json"
    payload: '{"volume": {{ volume }}}'
```
