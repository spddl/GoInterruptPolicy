package main

import (
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"
)

// Maps the measured values (modules) to devices and evaluates them against the policy.
// Used by the monitor console.

// etwInMaskOK is the share of events that must run on the CPUs allowed by the policy
// for the policy to be considered effective.
const etwInMaskOK = 0.9

// etwClassModules lists modules that contain the routines of class drivers even though the
// device's service is a different one (e.g. NVMe: service stornvme, ISR/DPC run in storport.sys).
var etwClassModules = map[string]string{
	"net":         "ndis.sys",
	"display":     "dxgkrnl.sys",
	"scsiadapter": "storport.sys",
	"hdc":         "storport.sys",
}

// etwDeviceModules returns the modules whose events are attributed to a device.
func etwDeviceModules(dev *Device) []string {
	var mods []string
	if dev.Module != "" {
		mods = append(mods, dev.Module)
	}
	class, _, _ := strings.Cut(dev.Class, " (")
	if m, ok := etwClassModules[strings.ToLower(class)]; ok && !slices.Contains(mods, m) {
		mods = append(mods, m)
	}
	return mods
}

// etwModuleGroups counts how many devices use a module for their mapping (driver and
// class module such as storport.sys). A module with only one device allows an unambiguous mapping.
func etwModuleGroups(devs []Device) map[string]int {
	groups := make(map[string]int)
	for i := range devs {
		for _, m := range etwDeviceModules(&devs[i]) {
			groups[m]++
		}
	}
	return groups
}

// etwSelfDistributes detects devices whose driver distributes the load itself
// (RSS, multiple MSI-X messages, "Spread" policy).
func etwSelfDistributes(dev *Device) bool {
	if dev.DevicePolicy == IrqPolicySpreadMessagesAcrossAllProcessors {
		return true
	}
	return dev.MaxMSILimit > 1 && dev.MsiSupported != MSI_Off && dev.InterruptTypeMap&(2|4) != 0
}

type etwDevResult struct {
	Modules         []string
	Events          uint64
	RatePerSec      float64 // events/s in the sliding window
	BusyShare       float64 // CPU time in the window, 1.0 = one full CPU
	P99Ns, MaxNs    uint64
	CPUCount        []uint64 // all events (ISR+DPC) per CPU
	ISRCPU          []uint64 // ISR events only, per CPU
	Basis           []uint64 // basis for the map and the policy evaluation: ISR, otherwise all events
	BasisISR        bool     // Basis consists of ISR events
	TopCPU          int
	TopShare        float64
	Shared          int    // largest number of devices sharing one of the modules (>= 2: ambiguous)
	Sources         string // ISR sources of the modules, e.g. "vec 0x63 msg 0"
	OSKnown         bool   // the system reported an affinity for the interrupt resources
	OSAffinity      Bits   // OR of the assigned affinities (0: no fixed assignment reported)
	SelfDistributes bool
	PolicyChanged   bool // policy was changed since the measurement started: some values predate the change
	ClassPartial    bool // class modules only contribute their ISRs: load and durations are a lower bound
	Ambiguous       bool // modules are used by several devices: values cannot be attributed to one device
	Policy          uint32
	Expected        Bits // allowed CPUs with the "Specified Processors" policy, otherwise 0
	InMaskShare     float64
}

// HasMask reports whether a fixed set of CPUs is specified.
func (r *etwDevResult) HasMask() bool { return r.Expected != ZeroBit }

// OK is true if the measurement matches the policy (only meaningful with HasMask).
func (r *etwDevResult) OK() bool { return r.InMaskShare >= etwInMaskOK }

// Verifiable reports whether the measurement allows a verdict on the policy: the policy determines where
// the interrupt (ISR) arrives, and the values must clearly belong to this device.
func (r *etwDevResult) Verifiable() bool {
	return r.HasMask() && r.Events > 0 && r.BasisISR && !r.Ambiguous && !r.PolicyChanged
}

