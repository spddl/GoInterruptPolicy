package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Monitor process (the same EXE with the internal flag "--etw-monitor") with a live console.
// The GUI starts it via startEtwMonitor and stops the session itself after the process has ended.

const etwMonitorFlag = "--etw-monitor"

var (
	procAllocConsole          = libKernel32.NewProc("AllocConsole")
	procGetConsoleWindow      = libKernel32.NewProc("GetConsoleWindow")
	procSetConsoleTitleW      = libKernel32.NewProc("SetConsoleTitleW")
	procSetConsoleOutputCP    = libKernel32.NewProc("SetConsoleOutputCP")
	procSetConsoleCtrlHandler = libKernel32.NewProc("SetConsoleCtrlHandler")
)

// startEtwMonitor starts the monitor process in a new console.
// No AllocConsole in the GUI process: closing the console would otherwise terminate the GUI.
func startEtwMonitor() (windows.Handle, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	return startEtwMonitorExe(exe)
}

func startEtwMonitorExe(exe string) (windows.Handle, error) {
	cmdline, err := windows.UTF16PtrFromString(windows.EscapeArg(exe) + " " + etwMonitorFlag)
	if err != nil {
		return 0, err
	}
	si := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{}))}
	var pi windows.ProcessInformation
	// ABOVE_NORMAL: does not affect ISRs/DPCs, but events are lost less often.
	flags := uint32(windows.CREATE_NEW_CONSOLE | windows.ABOVE_NORMAL_PRIORITY_CLASS)
	if err := windows.CreateProcess(nil, cmdline, nil, nil, false, flags, nil, nil, &si, &pi); err != nil {
		return 0, fmt.Errorf("CreateProcess: %w", err)
	}
	windows.CloseHandle(pi.Thread)
	return pi.Process, nil
}

// etwOpenConsole returns the output handle of the (possibly new) console with VT mode enabled.
// In a GUI build (-H windowsgui) CREATE_NEW_CONSOLE does not create a console, so the
// monitor process gets one itself via AllocConsole. In a console build it already exists.
func etwOpenConsole() (windows.Handle, error) {
	if hwnd, _, _ := procGetConsoleWindow.Call(); hwnd == 0 {
		if r, _, err := procAllocConsole.Call(); r == 0 {
			return 0, fmt.Errorf("AllocConsole: %w", err)
		}
	}
	// The output is UTF-8; without this code page non-ASCII characters show up garbled.
	procSetConsoleOutputCP.Call(65001)
	name, _ := windows.UTF16PtrFromString("CONOUT$")
	out, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("CONOUT$: %w", err)
	}
	var mode uint32
	if err := windows.GetConsoleMode(out, &mode); err == nil {
		// ENABLE_PROCESSED_OUTPUT | ENABLE_VIRTUAL_TERMINAL_PROCESSING
		_ = windows.SetConsoleMode(out, mode|0x1|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	}
	title, _ := windows.UTF16PtrFromString("GoInterruptPolicy ETW Monitor")
	procSetConsoleTitleW.Call(uintptr(unsafe.Pointer(title)))
	return out, nil
}

func etwConsoleSize(out windows.Handle) (width, height int) {
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(out, &info); err != nil {
		return 120, 30
	}
	return int(info.Window.Right-info.Window.Left) + 1, int(info.Window.Bottom-info.Window.Top) + 1
}

func etwWriteConsole(out windows.Handle, s string) {
	b := []byte(s)
	var n uint32
	_ = windows.WriteFile(out, b, &n, nil)
}

