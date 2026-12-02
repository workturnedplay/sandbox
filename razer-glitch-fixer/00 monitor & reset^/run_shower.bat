rem razer-glitch-fixer.exe -noreset -allkeys
set "EXE_NAME=razer-glitch-fixer.exe"

echo will not reset
set "EXE_ARGS=-noreset -allkeys -noexit"

rem echo will reset because reset has a change to cause the glitch anew
rem set "EXE_ARGS=-allkeys  -noexit"

powershell -NoProfile -Command "$wd = (Get-Location).Path; $exe = Join-Path -Path $wd -ChildPath $env:EXE_NAME; Start-Process -FilePath $exe -WorkingDirectory $wd -ArgumentList $env:EXE_ARGS -Verb RunAs"

pause