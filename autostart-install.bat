@echo off
setlocal
cd /d "%~dp0"

if not exist "%~dp0winairplay.exe" (
    echo [Fehler] winairplay.exe fehlt. Bitte zuerst build.bat ausfuehren.
    pause
    exit /b 1
)

set "STARTUP_DIR=%APPDATA%\Microsoft\Windows\Start Menu\Programs\Startup"
set "SHORTCUT=%STARTUP_DIR%\WinAirPlay.lnk"
set "TARGET=%~dp0winairplay.exe"

powershell -NoProfile -ExecutionPolicy Bypass -Command "$ws = New-Object -ComObject WScript.Shell; $s = $ws.CreateShortcut('%SHORTCUT%'); $s.TargetPath = '%TARGET%'; $s.WorkingDirectory = '%~dp0'; $s.WindowStyle = 7; $s.Description = 'WinAirPlay (Go) - Streamt Windows-Audio an AirPort Express'; $s.Save()"

if errorlevel 1 (
    echo [Fehler] Konnte Autostart-Verknuepfung nicht anlegen.
    pause
    exit /b 1
)

echo OK! winairplay.exe startet ab sofort minimiert beim Windows-Login.
echo Zum Entfernen einfach autostart-remove.bat ausfuehren.
pause