// runEtwMonitor is the entry point of the monitor process. It returns the exit code.
func runEtwMonitor() int {
	out, err := etwOpenConsole()
	if err != nil {
		return 2
	}
	fail := func(msg string, err error) int {
		etwWriteConsole(out, fmt.Sprintf("\x1b[?25h\n%s: %v\n\nThis window closes in 15 s.\n", msg, err))
		time.Sleep(15 * time.Second)
		return 1
	}

	// Do not leave the session orphaned when the console is closed (the GUI stops it as well).
	procSetConsoleCtrlHandler.Call(windows.NewCallback(func(ctrl uint32) uintptr {
		etwStopSession()
		return 0 // not handled: default behavior (process exit)
	}), 1)

	var devs []Device
	devs, handle = FindAllDevices()
	refreshAffinities := func() {
		for i := range devs {
			devs[i].IRQAffinity = devIRQAffinities(devs[i].Idata.DevInst)
		}
	}
	refreshAffinities()

	if err := etwStartSession(); err != nil {
		return fail("Could not start the trace session (administrator rights?)", err)
	}

	var qpf int64
	_ = queryPerformanceFrequency(&qpf)
	agg := newEtwAgg()
	done := etwConsume(agg.Handle, func(h etwLogfileHeader) {
		freq := uint64(qpf)
		if h.PerfFreq > 0 {
			freq = uint64(h.PerfFreq)
		}
		agg.SetFreq(freq)
	})

	// Policies at the start of the measurement: later changes make the verdict unreliable (key r).
	type policySig struct {
		policy uint32
		mask   Bits
	}
	baseline := map[string]policySig{}
	resetBaseline := func() {
		for i := range devs {
			baseline[devs[i].DevObjName] = policySig{devs[i].DevicePolicy, devs[i].AssignmentSetOverride}
			devs[i].PolicyChanged = false
		}
	}
	resetBaseline()

	if len(cs.CPU) == 0 {
		cs.Init() // CPU topology (L3, core) for the CPU overview
	}

	keys := make(chan rune, 8)
	go etwReadKeys(keys)

	etwWriteConsole(out, "\x1b[2J\x1b[H\x1b[?25l")
	start := time.Now()
	var noticeUntil time.Time
	var lastFrame string
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	n := 0
	for {
		select {
		case res := <-done:
			etwStopSession()
			msg := "\x1b[?25h\n\nMeasurement finished."
			if res.Err != nil {
				msg += " (" + res.Err.Error() + ")"
			}
			etwWriteConsole(out, msg+"\n")
			time.Sleep(2 * time.Second)
			return 0
		case k := <-keys:
			switch k {
			case 'r', 'R':
				agg.Reset()
				resetBaseline()
				start = time.Now()
				etwNotice, noticeUntil = "measurement restarted", time.Now().Add(4*time.Second)
			case 'h', 'H':
				etwShowHelp = !etwShowHelp
			case 'u', 'U':
				etwShowUSB = !etwShowUSB
			case 's', 'S':
				path, err := etwSaveSnapshot(agg, devs, time.Since(start))
				if err != nil {
					etwNotice = "could not save: " + err.Error()
				} else {
					etwNotice = "saved " + path
				}
				noticeUntil = time.Now().Add(8 * time.Second)
			}
		case <-tick.C:
			n++
			if n%2 == 0 { // re-read the policies every 2 s
				for i := range devs {
					devs[i].readPolicy()
					if b, ok := baseline[devs[i].DevObjName]; ok {
						devs[i].PolicyChanged = b.policy != devs[i].DevicePolicy || (devs[i].DevicePolicy == IrqPolicySpecifiedProcessors && b.mask != devs[i].AssignmentSetOverride)
					}
				}
				refreshAffinities()
			}
			if time.Now().After(noticeUntil) {
				etwNotice = ""
			}
			w, h := etwConsoleSize(out)
			sess, _ := etwQuerySession()
			snap := agg.Snapshot(5)
			lastFrame = etwRenderFrame(&snap, devs, sess, time.Since(start), w, h)
			etwWriteConsole(out, lastFrame)
		}
	}
}

// etwNotice is a short message in the header line (only written by the monitor's main loop).
var etwNotice string

// etwPlainCells replaces the color blocks of the map with characters (for the text file).
var etwPlainCells bool

// etwInputRecord corresponds to INPUT_RECORD (20 bytes); for key presses Event contains KEY_EVENT_RECORD.
type etwInputRecord struct {
	EventType uint16
	_         uint16
	Event     [16]byte
}

var procReadConsoleInputW = libKernel32.NewProc("ReadConsoleInputW")

// etwReadKeys reads key presses from the console.
func etwReadKeys(keys chan<- rune) {
	name, _ := windows.UTF16PtrFromString("CONIN$")
	in, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return
	}
	for {
		var rec etwInputRecord
		var read uint32
		if r, _, _ := procReadConsoleInputW.Call(uintptr(in), uintptr(unsafe.Pointer(&rec)), 1, uintptr(unsafe.Pointer(&read))); r == 0 {
			return
		}
		// KEY_EVENT: bKeyDown (4 bytes), wRepeatCount, wVirtualKeyCode, wVirtualScanCode, uChar (WCHAR)
		if read == 1 && rec.EventType == 1 && rec.Event[0] != 0 {
			if ch := rune(uint16(rec.Event[10]) | uint16(rec.Event[11])<<8); ch != 0 {
				select {
				case keys <- ch:
				default:
				}
			}
		}
	}
}

