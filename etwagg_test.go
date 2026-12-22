package main

import (
	"testing"
)

func TestEtwHistIndexAndUpper(t *testing.T) {
	// The value must always lie in the bucket [upper bound of the predecessor, upper bound).
	for _, v := range []uint64{0, 1, 7, 8, 9, 15, 16, 100, 1000, 38_000, 1 << 20, 1<<40 + 12345, 1<<63 + 1} {
		idx := etwHistIndex(v)
		if idx < 0 || idx >= etwHistBuckets {
			t.Fatalf("index %d for %d out of range", idx, v)
		}
		upper := etwHistUpper(idx)
		var lower uint64
		if idx > 0 {
			lower = etwHistUpper(idx - 1)
		}
		if v < lower || (upper != 0 && v >= upper) { // upper==0: overflow in the topmost bucket
			t.Errorf("v=%d idx=%d is not in [%d,%d)", v, idx, lower, upper)
		}
	}
}

func TestEtwHistQuantile(t *testing.T) {
	tests := []struct {
		name   string
		values []uint64
		q      float64
		minOK  uint64
		maxOK  uint64
	}{
		{"empty", nil, 0.99, 0, 0},
		{"single value", []uint64{5000}, 0.99, 5000, 5000}, // limited by the maximum
		{"p50 of 1..100 µs", seq(1000, 100_000, 1000), 0.5, 50_000, 57_000},
		{"p99 with outlier", append(seq(1000, 99_000, 1000), 500_000), 0.99, 99_000, 112_000},
		{"p100 is the maximum", append(seq(1000, 99_000, 1000), 500_000), 1.0, 500_000, 500_000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var h etwHist
			for _, v := range tt.values {
				h.Add(v)
			}
			got := h.Quantile(tt.q)
			if got < tt.minOK || got > tt.maxOK {
				t.Errorf("Quantile(%v) = %d, want %d..%d", tt.q, got, tt.minOK, tt.maxOK)
			}
		})
	}
}

func TestEtwHistMerge(t *testing.T) {
	var a, b, all etwHist
	for i, v := range seq(1000, 200_000, 1000) {
		all.Add(v)
		if i%2 == 0 {
			a.Add(v)
		} else {
			b.Add(v)
		}
	}
	a.Merge(&b)
	if a.n != all.n || a.max != all.max {
		t.Fatalf("n/max: %d/%d instead of %d/%d", a.n, a.max, all.n, all.max)
	}
	for _, q := range []float64{0.5, 0.9, 0.99, 0.999} {
		if a.Quantile(q) != all.Quantile(q) {
			t.Errorf("q=%v: merged %d, direct %d", q, a.Quantile(q), all.Quantile(q))
		}
	}
}

func TestTicksToNs(t *testing.T) {
	tests := []struct {
		ticks, freq, want uint64
	}{
		{0, 10_000_000, 0},
		{10, 10_000_000, 1000},                              // 10 MHz: 1 tick = 100 ns
		{10_000_000, 10_000_000, 1e9},                       // exactly one second
		{3, 3_000_000_000, 1},                               // 3 GHz
		{1 << 50, 10_000_000, (1 << 50) / 10_000_000 * 1e9}, // no overflow for large values (a remainder of 0 is not guaranteed)
		{5, 0, 0}, // unknown frequency
	}
	for _, tt := range tests {
		got := ticksToNs(tt.ticks, tt.freq)
		if tt.ticks == 1<<50 { // only check the order of magnitude
			if got < tt.want || got > tt.want+1e9 {
				t.Errorf("ticksToNs(%d,%d)=%d, want ~%d", tt.ticks, tt.freq, got, tt.want)
			}
			continue
		}
		if got != tt.want {
			t.Errorf("ticksToNs(%d,%d)=%d, want %d", tt.ticks, tt.freq, got, tt.want)
		}
	}
}

