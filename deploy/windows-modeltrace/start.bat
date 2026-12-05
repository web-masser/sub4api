@echo off
setlocal
cd /d "%~dp0"
if not defined SERVER_HOST set "SERVER_HOST=127.0.0.1"
"%~dp0sub4api.exe"
if errorlevel 1 pause
