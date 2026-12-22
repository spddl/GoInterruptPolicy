package main

import (
	"fmt"
	"log"
	"slices"
	"strings"

	"syscall"
	"unsafe"

	"github.com/tailscale/walk"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	modSetupapi = windows.NewLazySystemDLL("setupapi.dll")

	procSetupDiGetClassDevsW = modSetupapi.NewProc("SetupDiGetClassDevsW")
)

const CONFIG_FLAG_DISABLED uint32 = 1

const (
	DN_DISABLEABLE   uint32 = 0x00002000
	DN_HAS_PROBLEM   uint32 = 0x00000400
	CM_PROB_DISABLED uint32 = 22
)

func QueryDevNodeState(devInst uint32) (canDisable bool, isDisabled bool) {
	var status, problem uint32
	if err := windows.CM_Get_DevNode_Status(&status, &problem, windows.DEVINST(devInst), 0); err == nil {
		canDisable = (status & DN_DISABLEABLE) != 0
		isDisabled = (status&DN_HAS_PROBLEM != 0 && problem == CM_PROB_DISABLED)
	}
	return
}

func FindAllDevices() ([]Device, DevInfo) {
	var allDevices []Device
	handle, err := SetupDiGetClassDevs(nil, nil, 0, uint32(DIGCF_ALLCLASSES|DIGCF_PRESENT))
	if err != nil {
		if CLIMode {
			cliFatal(exitError, "FindAllDevices: %v", err)
		}
		walk.MsgBox(nil, "FindAllDevices Error", err.Error(), walk.MsgBoxIconError)
		panic(err)
	}

	// Without admin rights (CLI, read only) the key can only be opened for reading.
	regAccess := uint32(windows.KEY_SET_VALUE)
	if !isElevated() {
		regAccess = windows.KEY_READ
	}

	var index = 0
	for {
		idata, err := SetupDiEnumDeviceInfo(handle, index)
		if err != nil { // ERROR_NO_MORE_ITEMS
			break
		}
		index++

		canDisable, isDisabled := QueryDevNodeState(idata.DevInst)

		val, err := SetupDiGetDeviceRegistryProperty(handle, idata, SPDRP_CONFIGFLAGS)
		if err == nil {
			if val.(uint32)&CONFIG_FLAG_DISABLED != 0 {
				isDisabled = true
			}
		}

		hasIRQ, irqs, err := DevNodeHasIRQ(idata.DevInst)
		if err != nil {
			log.Printf("Error: %v\n", err)
			continue
		}

		// Devices without IRQ cannot have interrupt policies or MSI applied
		if !hasIRQ {
			continue
		}

		devID, _ := GetDeviceID(idata.DevInst)

		dev := Device{
			Idata:      *idata,
			DeviceID:   devID,
			CanDisable: canDisable,
			IsDisabled: isDisabled,
			IRQLanes:   irqs,
		}

		val, err = SetupDiGetDeviceRegistryProperty(handle, idata, SPDRP_DEVICEDESC)
		if err == nil {
			if v, ok := val.(string); ok {
				if v == "" || v == "PCI-Gerät" || v == "PCI Device" {
					continue
				}
				dev.DeviceDesc = v
			}
		} else {
			continue
		}

		valProp, err := GetDeviceProperty(handle, idata, DEVPKEY_PciDevice_InterruptSupport)
		if err == nil {
			dev.InterruptTypeMap = Bits(btoi16(valProp))
		}

		valProp, err = GetDeviceProperty(handle, idata, DEVPKEY_PciDevice_InterruptMessageMaximum)
		if err == nil {
			dev.MaxMSILimit = btoi32(valProp)
		}

		val, err = SetupDiGetDeviceRegistryProperty(handle, idata, SPDRP_FRIENDLYNAME)
		if err == nil {
			if v, ok := val.(string); ok {
				dev.FriendlyName = v
			}
		}

		val, err = SetupDiGetDeviceRegistryProperty(handle, idata, SPDRP_PHYSICAL_DEVICE_OBJECT_NAME)
		if err == nil {
			if v, ok := val.(string); ok {
				dev.DevObjName = v
			}
		}

		val, err = SetupDiGetDeviceRegistryProperty(handle, idata, SPDRP_LOCATION_INFORMATION)
		if err == nil {
			if v, ok := val.(string); ok {
				dev.LocationInformation = v
			}
		}

		val, err = SetupDiGetDeviceRegistryProperty(handle, idata, SPDRP_CLASS)
		if err == nil {
			if v, ok := val.(string); ok {
				dev.Class = v
			}
		}

		children, childClasses := CollectChildrenForDevInst(handle, idata.DevInst)
		dev.Children = children
		dev.BaseClass = dev.Class
		dev.ChildClasses = childClasses
		if len(childClasses) != 0 {
			dev.Class += fmt.Sprintf(" (%s)", strings.Join(childClasses, ", "))
		}
		dev.UpdateConnectedDevices()

		if !CLIMode {
			hIcon, err := LoadDeviceIcon(handle, idata, 16, 16)
			if err == nil {
				dev.IconHandle = hIcon
			}
		}

		dev.reg, _ = SetupDiOpenDevRegKey(handle, idata, DICS_FLAG_GLOBAL, 0, DIREG_DEV, regAccess)

		dev.readPolicy()

		if svc, err := GetDevInstProperty(idata.DevInst, CM_DRP_SERVICE); err == nil && svc != "" {
			dev.Service = svc
			dev.Module = ServiceModule(svc)
		}

		allDevices = append(allDevices, dev)
	}

	return allDevices, handle
}

