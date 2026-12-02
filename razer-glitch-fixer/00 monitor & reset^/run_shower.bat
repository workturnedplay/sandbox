rem razer-glitch-fixer.exe -noreset -allkeys
set "EXE_NAME=razer-glitch-fixer.exe"

rem echo will not reset
rem set "EXE_ARGS=-noreset -allkeys -noexit"

echo will reset because reset has a change to cause the glitch anew
set "EXE_ARGS=-allkeys  -noexit"

powershell -NoProfile -Command "$wd = (Get-Location).Path; $exe = Join-Path -Path $wd -ChildPath $env:EXE_NAME; Start-Process -FilePath $exe -WorkingDirectory $wd -ArgumentList $env:EXE_ARGS -Verb RunAs"

pause