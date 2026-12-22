package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Exit codes of the command line mode.
const (
	exitOK         = 0
	exitError      = 1
	exitUsage      = 2
	exitNeedsAdmin = 3
	exitNoDevice   = 4
)

const attachParentProcess = ^uintptr(0) // ATTACH_PARENT_PROCESS ((DWORD)-1)

var (
	procAttachConsole         = libKernel32.NewProc("AttachConsole")
	procFreeConsole           = libKernel32.NewProc("FreeConsole")
	procGetConsoleProcessList = libKernel32.NewProc("GetConsoleProcessList")
)

// detachOwnConsole hides the console of the GUI. The EXE is a console program: Windows 11
// 24H2+ does not create a console when started from Explorer (manifest consoleAllocationPolicy
// "detached"), older versions do. If the console belongs to this process alone it was created
// just for it and is released; the console of a calling terminal is left alone.
func detachOwnConsole() {
	if hwnd, _, _ := procGetConsoleWindow.Call(); hwnd == 0 {
		return
	}
	var pids [2]uint32
	if n, _, _ := procGetConsoleProcessList.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids))); n == 1 {
		procFreeConsole.Call()
	}
}

// attachParentConsole connects stdout/stderr to the console of the calling shell if the
// process has none (build with -H windowsgui, or started without a console because of
// consoleAllocationPolicy "detached"). Valid handles (console, pipe, file) are kept.
func attachParentConsole() {
	needOut := !validStdHandle(windows.STD_OUTPUT_HANDLE)
	needErr := !validStdHandle(windows.STD_ERROR_HANDLE)
	if !needOut && !needErr {
		return
	}

	if r, _, _ := procAttachConsole.Call(attachParentProcess); r == 0 {
		return // started without a console (e.g. Explorer, Task Scheduler)
	}

	if needOut {
		if f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
			os.Stdout = f
		}
	}
	if needErr {
		if f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
			os.Stderr = f
		}
	}
	log.SetOutput(os.Stderr)
}

func validStdHandle(std uint32) bool {
	h, err := windows.GetStdHandle(std)
	if err != nil || h == 0 || h == windows.InvalidHandle {
		return false
	}
	t, err := windows.GetFileType(h)
	return err == nil && t != windows.FILE_TYPE_UNKNOWN
}

// isElevated reports whether the process runs with an enabled Administrators group
// (UAC elevated and not restricted).
func isElevated() bool {
	sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	member, err := windows.Token(0).IsMember(sid)
	return err == nil && member
}

// relaunchElevated starts the program again with the UAC prompt ("runas").
// A forced language is passed on to the new process.
func relaunchElevated() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	dir, _ := windows.UTF16PtrFromString(cwd)
	var args *uint16
	if lang := forcedUILang(os.Args[1:]); lang != "" {
		if args, err = windows.UTF16PtrFromString(windows.EscapeArg(uiLangFlag + lang)); err != nil {
			return err
		}
	}
	return windows.ShellExecute(0, verb, file, args, dir, windows.SW_SHOWNORMAL)
}

// ---------------------------------------------------------------------------
// output

type cliError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// cliFatal prints the error (as JSON with -json) and terminates the program.
func cliFatal(code int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if flagJSON {
		writeJSON(os.Stdout, map[string]cliError{"error": {Code: code, Message: msg}})
	} else {
		fmt.Fprintln(os.Stderr, "error:", msg)
	}
	if handle != 0 {
		SetupDiDestroyDeviceInfoList(handle)
	}
	os.Exit(code)
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		log.Println(err)
	}
}

type jsonSettings struct {
	DevicePolicy       uint32 `json:"devicePolicy"`
	DevicePolicyName   string `json:"devicePolicyName"`
	DevicePriority     uint32 `json:"devicePriority"`
	DevicePriorityName string `json:"devicePriorityName"`
	CPUs               []int  `json:"cpus"`               // only used with devicePolicy 4
	MSI                string `json:"msi"`                // on, off, unsupported
	MessageNumberLimit uint32 `json:"messageNumberLimit"` // 0 = no limit
}

