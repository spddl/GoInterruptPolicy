package main

import (
	"encoding/hex"
	"log"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// https://www.digitalocean.com/community/tutorials/using-ldflags-to-set-version-information-for-go-applications
var Version = "development"

type ChildInfo struct {
	DevInst      uint32
	Parent       uint32 // parent device (DevInst)
	DisplayName  string
	DeviceDesc   string
	FriendlyName string
	Mfg          string
	Class        string
	DeviceID     string
	IconHandle   windows.Handle
	IsDisabled   bool
	CanDisable   bool
}

func (c *ChildInfo) ResolveDisplayName() string {
	if c.FriendlyName != "" {
		return c.FriendlyName
	}
	if c.DeviceDesc != "" {
		return c.DeviceDesc
	}
	if c.Mfg != "" {
		return c.Mfg
	}
	return c.Class
}

type Device struct {
	DeviceID              string
	IRQLanes              []uint32
	DeviceDesc            string
	DevObjName            string
	Driver                string
	Service               string   // name of the driver service (SPDRP_SERVICE)
	IRQAffinity           []uint64 // affinity assigned by the system per IRQ resource (monitor only)
	PolicyChanged         bool     // policy was changed since the measurement started (monitor only)
	Module                string   // driver file name from Services\<Service>\ImagePath (lower case)
	LocationInformation   string
	FriendlyName          string
	Class                 string   // class including child classes, e.g. "Net (NetService)"
	BaseClass             string   // class of the device itself
	ChildClasses          []string // classes of all child devices
	Children              []ChildInfo
	ConnectedDevices      string
	ChildSearchText       string
	Idata                 DevInfoData
	reg                   registry.Key
	IconHandle            windows.Handle
	AssignmentSetOverride Bits
	InterruptTypeMap      Bits
	IrqPolicy             int32
	DevicePolicy          uint32
	DevicePriority        uint32
	MsiSupported          uint32
	MessageNumberLimit    uint32
	MaxMSILimit           uint32
	HasSharedIRQ          bool
	IsDisabled            bool
	CanDisable            bool
}

func (d *Device) UpdateConnectedDevices() {
	var names []string
	var searchTerms []string
	for _, c := range d.Children {
		name := c.DisplayName
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
		if c.DeviceDesc != "" {
			searchTerms = append(searchTerms, strings.ToLower(c.DeviceDesc))
		}
		if c.FriendlyName != "" {
			searchTerms = append(searchTerms, strings.ToLower(c.FriendlyName))
		}
		if c.Mfg != "" {
			searchTerms = append(searchTerms, strings.ToLower(c.Mfg))
		}
		if c.Class != "" {
			searchTerms = append(searchTerms, strings.ToLower(c.Class))
		}
		if c.DeviceID != "" {
			searchTerms = append(searchTerms, strings.ToLower(c.DeviceID))
		}
	}
	d.ConnectedDevices = strings.Join(names, ", ")
	d.ChildSearchText = strings.Join(searchTerms, " ")
}

func (d *Device) getInstanceID() (string, error) {
	n := uint32(0)
	setupDiGetDeviceInstanceId(handle, &d.Idata, nil, 0, &n)
	buff := make([]uint16, n)
	if err := setupDiGetDeviceInstanceId(handle, &d.Idata, unsafe.Pointer(&buff[0]), uint32(len(buff)), &n); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buff), nil
}

const (
	// https://docs.microsoft.com/en-us/windows-hardware/drivers/kernel/interrupt-affinity-and-priority
	IrqPolicyMachineDefault                    = iota // 0
	IrqPolicyAllCloseProcessors                       // 1
	IrqPolicyOneCloseProcessor                        // 2
	IrqPolicyAllProcessorsInMachine                   // 3
	IrqPolicySpecifiedProcessors                      // 4
	IrqPolicySpreadMessagesAcrossAllProcessors        // 5
)

// msiLimitMixed is used in the policy dialog for differing MSI limits with a multi-selection:
// without input every device keeps its own value.
const msiLimitMixed = ^uint32(0)

const (
	MSI_Off uint32 = iota
	MSI_On
	MSI_Tristate
	MSI_Invalid
)

type Bits uint64

var CPUMap map[Bits]string

var CPUBits []Bits
var InterruptTypeMap = map[Bits]string{
	0: "unknown",
	1: "LineBased",
	2: "Msi",

	4: "MsiX",
}

var sysInfo SystemInfo
var handle DevInfo

const ZeroBit = Bits(0)

func init() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)

	sysInfo = GetSystemInfo()
	// AssignmentSetOverride applies to processor group 0, whereas GetSystemInfo counts the current group.
	count := int(windows.GetActiveProcessorCount(0))
	if count == 0 {
		count = int(sysInfo.NumberOfProcessors)
	}
	CPUMap = make(map[Bits]string, count)
	var index Bits = 1
	for i := range count {
		indexString := strconv.Itoa(i)
		CPUMap[index] = indexString
		CPUBits = append(CPUBits, index)
		index *= 2
	}
}

func Set(b, flag Bits) Bits    { return b | flag }
func Clear(b, flag Bits) Bits  { return b &^ flag }
func Toggle(b, flag Bits) Bits { return b ^ flag }
func Has(b, flag Bits) bool    { return b&flag != 0 }

// https://gist.github.com/chiro-hiro/2674626cebbcb5a676355b7aaac4972d
func i64tob(val uint64) []byte {
	r := make([]byte, 8)
	for i := range uint64(8) {
		r[i] = byte((val >> (i * 8)) & 0xff)
	}
	return r
}

func btoi64(val []byte) uint64 {
	r := uint64(0)
	for i := range uint64(8) {
		r |= uint64(val[i]) << (8 * i)
	}
	return r
}

func btoi32(val []byte) uint32 {
	r := uint32(0)
	for i := range uint32(4) {
		r |= uint32(val[i]) << (8 * i)
	}
	return r
}

func btoi16(val []byte) uint16 {
	r := uint16(0)
	for i := range uint16(2) {
		r |= uint16(val[i]) << (8 * i)
	}
	return r
}

func ToLittleEndian(v uint64) string {
	if v == 0 {
		return "00"
	}
	var b [8]byte
	i := 0
	for v > 0 {
		b[i] = byte(v & 0xff)
		v >>= 8
		i++
	}
	return hex.EncodeToString(b[:i])
}
