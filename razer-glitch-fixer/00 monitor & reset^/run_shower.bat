rem razer-glitch-fixer.exe -noreset -allkeys
set "EXE_NAME=razer-glitch-fixer.exe"
set "EXE_ARGS=-noreset -allkeys"
rem set "EXE_ARGS=-allkeys"

powershell -NoProfile -Command "$wd = (Get-Location).Path; $exe = Join-Path -Path $wd -ChildPath $env:EXE_NAME; Start-Process -FilePath $exe -WorkingDirectory $wd -ArgumentList $env:EXE_ARGS -Verb RunAs"

pause