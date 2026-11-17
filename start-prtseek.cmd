@echo off
rem Compatibility shim: every entry point now runs start-local.cmd, which owns the
rem port (8789/8790), kills stale instances, and builds on demand. Keeping a second
rem implementation here is how this project ended up with a launcher on 18787 while
rem the real service ran on 8789.
call "%~dp0start-local.cmd" %*
exit /b %errorlevel%