func TestEtwAggModuleResolution(t *testing.T) {
	a := newEtwAgg()
	a.AddImage(0xFFFFF80000000000, 0x1000, `\SystemRoot\system32\ntoskrnl.exe`)
	a.AddImage(0xFFFFF80000002000, 0x2000, `\SystemRoot\System32\drivers\StorNVMe.sys`)
	a.AddImage(0x00007FF600000000, 0x1000, `C:\user\app.exe`) // user mode: ignored

	tests := []struct {
		name string
		addr uint64
		want string
	}{
		{"start of ntoskrnl", 0xFFFFF80000000000, "ntoskrnl.exe"},
		{"end of ntoskrnl", 0xFFFFF80000000FFF, "ntoskrnl.exe"},
		{"gap", 0xFFFFF80000001000, etwUnknownModule},
		{"start of stornvme", 0xFFFFF80000002000, "stornvme.sys"},
		{"middle of stornvme", 0xFFFFF80000003000, "stornvme.sys"},
		{"after stornvme", 0xFFFFF80000004000, etwUnknownModule},
		{"before all", 0xFFFFF7FFFFFFFFFF, etwUnknownModule},
		{"user mode ignored", 0x00007FF600000010, etwUnknownModule},
	}
	for _, tt := range tests {
		if got := a.Module(tt.addr); got != tt.want {
			t.Errorf("%s: Module(%#x) = %q, want %q", tt.name, tt.addr, got, tt.want)
		}
	}

	// A new image covers the old one (driver unloaded and reloaded at the same address).
	a.AddImage(0xFFFFF80000002000, 0x1000, `\drivers\other.sys`)
	if got := a.Module(0xFFFFF80000002800); got != "other.sys" {
		t.Errorf("after overlap: %q", got)
	}
	if got := a.Module(0xFFFFF80000003800); got != etwUnknownModule {
		t.Errorf("old remainder must be gone: %q", got)
	}
}

func TestEtwAggRecordAndSnapshot(t *testing.T) {
	a := newEtwAgg()
	a.SetFreq(1_000_000_000) // 1 tick = 1 ns
	a.AddImage(0xFFFFF80000000000, 0x1000, `\drivers\nic.sys`)
	a.AddImage(0xFFFFF80000010000, 0x1000, `\drivers\gpu.sys`)

	const sec = 1_000_000_000
	// nic.sys: 10 events/s on CPU 4 for 3 seconds, 20 µs each; plus 2 outliers on CPU 0
	for s := 100; s < 103; s++ {
		for i := 0; i < 10; i++ {
			ts := uint64(s)*sec + uint64(i)*1000
			a.record(etwDPC, 4, 0xFFFFF80000000100, ts, ts-20_000)
		}
	}
	a.record(etwISR, 0, 0xFFFFF80000000100, 102*sec+500_000, 102*sec+500_000-300_000)
	a.record(etwISR, 0, 0xFFFFF80000000100, 102*sec+600_000, 102*sec+600_000-5_000)
	a.record(etwDPC, 2, 0xFFFFF80000010100, 102*sec+700_000, 102*sec+700_000-1_000)
	a.record(etwDPC, 2, 0xDEAD, 102*sec+800_000, 102*sec+800_000-1_000) // not resolvable

	snap := a.Snapshot(3)
	if snap.Events != 34 || snap.Unresolved != 1 {
		t.Fatalf("Events=%d Unresolved=%d", snap.Events, snap.Unresolved)
	}
	if len(snap.Modules) != 3 || snap.Modules[0].Name != "nic.sys" {
		t.Fatalf("Module: %+v", snap.Modules)
	}
	nic := snap.Modules[0]
	if nic.ISR != 2 || nic.DPC != 30 {
		t.Errorf("ISR/DPC = %d/%d", nic.ISR, nic.DPC)
	}
	if nic.TopCPU != 4 || nic.TopShare < 0.93 || nic.TopShare > 0.94 { // 30 of 32
		t.Errorf("TopCPU=%d TopShare=%v", nic.TopCPU, nic.TopShare)
	}
	if nic.MaxNs != 300_000 {
		t.Errorf("MaxNs=%d", nic.MaxNs)
	}
	if want := 32.0 / 3; nic.RatePerSec < want-0.01 || nic.RatePerSec > want+0.01 {
		t.Errorf("RatePerSec=%v, want %v", nic.RatePerSec, want)
	}
	if len(nic.CPUCount) != 5 || nic.CPUCount[4] != 30 || nic.CPUCount[0] != 2 {
		t.Errorf("CPUCount=%v", nic.CPUCount)
	}

	if len(snap.CPUs) != 5 || snap.CPUs[4].DPCCount != 30 || snap.CPUs[0].ISRCount != 2 {
		t.Errorf("CPUs=%+v", snap.CPUs)
	}
}

func TestEtwRingWindow(t *testing.T) {
	var r etwRing
	for s := int64(0); s < 25; s++ { // longer than the window: old buckets are overwritten
		r.add(s, 100)
	}
	ev, busy := r.sum(24, 5)
	if ev != 5 || busy != 500 {
		t.Errorf("window 5: ev=%d busy=%d", ev, busy)
	}
	ev, _ = r.sum(24, etwLiveWindow)
	if ev != etwLiveWindow {
		t.Errorf("window %d: ev=%d", etwLiveWindow, ev)
	}
	if ev, _ = r.sum(100, 5); ev != 0 {
		t.Errorf("window without data: ev=%d", ev)
	}
}

