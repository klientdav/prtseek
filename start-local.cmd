@echo off
rem ============================================================
rem  prtseek local launcher (port 8789 / proxy 8790)
rem  - rebuilds the Go backend from current sources using the Go cache
rem  - requires Go; Node.js is only needed for a full UI build
rem  - stops old instances before installing the rebuilt executable
rem ============================================================
setlocal enabledelayedexpansion
chcp 65001 >nul
set "ROOT=%~dp0"
set "EXE=%ROOT%.dev\prtseek.exe"
set "PORT=8789"
set "PROXY_PORT=8790"

rem ffmpeg/ffprobe used by analyze_media video frames
set "FFDIR=%USERPROFILE%\tools\ffmpeg\bin"
if exist "%FFDIR%\ffmpeg.exe" (
    set "prtseek_FFMPEG_PATH=%FFDIR%\ffmpeg.exe"
    set "PATH=%FFDIR%;%PATH%"
)

rem --- build the backend from current sources using the existing Go cache ---
echo [prtseek] building backend from current sources...
if not exist "%ROOT%build-prtseek.ps1" (
    echo [prtseek] build script missing, cannot start.
    pause
    exit /b 1
)
powershell.exe -NoLogo -NoProfile -ExecutionPolicy Bypass -File "%ROOT%build-prtseek.ps1" -BackendOnly
if errorlevel 1 (
    echo [prtseek] build failed, cannot start.
    pause
    exit /b 1
)

rem ------------------------------------------------------------
rem  Kill every running instance before starting a new one.
rem
rem  This used to "skip if already running", which was wrong: on
rem  Windows a live process keeps the binary image it was started
rem  from, so a rebuilt .dev\prtseek.exe never took effect and the
rem  browser kept talking to a stale build (embedded UI included).
rem  Always restarting is the only way clicking this file means
rem  "run what is on disk right now".
rem
rem  Two passes, because a second instance may be holding another
rem  port (18787, 8788, ...) and finding it via netstat would miss
rem  ones that failed to bind:
rem   1) taskkill by image name - catches every instance we own
rem   2) taskkill by PID on our two ports - catches a differently
rem      named copy that grabbed 8789/8790
rem ------------------------------------------------------------
echo [prtseek] stopping any running instance...
taskkill /F /IM prtseek.exe >nul 2>&1

for %%P in (%PORT% %PROXY_PORT%) do (
    for /f "tokens=5" %%A in ('netstat -ano ^| findstr ":%%P " ^| findstr "LISTENING"') do (
        echo [prtseek] freeing port %%P (pid %%A)
        taskkill /F /PID %%A >nul 2>&1
    )
)

rem Give Windows a moment to release the listening sockets; without this a
rem fast restart can still hit "bind: address already in use".
call :waitport %PORT%
call :waitport %PROXY_PORT%

copy /y "%ROOT%.dev\prtseek-next.exe" "%EXE%" >nul
if errorlevel 1 (
    echo [prtseek] could not install the freshly built executable.
    pause
    exit /b 1
)

rem --- Start the existing or freshly built binary ---

echo [prtseek] starting: http://127.0.0.1:%PORT%/chat/  (Ctrl-C to stop)
start "" "http://127.0.0.1:%PORT%/chat/"
"%EXE%" -addr "127.0.0.1:%PORT%" -proxy "127.0.0.1:%PROXY_PORT%" -data "%ROOT%data"

set "ec=%errorlevel%"
if not "%ec%"=="0" (
    echo [prtseek] exited abnormally, code %ec%
    pause
)
endlocal & exit /b %ec%

rem ------------------------------------------------------------
rem  :waitport <port> - wait up to ~10s for the port to go free.
rem  Loop variable is expanded with delayed expansion so the
rem  counter actually advances inside the block.
rem ------------------------------------------------------------
:waitport
setlocal enabledelayedexpansion
set "WP=%~1"
for /l %%I in (1,1,20) do (
    netstat -ano | findstr ":%WP% " | findstr "LISTENING" >nul 2>&1
    if errorlevel 1 (
        endlocal & exit /b 0
    )
    >nul ping -n 2 127.0.0.1
)
echo [prtseek] warning: port %WP% still busy after 10s
endlocal & exit /b 1
