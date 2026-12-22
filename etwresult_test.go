package main

import "testing"

func TestEtwDeviceModules(t *testing.T) {
	tests := []struct {
		name string
		dev  Device
		want []string
	}{
		{"service only", Device{Module: "xhci.sys", Class: "USB"}, []string{"xhci.sys"}},
		{"NVMe: storport added", Device{Module: "stornvme.sys", Class: "SCSIAdapter (DiskDrive)"}, []string{"stornvme.sys", "storport.sys"}},
		{"NIC: ndis added", Device{Module: "e2f.sys", Class: "Net"}, []string{"e2f.sys", "ndis.sys"}},
		{"GPU", Device{Module: "nvlddmkm.sys", Class: "Display"}, []string{"nvlddmkm.sys", "dxgkrnl.sys"}},
		{"no duplicate", Device{Module: "storport.sys", Class: "HDC"}, []string{"storport.sys"}},
		{"without service", Device{Class: "Net"}, []string{"ndis.sys"}},
	}
	for i := range tests {
		tt := &tests[i]
		got := etwDeviceModules(&tt.dev)
		if len(got) != len(tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
			}
		}
	}
}

func TestEtwResultFor(t *testing.T) {
	snap := etwSnapshot{Modules: []etwModuleRow{
		{Name: "stornvme.sys", ISR: 10, DPC: 90, P99Ns: 38_000, MaxNs: 90_000, CPUCount: []uint64{0, 0, 0, 0, 99, 0, 0, 0, 0, 1}},
		{Name: "storport.sys", ISR: 0, DPC: 100, P99Ns: 20_000, MaxNs: 40_000, CPUCount: []uint64{0, 0, 0, 0, 100}},
		{Name: "ndis.sys", ISR: 50, P99Ns: 5_000, MaxNs: 9_000, CPUCount: []uint64{50}, ISRCPU: []uint64{50}},
	}}

	nvme := Device{Module: "stornvme.sys", Class: "SCSIAdapter", DevicePolicy: IrqPolicySpecifiedProcessors, AssignmentSetOverride: 1 << 4}
	nic := Device{Module: "e2f.sys", Class: "Net", DevicePolicy: IrqPolicySpecifiedProcessors, AssignmentSetOverride: 1 << 4}
	free := Device{Module: "xhci.sys", Class: "USB"}
	groups := etwModuleGroups([]Device{nvme, nic, free})

	res, ok := etwResultFor(&nvme, &snap, groups)
	if !ok || res.Events != 100 { // stornvme.sys (100); the DPCs of storport.sys do not certainly belong to this device
		t.Fatalf("nvme: ok=%v events=%d", ok, res.Events)
	}
	if res.TopCPU != 4 || !res.HasMask() || !res.OK() || res.Shared != 1 || !res.ClassPartial {
		t.Errorf("nvme: %+v", res)
	}

	res, ok = etwResultFor(&nic, &snap, groups)
	if !ok || res.OK() || res.TopCPU != 0 {
		t.Fatalf("nic (policy CPU4, measured CPU0): ok=%v %+v", ok, res)
	}

	if _, ok = etwResultFor(&free, &snap, groups); ok {
		t.Errorf("device without events must not return a result")
	}

	// If two devices share the module, the values belong to neither of them.
	shared := etwModuleGroups([]Device{nvme, nic, free, {Module: "stornvme.sys", Class: "SCSIAdapter"}})
	res, ok = etwResultFor(&nvme, &snap, shared)
	if !ok || !res.Ambiguous || res.Events != 0 || res.Verifiable() {
		t.Errorf("shared module: %+v", res)
	}
}

func TestEtwFormatDuration(t *testing.T) {
	tests := map[uint64]string{
		0: "0 ns", 850: "850 ns", 1500: "1.5 us", 38_000: "38 us", 38_400: "38 us", 250_000: "250 us", 1_234_567: "1.2 ms",
	}
	for ns, want := range tests {
		if got := etwFormatDuration(ns); got != want {
			t.Errorf("%d: %q, want %q", ns, got, want)
		}
	}
}