// etwSaveSnapshot writes the current state as text (without colors) to the desktop.
func etwSaveSnapshot(agg *etwAgg, devs []Device, elapsed time.Duration) (string, error) {
	dir, err := os.UserHomeDir()
	if err != nil {
		dir = os.TempDir()
	} else if d := filepath.Join(dir, "Desktop"); dirExists(d) {
		dir = d
	}
	snap := agg.Snapshot(5)
	sess, _ := etwQuerySession()
	etwPlainCells = true
	frame := etwRenderFrame(&snap, devs, sess, elapsed, 200, 400)
	etwPlainCells = false
	plain := etwAnsiRe.ReplaceAllString(frame, "")
	path := filepath.Join(dir, "GoInterruptPolicy-monitor-"+time.Now().Format("20060102-150405")+".txt")
	return path, os.WriteFile(path, []byte(plain), 0o644)
}

var etwAnsiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// --- Rendering ---------------------------------------------------------------

// For text the console only uses ASCII (plus ANSI colors): this keeps the columns aligned in every
// font and code page. Only ✓ and ✗ appear in the last column.
const (
	etwColCPU    = 6
	etwColRuns   = 22
	etwColDur    = 8
	etwColSep    = " | "
	etwMaxMapCPU = 128 // limit the width of the CPU map
)

// etwBlock draws a filled bar segment (spaces with a background color).
func etwBlock() string {
	if etwPlainCells {
		return "#"
	}
	return "\x1b[48;5;33m \x1b[0m"
}

// etwShowHelp shows the explanation at the end (key h).
var etwShowHelp = true

// etwShowUSB shows the list of USB controllers (key u).
var etwShowUSB bool

type etwTable struct {
	nameW int
}

func (t etwTable) row(name, cpu, p99, runsOn, note string) string {
	return fmt.Sprintf("%-*s"+etwColSep+"%*s"+etwColSep+"%*s"+etwColSep+"%-*s"+etwColSep+"%s",
		t.nameW, etwClip(name, t.nameW), etwColCPU, cpu, etwColDur, p99, etwColRuns, runsOn, note)
}

// etwRunsOn tells where the device's interrupts arrive (ISR, otherwise all events of its own drivers).
func etwRunsOn(r *etwDevResult) string {
	if r.Ambiguous || r.Events == 0 || r.TopCPU < 0 {
		return "-"
	}
	used := 0
	for _, c := range r.Basis {
		if c > 0 {
			used++
		}
	}
	if used <= 1 {
		return fmt.Sprintf("CPU %d (100 %%)", r.TopCPU)
	}
	return fmt.Sprintf("%d CPUs, top %d (%d %%)", used, r.TopCPU, int(r.TopShare*100))
}

