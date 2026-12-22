package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

var (
	// Selection (filters, combined with AND)
	flagDevObjName string
	flagInstanceID string
	flagClass      string
	flagChildClass string
	flagName       string

	// Read / export
	flagList      bool
	flagCPUInfo   bool
	flagJSON      bool
	flagExportReg string
	flagVersion   bool

	// Write
	flagDevicePriority     int
	flagDevicePolicy       int
	flagMsiSupported       int
	flagMessageNumberLimit int
	flagCPU                string
	flagRestart            bool
	flagRestartOnChange    bool
	flagDryRun             bool

	// flagsSet contains the names of all flags given on the command line.
	flagsSet = map[string]bool{}

	CLIMode bool

	// Internal switch: the GUI starts its own EXE as the ETW monitor (see etwmonitor.go).
	// Deliberately not a flag.*: it should not appear in -help and is not meant for users.
	etwMonitorMode bool
)

func inTest() bool {
	for _, arg := range os.Args {
		if strings.HasPrefix(arg, "-test.") {
			return true
		}
	}
	return false
}

const usageText = `GoInterruptPolicy %[1]s - interrupt affinity, priority and MSI settings of PCI devices

Without arguments the GUI is started (it asks for admin rights).
With arguments the program runs as a command line tool and prints to stdout.

USAGE
  GoInterruptPolicy.exe [SELECTION] [ACTION] [OPTIONS]

ACTIONS
  -list                 List devices with interrupt settings (default if only a selection is given)
  -cpuinfo              Show the CPU topology (index for -cpu, core, SMT, P/E class, cache group, NUMA)
  -export-reg <file>    Export the current settings of the selected devices (all if no selection)
                        as .reg file; "-" writes to stdout. Combined with a change it is the backup
                        taken before the change.
  -version              Print the version

SELECTION (filters are combined with AND, values are case-insensitive)
  -devobj <name,...>      PDO name, e.g. \Device\NTPNP_PCI0015
  -instanceid <id,...>    Device instance ID, e.g. "PCI\VEN_8086&DEV_15F3&..." (stable across reboots)
  -class <class,...>      Device class, e.g. Net,Display,USB,SCSIAdapter,HDC,System
  -childclass <class,...> Class of any child device, e.g. MEDIA (audio controller), Mouse, Keyboard,
                          AudioEndpoint, DiskDrive (the controller the device hangs on)
  -name <text>            Substring of the device description or friendly name

CHANGE SETTINGS (requires admin rights and a selection that matches exactly one device)
  -policy <0-5>         0=MachineDefault 1=AllCloseProcessors 2=OneCloseProcessor
                        3=AllProcessorsInMachine 4=SpecifiedProcessors 5=SpreadMessagesAcrossAllProcessors
  -cpu <list>           CPUs for policy 4, e.g. 2,4,6 or 2-5,8 (indexes from -cpuinfo)
  -priority <0-3>       0=Undefined (removes the value) 1=Low 2=Normal 3=High
  -msisupported <0|1>   0=Off (line based) 1=On (MSI/MSI-X)
  -msilimit <n>         MSI message number limit, 0=no limit (requires MSI on)
  -restart              Restart the device afterwards (always)
  -restart-on-change    Restart the device only if something was changed
  -dry-run              Validate and show the planned change without writing anything

OUTPUT
  -json                 Machine-readable JSON on stdout (also for errors: {"error":{...}})

EXIT CODES
  0 ok   1 runtime error   2 invalid arguments   3 admin rights required   4 device not found or not unique

EXAMPLES
  GoInterruptPolicy.exe -cpuinfo -json
  GoInterruptPolicy.exe -list -json
  GoInterruptPolicy.exe -list -class Net,Display
  GoInterruptPolicy.exe -export-reg backup.reg
  GoInterruptPolicy.exe -devobj \Device\NTPNP_PCI0015 -policy 4 -cpu 2,4 -dry-run -json
  GoInterruptPolicy.exe -devobj \Device\NTPNP_PCI0015 -policy 4 -cpu 2,4 -export-reg before.reg -restart-on-change -json
  GoInterruptPolicy.exe -name "Ethernet" -msisupported 1 -msilimit 0 -json

NOTES
  Changes are written to HKLM\SYSTEM\CurrentControlSet\Enum\<instance>\Device Parameters\Interrupt Management
  and take effect after a device restart (-restart) or a reboot (see "rebootRequired" in the result).
`

func printUsage(w io.Writer) {
	fmt.Fprintf(w, usageText, Version)
}

func init() {
	if inTest() || len(os.Args) < 2 {
		return
	}

	if len(os.Args) == 2 && os.Args[1] == etwMonitorFlag {
		etwMonitorMode = true
		return
	}

	// GUI with a forced language: evaluated in detectUILang.
	if len(os.Args) == 2 && strings.HasPrefix(os.Args[1], uiLangFlag) {
		return
	}

	// Any argument switches to the command line mode.
	CLIMode = true
	attachParentConsole()

	fs := flag.CommandLine
	fs.Init(os.Args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	fs.StringVar(&flagDevObjName, "devobj", "", "")
	fs.StringVar(&flagInstanceID, "instanceid", "", "")
	fs.StringVar(&flagClass, "class", "", "")
	fs.StringVar(&flagChildClass, "childclass", "", "")
	fs.StringVar(&flagName, "name", "", "")

	fs.BoolVar(&flagList, "list", false, "")
	fs.BoolVar(&flagCPUInfo, "cpuinfo", false, "")
	fs.BoolVar(&flagJSON, "json", false, "")
	fs.StringVar(&flagExportReg, "export-reg", "", "")
	fs.BoolVar(&flagVersion, "version", false, "")

	fs.StringVar(&flagCPU, "cpu", "", "")
	fs.IntVar(&flagDevicePriority, "priority", -1, "")
	fs.IntVar(&flagDevicePolicy, "policy", -1, "")
	fs.IntVar(&flagMsiSupported, "msisupported", -1, "")
	fs.IntVar(&flagMessageNumberLimit, "msilimit", -1, "")
	fs.BoolVar(&flagRestart, "restart", false, "")
	fs.BoolVar(&flagRestartOnChange, "restart-on-change", false, "")
	fs.BoolVar(&flagDryRun, "dry-run", false, "")

	// -json is looked up before parsing so that parse errors are reported in the requested format.
	for _, arg := range os.Args[1:] {
		if arg == "-json" || arg == "--json" || arg == "-json=true" || arg == "--json=true" {
			flagJSON = true
		}
	}

	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(os.Stdout)
			os.Exit(exitOK)
		}
		cliFatal(exitUsage, "%v (see -help)", err)
	}
	if fs.NArg() > 0 {
		cliFatal(exitUsage, "unexpected argument %q (see -help)", fs.Arg(0))
	}

	fs.Visit(func(f *flag.Flag) { flagsSet[f.Name] = true })
}
