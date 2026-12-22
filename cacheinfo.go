package main

import (
	"fmt"
	"sync"
	"unsafe"
)

const (
	RelationCache uint32 = 2
)

type L3CacheInfo struct {
	Index         int
	SizeBytes     uint64
	SizeFormatted string
	Mask          uint64
	Cores         []int
}

var (
	procGetLogicalProcessorInformationEx = libKernel32.NewProc("GetLogicalProcessorInformationEx")
	l3InfoOnce                           sync.Once
	cachedL3Info                         []L3CacheInfo
)

// FormatCacheSize formats bytes into human-readable string (e.g. "32 MB", "96 MB")
func FormatCacheSize(bytes uint64) string {
	if bytes == 0 {
		return ""
	}
	const mb = 1024 * 1024
	const kb = 1024

	if bytes >= mb {
		if bytes%mb == 0 {
			return fmt.Sprintf("%d MB", bytes/mb)
		}
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(mb))
	}
	if bytes >= kb {
		if bytes%kb == 0 {
			return fmt.Sprintf("%d KB", bytes/kb)
		}
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(kb))
	}
	return fmt.Sprintf("%d B", bytes)
}

// GetL3CacheInfo returns detected L3 cache information from Windows API
func GetL3CacheInfo() []L3CacheInfo {
	l3InfoOnce.Do(func() {
		cachedL3Info = queryL3CacheInfo()
	})
	return cachedL3Info
}

func queryL3CacheInfo() []L3CacheInfo {
	var returnedLength uint32
	// First call to determine required buffer size
	ret, _, _ := procGetLogicalProcessorInformationEx.Call(
		uintptr(RelationCache),
		0,
		uintptr(unsafe.Pointer(&returnedLength)),
	)
	if ret != 0 || returnedLength == 0 {
		return nil
	}

	buf := make([]byte, returnedLength)
	ret, _, err := procGetLogicalProcessorInformationEx.Call(
		uintptr(RelationCache),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&returnedLength)),
	)
	if ret == 0 {
		_ = err
		return nil
	}

	var results []L3CacheInfo
	offset := 0
	l3Index := 0

	for offset < int(returnedLength) {
		if offset+8 > int(returnedLength) {
			break
		}
		rel := *(*uint32)(unsafe.Pointer(&buf[offset]))
		size := *(*uint32)(unsafe.Pointer(&buf[offset+4]))
		if size == 0 || offset+int(size) > int(returnedLength) {
			break
		}

		if rel == RelationCache {
			// Offset 8: CACHE_RELATIONSHIP
			// Level: byte at offset + 8
			level := buf[offset+8]
			if level == 3 {
				// CacheSize: DWORD at offset + 12
				cacheSize := *(*uint32)(unsafe.Pointer(&buf[offset+12]))

				// GROUP_AFFINITY starts at offset + 40 (due to 8-byte alignment of KAFFINITY on 64-bit Windows)
				var mask uint64
				if offset+48 <= int(returnedLength) {
					mask = uint64(*(*uintptr)(unsafe.Pointer(&buf[offset+40])))
				}

				var cores []int
				for c := 0; c < 64; c++ {
					if (mask & (1 << c)) != 0 {
						cores = append(cores, c)
					}
				}

				results = append(results, L3CacheInfo{
					Index:         l3Index,
					SizeBytes:     uint64(cacheSize),
					SizeFormatted: FormatCacheSize(uint64(cacheSize)),
					Mask:          mask,
					Cores:         cores,
				})
				l3Index++
			}
		}
		offset += int(size)
	}

	return results
}

// GetL3CacheSizeForMask returns formatted L3 cache size matching any processor bit in the mask
func GetL3CacheSizeForMask(mask uint64) string {
	info := GetL3CacheInfo()
	for _, item := range info {
		if (item.Mask & mask) != 0 {
			return item.SizeFormatted
		}
	}
	return ""
}

// GetL3CacheSizeForThreads returns formatted L3 cache size for the given logical thread IDs
func GetL3CacheSizeForThreads(threads []int) string {
	var mask uint64
	for _, t := range threads {
		if t >= 0 && t < 64 {
			mask |= (uint64(1) << t)
		}
	}
	if mask != 0 {
		if size := GetL3CacheSizeForMask(mask); size != "" {
			return size
		}
	}
	return ""
}

// GetL3CacheSizeForCCD returns formatted L3 cache size string for the given CCD index, if known
func GetL3CacheSizeForCCD(ccdIdx int) string {
	info := GetL3CacheInfo()
	if ccdIdx >= 0 && ccdIdx < len(info) {
		return info[ccdIdx].SizeFormatted
	}
	return ""
}