// etwRenderFrame builds the complete frame (cursor home, no clear sequence, line remainders
// are erased with \x1b[K) for a single write → flicker-free.
func etwRenderFrame(snap *etwSnapshot, devs []Device, sess etwSessionStats, elapsed time.Duration, width, height int) string {
	width = min(max(width, 80), 220)
	// Disabled devices do not generate interrupts. They would otherwise be shown with the load of
	// shared modules (e.g. ndis.sys of an active network adapter).
	devs = slices.DeleteFunc(slices.Clone(devs), func(d Device) bool { return d.IsDisabled })
	// The frame must never be taller than the window: otherwise the console scrolls, and scrolling back
	// shows the table several times. Lines carry a priority; if space is short, the least
	// important ones are dropped first (2 = extra info, 1 = help, 0 = core).
	type outLine struct {
		text string
		prio int
	}
	var out []outLine
	prio := 0
	line := func(format string, args ...any) {
		out = append(out, outLine{etwClipVisible(fmt.Sprintf(format, args...), width-1), prio})
	}

	// Number of CPUs shown
	n := int(sysInfo.NumberOfProcessors)
	for i := range snap.Modules {
		n = max(n, len(snap.Modules[i].CPUCount))
	}
	for i := range snap.CPUs {
		n = max(n, snap.CPUs[i].CPU+1)
	}
	n = min(max(n, 1), etwMaxMapCPU)

	// Only show diagnostic values if they affect the measurement.
	head := fmt.Sprintf("GoInterruptPolicy ETW Monitor   uptime %s", elapsed.Truncate(time.Second))
	if sess.EventsLost > 0 {
		head += fmt.Sprintf("   \x1b[33mlost %d events\x1b[0m", sess.EventsLost)
	}
	if snap.Events > 0 {
		if u := float64(snap.Unresolved) / float64(snap.Events) * 100; u >= 5 {
			head += fmt.Sprintf("   \x1b[33m%.0f %% of the events could not be attributed\x1b[0m", u)
		}
	}
	if etwNotice != "" {
		head += "   \x1b[1;96m" + etwNotice + "\x1b[0m"
	}
	line("%s", head)

	groups := etwModuleGroups(devs)
	type devRow struct {
		dev      *Device
		res      etwDevResult
		mismatch bool
	}
	var rows []*devRow
	var shared []string // devices with their own policy whose driver is shared by several devices
	used := map[string]bool{}
	for i := range devs {
		res, ok := etwResultFor(&devs[i], snap, groups)
		if (!ok || res.Ambiguous) && devs[i].DevicePolicy == IrqPolicyMachineDefault {
			continue // without events and without a policy there is nothing to show
		}
		if res.Ambiguous {
			shared = append(shared, fmt.Sprintf("%s (%s)", etwDeviceName(&devs[i]), etwPolicyName(&res)))
			continue
		}
		for _, m := range res.Modules {
			used[m] = true
		}
		rows = append(rows, &devRow{&devs[i], res, res.Verifiable() && !res.OK()})
	}
	// Deviations first: that is where the user has to act.
	slices.SortFunc(rows, func(x, y *devRow) int {
		if x.mismatch != y.mismatch {
			if x.mismatch {
				return -1
			}
			return 1
		}
		return cmp.Compare(y.res.BusyShare, x.res.BusyShare)
	})

	t := etwTable{}
	t.nameW = min(max(width-etwColCPU-etwColDur-etwColRuns-4*len(etwColSep)-24, 16), 40)

	line("")
	line("\x1b[1m%s\x1b[0m", t.row("Device", "CPU %", "p99", "Interrupts on", "Policy"))
	fill := func(w int) string { return strings.Repeat("-", w) }
	line("%s", strings.Join([]string{fill(t.nameW), fill(etwColCPU), fill(etwColDur), fill(etwColRuns), fill(24)}, "-+-"))

	usb := etwUSBControllers(devs)
	maxRows := max(height-24, 5)
	partial := false
	for i, r := range rows {
		if i >= maxRows {
			line("... %d more devices", len(rows)-i)
			break
		}
		note, color := etwNote(&r.res)
		partial = partial || r.res.ClassPartial
		line("%s\x1b[0m", t.row(etwDeviceName(r.dev), etwCPUPct(&r.res), etwDurOrDash(&r.res), etwRunsOn(&r.res), color+note))
	}
	if len(rows) == 0 {
		line("(no events yet)")
	}
	prio = 2
	if partial {
		line("\x1b[2mn/a: the driver stack is shared (e.g. ndis.sys, dxgkrnl.sys), so the load cannot be assigned to this device alone; where the interrupts arrive is still exact.\x1b[0m")
	}
	if len(shared) > 0 {
		// Devices with fixed CPUs first: the user deliberately set a policy for them.
		slices.SortStableFunc(shared, func(x, y string) int {
			return cmp.Compare(strings.Count(y, "(CPUs "), strings.Count(x, "(CPUs "))
		})
		line("\x1b[2mNot measurable (driver shared with other devices): %s\x1b[0m", strings.Join(etwCompactNames(shared), ", "))
	}

	// Modules without a device (kernel/libraries): no interrupt policy possible, hence only one line.
	var rest []string
	for i := range snap.Modules {
		m := &snap.Modules[i]
		if used[m.Name] || len(rest) >= 4 {
			continue
		}
		entry := fmt.Sprintf("%s %.1f %%", m.Name, m.BusyShare*100)
		if g := groups[m.Name]; g > 1 {
			entry += fmt.Sprintf(" (shared by %d devices)", g)
		}
		rest = append(rest, entry)
	}
	if len(rest) > 0 {
		line("\x1b[2mNot assignable to a single device: %s\x1b[0m", strings.Join(rest, ", "))
	}

	// ISRs of KMDF drivers run through wdf01000.sys. Only vector, rate and CPU are measured;
	// the data does not reveal which device a vector belongs to.
	var vecs []etwVectorRow
	for _, v := range snap.Vectors {
		if v.Module == "wdf01000.sys" && v.Count > 0 {
			vecs = append(vecs, v)
		}
	}
	slices.SortFunc(vecs, func(x, y etwVectorRow) int { return cmp.Compare(y.Count, x.Count) })
	if len(vecs) > 0 {
		line("\x1b[2mInterrupts of KMDF drivers (wdf01000.sys) by vector; the device behind a vector is not known:\x1b[0m")
		for i, v := range vecs {
			if i == 3 {
				break
			}
			top, total := 0, uint64(0)
			for cpu, c := range v.CPUCount {
				total += c
				if c > v.CPUCount[top] {
					top = cpu
				}
			}
			line("    vector %d: %.0f/s, %.0f %% on CPU %d", v.Vector, float64(v.Count)/max(elapsed.Seconds(), 1), float64(v.CPUCount[top])/float64(total)*100, top)
		}
	}

	// USB controllers (key u): which devices are attached to which controller, to help distribute
	// devices better. Nothing is measured here. Controllers without devices share a single line.
	if len(usb) > 0 && etwShowUSB {
		line("")
		line("\x1b[1mUSB controllers\x1b[0m \x1b[2m(attached devices; not a measurement)\x1b[0m")
		var empty []string
		for _, c := range usb {
			if len(c.Devices) == 0 {
				empty = append(empty, c.PCIID+" "+etwUSBIdent(c.Dev))
				continue
			}
			res, _ := etwResultFor(c.Dev, snap, groups)
			line("%s \x1b[2m[%s]\x1b[0m  \x1b[1;96m%s\x1b[0m  policy: %s  -  %d devices", etwClip(etwDeviceName(c.Dev), 60), c.PCIID, etwUSBIdent(c.Dev), etwPolicyName(&res), len(c.Devices))
			line("    \x1b[2m%s\x1b[0m", strings.Join(c.Devices, ", "))
		}
		if len(empty) > 0 {
			line("\x1b[2mNo devices attached: %s\x1b[0m", strings.Join(empty, ", "))
		}
	}

	// CPU overview: load, devices pinned by policy and measured causes per CPU
	help := []string{
		"ISR = the interrupt itself: the CPU stops and runs a short piece of driver code.",
		"DPC = follow-up work the driver starts right after the ISR (usually on the same CPU).",
		"p99 = 99 % of the ISR/DPC runs were shorter than this. Same core number = SMT siblings (one physical core).",
		"Look for: a quiet CPU for latency-critical devices (audio, GPU) | ✗ = policy not in effect (restart the device or reboot)",
		"          two busy devices on SMT siblings slow each other | a high p99 = rare long stalls for everything on that CPU",
	}
	footer := 2
	if etwShowHelp {
		footer += len(help)
	}
	prio = 0
	line("")
	line("\x1b[1mCPU overview\x1b[0m \x1b[2m(last 5 s; load = share of CPU time in ISR/DPC, bar 0-25 %%)\x1b[0m")
	for _, l := range etwCPUOverview(snap, devs, etwModuleOwners(devs, groups), n, max(height-1-len(out)-footer, 4)) {
		line("%s", l)
	}

	prio = 1
	line("")
	line("\x1b[2mKeys: r = restart measurement (after a policy change) | s = save as text | u = USB controllers | h = show/hide help. Stop: close this window.\x1b[0m")
	if etwShowHelp {
		for _, h := range help {
			line("\x1b[2m%s\x1b[0m", h)
		}
	}

	// If the frame does not fit into the window, the last lines of the least important class are dropped.
	for maxLines := max(height-1, 5); len(out) > maxLines; {
		drop := 0
		for i, l := range out {
			if l.prio >= out[drop].prio {
				drop = i
			}
		}
		out = slices.Delete(out, drop, drop+1)
	}

	var b strings.Builder
	b.WriteString("\x1b[H")
	for _, l := range out {
		b.WriteString(l.text)
		b.WriteString("\x1b[K\n")
	}
	b.WriteString("\x1b[J")
	return b.String()
}

