@echo off
rem One-click restart for BargainProxy on Windows.
rem
rem   stop-all  : stop the gateway (port 13140) + portable PostgreSQL
rem   start-all : rebuild the exe from the CURRENT source, then start PG + gateway
rem   verify    : print the deployment check (informational; its own exit code
rem               is not a reliable success signal, so it is not gated here)
rem
rem This is the single step a source change needs to take effect. Prefer this
rem over clicking stop-all and start-all separately.
setlocal
set "ROOT=%~dp0.."
pushd "%ROOT%"

echo === restart: stop ===
call "%~dp0stop-all.cmd"
if errorlevel 1 goto failed

rem Give the killed gateway / stopped PG a moment to release the port.
ping -n 3 127.0.0.1 >nul

echo === restart: start (rebuilds the exe) ===
call "%~dp0start-all.cmd"
if errorlevel 1 goto failed

echo === restart: verify ===
call "%~dp0verify-deploy.cmd"

echo.
echo [ok] restart complete. Panel: http://127.0.0.1:13140/panel/
popd
endlocal
exit /b 0

:failed
echo [error] restart failed; see the messages above
popd
endlocal
exit /b 1
