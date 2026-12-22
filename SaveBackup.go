package main

import (
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/tailscale/walk"
)

const REG_FILE_HEADER = "Windows Registry Editor Version 5.00\n\n"

// createRegFile returns the .reg entries for the settings that are actually set
// on the device. Unset values (default policy, tristate/off MSI) are omitted.
// It returns "" if there is nothing to export.
func createRegFile(regpath string, item *Device) string {
	var b strings.Builder

	if item.DevicePolicy != 0 || item.DevicePriority != 0 {
		fmt.Fprintf(&b, "[%s\\Interrupt Management\\Affinity Policy]\n", regpath)
		fmt.Fprintf(&b, "\"DevicePolicy\"=dword:%08x\n", item.DevicePolicy)
		if item.DevicePriority != 0 {
			fmt.Fprintf(&b, "\"DevicePriority\"=dword:%08x\n", item.DevicePriority)
		}
		if item.DevicePolicy == IrqPolicySpecifiedProcessors {
			fmt.Fprintf(&b, "\"AssignmentSetOverride\"=hex:%s\n", addComma(ToLittleEndian(uint64(item.AssignmentSetOverride))))
		}
		b.WriteString("\n")
	}

	if item.MsiSupported == MSI_On {
		fmt.Fprintf(&b, "[%s\\Interrupt Management\\MessageSignaledInterruptProperties]\n", regpath)
		b.WriteString("\"MSISupported\"=dword:00000001\n")
		if item.MessageNumberLimit != 0 {
			fmt.Fprintf(&b, "\"MessageNumberLimit\"=dword:%08x\n", item.MessageNumberLimit)
		}
		b.WriteString("\n")
	}

	return strings.ReplaceAll(b.String(), "\n", "\r\n")
}

// createRestoreRegFile returns .reg entries that restore exactly the current state
// of the device, including the removal of values that are not set (backup before a
// change via the command line). Devices without MSI support get no MSI section.
func createRestoreRegFile(regpath string, item *Device) string {
	var b strings.Builder

	if item.DevicePolicy == 0 && item.DevicePriority == 0 {
		fmt.Fprintf(&b, "[-%s\\Interrupt Management\\Affinity Policy]\n\n", regpath)
	} else {
		fmt.Fprintf(&b, "[%s\\Interrupt Management\\Affinity Policy]\n", regpath)
		fmt.Fprintf(&b, "\"DevicePolicy\"=dword:%08x\n", item.DevicePolicy)
		if item.DevicePriority != 0 {
			fmt.Fprintf(&b, "\"DevicePriority\"=dword:%08x\n", item.DevicePriority)
		} else {
			b.WriteString("\"DevicePriority\"=-\n")
		}
		if item.DevicePolicy == IrqPolicySpecifiedProcessors {
			fmt.Fprintf(&b, "\"AssignmentSetOverride\"=hex:%s\n", addComma(ToLittleEndian(uint64(item.AssignmentSetOverride))))
		} else {
			b.WriteString("\"AssignmentSetOverride\"=-\n")
		}
		b.WriteString("\n")
	}

	switch item.MsiSupported {
	case MSI_On:
		fmt.Fprintf(&b, "[%s\\Interrupt Management\\MessageSignaledInterruptProperties]\n", regpath)
		b.WriteString("\"MSISupported\"=dword:00000001\n")
		if item.MessageNumberLimit != 0 {
			fmt.Fprintf(&b, "\"MessageNumberLimit\"=dword:%08x\n", item.MessageNumberLimit)
		} else {
			b.WriteString("\"MessageNumberLimit\"=-\n")
		}
		b.WriteString("\n")
	case MSI_Off:
		fmt.Fprintf(&b, "[%s\\Interrupt Management\\MessageSignaledInterruptProperties]\n", regpath)
		b.WriteString("\"MSISupported\"=dword:00000000\n")
		b.WriteString("\"MessageNumberLimit\"=-\n\n")
	}

	return strings.ReplaceAll(b.String(), "\n", "\r\n")
}

