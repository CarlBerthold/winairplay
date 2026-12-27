@echo off
setlocal
set "SHORTCUT=%APPDATA%\Microsoft\Windows\Start Menu\Programs\Startup\WinAirPlay.lnk"

if exist "%SHORTCUT%" (
    del "%SHORTCUT%"
    echo OK! WinAirPlay wurde aus dem Windows-Autostart entfernt.
) else (
    echo Hinweis: Kein WinAirPlay-Autostart-Eintrag gefunden.
)
pause