// readPolicy re-reads the affinity policy and MSI properties from the device registry key
// (dev.reg). Used by the GUI and the ETW monitor.
func (dev *Device) readPolicy() {
	dev.DevicePolicy = 0
	dev.DevicePriority = 0
	dev.AssignmentSetOverride = 0
	dev.MsiSupported = 0
	dev.MessageNumberLimit = 0

	affinityPolicyKey, _ := registry.OpenKey(dev.reg, `Interrupt Management\Affinity Policy`, registry.QUERY_VALUE)
	dev.DevicePolicy = GetDWORDuint32Value(affinityPolicyKey, "DevicePolicy")               // REG_DWORD
	dev.DevicePriority = GetDWORDuint32Value(affinityPolicyKey, "DevicePriority")           // REG_DWORD
	AssignmentSetOverrideByte := GetBinaryValue(affinityPolicyKey, "AssignmentSetOverride") // REG_BINARY
	affinityPolicyKey.Close()

	if len(AssignmentSetOverrideByte) != 0 {
		AssignmentSetOverrideBytes := make([]byte, 8)
		copy(AssignmentSetOverrideBytes, AssignmentSetOverrideByte)
		dev.AssignmentSetOverride = Bits(btoi64(AssignmentSetOverrideBytes))
	}

	if dev.InterruptTypeMap != ZeroBit {
		messageSignaledInterruptPropertiesKey, _ := registry.OpenKey(dev.reg, `Interrupt Management\MessageSignaledInterruptProperties`, registry.QUERY_VALUE)
		dev.MessageNumberLimit = GetDWORDuint32Value(messageSignaledInterruptPropertiesKey, "MessageNumberLimit") // REG_DWORD https://learn.microsoft.com/en-us/windows-hardware/drivers/kernel/enabling-message-signaled-interrupts-in-the-registry
		dev.MsiSupported = GetDWORDuint32Value(messageSignaledInterruptPropertiesKey, "MSISupported")             // REG_DWORD
		messageSignaledInterruptPropertiesKey.Close()
	} else {
		dev.MsiSupported = MSI_Invalid
	}
}

func SetupDiGetClassDevs(classGuid *windows.GUID, enumerator *uint16, hwndParent uintptr, flags uint32) (handle DevInfo, err error) {
	r0, _, e1 := syscall.SyscallN(procSetupDiGetClassDevsW.Addr(), uintptr(unsafe.Pointer(classGuid)), uintptr(unsafe.Pointer(enumerator)), uintptr(hwndParent), uintptr(flags))
	handle = DevInfo(r0)
	if handle == DevInfo(windows.InvalidHandle) {
		if e1 != 0 {
			err = error(e1)
		} else {
			err = syscall.EINVAL
		}
	}
	return
}

func GetDeviceProperty(dis DevInfo, devInfoData *DevInfoData, devPropKey DEVPROPKEY) ([]byte, error) {
	var propt, size uint32
	buf := make([]byte, 16)
	run := true
	for run {
		err := SetupDiGetDeviceProperty(dis, devInfoData, &devPropKey, &propt, &buf[0], uint32(len(buf)), &size, 0)
		switch {
		case size > uint32(len(buf)):
			buf = make([]byte, size+16)
		case err != nil:
			return buf, err
		default:
			run = false
		}
	}

	return buf, nil
}