func seq(from, to, step uint64) []uint64 {
	var out []uint64
	for v := from; v <= to; v += step {
		out = append(out, v)
	}
	return out
}

// The list of causes of a CPU covers the sliding window: old load must no longer
// appear, current load must be listed with module, kind and interrupt source.
func TestEtwAggWhyBusy(t *testing.T) {
	a := newEtwAgg()
	a.SetFreq(1_000_000_000) // 1 tick = 1 ns
	a.AddImage(0xFFFFF80000000000, 0x1000, `\drivers\old.sys`)
	a.AddImage(0xFFFFF80000010000, 0x1000, `\drivers\gpu.sys`)
	a.AddImage(0xFFFFF80000020000, 0x1000, `\drivers\net.sys`)

	const sec = uint64(1_000_000_000)
	ev := func(kind etwKind, cpu int, routine, ts, ns uint64, vec etwVec) {
		a.recordVec(kind, cpu, routine, ts, ts-ns, vec)
	}
	for s := uint64(100); s <= 104; s++ { // old load: only seconds 100..104
		for i := range uint64(10) {
			ev(etwDPC, 5, 0xFFFFF80000000100, s*sec+i*1000, 200_000, etwVec{})
		}
	}
	for s := uint64(110); s <= 114; s++ { // current load
		for i := range uint64(20) {
			ev(etwISR, 5, 0xFFFFF80000010100, s*sec+i*1000, 50_000, etwVec{valid: true, vector: 0x63, msg: 0})
		}
		for i := range uint64(10) {
			ev(etwDPC, 5, 0xFFFFF80000020100, s*sec+500_000+i*1000, 10_000, etwVec{})
		}
	}

	snap := a.Snapshot(5)
	var row *etwCPURow
	for i := range snap.CPUs {
		if snap.CPUs[i].CPU == 5 {
			row = &snap.CPUs[i]
		}
	}
	if row == nil || len(row.Why) != 2 {
		t.Fatalf("Why: %+v", row)
	}
	// gpu.sys: 20 ISRs x 50 us per second = 0.1 % of the CPU time; net.sys: 10 x 10 us = 0.01 %
	gpu, net := row.Why[0], row.Why[1]
	if gpu.Module != "gpu.sys" || gpu.Kind != etwISR || gpu.Events != 100 || gpu.Vector != "vec 0x63 msg 0" {
		t.Errorf("contributor 1: %+v", gpu)
	}
	if gpu.BusyShare < 0.00099 || gpu.BusyShare > 0.00101 {
		t.Errorf("gpu.sys BusyShare=%v, want 0.001", gpu.BusyShare)
	}
	if net.Module != "net.sys" || net.Kind != etwDPC || net.Events != 50 {
		t.Errorf("contributor 2: %+v", net)
	}
	if row.ISRShare < 0.00099 || row.ISRShare > 0.00101 || row.DPCShare < 0.000099 || row.DPCShare > 0.000101 {
		t.Errorf("ISR/DPC share in the window: %v / %v", row.ISRShare, row.DPCShare)
	}
	for _, c := range row.Why {
		if c.Module == "old.sys" {
			t.Errorf("old load (old.sys) must not appear in the window: %+v", c)
		}
	}

	// Interrupt sources since the start
	if len(snap.Vectors) != 1 || snap.Vectors[0].Module != "gpu.sys" || snap.Vectors[0].Vector != 0x63 || snap.Vectors[0].Count != 100 {
		t.Errorf("Vectors: %+v", snap.Vectors)
	}
}

func TestEtwAggWindowReachesStart(t *testing.T) {
	a := newEtwAgg()
	a.SetFreq(1_000_000_000)
	a.AddImage(0xFFFFF80000000000, 0x1000, `\drivers\old.sys`)
	const sec = uint64(1_000_000_000)
	for s := uint64(100); s <= 102; s++ {
		ts := s*sec + 1000
		a.recordVec(etwDPC, 1, 0xFFFFF80000000100, ts, ts-100_000, etwVec{})
	}
	snap := a.Snapshot(5) // window 98..102 reaches back before the start: everything counts
	var dpc uint64
	for _, c := range snap.CPUs {
		if c.CPU == 1 && len(c.Why) == 1 {
			dpc = c.Why[0].Events
		}
	}
	if dpc != 3 {
		t.Errorf("DPC events in the window = %d, want 3", dpc)
	}
}

func TestEtwVecLabel(t *testing.T) {
	if got := etwVecLabel(0x63, 0); got != "vec 0x63 msg 0" {
		t.Errorf("%q", got)
	}
	if got := etwVecLabel(0xb0, -1); got != "vec 0xb0" {
		t.Errorf("%q", got)
	}
}