// etwCompactNames merges equal entries: "A (x)", "A (x)" -> "A (x) x2".
func etwCompactNames(names []string) []string {
	var out []string
	counts := map[string]int{}
	for _, n := range names {
		if counts[n] == 0 {
			out = append(out, n)
		}
		counts[n]++
	}
	for i, n := range out {
		if counts[n] > 1 {
			out[i] = fmt.Sprintf("%s x%d", n, counts[n])
		}
	}
	return out
}

// etwClipVisible truncates s to n visible characters. ANSI sequences (ESC [ ... letter) do not
// count and are never cut apart; after a cut the formatting is reset.
func etwClipVisible(s string, n int) string {
	visible := 0
	inEsc := false
	for i, r := range s {
		switch {
		case inEsc:
			if r >= '@' && r <= '~' && r != '[' {
				inEsc = false
			}
		case r == '\x1b':
			inEsc = true
		default:
			if visible == n {
				return s[:i] + "\x1b[0m"
			}
			visible++
		}
	}
	return s
}

func etwDeviceName(d *Device) string {
	if d.FriendlyName != "" {
		return d.FriendlyName
	}
	return d.DeviceDesc
}

// etwClip truncates s to n characters; truncation is indicated by "~" (ASCII).
func etwClip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "~"
}

// etwPolicyName describes the configured policy.
func etwPolicyName(r *etwDevResult) string {
	switch r.Policy {
	case IrqPolicyMachineDefault:
		return "default"
	case IrqPolicyAllCloseProcessors:
		return "all close CPUs"
	case IrqPolicyOneCloseProcessor:
		return "one close CPU"
	case IrqPolicyAllProcessorsInMachine:
		return "all CPUs"
	case IrqPolicySpecifiedProcessors:
		return "CPUs " + etwCPUList(r.Expected)
	case IrqPolicySpreadMessagesAcrossAllProcessors:
		return "spread messages"
	}
	return fmt.Sprintf("%d", r.Policy)
}