var (
	cfgmgr32 = windows.NewLazySystemDLL("cfgmgr32.dll")

	procCM_Get_First_Log_Conf    = cfgmgr32.NewProc("CM_Get_First_Log_Conf")
	procCM_Get_Next_Res_Des      = cfgmgr32.NewProc("CM_Get_Next_Res_Des")
	procCM_Get_Res_Des_Data_Size = cfgmgr32.NewProc("CM_Get_Res_Des_Data_Size")
	procCM_Get_Res_Des_Data      = cfgmgr32.NewProc("CM_Get_Res_Des_Data")
	procCM_Free_Res_Des_Handle   = cfgmgr32.NewProc("CM_Free_Res_Des_Handle")
	procCM_Free_Log_Conf_Handle  = cfgmgr32.NewProc("CM_Free_Log_Conf_Handle")
)

const (
	CR_SUCCESS          uintptr = 0x00000000
	CR_NO_MORE_LOG_CONF uintptr = 0x0000000F
	CR_NO_MORE_RES_DES  uintptr = 0x0000000E
	CR_INVALID_RES_DES  uintptr = 0x00000006

	ALLOC_LOG_CONF    uintptr = 0x00000002
	FILTERED_LOG_CONF uintptr = 0x00000001
	BASIC_LOG_CONF    uintptr = 0x00000000
	BOOT_LOG_CONF     uintptr = 0x00000003

	ResType_IRQ uintptr = 0x00000004
)

type IRQ_DES struct {
	IRQD_Count     uint32
	IRQD_Type      uint32
	IRQD_Flags     uint32
	IRQD_Alloc_Num uint32
	IRQD_Affinity  uint64
}

func DevNodeHasIRQ(devInst uint32) (bool, []uint32, error) {
	for _, confType := range []uintptr{ALLOC_LOG_CONF, BOOT_LOG_CONF, FILTERED_LOG_CONF, BASIC_LOG_CONF} {
		var logConf uintptr
		// https://learn.microsoft.com/en-us/windows/win32/api/cfgmgr32/nf-cfgmgr32-cm_get_first_log_conf
		ret, _, _ := procCM_Get_First_Log_Conf.Call(
			uintptr(unsafe.Pointer(&logConf)),
			uintptr(devInst),
			confType,
		)
		if ret != CR_SUCCESS {
			continue
		}

		irqs, err := collectIRQsFromLogConf(logConf)
		// https://learn.microsoft.com/en-us/windows/win32/api/cfgmgr32/nf-cfgmgr32-cm_free_log_conf_handle
		procCM_Free_Log_Conf_Handle.Call(logConf)
		if err != nil {
			return false, nil, err
		}
		if len(irqs) > 0 {
			return true, irqs, nil
		}
	}
	return false, nil, nil
}

func collectIRQsFromLogConf(logConf uintptr) ([]uint32, error) {
	var irqNumbers []uint32

	var firstResDes uintptr
	// https://learn.microsoft.com/en-us/windows/win32/api/cfgmgr32/nf-cfgmgr32-cm_get_next_res_des
	ret, _, _ := procCM_Get_Next_Res_Des.Call(
		uintptr(unsafe.Pointer(&firstResDes)),
		logConf,
		ResType_IRQ,
		0,
		0,
	)

	if ret == CR_NO_MORE_RES_DES || ret == CR_NO_MORE_LOG_CONF {
		return nil, nil
	}

	if ret != CR_SUCCESS {
		return nil, fmt.Errorf("CM_Get_Next_Res_Des (first): CONFIGRET 0x%X", ret)
	}

	currentResDes := firstResDes
	for {
		irq, err := readIRQResDes(currentResDes)
		if err != nil {
			// https://learn.microsoft.com/en-us/windows/win32/api/cfgmgr32/nf-cfgmgr32-cm_free_res_des_handle
			procCM_Free_Res_Des_Handle.Call(currentResDes)
			return irqNumbers, err
		}
		irqNumbers = append(irqNumbers, *irq)

		var nextResDes uintptr
		ret, _, _ = procCM_Get_Next_Res_Des.Call(
			uintptr(unsafe.Pointer(&nextResDes)),
			currentResDes,
			ResType_IRQ,
			0,
			0,
		)

		procCM_Free_Res_Des_Handle.Call(currentResDes)

		if ret == CR_NO_MORE_RES_DES || ret == CR_NO_MORE_LOG_CONF {
			break
		}
		if ret != CR_SUCCESS {
			return irqNumbers, fmt.Errorf("CM_Get_Next_Res_Des CONFIGRET 0x%X", ret)
		}

		currentResDes = nextResDes
	}

	return irqNumbers, nil
}

