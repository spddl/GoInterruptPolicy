package main

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// sys	setupDiEnumDeviceInfo(deviceInfoSet DevInfo, memberIndex uint32, deviceInfoData *DevInfoData) (err error) = setupapi.SetupDiEnumDeviceInfo

// SetupDiEnumDeviceInfo function returns a DevInfoData structure that specifies a device information element in a device information set.
func SetupDiEnumDeviceInfo(deviceInfoSet DevInfo, memberIndex int) (*DevInfoData, error) {
	data := &DevInfoData{}
	data.size = uint32(unsafe.Sizeof(*data))

	return data, setupDiEnumDeviceInfo(deviceInfoSet, uint32(memberIndex), data)
}

// sys	setupDiOpenDevRegKey(deviceInfoSet DevInfo, deviceInfoData *DevInfoData, Scope DICS_FLAG, HwProfile uint32, KeyType DIREG, samDesired uint32) (key windows.Handle, err error) [failretval==windows.InvalidHandle] = setupapi.SetupDiOpenDevRegKey

// SetupDiOpenDevRegKey function opens a registry key for device-specific configuration information.
func SetupDiOpenDevRegKey(deviceInfoSet DevInfo, deviceInfoData *DevInfoData, scope DICS_FLAG, hwProfile uint32, keyType DIREG, samDesired uint32) (registry.Key, error) {
	handle, err := setupDiOpenDevRegKey(deviceInfoSet, deviceInfoData, scope, hwProfile, keyType, samDesired)
	return registry.Key(handle), err
}

// sys	setupDiGetDeviceRegistryProperty(deviceInfoSet DevInfo, deviceInfoData *DevInfoData, property SPDRP, propertyRegDataType *uint32, propertyBuffer *byte, propertyBufferSize uint32, requiredSize *uint32) (err error) = setupapi.SetupDiGetDeviceRegistryPropertyW

// SetupDiGetDeviceRegistryProperty function retrieves a specified Plug and Play device property.
func SetupDiGetDeviceRegistryProperty(deviceInfoSet DevInfo, deviceInfoData *DevInfoData, property SPDRP) (value any, err error) {
	buf := make([]byte, 0x100)
	var dataType, bufLen uint32
	err = setupDiGetDeviceRegistryProperty(deviceInfoSet, deviceInfoData, property, &dataType, &buf[0], uint32(cap(buf)), &bufLen)
	if err == nil {
		// The buffer was sufficiently big.
		return getRegistryValue(buf[:bufLen], dataType)
	}

	if errWin, ok := err.(syscall.Errno); ok && errWin == windows.ERROR_INSUFFICIENT_BUFFER {
		// The buffer was too small. Now that we got the required size, create another one big enough and retry.
		buf = make([]byte, bufLen)
		err = setupDiGetDeviceRegistryProperty(deviceInfoSet, deviceInfoData, property, &dataType, &buf[0], uint32(cap(buf)), &bufLen)
		if err == nil {
			return getRegistryValue(buf[:bufLen], dataType)
		}
	}

	return
}

func getRegistryValue(buf []byte, dataType uint32) (any, error) {
	switch dataType {
	case windows.REG_SZ:
		return windows.UTF16ToString(BufToUTF16(buf)), nil
	case windows.REG_EXPAND_SZ:
		return registry.ExpandString(windows.UTF16ToString(BufToUTF16(buf)))
	case windows.REG_BINARY:
		return buf, nil
	case windows.REG_DWORD_LITTLE_ENDIAN:
		return binary.LittleEndian.Uint32(buf), nil
	case windows.REG_DWORD_BIG_ENDIAN:
		return binary.BigEndian.Uint32(buf), nil
	case windows.REG_MULTI_SZ:
		bufW := BufToUTF16(buf)
		a := []string{}
		for i := 0; i < len(bufW); {
			j := i + wcslen(bufW[i:])
			if i < j {
				a = append(a, windows.UTF16ToString(bufW[i:j]))
			}
			i = j + 1
		}
		return a, nil
	case windows.REG_QWORD_LITTLE_ENDIAN:
		return binary.LittleEndian.Uint64(buf), nil
	default:
		return nil, fmt.Errorf("unsupported registry value type: %v", dataType)
	}
}

func BufToUTF16(buf []byte) []uint16 {
	if len(buf) == 0 {
		return nil
	}
	return unsafe.Slice((*uint16)(unsafe.Pointer(&buf[0])), len(buf)/2)
}

func wcslen(str []uint16) int {
	for i := range str {
		if str[i] == 0 {
			return i
		}
	}
	return len(str)
}