// etwResultFor builds the measurement result for a device. ok is false if there are no events.
func etwResultFor(dev *Device, snap *etwSnapshot, groups map[string]int) (res etwDevResult, ok bool) {
	res.Modules = etwDeviceModules(dev)
	for _, m := range res.Modules {
		res.Shared = max(res.Shared, groups[m])
	}
	res.SelfDistributes = etwSelfDistributes(dev)
	res.PolicyChanged = dev.PolicyChanged
	if len(dev.IRQAffinity) > 0 {
		res.OSKnown = true
		for _, a := range dev.IRQAffinity {
			res.OSAffinity |= Bits(a)
		}
	}
	res.Policy = dev.DevicePolicy
	if dev.DevicePolicy == IrqPolicySpecifiedProcessors {
		res.Expected = dev.AssignmentSetOverride
	}

	// If several devices share a module, it is impossible to tell which device caused the events.
	if res.Shared > 1 {
		res.Ambiguous = true
		return res, true
	}

	for i := range snap.Modules {
		row := &snap.Modules[i]
		if !slices.Contains(res.Modules, row.Name) {
			continue
		}
		if row.Name != dev.Module {
			// Class module (e.g. ndis.sys): its DPCs, durations and load may also belong to other devices,
			// such as virtual adapters. Only ISRs certainly come from hardware with interrupt resources.
			res.ClassPartial = true
			res.Events += row.ISR
			if len(row.ISRCPU) > len(res.ISRCPU) {
				res.ISRCPU = append(res.ISRCPU, make([]uint64, len(row.ISRCPU)-len(res.ISRCPU))...)
			}
			for cpu, c := range row.ISRCPU {
				res.ISRCPU[cpu] += c
			}
			continue
		}
		res.Events += row.ISR + row.DPC
		res.RatePerSec += row.RatePerSec
		res.BusyShare += row.BusyShare
		res.P99Ns = max(res.P99Ns, row.P99Ns)
		res.MaxNs = max(res.MaxNs, row.MaxNs)
		if len(row.CPUCount) > len(res.CPUCount) {
			res.CPUCount = append(res.CPUCount, make([]uint64, len(row.CPUCount)-len(res.CPUCount))...)
		}
		if len(row.ISRCPU) > len(res.ISRCPU) {
			res.ISRCPU = append(res.ISRCPU, make([]uint64, len(row.ISRCPU)-len(res.ISRCPU))...)
		}
		for cpu, c := range row.CPUCount {
			res.CPUCount[cpu] += c
		}
		for cpu, c := range row.ISRCPU {
			res.ISRCPU[cpu] += c
		}
	}
	var sources []string
	for i := range snap.Vectors {
		if v := &snap.Vectors[i]; slices.Contains(res.Modules, v.Module) {
			sources = append(sources, etwVecLabel(v.Vector, v.Msg))
		}
	}
	switch {
	case len(sources) > 2:
		res.Sources = fmt.Sprintf("%d interrupt sources", len(sources))
	default:
		res.Sources = strings.Join(sources, ", ")
	}

	if res.Events == 0 {
		return res, false
	}

	// The interrupt policy determines on which CPU the interrupt (ISR) arrives. DPCs can
	// also be queued from other CPUs. The evaluation is therefore based on the ISRs where possible.
	var isrTotal uint64
	for _, c := range res.ISRCPU {
		isrTotal += c
	}
	res.Basis = res.CPUCount
	if isrTotal > 0 {
		res.Basis, res.BasisISR = res.ISRCPU, true
	}

	var total, inMask uint64
	res.TopCPU = -1
	for cpu, c := range res.Basis {
		if c == 0 {
			continue
		}
		total += c
		if res.TopCPU < 0 || c > res.Basis[res.TopCPU] {
			res.TopCPU = cpu
		}
		if cpu < 64 && Has(res.Expected, Bits(1)<<uint(cpu)) {
			inMask += c
		}
	}
	res.TopShare = float64(res.Basis[res.TopCPU]) / float64(total)
	res.InMaskShare = float64(inMask) / float64(total)
	return res, true
}

// etwOSNote describes the interrupt affinity assigned by the system. It comes from the
// device's resource list (CM_Get_Res_Des_Data, IRQD_Affinity) and is independent of the
// ETW measurement. With a CPU policy it shows whether Windows actually applied the policy.
func etwOSNote(r *etwDevResult) string {
	if !r.OSKnown {
		return ""
	}
	cpus := bits.OnesCount64(uint64(r.OSAffinity))
	switch {
	case r.OSAffinity == 0 && r.HasMask():
		return "OS affinity: none assigned (policy not applied)"
	case r.OSAffinity == 0:
		return "OS affinity: none assigned"
	case r.HasMask() && r.OSAffinity&^r.Expected == 0:
		return "OS affinity: inside policy"
	case r.HasMask():
		return "OS affinity: CPUs " + etwCPUList(r.OSAffinity) + " (outside policy)"
	case cpus <= 4:
		return "OS affinity: CPUs " + etwCPUList(r.OSAffinity)
	}
	return fmt.Sprintf("OS affinity: %d CPUs", cpus)
}

// etwFormatDuration formats nanoseconds compactly ("850 ns", "38 us", "1.2 ms").
func etwFormatDuration(ns uint64) string {
	switch {
	case ns < 1000:
		return fmt.Sprintf("%d ns", ns)
	case ns < 100_000:
		if ns < 10_000 {
			return fmt.Sprintf("%.1f us", float64(ns)/1000)
		}
		return fmt.Sprintf("%d us", (ns+500)/1000)
	case ns < 1_000_000:
		return fmt.Sprintf("%d us", (ns+500)/1000)
	default:
		return fmt.Sprintf("%.1f ms", float64(ns)/1e6)
	}
}

// etwCPUList formats a CPU mask as "2,4".
func etwCPUList(b Bits) string {
	var parts []string
	for cpu := 0; cpu < 64; cpu++ {
		if Has(b, Bits(1)<<uint(cpu)) {
			parts = append(parts, strconv.Itoa(cpu))
		}
	}
	return strings.Join(parts, ",")
}