func readIRQResDes(resDes uintptr) (*uint32, error) {
	var dataSize uint32
	// https://learn.microsoft.com/en-us/windows/win32/api/cfgmgr32/nf-cfgmgr32-cm_get_res_des_data_size
	ret, _, _ := procCM_Get_Res_Des_Data_Size.Call(
		uintptr(unsafe.Pointer(&dataSize)),
		resDes,
		0,
	)

	if ret != CR_SUCCESS {
		return nil, fmt.Errorf("CONFIGRET 0x%X", ret)
	}
	if dataSize < uint32(unsafe.Sizeof(IRQ_DES{})) {
		return nil, fmt.Errorf("IRQ_DES too small: %d bytes", dataSize)
	}

	buf := make([]byte, dataSize)
	ret, _, _ = procCM_Get_Res_Des_Data.Call(
		resDes,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(dataSize),
		0,
	)
	if ret != CR_SUCCESS {
		return nil, fmt.Errorf("CM_Get_Res_Des_Data CONFIGRET 0x%X", ret)
	}

	irqDes := (*IRQ_DES)(unsafe.Pointer(&buf[0]))
	// log.Printf("[DEBUG] Count=%d Type=%d Flags=0x%X Alloc_Num=%d Affinity=0x%X\n",
	// 	irqDes.IRQD_Count,
	// 	irqDes.IRQD_Type,
	// 	irqDes.IRQD_Flags,
	// 	irqDes.IRQD_Alloc_Num,
	// 	irqDes.IRQD_Affinity,
	// )

	return &irqDes.IRQD_Alloc_Num, nil
}

var (
	procCMGetChild    = cfgmgr32.NewProc("CM_Get_Child")
	procCMGetSibling  = cfgmgr32.NewProc("CM_Get_Sibling")
	procCMGetParent   = cfgmgr32.NewProc("CM_Get_Parent")
	procCMGetDeviceID = cfgmgr32.NewProc("CM_Get_Device_IDW")
)

func GetChild(devInst uint32) (uint32, error) {
	var child uint32
	ret, _, _ := procCMGetChild.Call(uintptr(unsafe.Pointer(&child)), uintptr(devInst), 0)
	if ret != 0 { // CR_SUCCESS = 0
		return 0, fmt.Errorf("no child found")
	}
	return child, nil
}

// GetParent returns the parent device (0 if there is none).
func GetParent(devInst uint32) uint32 {
	var parent uint32
	if ret, _, _ := procCMGetParent.Call(uintptr(unsafe.Pointer(&parent)), uintptr(devInst), 0); ret != 0 {
		return 0
	}
	return parent
}

func GetSibling(devInst uint32) (uint32, error) {
	var sibling uint32
	ret, _, _ := procCMGetSibling.Call(uintptr(unsafe.Pointer(&sibling)), uintptr(devInst), 0)
	if ret != 0 {
		return 0, fmt.Errorf("no sibling found")
	}
	return sibling, nil
}

func CollectAllChildren(parentInst uint32, recursive bool) []uint32 {
	var results []uint32

	child, err := GetChild(parentInst)
	if err != nil {
		return nil // no children
	}

	curr := child
	for {
		results = append(results, curr)

		if recursive {
			subChildren := CollectAllChildren(curr, true)
			results = append(results, subChildren...)
		}

		next, err := GetSibling(curr)
		if err != nil {
			break
		}
		curr = next
	}

	return results
}

func GetDeviceID(devInst uint32) (string, error) {
	var deviceID [MAX_DEVICE_ID_LEN]uint16
	ret, _, _ := procCMGetDeviceID.Call(
		uintptr(devInst),
		uintptr(unsafe.Pointer(&deviceID[0])),
		uintptr(MAX_DEVICE_ID_LEN),
		0,
	)
	if ret != 0 {
		return "", fmt.Errorf("failed to get device id")
	}
	return windows.UTF16ToString(deviceID[:]), nil
}