// sys	setupDiGetDeviceInstallParams(deviceInfoSet DevInfo, deviceInfoData *DevInfoData, deviceInstallParams *DevInstallParams) (err error) = setupapi.SetupDiGetDeviceInstallParamsW

// SetupDiGetDeviceInstallParams function retrieves device installation parameters for a device information set or a particular device information element.
func SetupDiGetDeviceInstallParams(deviceInfoSet DevInfo, deviceInfoData *DevInfoData) (*DevInstallParams, error) {
	params := &DevInstallParams{}
	params.size = uint32(unsafe.Sizeof(*params))

	return params, setupDiGetDeviceInstallParams(deviceInfoSet, deviceInfoData, params)
}

var (
	procSetupDiCreateDeviceInfoList = modSetupapi.NewProc("SetupDiCreateDeviceInfoList")
	procSetupDiOpenDeviceInfo       = modSetupapi.NewProc("SetupDiOpenDeviceInfoW")
)

func SetupDiCreateDeviceInfoList(classGuid *windows.GUID, hwndParent uintptr) (DevInfo, error) {
	r0, _, e1 := procSetupDiCreateDeviceInfoList.Call(
		uintptr(unsafe.Pointer(classGuid)),
		hwndParent,
	)
	if DevInfo(r0) == DevInfo(windows.InvalidHandle) {
		return DevInfo(windows.InvalidHandle), e1
	}
	return DevInfo(r0), nil
}

func SetupDiOpenDeviceInfo(deviceInfoSet DevInfo, deviceInstanceID string, hwndParent uintptr, openFlags uint32, devInfoData *DevInfoData) error {
	// Convert the Go string to a C-compatible UTF-16 pointer
	pDeviceID, err := windows.UTF16PtrFromString(deviceInstanceID)
	if err != nil {
		return err
	}

	r1, _, e1 := procSetupDiOpenDeviceInfo.Call(
		uintptr(deviceInfoSet),
		uintptr(unsafe.Pointer(pDeviceID)), // must point to the UTF-16 array
		hwndParent,
		uintptr(openFlags),
		uintptr(unsafe.Pointer(devInfoData)),
	)

	if r1 == 0 {
		// e1 is always set if r1 == 0 (FALSE)
		return e1
	}
	return nil
}

var (
	procSetupDiLoadDeviceIcon = modsetupapi.NewProc("SetupDiLoadDeviceIcon")
)

// SetupDiLoadDeviceIcon loads the icon of a specific device.
func LoadDeviceIcon(devInfoSet DevInfo, devInfoData *DevInfoData, cxIcon, cyIcon uint32) (windows.Handle, error) {
	if h, ok := lookupDeviceIcon(devInfoData.DevInst); ok {
		if h == 0 {
			return 0, errNoDeviceIcon
		}
		return h, nil
	}

	var hIcon windows.Handle
	// Parameters: handle, DeviceInfoData, width, height, flags (0), address of the icon handle
	ret, _, err := procSetupDiLoadDeviceIcon.Call(
		uintptr(devInfoSet),
		uintptr(unsafe.Pointer(devInfoData)),
		uintptr(cxIcon),
		uintptr(cyIcon),
		0,
		uintptr(unsafe.Pointer(&hIcon)),
	)

	// ret is TRUE (1) on success
	if ret == 0 {
		storeDeviceIcon(devInfoData.DevInst, 0)
		return 0, err
	}
	storeDeviceIcon(devInfoData.DevInst, hIcon)
	return hIcon, nil
}

var (
	procSetupDiGetDeviceInterfaceDetailW = modsetupapi.NewProc("SetupDiGetDeviceInterfaceDetailW")
)

type SpDevInterfaceData struct {
	CbSize             uint32
	InterfaceClassGuid windows.GUID
	Flags              uint32
	Reserved           uintptr
}

func SetupDiGetDeviceInterfaceDetail(devInfoSet syscall.Handle, dintfdata *SpDevInterfaceData, detail *uint16, detailSize uint32, reqsize *uint32, devInfData *DevInfoData) (err error) {
	r1, _, e1 := syscall.SyscallN(procSetupDiGetDeviceInterfaceDetailW.Addr(), uintptr(devInfoSet), uintptr(unsafe.Pointer(dintfdata)), uintptr(unsafe.Pointer(detail)), uintptr(detailSize), uintptr(unsafe.Pointer(reqsize)), uintptr(unsafe.Pointer(devInfData)))

	if r1 == 0 {
		if e1 != 0 {
			err = error(e1)
		} else {
			err = syscall.EINVAL
		}
	}

	return err
}