func addComma(data string) string {
	var b strings.Builder
	for i := 0; i < len(data); i++ {
		if i != 0 && i%2 == 0 {
			b.WriteString(",")
		}
		b.WriteString(string(data[i]))
	}

	return b.String()
}

func saveFileExplorer(owner walk.Form, path, filename, title, filter string) (filePath string, cancel bool, err error) {
	dlg := new(walk.FileDialog)

	dlg.Title = title
	dlg.InitialDirPath = path
	dlg.Filter = filter
	dlg.FilePath = filename

	ok, err := dlg.ShowSave(owner)
	if err != nil {
		return "", !ok, err
	} else if !ok {
		return "", !ok, nil
	}

	return dlg.FilePath, !ok, nil
}

// applyDialogSettings returns a copy of dev with the values currently chosen in
// the dialog applied on top. Values the dialog leaves undefined (mixed selection:
// policy/priority 32, MSI tristate, msiLimitMixed, empty CPU mask) keep the device's own setting.
func applyDialogSettings(dev, dlg *Device) Device {
	out := *dev

	if dlg.DevicePolicy != 32 {
		out.DevicePolicy = dlg.DevicePolicy
	}
	if dlg.DevicePriority != 32 {
		out.DevicePriority = dlg.DevicePriority
	}
	if out.DevicePolicy == IrqPolicySpecifiedProcessors && dlg.DevicePolicy == IrqPolicySpecifiedProcessors && dlg.AssignmentSetOverride != ZeroBit {
		out.AssignmentSetOverride = dlg.AssignmentSetOverride
	}

	if dev.MsiSupported != MSI_Invalid && dlg.MsiSupported != MSI_Tristate {
		out.MsiSupported = dlg.MsiSupported
		if dlg.MsiSupported == MSI_On && dlg.MessageNumberLimit != msiLimitMixed {
			out.MessageNumberLimit = dlg.MessageNumberLimit
		}
	}

	return out
}

// exportRegFile asks for a file name and writes the settings of all devices into
// a single .reg file. With dlgSettings != nil the values chosen in the policy
// dialog are exported, otherwise the devices' current settings.
func exportRegFile(owner walk.Form, devices []Device, dlgSettings *Device) {
	if len(devices) == 0 {
		return
	}

	var content strings.Builder
	for i := range devices {
		dev := devices[i]
		if dlgSettings != nil {
			dev = applyDialogSettings(&devices[i], dlgSettings)
		}

		regPath, err := GetRegistryLocation(uintptr(devices[i].reg))
		if err != nil || regPath == "" {
			if err == nil {
				err = fmt.Errorf("registry path of %q not found", devices[i].DeviceDesc)
			}
			walk.MsgBox(owner, T("Error"), err.Error(), walk.MsgBoxIconError)
			continue
		}

		content.WriteString(createRegFile(regPath, &dev))
	}

	if content.Len() == 0 {
		walk.MsgBox(owner, T("Export"), T("No custom settings to export."), walk.MsgBoxIconInformation)
		return
	}

	dir, err := os.Getwd()
	if err != nil {
		log.Println(err)
	}

	name := strings.Map(func(r rune) rune {
		if strings.ContainsRune(`\/:*?"<>|`, r) {
			return '_'
		}
		return r
	}, strings.ReplaceAll(devices[0].DeviceDesc, " ", "_"))

	filePath, cancel, err := saveFileExplorer(owner, dir, name+".reg", "Export Registry Settings", "Registry File (*.reg)|*.reg")
	if err != nil {
		walk.MsgBox(owner, T("Error"), err.Error(), walk.MsgBoxIconError)
		return
	}
	if cancel {
		return
	}
	if err := os.WriteFile(filePath, []byte(REG_FILE_HEADER+content.String()), 0o644); err != nil {
		walk.MsgBox(owner, T("Error"), err.Error(), walk.MsgBoxIconError)
	}
}
