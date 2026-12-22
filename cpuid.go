//go:build !AMD && !Intel

package main

import (
	"log"
	"sync"

	"golang.org/x/sys/windows/registry"
)

// cpuVendor returns the CPUID vendor string as recorded by Windows at boot.
var cpuVendor = sync.OnceValue(func() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DESCRIPTION\System\CentralProcessor\0`, registry.QUERY_VALUE)
	if err != nil {
		log.Println(err)
		return ""
	}
	defer k.Close()

	vendor, _, err := k.GetStringValue("VendorIdentifier")
	if err != nil {
		log.Println(err)
	}
	return vendor
})

func isAMD() bool {
	return cpuVendor() == "AuthenticAMD"
}

func isIntel() bool {
	return cpuVendor() == "GenuineIntel"
}
