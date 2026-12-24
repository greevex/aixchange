@echo off
rem axc for harnesses that run hooks from cmd or PowerShell: finds Git Bash (WSL bash has another home) and calls axc.
setlocal
set "B=%ProgramFiles%\Git\bin\bash.exe"
if not exist "%B%" set "B=%LocalAppData%\Programs\Git\bin\bash.exe"
if not exist "%B%" for /f "delims=" %%G in ('where git 2^>nul') do if exist "%%~dpG..\bin\bash.exe" set "B=%%~dpG..\bin\bash.exe"
if not exist "%B%" exit /b 0
"%B%" "%~dp0axc" %*