type jsonDevice struct {
	DevObjName     string       `json:"devObjName"`
	InstanceID     string       `json:"instanceId"`
	Name           string       `json:"name"`
	DeviceDesc     string       `json:"deviceDesc"`
	FriendlyName   string       `json:"friendlyName,omitempty"`
	Class          string       `json:"class"`
	ChildClasses   []string     `json:"childClasses"`
	Children       []jsonChild  `json:"children"` // connected devices (recursive)
	Location       string       `json:"location,omitempty"`
	Service        string       `json:"service,omitempty"`
	Driver         string       `json:"driver,omitempty"` // driver file of the service, e.g. stornvme.sys
	Disabled       bool         `json:"disabled"`
	IRQs           []int64      `json:"irqs"`
	SharedIRQWith  []string     `json:"sharedIrqWith"`  // devObjName of devices sharing a line-based IRQ
	InterruptTypes []string     `json:"interruptTypes"` // supported by the device
	MaxMSILimit    uint32       `json:"maxMsiLimit"`    // maximum number of messages supported by the device
	RegistryPath   string       `json:"registryPath,omitempty"`
	Settings       jsonSettings `json:"settings"`
}

type jsonChild struct {
	Name       string `json:"name"`
	Class      string `json:"class,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
	Disabled   bool   `json:"disabled"`
}

// cliDevices holds all enumerated devices (for the shared IRQ lookup).
var cliDevices []Device

type jsonCPU struct {
	Index           int    `json:"index"` // value for -cpu
	Core            int    `json:"core"`  // logical processors with the same core are SMT siblings
	SMTThread       int    `json:"smtThread"`
	EfficiencyClass int    `json:"efficiencyClass"` // higher = faster
	CoreType        string `json:"coreType,omitempty"`
	LastLevelCache  int    `json:"lastLevelCache"` // CPUs sharing the last level cache (e.g. CCD)
	NumaNode        int    `json:"numaNode"`
}

type jsonCPUInfo struct {
	LogicalProcessors int       `json:"logicalProcessors"`
	HyperThreading    bool      `json:"hyperThreading"`
	Hybrid            bool      `json:"hybrid"`                 // different efficiency classes (P/E cores)
	MultipleLLC       bool      `json:"multipleLastLevelCache"` // e.g. several CCDs
	NUMA              bool      `json:"numa"`
	CPUs              []jsonCPU `json:"cpus"`
}

type jsonChangeResult struct {
	Device         jsonDevice   `json:"device"`
	Before         jsonSettings `json:"before"`
	After          jsonSettings `json:"after"`
	Changed        bool         `json:"changed"`
	DryRun         bool         `json:"dryRun"`
	Restart        string       `json:"restart"` // none, planned, done, failed
	RebootRequired bool         `json:"rebootRequired"`
	BackupFile     string       `json:"backupFile,omitempty"`
}

func policyName(p uint32) string {
	switch p {
	case IrqPolicyMachineDefault:
		return "MachineDefault"
	case IrqPolicyAllCloseProcessors:
		return "AllCloseProcessors"
	case IrqPolicyOneCloseProcessor:
		return "OneCloseProcessor"
	case IrqPolicyAllProcessorsInMachine:
		return "AllProcessorsInMachine"
	case IrqPolicySpecifiedProcessors:
		return "SpecifiedProcessors"
	case IrqPolicySpreadMessagesAcrossAllProcessors:
		return "SpreadMessagesAcrossAllProcessors"
	}
	return strconv.Itoa(int(p))
}

func priorityName(p uint32) string {
	switch p {
	case 0:
		return "Undefined"
	case 1:
		return "Low"
	case 2:
		return "Normal"
	case 3:
		return "High"
	}
	return strconv.Itoa(int(p))
}

func msiName(m uint32) string {
	switch m {
	case MSI_Off:
		return "off"
	case MSI_On:
		return "on"
	case MSI_Invalid:
		return "unsupported"
	}
	return strconv.Itoa(int(m))
}

func cpuList(b Bits) []int {
	cpus := []int{}
	for i, bit := range CPUBits {
		if Has(b, bit) {
			cpus = append(cpus, i)
		}
	}
	return cpus
}

func formatCPUList(cpus []int) string {
	parts := make([]string, len(cpus))
	for i, c := range cpus {
		parts[i] = strconv.Itoa(c)
	}
	return strings.Join(parts, ",")
}

func toJSONSettings(d *Device) jsonSettings {
	return jsonSettings{
		DevicePolicy:       d.DevicePolicy,
		DevicePolicyName:   policyName(d.DevicePolicy),
		DevicePriority:     d.DevicePriority,
		DevicePriorityName: priorityName(d.DevicePriority),
		CPUs:               cpuList(d.AssignmentSetOverride),
		MSI:                msiName(d.MsiSupported),
		MessageNumberLimit: d.MessageNumberLimit,
	}
}

func displayName(d *Device) string {
	if d.FriendlyName != "" {
		return d.FriendlyName
	}
	return d.DeviceDesc
}

func toJSONDevice(d *Device) jsonDevice {
	regPath, _ := GetRegistryLocation(uintptr(d.reg))

	irqs := make([]int64, len(d.IRQLanes))
	for i, irq := range d.IRQLanes {
		irqs[i] = int64(int32(irq)) // MSI interrupts are reported as negative numbers
	}

	types := []string{}
	for _, bit := range []Bits{1, 2, 4} {
		if Has(d.InterruptTypeMap, bit) {
			types = append(types, InterruptTypeMap[bit])
		}
	}

	childClasses := d.ChildClasses
	if childClasses == nil {
		childClasses = []string{}
	}

	children := make([]jsonChild, 0, len(d.Children))
	for _, c := range d.Children {
		children = append(children, jsonChild{
			Name:       c.ResolveDisplayName(),
			Class:      c.Class,
			InstanceID: c.DeviceID,
			Disabled:   c.IsDisabled,
		})
	}

	sharedWith := []string{}
	if d.HasSharedIRQ {
		for i := range cliDevices {
			o := &cliDevices[i]
			if o.Idata.DevInst == d.Idata.DevInst {
				continue
			}
			for _, lane := range o.IRQLanes {
				if lane != 0 && slices.Contains(d.IRQLanes, lane) {
					sharedWith = append(sharedWith, o.DevObjName)
					break
				}
			}
		}
	}

	return jsonDevice{
		DevObjName:     d.DevObjName,
		InstanceID:     d.DeviceID,
		Name:           displayName(d),
		DeviceDesc:     d.DeviceDesc,
		FriendlyName:   d.FriendlyName,
		Class:          d.BaseClass,
		ChildClasses:   childClasses,
		Children:       children,
		Location:       d.LocationInformation,
		Service:        d.Service,
		Driver:         d.Module,
		Disabled:       d.IsDisabled,
		IRQs:           irqs,
		SharedIRQWith:  sharedWith,
		InterruptTypes: types,
		MaxMSILimit:    d.MaxMSILimit,
		RegistryPath:   regPath,
		Settings:       toJSONSettings(d),
	}
}

func cpuInfo() jsonCPUInfo {
	info := jsonCPUInfo{
		LogicalProcessors: len(CPUBits),
		HyperThreading:    cs.HyperThreading,
		Hybrid:            cs.EfficiencyClass,
		MultipleLLC:       cs.LastLevelCache,
		NUMA:              cs.NumaNode,
		CPUs:              []jsonCPU{},
	}

	var maxEff byte
	for _, c := range cs.CPU {
		maxEff = max(maxEff, c.EfficiencyClass)
	}

	for _, c := range cs.CPU {
		cpu := jsonCPU{
			Index:           int(c.LogicalProcessorIndex),
			Core:            int(c.CoreIndex),
			SMTThread:       int(c.LogicalProcessorIndex - c.CoreIndex),
			EfficiencyClass: int(c.EfficiencyClass),
			LastLevelCache:  int(c.LastLevelCacheIndex),
			NumaNode:        int(c.NumaNodeIndex),
		}
		if cs.EfficiencyClass {
			if c.EfficiencyClass == maxEff {
				cpu.CoreType = "P"
			} else {
				cpu.CoreType = "E"
			}
		}
		info.CPUs = append(info.CPUs, cpu)
	}
	sort.Slice(info.CPUs, func(i, j int) bool { return info.CPUs[i].Index < info.CPUs[j].Index })
	return info
}

func printDeviceTable(w io.Writer, devices []*Device) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "DEVOBJ\tCLASS\tPOLICY\tPRIORITY\tCPUS\tMSI\tLIMIT\tNAME")
	for _, d := range devices {
		limit := "-"
		if d.MsiSupported == MSI_On {
			limit = strconv.Itoa(int(d.MessageNumberLimit))
		}
		cpus := "-"
		if d.DevicePolicy == IrqPolicySpecifiedProcessors {
			cpus = formatCPUList(cpuList(d.AssignmentSetOverride))
		}
		name := displayName(d)
		if d.IsDisabled {
			name += " (disabled)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			d.DevObjName, d.BaseClass, policyName(d.DevicePolicy), priorityName(d.DevicePriority),
			cpus, msiName(d.MsiSupported), limit, name)
	}
	tw.Flush()
}

func printCPUTable(w io.Writer, info jsonCPUInfo) {
	fmt.Fprintf(w, "Logical processors: %d  HyperThreading: %v  Hybrid (P/E): %v  Multiple LLC: %v  NUMA: %v\n\n",
		info.LogicalProcessors, info.HyperThreading, info.Hybrid, info.MultipleLLC, info.NUMA)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CPU\tCORE\tSMT\tEFF\tTYPE\tLLC\tNUMA")
	for _, c := range info.CPUs {
		coreType := c.CoreType
		if coreType == "" {
			coreType = "-"
		}
		fmt.Fprintf(tw, "%d\t%d\t%d\t%d\t%s\t%d\t%d\n", c.Index, c.Core, c.SMTThread, c.EfficiencyClass, coreType, c.LastLevelCache, c.NumaNode)
	}
	tw.Flush()
}

// ---------------------------------------------------------------------------
// selection

func splitList(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, strings.ToLower(v))
		}
	}
	return out
}

func hasSelection() bool {
	return flagsSet["devobj"] || flagsSet["instanceid"] || flagsSet["class"] || flagsSet["childclass"] || flagsSet["name"]
}

func selectDevices(devices []Device) []*Device {
	devObjs := splitList(flagDevObjName)
	instanceIDs := splitList(flagInstanceID)
	classes := splitList(flagClass)
	childClasses := splitList(flagChildClass)
	name := strings.ToLower(strings.TrimSpace(flagName))

	var result []*Device
	for i := range devices {
		d := &devices[i]

		if len(devObjs) != 0 && !slices.Contains(devObjs, strings.ToLower(d.DevObjName)) {
			continue
		}

		if len(instanceIDs) != 0 && !slices.Contains(instanceIDs, strings.ToLower(d.DeviceID)) {
			continue
		}

		if len(classes) != 0 && !slices.Contains(classes, strings.ToLower(d.BaseClass)) {
			continue
		}

		if len(childClasses) != 0 && !slices.ContainsFunc(d.ChildClasses, func(c string) bool {
			return slices.Contains(childClasses, strings.ToLower(c))
		}) {
			continue
		}

		if name != "" && !strings.Contains(strings.ToLower(d.DeviceDesc), name) && !strings.Contains(strings.ToLower(d.FriendlyName), name) {
			continue
		}

		result = append(result, d)
	}

	sort.SliceStable(result, func(i, j int) bool { return displayName(result[i]) < displayName(result[j]) })
	return result
}

// parseCPUList parses "2,4,6" or "2-5,8" into an affinity mask.
func parseCPUList(s string) (Bits, error) {
	var mask Bits
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		from, to := part, part
		if a, b, ok := strings.Cut(part, "-"); ok {
			from, to = a, b
		}
		start, err := strconv.Atoi(strings.TrimSpace(from))
		if err != nil {
			return 0, fmt.Errorf("invalid CPU %q", part)
		}
		end, err := strconv.Atoi(strings.TrimSpace(to))
		if err != nil {
			return 0, fmt.Errorf("invalid CPU %q", part)
		}
		if start > end {
			return 0, fmt.Errorf("invalid CPU range %q", part)
		}
		for i := start; i <= end; i++ {
			if i < 0 || i >= len(CPUBits) {
				return 0, fmt.Errorf("CPU %d does not exist (valid: 0-%d, see -cpuinfo)", i, len(CPUBits)-1)
			}
			mask = Set(mask, CPUBits[i])
		}
	}
	if mask == ZeroBit {
		return 0, fmt.Errorf("-cpu contains no CPU")
	}
	return mask, nil
}

// ---------------------------------------------------------------------------
// actions

func exportReg(devices []*Device, path string) (int, error) {
	var b strings.Builder
	b.WriteString(strings.ReplaceAll(REG_FILE_HEADER, "\n", "\r\n"))
	for _, d := range devices {
		regPath, err := GetRegistryLocation(uintptr(d.reg))
		if err != nil || regPath == "" {
			return 0, fmt.Errorf("registry path of %s: %v", d.DevObjName, err)
		}
		b.WriteString(createRestoreRegFile(regPath, d))
	}

	if path == "-" {
		_, err := io.WriteString(os.Stdout, b.String())
		return len(devices), err
	}
	return len(devices), os.WriteFile(path, []byte(b.String()), 0o644)
}

func restartDevice(d *Device) (rebootRequired bool, err error) {
	propChangeParams := PropChangeParams{
		ClassInstallHeader: *MakeClassInstallHeader(DIF_PROPERTYCHANGE),
		StateChange:        DICS_PROPCHANGE,
		Scope:              DICS_FLAG_GLOBAL,
	}

	for range 2 {
		if err := SetupDiSetClassInstallParams(handle, &d.Idata, &propChangeParams.ClassInstallHeader, uint32(unsafe.Sizeof(propChangeParams))); err != nil {
			return false, err
		}
		if err := SetupDiCallClassInstaller(DIF_PROPERTYCHANGE, handle, &d.Idata); err != nil {
			return false, err
		}
	}

	params, err := SetupDiGetDeviceInstallParams(handle, &d.Idata)
	if err != nil {
		return false, err
	}
	return params.Flags&DI_NEEDREBOOT != 0, nil
}

func isWriteRequest() bool {
	for _, name := range []string{"policy", "priority", "cpu", "msisupported", "msilimit", "restart", "restart-on-change"} {
		if flagsSet[name] {
			return true
		}
	}
	return false
}

func validateWriteFlags() {
	if flagsSet["policy"] && (flagDevicePolicy < 0 || flagDevicePolicy > 5) {
		cliFatal(exitUsage, "-policy must be 0-5, got %d", flagDevicePolicy)
	}
	if flagsSet["priority"] && (flagDevicePriority < 0 || flagDevicePriority > 3) {
		cliFatal(exitUsage, "-priority must be 0-3, got %d", flagDevicePriority)
	}
	if flagsSet["msisupported"] && (flagMsiSupported < 0 || flagMsiSupported > 1) {
		cliFatal(exitUsage, "-msisupported must be 0 or 1, got %d", flagMsiSupported)
	}
	if flagsSet["msilimit"] && (flagMessageNumberLimit < 0 || flagMessageNumberLimit > 2048) {
		cliFatal(exitUsage, "-msilimit must be 0-2048, got %d", flagMessageNumberLimit)
	}
	if flagList || flagCPUInfo {
		cliFatal(exitUsage, "-list and -cpuinfo cannot be combined with a change")
	}
	if flagExportReg == "-" {
		cliFatal(exitUsage, "-export-reg - (stdout) cannot be combined with a change, use a file name")
	}
	if !hasSelection() {
		cliFatal(exitUsage, "a change needs a selection (-devobj, -instanceid, -class, -childclass or -name)")
	}
}

func runChange(target *Device) {
	org := *target
	planned := *target

	if flagsSet["policy"] {
		planned.DevicePolicy = uint32(flagDevicePolicy)
	}
	if flagsSet["priority"] {
		planned.DevicePriority = uint32(flagDevicePriority)
	}
	if flagsSet["cpu"] {
		mask, err := parseCPUList(flagCPU)
		if err != nil {
			cliFatal(exitUsage, "%v", err)
		}
		if planned.DevicePolicy != IrqPolicySpecifiedProcessors {
			cliFatal(exitUsage, "-cpu requires -policy 4 (current policy of the device: %d %s)", planned.DevicePolicy, policyName(planned.DevicePolicy))
		}
		planned.AssignmentSetOverride = mask
	}
	if planned.DevicePolicy == IrqPolicySpecifiedProcessors && planned.AssignmentSetOverride == ZeroBit {
		cliFatal(exitUsage, "-policy 4 requires -cpu")
	}
	if planned.DevicePolicy != IrqPolicySpecifiedProcessors {
		planned.AssignmentSetOverride = ZeroBit
	}

	if (flagsSet["msisupported"] || flagsSet["msilimit"]) && org.MsiSupported == MSI_Invalid {
		cliFatal(exitUsage, "device %s does not support MSI", org.DevObjName)
	}
	if flagsSet["msisupported"] {
		planned.MsiSupported = uint32(flagMsiSupported)
	}
	if flagsSet["msilimit"] {
		if planned.MsiSupported != MSI_On {
			cliFatal(exitUsage, "-msilimit requires MSI to be on (-msisupported 1)")
		}
		planned.MessageNumberLimit = uint32(flagMessageNumberLimit)
	}
	if planned.MsiSupported == MSI_Off {
		planned.MessageNumberLimit = 0
	}

	affinityChanged := org.DevicePolicy != planned.DevicePolicy || org.DevicePriority != planned.DevicePriority || org.AssignmentSetOverride != planned.AssignmentSetOverride
	msiChanged := org.MsiSupported != planned.MsiSupported || org.MessageNumberLimit != planned.MessageNumberLimit
	changed := affinityChanged || msiChanged
	wantRestart := flagRestart || (flagRestartOnChange && changed)

	result := jsonChangeResult{
		Before:  toJSONSettings(&org),
		After:   toJSONSettings(&planned),
		Changed: changed,
		DryRun:  flagDryRun,
		Restart: "none",
	}

	if flagDryRun {
		if wantRestart {
			result.Restart = "planned"
		}
		result.Device = toJSONDevice(&planned)
		printChangeResult(&result)
		return
	}

	if !isElevated() {
		cliFatal(exitNeedsAdmin, "changing settings requires admin rights: run from an elevated shell (or use -dry-run)")
	}

	if flagExportReg != "" {
		if _, err := exportReg([]*Device{&org}, flagExportReg); err != nil {
			cliFatal(exitError, "backup %s: %v", flagExportReg, err)
		}
		result.BackupFile = flagExportReg
	}

	if msiChanged {
		target.setMSIMode(&planned)
	}
	if affinityChanged {
		target.setAffinityPolicy(&planned)
	}

	// Verify by reading the registry again.
	target.readPolicy()
	result.After = toJSONSettings(target)
	if target.DevicePolicy != planned.DevicePolicy || target.DevicePriority != planned.DevicePriority ||
		target.AssignmentSetOverride != planned.AssignmentSetOverride || target.MsiSupported != planned.MsiSupported ||
		target.MessageNumberLimit != planned.MessageNumberLimit {
		cliFatal(exitError, "the registry does not contain the expected values after writing (expected %+v, found %+v)", toJSONSettings(&planned), result.After)
	}

	if wantRestart {
		rebootRequired, err := restartDevice(target)
		if err != nil {
			result.Restart = "failed"
			result.RebootRequired = true
			log.Println("restart:", err)
		} else {
			result.Restart = "done"
			result.RebootRequired = rebootRequired
		}
	} else if changed {
		result.RebootRequired = true // takes effect after a device restart or reboot
	}

	result.Device = toJSONDevice(target)
	printChangeResult(&result)
	if result.Restart == "failed" {
		SetupDiDestroyDeviceInfoList(handle)
		os.Exit(exitError)
	}
}

func printChangeResult(r *jsonChangeResult) {
	if flagJSON {
		writeJSON(os.Stdout, r)
		return
	}

	prefix := ""
	if r.DryRun {
		prefix = "[dry-run] "
	}
	fmt.Printf("%s%s (%s)\n", prefix, r.Device.Name, r.Device.DevObjName)
	row := func(label, before, after string) {
		mark := " "
		if before != after {
			mark = "*"
		}
		fmt.Printf("  %s %-20s %-36s -> %s\n", mark, label, before, after)
	}
	row("DevicePolicy", fmt.Sprintf("%d %s", r.Before.DevicePolicy, r.Before.DevicePolicyName), fmt.Sprintf("%d %s", r.After.DevicePolicy, r.After.DevicePolicyName))
	row("DevicePriority", fmt.Sprintf("%d %s", r.Before.DevicePriority, r.Before.DevicePriorityName), fmt.Sprintf("%d %s", r.After.DevicePriority, r.After.DevicePriorityName))
	row("CPUs", formatCPUList(r.Before.CPUs), formatCPUList(r.After.CPUs))
	row("MSI", r.Before.MSI, r.After.MSI)
	row("MessageNumberLimit", strconv.Itoa(int(r.Before.MessageNumberLimit)), strconv.Itoa(int(r.After.MessageNumberLimit)))

	switch {
	case !r.Changed:
		fmt.Println("No changes.")
	case r.DryRun:
		fmt.Println("Nothing written (dry-run).")
	}
	if r.BackupFile != "" {
		fmt.Println("Backup:", r.BackupFile)
	}
	switch r.Restart {
	case "planned":
		fmt.Println("The device would be restarted.")
	case "done":
		if r.RebootRequired {
			fmt.Println("Device could not be restarted. Changes will take effect the next time you reboot.")
		} else {
			fmt.Println("Device successfully restarted.")
		}
	case "failed":
		fmt.Println("Device restart failed. Changes will take effect the next time you reboot.")
	default:
		if r.Changed && !r.DryRun {
			fmt.Println("Changes take effect after a device restart (-restart) or a reboot.")
		}
	}
}

// runCLI executes the command line mode and returns the exit code.
func runCLI() int {
	if flagVersion {
		if flagJSON {
			writeJSON(os.Stdout, map[string]string{"version": Version})
		} else {
			fmt.Println(Version)
		}
		return exitOK
	}

	write := isWriteRequest()
	if flagDryRun && !write {
		cliFatal(exitUsage, "-dry-run needs a change (-policy, -cpu, -priority, -msisupported, -msilimit, -restart)")
	}
	if write {
		validateWriteFlags()
	}

	// Without an action a selection (or only -json) means -list.
	if !write && !flagCPUInfo && flagExportReg == "" {
		flagList = true
	}

	cs.Init()

	if flagCPUInfo && !flagList && flagExportReg == "" {
		info := cpuInfo()
		if flagJSON {
			writeJSON(os.Stdout, info)
		} else {
			printCPUTable(os.Stdout, info)
		}
		return exitOK
	}

	var devices []Device
	devices, handle = FindAllDevices()
	defer SetupDiDestroyDeviceInfoList(handle)
	updateIRQSharing(devices)
	cliDevices = devices

	selected := selectDevices(devices)
	if hasSelection() && len(selected) == 0 {
		cliFatal(exitNoDevice, "no device matches the selection (see -list)")
	}

	if write {
		if len(selected) != 1 {
			names := make([]string, len(selected))
			for i, d := range selected {
				names[i] = fmt.Sprintf("%s (%s)", d.DevObjName, displayName(d))
			}
			cliFatal(exitNoDevice, "the selection matches %d devices, a change needs exactly one: %s", len(selected), strings.Join(names, "; "))
		}
		runChange(selected[0])
		return exitOK
	}

	if flagExportReg != "" {
		n, err := exportReg(selected, flagExportReg)
		if err != nil {
			cliFatal(exitError, "export: %v", err)
		}
		if flagExportReg == "-" {
			return exitOK
		}
		if !flagList && !flagCPUInfo {
			if flagJSON {
				writeJSON(os.Stdout, map[string]any{"exported": n, "file": flagExportReg})
			} else {
				fmt.Printf("Exported %d devices to %s\n", n, flagExportReg)
			}
			return exitOK
		}
		fmt.Fprintf(os.Stderr, "Exported %d devices to %s\n", n, flagExportReg)
	}

	if flagJSON {
		list := make([]jsonDevice, len(selected))
		for i, d := range selected {
			list[i] = toJSONDevice(d)
		}
		if flagCPUInfo {
			writeJSON(os.Stdout, map[string]any{"cpuInfo": cpuInfo(), "devices": list})
		} else {
			writeJSON(os.Stdout, list)
		}
		return exitOK
	}

	if flagCPUInfo {
		printCPUTable(os.Stdout, cpuInfo())
		fmt.Println()
	}
	printDeviceTable(os.Stdout, selected)
	return exitOK
}
