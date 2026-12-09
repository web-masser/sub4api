@echo off
setlocal
cd /d "%~dp0"
if not defined SERVER_HOST set "SERVER_HOST=127.0.0.1"
if exist "%~dp0tools\change2fa\change2fa_job.py" (
  if not defined CHANGE2FA_ROOT set "CHANGE2FA_ROOT=%~dp0tools\change2fa"
)
if defined CHANGE2FA_ROOT (
  if not defined CHANGE2FA_PYTHON if exist "%CHANGE2FA_ROOT%\python\python.exe" set "CHANGE2FA_PYTHON=%CHANGE2FA_ROOT%\python\python.exe"
  if not defined CHANGE2FA_PYTHON if exist "%CHANGE2FA_ROOT%\.venv\Scripts\python.exe" set "CHANGE2FA_PYTHON=%CHANGE2FA_ROOT%\.venv\Scripts\python.exe"
  if not defined WIN_PD_OVERRIDE_LOCAL_APPDATA if exist "%CHANGE2FA_ROOT%\runtime\camoufox-cache" set "WIN_PD_OVERRIDE_LOCAL_APPDATA=%CHANGE2FA_ROOT%\runtime\camoufox-cache"
)
"%~dp0sub4api.exe"
if errorlevel 1 pause
