package main

import (
	"encoding/binary"
	"unsafe"
)

// Interrupt affinity of a device as assigned by the system.
//
// The resource list of the active configuration (ALLOC_LOG_CONF) contains for each interrupt (with
// MSI for each message) an IRQ_DES with IRQD_Affinity. This is the set of CPUs Windows actually
// assigned to the interrupt. It is independent of the ETW measurement and shows whether Windows
// applied an affinity policy. Layout verified: 36 bytes, Count@0, Type@4, Flags@8,
// Alloc_Num@12, Affinity@16 (u64). For NVMe controllers with the "Spread" policy there is exactly
// one CPU per message, matching the ISR events.

const irqDesAffinityOffset = 16

// devIRQAffinities returns IRQD_Affinity for each IRQ resource of the assigned configuration.
// A value of 0 means: no fixed assignment reported.
func devIRQAffinities(devInst uint32) []uint64 {
	var logConf uintptr
	ret, _, _ := procCM_Get_First_Log_Conf.Call(uintptr(unsafe.Pointer(&logConf)), uintptr(devInst), ALLOC_LOG_CONF)
	if ret != CR_SUCCESS {
		return nil
	}
	defer procCM_Free_Log_Conf_Handle.Call(logConf)

	var res uintptr
	ret, _, _ = procCM_Get_Next_Res_Des.Call(uintptr(unsafe.Pointer(&res)), logConf, ResType_IRQ, 0, 0)
	var out []uint64
	for ret == CR_SUCCESS {
		out = append(out, readIRQAffinity(res))

		var next uintptr
		ret, _, _ = procCM_Get_Next_Res_Des.Call(uintptr(unsafe.Pointer(&next)), res, ResType_IRQ, 0, 0)
		procCM_Free_Res_Des_Handle.Call(res)
		res = next
	}
	return out
}

func readIRQAffinity(resDes uintptr) uint64 {
	var size uint32
	if ret, _, _ := procCM_Get_Res_Des_Data_Size.Call(uintptr(unsafe.Pointer(&size)), resDes, 0); ret != CR_SUCCESS {
		return 0
	}
	if size < irqDesAffinityOffset+8 {
		return 0
	}
	buf := make([]byte, size)
	if ret, _, _ := procCM_Get_Res_Des_Data.Call(resDes, uintptr(unsafe.Pointer(&buf[0])), uintptr(size), 0); ret != CR_SUCCESS {
		return 0
	}
	return binary.LittleEndian.Uint64(buf[irqDesAffinityOffset:])
}
