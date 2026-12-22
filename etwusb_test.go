package main

import (
	"slices"
	"testing"
)

func TestEtwUSBDeviceNames(t *testing.T) {
	children := []ChildInfo{
		{Class: "USB", DeviceDesc: "USB-Root-Hub (USB 3.0)", DeviceID: `USB\ROOT_HUB30\5&1`, DevInst: 1},
		{Class: "USB", DeviceDesc: "USB Composite Device", DeviceID: `USB\VID_152A&PID_8750\6&1`},
		{Class: "MEDIA", FriendlyName: "DX3 Pro+", DeviceDesc: "USB Audio 2.0", DeviceID: `USB\VID_152A&PID_8750&MI_00\7&1`},
		{Class: "AudioEndpoint", FriendlyName: "Speakers (3- DX3 Pro+)", DeviceID: `SWD\MMDEVAPI\{1}`},
		{Class: "USB", DeviceDesc: "Generic USB Hub", DeviceID: `USB\VID_174C&PID_2074\8&1`, DevInst: 5, Parent: 1},
		{Class: "USB", DeviceDesc: "USB Composite Device", DeviceID: `USB\VID_1532&PID_00BF\329D`},
		{Class: "HIDClass", DeviceDesc: "USB Input Device", DeviceID: `USB\VID_1532&PID_00BF&MI_00\7&1`},
		{Class: "Mouse", DeviceDesc: "HID-konforme Maus", DeviceID: `HID\VID_1532&PID_00BF&MI_00\8&1`},
		{Class: "Bluetooth", DeviceDesc: "Generic Bluetooth Adapter", DeviceID: `USB\VID_13D3&PID_3617\00E0`, DevInst: 9, Parent: 5},
	}
	want := []string{"DX3 Pro+ [152A:8750]", "USB Composite Device [1532:00BF] (Mouse)", "Generic Bluetooth Adapter [13D3:3617] via Generic USB Hub"}
	if got := etwUSBDeviceNames(children); !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestEtwUSBControllers(t *testing.T) {
	devs := []Device{
		{Class: "USB (USB, MEDIA)", DeviceID: `PCI\VEN_1022&DEV_15B7&SUBSYS_1&REV_00\4&1`},
		{Class: "USB (USB)", DeviceID: `PCI\VEN_1B21&DEV_2425&SUBSYS_1&REV_01&USB4_MS_CM\45`},
		{Class: "USB", DeviceID: `ACPI\ITE8853\2`},
		{Class: "Net", DeviceID: `PCI\VEN_8086&DEV_1&SUBSYS_1\1`},
	}
	got := etwUSBControllers(devs)
	if len(got) != 1 || got[0].PCIID != "1022:15B7" {
		t.Errorf("%+v", got)
	}
}
