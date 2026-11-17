@echo off
rem Compatibility entry point; forwards to the single launcher.
call "%~dp0start-local.cmd" %*
exit /b %errorlevel%