// The policy applies to the interrupt (ISR). DPCs may run elsewhere without this being
// counted as a deviation.
func TestEtwResultUsesISRForPolicy(t *testing.T) {
	snap := etwSnapshot{Modules: []etwModuleRow{{
		Name: "dxgkrnl.sys", ISR: 10, DPC: 90,
		CPUCount: []uint64{0, 0, 0, 0, 10, 0, 0, 0, 0, 90},
		ISRCPU:   []uint64{0, 0, 0, 0, 10},
	}}}
	dev := Device{Module: "dxgkrnl.sys", DevicePolicy: IrqPolicySpecifiedProcessors, AssignmentSetOverride: 1 << 4}
	res, ok := etwResultFor(&dev, &snap, nil)
	if !ok || !res.BasisISR || !res.OK() || res.TopCPU != 4 {
		t.Errorf("ISR inside the policy, DPC outside must be OK: %+v", res)
	}

	// ISR outside the policy → deviation, even if the DPCs happen to match
	snap.Modules[0].ISRCPU = []uint64{0, 0, 0, 0, 0, 0, 0, 0, 0, 10}
	snap.Modules[0].CPUCount = []uint64{0, 0, 0, 0, 90, 0, 0, 0, 0, 10}
	res, _ = etwResultFor(&dev, &snap, nil)
	if res.OK() || res.TopCPU != 9 {
		t.Errorf("ISR outside the policy must deviate: %+v", res)
	}

	// Without ISR events (DPCs only) the DPCs are evaluated
	snap.Modules[0].ISRCPU = nil
	res, _ = etwResultFor(&dev, &snap, nil)
	if res.BasisISR || res.TopCPU != 4 {
		t.Errorf("fallback to DPCs: %+v", res)
	}
}

func TestEtwModuleGroupsCountAllAttributionModules(t *testing.T) {
	devs := []Device{
		{Module: "stornvme.sys", Class: "SCSIAdapter"},
		{Module: "stornvme.sys", Class: "SCSIAdapter"},
		{Module: "storahci.sys", Class: "HDC"},
		{Module: "nvlddmkm.sys", Class: "Display (Monitor)"},
	}
	groups := etwModuleGroups(devs)
	if groups["storport.sys"] != 3 || groups["stornvme.sys"] != 2 || groups["nvlddmkm.sys"] != 1 || groups["dxgkrnl.sys"] != 1 {
		t.Errorf("groups = %v", groups)
	}

	snap := etwSnapshot{Modules: []etwModuleRow{
		{Name: "dxgkrnl.sys", ISR: 5, CPUCount: []uint64{0, 0, 5}, ISRCPU: []uint64{0, 0, 5}},
		{Name: "storport.sys", ISR: 5, CPUCount: []uint64{5}, ISRCPU: []uint64{5}},
	}, Vectors: []etwVectorRow{
		{Module: "dxgkrnl.sys", Vector: 0x63, Msg: 0, Count: 5},
		{Module: "storport.sys", Vector: 0x50, Msg: 0, Count: 2},
		{Module: "storport.sys", Vector: 0x50, Msg: 1, Count: 2},
		{Module: "storport.sys", Vector: 0x50, Msg: 2, Count: 1},
	}}
	gpu, ok := etwResultFor(&devs[3], &snap, groups)
	if !ok || gpu.Shared != 1 || gpu.Sources != "vec 0x63 msg 0" {
		t.Errorf("GPU: ok=%v shared=%d sources=%q", ok, gpu.Shared, gpu.Sources)
	}
	nvme, _ := etwResultFor(&devs[0], &snap, groups)
	if nvme.Shared != 3 || !nvme.Ambiguous || nvme.Sources != "" {
		t.Errorf("NVMe: shared=%d ambiguous=%v sources=%q", nvme.Shared, nvme.Ambiguous, nvme.Sources)
	}
}

// The affinity assigned by the system proves independently of ETW whether a policy was applied.
func TestEtwOSNote(t *testing.T) {
	policy := Bits(0x5554) // CPUs 2,4,...,14
	tests := []struct {
		name string
		res  etwDevResult
		want string
	}{
		{"unknown", etwDevResult{}, ""},
		{"policy not applied", etwDevResult{OSKnown: true, OSAffinity: 0, Expected: policy}, "OS affinity: none assigned (policy not applied)"},
		{"policy applied", etwDevResult{OSKnown: true, OSAffinity: 1 << 4, Expected: policy}, "OS affinity: inside policy"},
		{"outside the policy", etwDevResult{OSKnown: true, OSAffinity: 1 << 22, Expected: policy}, "OS affinity: CPUs 22 (outside policy)"},
		{"without policy, no assignment", etwDevResult{OSKnown: true}, "OS affinity: none assigned"},
		{"without policy, one CPU", etwDevResult{OSKnown: true, OSAffinity: 1 << 18}, "OS affinity: CPUs 18"},
		{"without policy, many CPUs", etwDevResult{OSKnown: true, OSAffinity: 0xFFFF}, "OS affinity: 16 CPUs"},
	}
	for i := range tests {
		tt := &tests[i]
		if got := etwOSNote(&tt.res); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