// etwNote returns status and policy including the ANSI color for the last column. Proven statements only:
// there is a verdict only if ISRs were measured and the values clearly belong to the device.
func etwNote(r *etwDevResult) (note, color string) {
	policy := etwPolicyName(r)
	switch {
	case r.PolicyChanged:
		policy += " (changed since measurement start, press r)"
	case r.Ambiguous:
		policy += fmt.Sprintf(" (not measurable: driver module shared by %d devices)", r.Shared)
	case r.Events == 0:
		policy += " (no interrupts seen)"
	case r.HasMask() && !r.BasisISR:
		policy += " (no ISR seen, cannot verify)"
	case r.Verifiable() && r.OK():
		policy = "✓ " + policy
		color = "\x1b[32m"
	case r.Verifiable():
		policy = fmt.Sprintf("✗ %s, ran on CPU %d", policy, r.TopCPU)
		if osNote := etwOSNote(r); osNote != "" {
			policy += " (" + osNote + ")"
		}
		color = "\x1b[33m"
	}
	return policy, color
}

// etwOwner describes which device uses a module.
type etwOwner struct {
	Name   string
	Own    bool // the module is the device's driver (otherwise a class module such as ndis.sys)
	Shared int  // number of devices using the module
}

// etwModuleOwners maps modules to devices. Modules without a device are missing.
func etwModuleOwners(devs []Device, groups map[string]int) map[string]etwOwner {
	owners := map[string]etwOwner{}
	for i := range devs {
		for _, m := range etwDeviceModules(&devs[i]) {
			owners[m] = etwOwner{etwDeviceName(&devs[i]), m == devs[i].Module, groups[m]}
		}
	}
	return owners
}

// etwSourceName names the source of an ISR/DPC for the CPU overview. A device name (highlighted)
// only appears if the module belongs to exactly one device; DPCs of a class module (e.g. ndis.sys)
// may also originate from other adapters and keep the module name.
func etwSourceName(owners map[string]etwOwner, module string, kind etwKind) string {
	if o, ok := owners[module]; ok {
		switch {
		case o.Shared > 1:
			return fmt.Sprintf("%s \x1b[2m(shared by %d devices)\x1b[0m", module, o.Shared)
		case o.Own || kind == etwISR:
			return "\x1b[1;96m" + o.Name + "\x1b[0m"
		}
	}
	return "\x1b[2m" + module + "\x1b[0m"
}

// etwCPUPct formats the load; "n/a" if parts of the driver stack are shared.
func etwCPUPct(r *etwDevResult) string {
	if r.ClassPartial {
		return "n/a"
	}
	return fmt.Sprintf("%.1f", r.BusyShare*100)
}

// etwDurOrDash returns the p99 of the device's own driver; without own events there is no value.
func etwDurOrDash(r *etwDevResult) string {
	if r.P99Ns == 0 && r.ClassPartial {
		return "-"
	}
	return etwFormatDuration(r.P99Ns)
}
