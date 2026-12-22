# GoInterruptPolicy
[![Downloads][1]][2] [![GitHub stars][3]][4]

[1]: https://img.shields.io/github/downloads/spddl/GoInterruptPolicy/total.svg
[2]: https://github.com/spddl/GoInterruptPolicy/releases "Downloads"

[3]: https://img.shields.io/github/stars/spddl/GoInterruptPolicy.svg
[4]: https://github.com/spddl/GoInterruptPolicy/stargazers "GitHub stars"

I just tried to create a better version of the "Interrupt Affinity Policy" and "MSI Mode" Tool

![screenshot](https://github.com/user-attachments/assets/522292a5-1e43-458e-b645-7e9d03e6cf30)

## Features
- Change device policy, priority, MSI mode and MSI limit, for one or several devices at once
- See which peripherals are connected to which controller
- Spot devices that share an IRQ
- Browse devices as a list or as a tree by type, connection or driver
- Enable, disable and restart devices
- Export settings as a `.reg` file
- Measure core-to-core latency to help you choose a CPU
- Watch live which CPUs handle the interrupts (ETW monitor)
- Command line mode with JSON output for scripts
- Available in English, German, French, Spanish, Russian and Hindi (follows the Windows display language)

## Usage
Download the latest version from the [releases page](https://github.com/spddl/GoInterruptPolicy/releases) and start it. The GUI asks for admin rights.

Double-click a device to edit its settings. Changes take effect after the device is restarted or after a reboot.

> **Before you change anything:** export the current settings of the device. Restarting a device interrupts it for a moment: the screen may go black or the network connection may drop.

### Choosing CPUs
On the systems tested so far, Windows only honored "Specified Processors" when exactly one CPU was selected. With several CPUs, the interrupts fell back to CPU 0. Selecting multiple CPUs is therefore marked as experimental.

### Checking the result
Click **Start measurement** to open the ETW monitor. It shows the interrupt load per device and CPU, and whether a policy is in effect. Some devices share a driver and cannot be measured individually.

| Key | Action |
|---|---|
| `r` | Restart the measurement, e.g. after changing a policy |
| `s` | Save the current view as a text file |
| `u` | Show or hide USB controllers and their devices |
| `h` | Show or hide the help |

## Command line
Any argument starts the command line mode. Reading and `-dry-run` work without admin rights, changing settings requires them.

```bat
:: List all devices
GoInterruptPolicy.exe -list

:: Show the CPU topology
GoInterruptPolicy.exe -cpuinfo

:: Back up the settings of all devices
GoInterruptPolicy.exe -export-reg backup.reg

:: Preview a change without writing anything
GoInterruptPolicy.exe -devobj \Device\NTPNP_PCI0015 -policy 4 -cpu 4 -dry-run

:: Back up, apply the change and restart the device if something changed
GoInterruptPolicy.exe -devobj \Device\NTPNP_PCI0015 -policy 4 -cpu 4 -export-reg before.reg -restart-on-change
```

A change must match exactly one device. For scripts, use `-instanceid`, which stays the same across reboots, and add `-json` for machine-readable output. Run `GoInterruptPolicy.exe -help` for all options and exit codes.

## Building
Requires [Go](https://go.dev/dl/).

```bat
go build -trimpath -ldflags="-w -s" -o GoInterruptPolicy.exe
```