func OpenDevInstRegistry(handle DevInfo, devInst uint32) (registry.Key, error) {
	deviceID, err := GetDeviceID(devInst)
	if err != nil {
		return 0, err
	}

	var idata DevInfoData
	idata.size = uint32(unsafe.Sizeof(idata))

	err = SetupDiOpenDeviceInfo(handle, deviceID, 0, 0, &idata)
	if err != nil {
		return 0, err
	}

	return SetupDiOpenDevRegKey(handle, &idata, DICS_FLAG_GLOBAL, 0, DIREG_DEV, windows.KEY_READ)
}

func GetIconForDevInst(handle DevInfo, devInst uint32) (windows.Handle, error) {
	if h, ok := lookupDeviceIcon(devInst); ok {
		if h == 0 {
			return 0, errNoDeviceIcon
		}
		return h, nil
	}

	deviceID, err := GetDeviceID(devInst)
	if err != nil {
		return 0, err
	}

	var idata DevInfoData
	idata.size = uint32(unsafe.Sizeof(idata))

	err = SetupDiOpenDeviceInfo(handle, deviceID, 0, 0, &idata)
	if err != nil {
		return 0, err
	}

	return LoadDeviceIcon(handle, &idata, 16, 16)
}

func GetDeviceDeviceDesc(devInst uint32) string {
	desc, err := GetDevInstProperty(devInst, CM_DRP_DEVICEDESC)
	if err != nil {
		log.Println(err)
		return ""
	}
	return desc
}

var (
	procCMGetDevNodeRegProp = cfgmgr32.NewProc("CM_Get_DevNode_Registry_PropertyW")
)

// Constants for the properties from cfgmgr32.h
const (
	CM_DRP_DEVICEDESC                  = 0x00000001
	CM_DRP_HARDWAREID                  = 0x00000002
	CM_DRP_COMPATIBLEIDS               = 0x00000003
	CM_DRP_SERVICE                     = 0x00000005
	CM_DRP_CLASS                       = 0x00000008
	CM_DRP_CLASSGUID                   = 0x00000009
	CM_DRP_DRIVER                      = 0x0000000A
	CM_DRP_CONFIGFLAGS                 = 0x0000000B
	CM_DRP_MFG                         = 0x0000000C
	CM_DRP_FRIENDLYNAME                = 0x0000000D
	CM_DRP_LOCATION_INFORMATION        = 0x0000000E
	CM_DRP_PHYSICAL_DEVICE_OBJECT_NAME = 0x0000000F
	CM_DRP_BUSNUMBER                   = 0x00000016
	CM_DRP_ENUMERATOR_NAME             = 0x00000017
)

func GetDevInstProperty(devInst uint32, property uint32) (string, error) {
	var buffer [1024]uint16
	var size uint32 = uint32(len(buffer) * 2)

	// Call CM_Get_DevNode_Registry_PropertyW
	ret, _, _ := procCMGetDevNodeRegProp.Call(
		uintptr(devInst),
		uintptr(property),
		0, // PulRegDataType (optional)
		uintptr(unsafe.Pointer(&buffer[0])),
		uintptr(unsafe.Pointer(&size)),
		0,
	)

	if ret != 0 {
		return "", fmt.Errorf("CM Error: %d", ret)
	}

	return windows.UTF16ToString(buffer[:]), nil
}

// CR_BUFFER_SMALL: the buffer was too small, size contains the required size in bytes.
const crBufferSmall uintptr = 0x0000001A

// GetDevInstMultiString reads a complete REG_MULTI_SZ property (e.g. CM_DRP_HARDWAREID).
func GetDevInstMultiString(devInst uint32, property uint32) ([]string, error) {
	buffer := make([]uint16, 1024)
	for range 3 {
		size := uint32(len(buffer) * 2)
		ret, _, _ := procCMGetDevNodeRegProp.Call(
			uintptr(devInst),
			uintptr(property),
			0,
			uintptr(unsafe.Pointer(&buffer[0])),
			uintptr(unsafe.Pointer(&size)),
			0,
		)
		switch ret {
		case 0:
			return splitMultiSZ(buffer[:size/2]), nil
		case crBufferSmall:
			buffer = make([]uint16, size/2+2)
		default:
			return nil, fmt.Errorf("CM Error: %d", ret)
		}
	}
	return nil, fmt.Errorf("CM Error: %d", crBufferSmall)
}

