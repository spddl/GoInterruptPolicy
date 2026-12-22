package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestEtwClipVisible(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"short", "abc", 5, "abc"},
		{"truncated", "abcdef", 3, "abc\x1b[0m"},
		{"ANSI does not count", "\x1b[1mabc\x1b[0m", 3, "\x1b[1mabc\x1b[0m"},
		{"ANSI not cut apart", "ab\x1b[32mcd\x1b[0m", 3, "ab\x1b[32mc\x1b[0m"},
		{"umlauts", "äöüß", 2, "äö\x1b[0m"},
	}
	for _, tt := range tests {
		if got := etwClipVisible(tt.in, tt.n); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestEtwRenderFrame(t *testing.T) {
	agg := newEtwAgg()
	agg.SetFreq(1_000_000_000)
	agg.AddImage(0xFFFFF80000000000, 0x1000, `\drivers\stornvme.sys`)
	agg.AddImage(0xFFFFF80000010000, 0x1000, `\drivers\ntoskrnl.exe`)
	for i := range 100 {
		ts := uint64(50_000_000_000) + uint64(i)*1_000_000
		agg.record(etwISR, 4, 0xFFFFF80000000100, ts, ts-25_000)
	}
	agg.record(etwDPC, 1, 0xFFFFF80000010100, 50_100_000_000, 50_100_000_000-1000)

	devs := []Device{{
		FriendlyName: "Samsung SSD 990 PRO", Module: "stornvme.sys", Class: "SCSIAdapter",
		DevicePolicy: IrqPolicySpecifiedProcessors, AssignmentSetOverride: 1 << 4,
	}}
	snap := agg.Snapshot(5)
	frame := etwRenderFrame(&snap, devs, etwSessionStats{}, 83*time.Second, 160, 30)

	for _, want := range []string{"\x1b[H", "Samsung SSD 990 PRO", "CPU 4 (100 %)", "✓ CPUs 4", "ntoskrnl.exe", "uptime", "25 us", "\x1b[1;96mSamsung SSD 990 PRO\x1b[0m (ISR", "CPU overview"} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame does not contain %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "\x1b[2J") {
		t.Errorf("frame must not clear the screen (flicker)")
	}
	for _, l := range strings.Split(frame, "\n") {
		if len([]rune(l)) > 800 {
			t.Errorf("line too long: %d", len(l))
		}
	}
}

// TestEtwLive starts a real kernel session (requires administrator) and checks that the
// durations are plausible. Only with ETW_LIVE=1.
func TestEtwLive(t *testing.T) {
	if os.Getenv("ETW_LIVE") == "" {
		t.Skip("ETW_LIVE not set")
	}
	if err := etwStartSession(); err != nil {
		t.Fatal(err)
	}
	defer etwStopSession()

	var qpf int64
	if err := queryPerformanceFrequency(&qpf); err != nil {
		t.Fatal(err)
	}
	agg := newEtwAgg()
	done := etwConsume(agg.Handle, func(h etwLogfileHeader) {
		t.Logf("Header: PerfFreq=%d QPF=%d PointerSize=%d CPUs=%d", h.PerfFreq, qpf, h.PointerSize, h.NumberOfProcessors)
		freq := uint64(qpf)
		if h.PerfFreq > 0 {
			freq = uint64(h.PerfFreq)
		}
		agg.SetFreq(freq)
	})

	time.Sleep(5 * time.Second)
	sess, err := etwQuerySession()
	if err != nil {
		t.Error(err)
	}
	snap := agg.Snapshot(5)
	if err := etwStopSession(); err != nil {
		t.Error(err)
	}
	res := <-done
	if res.Err != nil {
		t.Error(res.Err)
	}
	t.Logf("Realtime after stop: Events=%d (snapshot after 5 s: %d)", agg.Snapshot(5).Events, snap.Events)

	t.Logf("Events=%d unresolved=%d lost=%d buffersLost=%d rtLost=%d", snap.Events, snap.Unresolved, sess.EventsLost, sess.LogBuffersLost, sess.RealTimeBuffersLost)
	for i := range min(len(snap.Modules), 8) {
		m := &snap.Modules[i]
		t.Logf("%-16s ISR=%-6d DPC=%-6d rate=%7.0f/s busy=%5.2f%% p99=%-8s max=%-8s topCPU=%d (%.0f%%)",
			m.Name, m.ISR, m.DPC, m.RatePerSec, m.BusyShare*100, etwFormatDuration(m.P99Ns), etwFormatDuration(m.MaxNs), m.TopCPU, m.TopShare*100)
	}
	if snap.Events == 0 {
		t.Fatal("no events")
	}
	if frac := float64(snap.Unresolved) / float64(snap.Events); frac > 0.2 {
		t.Errorf("too many unresolvable routines: %.1f %%", frac*100)
	}
	for i := range snap.Modules {
		m := &snap.Modules[i]
		if m.P99Ns > uint64(time.Second) {
			t.Errorf("%s: p99 %s implausible (wrong time base?)", m.Name, etwFormatDuration(m.P99Ns))
		}
	}
}

