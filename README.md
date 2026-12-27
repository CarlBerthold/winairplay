# WinAirPlay (Go)

Schlanke, einzelne Windows-`.exe` (~5,3 MB) in **Go** (ohne CGO, ohne Python, ohne Apple Bonjour, ohne FFmpeg). Streamt deinen kompletten Windows-Systemton per **WASAPI Loopback** in verlustfreier CD-Qualität (44,1 kHz / 16-Bit Stereo ALAC) an deine **AirPort Express (AirPlay 2 / HAP Transient Pairing & AirPlay 1 / RAOP)**.

## Highlights
- **AirPlay 2 (Firmware 7.8.1+)** via HAP Transient Pairing + ChaCha20-Poly1305 Realtime ALAC
- **AirPlay 1 (RAOP)** Fallback für ältere Firmware (embedded RAOP Public Key)
- **Familienfreundlich über `config.json`**: Einmal einrichten → danach reicht ein Doppelklick auf `winairplay.exe` (ohne Konsole oder Flags!)
- **Automatische Suche** per mDNS + schnellem LAN-Fallback (funktioniert selbst bei „Öffentlichem“ WLAN, Tailscale, Docker oder WSL)

## Einrichtung für Familie / Doppelklick (`config.json`)
Lege einfach eine **`config.json`** neben die `winairplay.exe` (Vorlage: `config.example.json` — oder automatisch erzeugen lassen mit `winairplay.exe --init-config`):

```json
{
  "default_profile": "wohnzimmer",
  "profiles": {
    "wohnzimmer": {
      "name": "Wohnzimmer AirPort Express",
      "host": "192.168.1.50",
      "port": 7000,
      "password": "",
      "volume": 80,
      "buffer_ms": 1000
    },
    "kueche": {
      "name": "Kueche AirPort Express",
      "host": "",
      "port": 7000,
      "volume": 75,
      "buffer_ms": 1000
    }
  }
}
```

- **Mit `default_profile`:** Doppelklick auf `winairplay.exe` verbindet sich sofort mit diesem Raum.
- **Ohne `default_profile` (leer `""`):** Beim Doppelklick erscheint eine einfache nummerierte Raum-Auswahl (`1`, `2`, ... + Enter).
- **`host` leer lassen (`""`):** Das Gerät wird automatisch anhand von `name` im WLAN gesucht (robust bei wechselnder IP). Mit fester `host`-IP verbindet es in < 1 Sekunde.
- **Teilen in der Familie:** Einfach `winairplay.exe` + eure `config.json` in einen Ordner kopieren (z. B. `C:\Tools\winairplay\`) — fertig!

## Nutzung im Terminal (optional)
```bat
:: Geräte im WLAN anzeigen
winairplay.exe --list

:: config.json automatisch aus gefundenen Geräten erstellen
winairplay.exe --init-config

:: Bestimmtes Profil aus config.json starten
winairplay.exe --profile kueche

:: Verbindung testen (ohne Audio-Loop)
winairplay.exe --test-connect

:: Mit Live-Diagnose starten (alle 5s Pakete, Timing, Retransmits)
winairplay.exe -v

:: Einzelne Werte per Flag überschreiben
winairplay.exe --volume 100 --buffer-ms 500
```

## Selbst bauen (optional)
1. **Go 1.26+** installieren (<https://go.dev/dl/>)
2. **`build.bat`** starten (oder in WSL: `CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="-s -w" -o winairplay.exe ./cmd/winairplay`)

## Windows-Autostart
- Empfehlung: `winairplay.exe` (+ optional `config.json`) in einen lokalen Ordner kopieren (z. B. `C:\Tools\winairplay\`) und dort **`autostart-install.bat`** ausführen (startet minimiert beim Windows-Login).
- **Entfernen:** `autostart-remove.bat`
