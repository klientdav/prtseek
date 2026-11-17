@echo off
rem Double-click entry point. Forward to the single launcher.
call "%~dp0start-local.cmd" %*
if errorlevel 1 pause
exit /b %errorlevel%
