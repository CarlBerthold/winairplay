@echo off
setlocal
pushd "%~dp0"

echo [1/3] Pruefe Go...
where go >nul 2>&1
if errorlevel 1 (
    echo [Fehler] Go wurde nicht gefunden.
    echo Bitte Go 1.26+ von https://go.dev/dl/ installieren.
    popd
    pause
    exit /b 1
)

echo [2/3] Pruefe Go-Abhaengigkeiten (go mod download)...
go mod download
if errorlevel 1 (
    echo [Fehler] go mod download fehlgeschlagen.
    popd
    pause
    exit /b 1
)

echo [3/3] Kompiliere winairplay.exe (ohne CGO)...
set CGO_ENABLED=0
set GOOS=windows
set GOARCH=amd64
go build -ldflags="-s -w" -o winairplay.exe ./cmd/winairplay
if errorlevel 1 (
    echo [Fehler] Build fehlgeschlagen.
    popd
    pause
    exit /b 1
)

echo.
echo Fertig! winairplay.exe wurde erstellt.
echo Starten im Terminal: winairplay.exe
echo Autostart einrichten: autostart-install.bat
popd
pause
