package main

import (
	"testing"

	"github.com/tailscale/walk/declarative"
)

// Placeholders of a mixed selection must never reach a device (and thus the registry).
func TestApplyDialogSettingsMixedSelection(t *testing.T) {
	dev := Device{DevicePolicy: 4, DevicePriority: 3, AssignmentSetOverride: 8, MsiSupported: MSI_On, MessageNumberLimit: 8}
	untouched := Device{DevicePolicy: 32, DevicePriority: 32, MsiSupported: MSI_Tristate, MessageNumberLimit: msiLimitMixed}
	if got := applyDialogSettings(&dev, &untouched); !sameMSI(&got, &dev) || !sameAffinity(&got, &dev) {
		t.Errorf("untouched dialog changed the device: %+v", got)
	}

	// Same policy and MSI enabled, but different masks and limits: only the priority changes.
	prio := Device{DevicePolicy: 4, DevicePriority: 1, MsiSupported: MSI_On, MessageNumberLimit: msiLimitMixed}
	got := applyDialogSettings(&dev, &prio)
	if got.DevicePriority != 1 || got.AssignmentSetOverride != 8 || got.MessageNumberLimit != 8 {
		t.Errorf("unexpected result: %+v", got)
	}

	noMSI := Device{MsiSupported: MSI_Invalid}
	if got := applyDialogSettings(&noMSI, &Device{MsiSupported: MSI_On}); got.MsiSupported != MSI_Invalid {
		t.Error("MSI must not be enabled on a device without MSI support")
	}
}

// CPUs with three efficiency classes: the compute tile only contains classes 1 and 2, the LP E-cores class 0.
func TestCheckBoxesForThreeEfficiencyClasses(t *testing.T) {
	old := cs
	defer func() { cs = old }()
	if len(CPUBits) < 10 {
		t.Skip("needs 10 logical processors")
	}
	cs = CpuSets{CoreLayout: new(CoreLayout), EfficiencyClass: true, CoreGroups: []CoreGroups{{2, 1}, {2, 2}, {2, 2}}}
	for cpu, class := range []int{2, 2, 2, 2, 1, 1, 1, 1, 0, 0} {
		llc := 0
		if class == 0 {
			llc = 8
		}
		cs.CoreLayout.add(0, llc, class, cpu, cpu)
		cs.CPU = append(cs.CPU, CpuSet{CoreIndex: byte(cpu), LogicalProcessorIndex: byte(cpu), EfficiencyClass: byte(class), LastLevelCacheIndex: byte(llc)})
	}
	c := new(CheckBoxList)
	var bits Bits
	c.create(&bits)
	for cpu, cb := range c.List {
		if cb == nil {
			t.Errorf("CPU %d has no checkbox", cpu)
		}
	}
	if got := maxEffClass(); got != 2 {
		t.Errorf("maxEffClass = %d", got)
	}
}

func TestIsOnScreen(t *testing.T) {
	if isOnScreen(declarative.Rectangle{X: -32000, Y: -32000, Width: 160, Height: 28}) {
		t.Error("minimized position must be rejected")
	}
	if !isOnScreen(declarative.Rectangle{Width: 400, Height: 400}) {
		t.Error("primary monitor must be accepted")
	}
}