// splitMultiSZ splits a REG_MULTI_SZ buffer (strings separated by NUL, terminated by an empty string).
func splitMultiSZ(buf []uint16) []string {
	var out []string
	for len(buf) > 0 {
		end := 0
		for end < len(buf) && buf[end] != 0 {
			end++
		}
		if end == 0 {
			break // empty string = end of the list
		}
		out = append(out, windows.UTF16ToString(buf[:end]))
		if end >= len(buf) {
			break // buffer without terminating NUL
		}
		buf = buf[end+1:]
	}
	return out
}

func CollectChildrenForDevInst(handle DevInfo, parentInst uint32) ([]ChildInfo, []string) {
	var children []ChildInfo
	var childClasses []string

	for _, childInst := range CollectAllChildren(parentInst, true) {
		desc, _ := GetDevInstProperty(childInst, CM_DRP_DEVICEDESC)
		friendly, _ := GetDevInstProperty(childInst, CM_DRP_FRIENDLYNAME)
		mfg, _ := GetDevInstProperty(childInst, CM_DRP_MFG)
		class, _ := GetDevInstProperty(childInst, CM_DRP_CLASS)

		name := friendly
		if name == "" {
			name = desc
		}
		if name == "" {
			name = mfg
		}
		if name == "" {
			name = class
		}

		if desc != "" || friendly != "" || mfg != "" {
			var hIcon windows.Handle
			if !CLIMode {
				hIcon, _ = GetIconForDevInst(handle, childInst)
			}
			deviceID, _ := GetDeviceID(childInst)
			canDisable, isDisabled := QueryDevNodeState(childInst)
			dispName := name
			if isDisabled {
				dispName = name + " (Disabled)"
			}
			children = append(children, ChildInfo{
				DevInst:      childInst,
				Parent:       GetParent(childInst),
				DisplayName:  dispName,
				DeviceDesc:   desc,
				FriendlyName: friendly,
				Mfg:          mfg,
				Class:        class,
				DeviceID:     deviceID,
				IconHandle:   hIcon,
				IsDisabled:   isDisabled,
				CanDisable:   canDisable,
			})
		}

		if class != "" && !slices.Contains(childClasses, class) {
			childClasses = append(childClasses, class)
		}
	}

	return children, childClasses
}

func ChangeDeviceStateByID(deviceID string, enable bool) error {
	hDevInfo, err := SetupDiCreateDeviceInfoList(nil, 0)
	if err != nil {
		return fmt.Errorf("SetupDiCreateDeviceInfoList: %w", err)
	}
	defer SetupDiDestroyDeviceInfoList(hDevInfo)

	var devInfoData DevInfoData
	devInfoData.size = uint32(unsafe.Sizeof(devInfoData))

	if err := SetupDiOpenDeviceInfo(hDevInfo, deviceID, 0, 0, &devInfoData); err != nil {
		return fmt.Errorf("SetupDiOpenDeviceInfo: %w", err)
	}

	var state DICS_STATE
	if enable {
		state = DICS_ENABLE
	} else {
		state = DICS_DISABLE
	}

	propChangeParams := PropChangeParams{
		ClassInstallHeader: *MakeClassInstallHeader(DIF_PROPERTYCHANGE),
		StateChange:        state,
		Scope:              DICS_FLAG_GLOBAL,
		HwProfile:          0,
	}

	if err := SetupDiSetClassInstallParams(hDevInfo, &devInfoData, &propChangeParams.ClassInstallHeader, uint32(unsafe.Sizeof(propChangeParams))); err != nil {
		return fmt.Errorf("SetupDiSetClassInstallParams: %w", err)
	}

	if err := SetupDiCallClassInstaller(DIF_PROPERTYCHANGE, hDevInfo, &devInfoData); err != nil {
		return fmt.Errorf("SetupDiCallClassInstaller: %w", err)
	}

	params, err := SetupDiGetDeviceInstallParams(hDevInfo, &devInfoData)
	if err == nil && params.Flags&DI_NEEDREBOOT != 0 {
		return fmt.Errorf("device state changed, but requires a system reboot to take effect")
	}
	return nil
}
