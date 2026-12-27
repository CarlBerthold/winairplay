# WinAirPlay (Go — Windows & Linux)

Schlanke, eigenständige AirPlay-Audio-Bridge in **Go** (ohne CGO, ohne Python, ohne Apple Bonjour, ohne FFmpeg). Streamt verlustfreies CD-Audio (44,1 kHz / 16-Bit Stereo ALAC) an **AirPort Express** und andere **AirPlay 2 (HAP Transient Pairing)** & **AirPlay 1 (RAOP)** Empfänger — für **Windows und Linux**.

## Highlights
- **Windows System-Tray-Menü (Standard bei Doppelklick):** Kein schwarzes Konsolenfenster — direkt neben der Uhr **Start/Stop**, **Raum**, **Ton-Quelle (Alles / Ausgabegerät / einzelne Anwendung)**, **Live-Lautstärke** und **Musik/Video-Latenz** umschalten.
- **Flexible Ton-Quellen (Windows & Linux):**
  - `all`: Gesamter PC-Ton (Windows WASAPI Loopback / Linux PipeWire & PulseAudio Monitor)
  - `app`: Nur eine einzelne Anwendung (Windows 10 20348+ / Windows 11 **WASAPI Process Loopback** ohne Treiber; Linux **PipeWire** `pw-record --target`)
  - `device`: Bestimmtes Ausgabegerät (z. B. virtuelles Kabel wie VB-Cable oder separater Linux-Sink)
- **AirPlay 2 & AirPlay 1:** Vollständiges HAP Transient Pairing (SRP-6a + ChaCha20-Poly1305) inkl. AirPort Express Firmware `7.8.1` sowie klassisches RAOP.
- **Smarte Suche:** mDNS + automatischer LAN-Fallback-Scan (funktioniert auch bei „Öffentlichem“ WLAN, Tailscale, Docker oder WSL).
- **Familienfreundlich über `config.json`:** Profile pro Raum/Anwendung, einfach teilbar.
- **Open-Source REST-API (v1):** Optional für Home Assistant, Skripte und eigene Frontends (siehe [docs/API.md](docs/API.md)).

---

## Schnellstart (Windows)
1. **Binary besorgen** (im Git-Repo liegt bewusst nur der Quellcode):
   - **Fertiger Download:** `winairplay-windows-amd64.zip` unter [**Releases**](https://github.com/CarlBerthold/winairplay/releases) herunterladen und entpacken (z. B. nach `C:\Tools\winairplay\`).
   - **Oder selbst bauen:** Repo klonen und **`build.bat`** starten (benötigt Go 1.26+) — erzeugt `winairplay.exe` direkt im Ordner.
2. Optional `config.example.json` als `config.json` daneben legen und anpassen.
3. **Doppelklick auf `winairplay.exe`** → erscheint direkt als Icon im System-Tray (rechts unten neben der Uhr).
4. Klick auf das Tray-Icon → Raum, Anwendung/Gerät, Lautstärke und Latenz direkt auswählen!

### Autostart (Windows)
- **`autostart-install.bat`** startet `winairplay.exe` automatisch beim Windows-Login im Tray.
- **`autostart-remove.bat`** entfernt den Autostart wieder.

---

## Schnellstart (Linux — PipeWire / PulseAudio)
```bash
# Bauen (Go 1.26+)
CGO_ENABLED=0 go build -ldflags="-s -w" -o winairplay ./cmd/winairplay

# AirPlay-Empfänger und Audio-Quellen anzeigen
./winairplay --list
./winairplay --list-sources

# Gesamten Systemton streamen (inkl. lokaler REST-API)
./winairplay --api 127.0.0.1:8765

# Nur eine bestimmte PipeWire-App streamen
./winairplay --mode app --app firefox
```
*Voraussetzung unter Linux:* `parec` (PulseAudio / `pipewire-pulse`) oder `pw-record` + `pw-dump` (PipeWire) sowie `pactl`.

---

## Konfiguration (`config.json`)
Vorlage in [config.example.json](config.example.json) — oder automatisch erzeugen mit `winairplay.exe --init-config`:

```json
{
  "default_profile": "wohnzimmer",
  "api_listen": "127.0.0.1:8765",
  "profiles": {
    "wohnzimmer": {
      "name": "Wohnzimmer AirPort Express",
      "host": "192.168.1.50",
      "port": 7000,
      "volume": 80,
      "buffer_ms": 1000,
      "mode": "all"
    },
    "spotify_only": {
      "name": "Wohnzimmer AirPort Express",
      "host": "192.168.1.50",
      "port": 7000,
      "volume": 90,
      "buffer_ms": 1000,
      "mode": "app",
      "app": "spotify.exe"
    }
  }
}
```

---

## Terminal-Optionen (`--cli`)
```bat
:: Terminal-Modus unter Windows (ohne Tray) + Live-Diagnose
winairplay.exe --cli -v

:: Nur eine laufende App streamen
winairplay.exe --cli --mode app --app spotify.exe

:: Bestimmtes Windows-Ausgabegerät (z. B. VB-Cable) streamen
winairplay.exe --cli --mode device --device "CABLE Input"

:: Alle verfügbaren Ausgabegeräte & Apps anzeigen
winairplay.exe --list-sources

:: REST-API aktivieren (Doku: docs/API.md)
winairplay.exe --api 127.0.0.1:8765
```

## Selbst bauen
- **Windows:** `build.bat` ausführen (benötigt Go 1.26+).
- **Cross-Compile von Linux für Windows:**
  ```bash
  CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o winairplay.exe ./cmd/winairplay
  ```
