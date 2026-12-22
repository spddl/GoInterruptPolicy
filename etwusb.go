package main

import (
	"slices"
	"strings"
)

// Overview of the USB controllers and the devices attached to them. The ETW monitor cannot separate
// the load per controller (all use usbxhci.sys), but the number of devices helps to distribute them.

type etwUSBController struct {
	Dev     *Device
	PCIID   string   // "1022:15B7"
	Devices []string // names of the connected devices (without hubs and interfaces)
}

// etwIsUSBController detects PCI USB controllers (excluding USB4 routers).
func etwIsUSBController(d *Device) bool {
	class, _, _ := strings.Cut(d.Class, " (")
	id := strings.ToUpper(d.DeviceID)
	return class == "USB" && strings.HasPrefix(id, `PCI\`) && !strings.Contains(id, "USB4")
}

// etwPCIID returns "VVVV:DDDD" from a PCI instance ID.
func etwPCIID(deviceID string) string {
	ven, dev := "", ""
	for _, p := range strings.Split(strings.ToUpper(deviceID), "&") {
		p = strings.TrimPrefix(p, `PCI\`)
		switch {
		case strings.HasPrefix(p, "VEN_"):
			ven = p[4:]
		case strings.HasPrefix(p, "DEV_"):
			dev = p[4:]
		}
	}
	if ven == "" || dev == "" {
		return ""
	}
	return ven + ":" + dev
}

// etwIsUSBDeviceNode is true for the device itself (not for "&MI_" interfaces and not for hubs).
func etwIsUSBDeviceNode(c *ChildInfo) bool {
	id := strings.ToUpper(c.DeviceID)
	return strings.HasPrefix(id, `USB\VID_`) && !strings.Contains(id, "&MI_") && !strings.Contains(strings.ToLower(c.DeviceDesc), "hub")
}

// etwUSBID returns "VVVV:PPPP" from a USB instance ID (`USB\VID_152A&PID_8750\...`).
func etwUSBID(deviceID string) string {
	ven, prod := "", ""
	for _, p := range strings.Split(strings.ToUpper(deviceID), "&") {
		p = strings.TrimPrefix(p, `USB\`)
		switch {
		case strings.HasPrefix(p, "VID_"):
			ven = p[4:]
		case strings.HasPrefix(p, "PID_"):
			prod = strings.SplitN(p[4:], `\`, 2)[0]
		}
	}
	return ven + ":" + prod
}

// etwUSBDeviceNames describes for each device what Windows reports about it: name and VID:PID. Composite
// devices are only called "USB Composite Device" by the system; in that case the first display name of an
// entry below is added, otherwise the device classes below (e.g. "Mouse, Keyboard"). Nothing is guessed.
func etwUSBDeviceNames(children []ChildInfo) []string {
	var names []string
	for i := range children {
		c := &children[i]
		if !etwIsUSBDeviceNode(c) {
			continue
		}
		name := c.FriendlyName
		if name == "" {
			name = c.DeviceDesc
		}
		var classes []string
		named := c.FriendlyName != "" || (c.Class != "USB" && c.DeviceDesc != "")
		for j := i + 1; j < len(children); j++ {
			n := &children[j]
			if strings.HasPrefix(strings.ToUpper(n.DeviceID), `USB\VID_`) && !strings.Contains(strings.ToUpper(n.DeviceID), "&MI_") {
				break // next device
			}
			if !named && n.FriendlyName != "" && n.Class != "AudioEndpoint" && n.Class != "Net" {
				name, named = n.FriendlyName, true
			}
			switch n.Class {
			case "", "USB", "HIDClass", "AudioEndpoint", "SoftwareDevice":
			default:
				if !slices.Contains(classes, n.Class) {
					classes = append(classes, n.Class)
				}
			}
		}
		entry := name + " [" + etwUSBID(c.DeviceID) + "]"
		// If the device is attached to an external hub (not directly to the controller's root hub), the hub is named too.
		for j := range children {
			if h := &children[j]; h.DevInst == c.Parent && c.Parent != 0 && !strings.Contains(strings.ToUpper(h.DeviceID), "ROOT_HUB") {
				entry += " via " + h.DeviceDesc
				break
			}
		}
		if !named && len(classes) > 0 {
			entry += " (" + strings.Join(classes, ", ") + ")"
		}
		names = append(names, entry)
	}
	return names
}

// etwUSBControllers collects the USB controllers and their devices, in the order of the device list.
func etwUSBControllers(devs []Device) []etwUSBController {
	var out []etwUSBController
	for i := range devs {
		if !etwIsUSBController(&devs[i]) {
			continue
		}
		out = append(out, etwUSBController{&devs[i], etwPCIID(devs[i].DeviceID), etwUSBDeviceNames(devs[i].Children)})
	}
	return out
}

// etwUSBIdent returns what uniquely identifies the device in the GUI's device list: the value of the
// "DevObj Name" column.
func etwUSBIdent(d *Device) string {
	if d.DevObjName == "" {
		return "(no DevObj name)"
	}
	return d.DevObjName
}