// TestEtwLiveFrame renders a frame with real devices and measurements (only with ETW_LIVE=1).
func TestEtwLiveFrame(t *testing.T) {
	if os.Getenv("ETW_LIVE") == "" {
		t.Skip("ETW_LIVE not set")
	}
	devs, h := FindAllDevices()
	handle = h
	for i := range devs {
		devs[i].IRQAffinity = devIRQAffinities(devs[i].Idata.DevInst)
	}
	if err := etwStartSession(); err != nil {
		t.Fatal(err)
	}
	defer etwStopSession()

	var qpf int64
	_ = queryPerformanceFrequency(&qpf)
	agg := newEtwAgg()
	done := etwConsume(agg.Handle, func(h etwLogfileHeader) { agg.SetFreq(uint64(h.PerfFreq)) })
	time.Sleep(6 * time.Second)
	snap := agg.Snapshot(5)
	sess, _ := etwQuerySession()
	_ = etwStopSession()
	<-done

	frame := etwRenderFrame(&snap, devs, sess, 6*time.Second, 190, 48)
	plain := regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`).ReplaceAllString(frame, "")
	t.Log("\n" + plain)
	t.Logf("devices/modules: %d devices, %d with a service", len(devs), func() (n int) {
		for i := range devs {
			if devs[i].Module != "" {
				n++
			}
		}
		return
	}())
}

// TestEtwMonitorProcess checks the GUI-side lifecycle with a real EXE (ETW_EXE=path):
// start with raised priority, session is running, stopping it by name ends the monitor.
func TestEtwMonitorProcess(t *testing.T) {
	exe := os.Getenv("ETW_EXE")
	if exe == "" {
		t.Skip("ETW_EXE not set")
	}
	proc, err := startEtwMonitorExe(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(proc)

	time.Sleep(6 * time.Second)
	if ev, _ := windows.WaitForSingleObject(proc, 0); ev != uint32(windows.WAIT_TIMEOUT) {
		t.Fatal("monitor is no longer running")
	}
	class, err := windows.GetPriorityClass(proc)
	if err != nil || class != windows.ABOVE_NORMAL_PRIORITY_CLASS {
		t.Errorf("priority class %#x (err %v), want ABOVE_NORMAL", class, err)
	}
	st, err := etwQuerySession()
	if err != nil {
		t.Fatalf("session is not running: %v", err)
	}
	t.Logf("Session: %+v", st)

	if err := etwStopSession(); err != nil {
		t.Fatal(err)
	}
	if ev, _ := windows.WaitForSingleObject(proc, 15000); ev != windows.WAIT_OBJECT_0 {
		t.Fatal("monitor does not exit after the session was stopped")
	}
	var code uint32
	_ = windows.GetExitCodeProcess(proc, &code)
	t.Logf("exit code %d", code)

	if _, err := etwQuerySession(); err == nil {
		t.Error("Session existiert noch")
	}
}

func TestEtwAggReset(t *testing.T) {
	agg := newEtwAgg()
	agg.SetFreq(1_000_000_000)
	agg.AddImage(0xFFFFF80000000000, 0x1000, `\drivers\stornvme.sys`)
	agg.record(etwISR, 4, 0xFFFFF80000000100, 50_000_000_000, 50_000_000_000-1000)
	if snap := agg.Snapshot(5); snap.Events != 1 {
		t.Fatalf("Events = %d", snap.Events)
	}
	agg.Reset()
	if snap := agg.Snapshot(5); snap.Events != 0 || len(snap.Modules) != 0 || len(snap.Vectors) != 0 {
		t.Fatalf("after reset: %+v", snap)
	}
	// The module mapping and the time base are kept.
	agg.record(etwISR, 4, 0xFFFFF80000000100, 51_000_000_000, 51_000_000_000-1000)
	snap := agg.Snapshot(5)
	if len(snap.Modules) != 1 || snap.Modules[0].Name != "stornvme.sys" || snap.Modules[0].P99Ns == 0 {
		t.Errorf("after reset: %+v", snap.Modules)
	}
}

// After a policy change there is no verdict until the measurement has been restarted.
func TestEtwNoVerdictAfterPolicyChange(t *testing.T) {
	r := etwDevResult{Events: 10, BasisISR: true, Policy: IrqPolicySpecifiedProcessors, Expected: 1 << 4, InMaskShare: 1}
	if note, _ := etwNote(&r); !strings.Contains(note, "✓") {
		t.Errorf("without a change: %q", note)
	}
	r.PolicyChanged = true
	note, color := etwNote(&r)
	if strings.ContainsAny(note, "✓✗") || color != "" || !strings.Contains(note, "press r") {
		t.Errorf("after a change: %q", note)
	}
}

// A frame taller than the window makes the console scroll: scrolling back would then show the
// table several times.
func TestEtwFrameFitsWindow(t *testing.T) {
	agg := newEtwAgg()
	agg.SetFreq(1_000_000_000)
	agg.AddImage(0xFFFFF80000000000, 0x1000, `\drivers\stornvme.sys`)
	for i := range 100 {
		ts := uint64(50_000_000_000) + uint64(i)*1_000_000
		agg.record(etwISR, i%8, 0xFFFFF80000000100, ts, ts-25_000)
	}
	devs := []Device{{FriendlyName: "Samsung SSD 990 PRO", Module: "stornvme.sys", Class: "SCSIAdapter",
		DevicePolicy: IrqPolicySpecifiedProcessors, AssignmentSetOverride: 1 << 4}}
	snap := agg.Snapshot(5)
	for _, height := range []int{10, 20, 30, 60} {
		frame := etwRenderFrame(&snap, devs, etwSessionStats{}, time.Second, 160, height)
		if n := strings.Count(frame, "\n"); n > height-1 {
			t.Errorf("height %d: %d lines", height, n)
		}
		if c := strings.Count(frame, "Interrupts on"); c > 1 {
			t.Errorf("height %d: table header %dx", height, c)
		}
	}
}

func TestEtwUSBListToggle(t *testing.T) {
	agg := newEtwAgg()
	agg.SetFreq(1_000_000_000)
	snap := agg.Snapshot(5)
	devs := []Device{
		{FriendlyName: "xHCI A", DeviceID: `PCI\VEN_1022&DEV_15B7&SUBSYS_1\4&1`, Class: "USB (USB)", DevObjName: `\Device\A`,
			Children: []ChildInfo{{Class: "USB", DeviceDesc: "Device", FriendlyName: "DX3 Pro+", DeviceID: `USB\VID_152A&PID_8750\6&1`}}},
		{FriendlyName: "xHCI B", DeviceID: `PCI\VEN_1022&DEV_15B6&SUBSYS_1\4&2`, Class: "USB (USB)", DevObjName: `\Device\B`},
	}
	defer func() { etwShowUSB = false }()

	etwShowUSB = false
	if f := etwRenderFrame(&snap, devs, etwSessionStats{}, time.Second, 160, 50); strings.Contains(f, "not a measurement") {
		t.Errorf("USB list must not appear by default")
	}
	etwShowUSB = true
	f := etwRenderFrame(&snap, devs, etwSessionStats{}, time.Second, 160, 50)
	for _, want := range []string{"not a measurement", "DX3 Pro+ [152A:8750]", `No devices attached: 1022:15B6 \Device\B`} {
		if !strings.Contains(f, want) {
			t.Errorf("missing %q:\n%s", want, f)
		}
	}
}
