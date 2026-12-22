@echo off

SET filename=GoInterruptPolicy

net session >nul 2>&1
set nilIsAdmin=%errorLevel%

@REM UI language for testing: en, de, fr, es, ru, hi (empty = Windows display language)
set "lang=en"

:loop
cls

@REM set tags="debug AMD 5900X"
@REM set tags="debug AMD 9950X3D"
@REM set tags="debug Intel 11400HPECORES"
@REM set tags="debug Intel 11400H"
@REM set tags="debug Intel 13600KF"
@REM set tags="debug Intel 13900"
@REM set tags="debug Intel 13900WithoutHT"
@REM set tags="debug AMD Fake2CCD12CoreHT"
@REM set tags="debug Intel Fake8Threads"
@REM set tags="debug Intel FakeNumaCCD12Core"
@REM set tags="%*"

if %nilIsAdmin% EQU 0 (
  go run -tags=%tags% -buildvcs=false . --ui-lang=%lang%
  ) else (
  go build -tags=%tags% -buildvcs=false -o %filename%_debug.exe && %filename%_debug.exe --ui-lang=%lang%
)

pause
goto loop

@REM IF %ERRORLEVEL% EQU 0 %filename%.exe -devobj \Device\NTPNP_PCI0015 -policy 4 -cpu 1,2,3 -restart
@REM IF %ERRORLEVEL% EQU 0 %filename%.exe -devobj \Device\NTPNP_PCI0015 -policy 4 -cpu 1,2,3,4 -restart-on-change
@REM IF %ERRORLEVEL% EQU 0 %filename%.exe -devobj \Device\NTPNP_PCI0015 -msisupported 0
