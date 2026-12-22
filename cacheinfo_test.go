package main

import (
	"testing"
)

func TestFormatCacheSize(t *testing.T) {
	tests := []struct {
		bytes    uint64
		expected string
	}{
		{32 * 1024 * 1024, "32 MB"},
		{96 * 1024 * 1024, "96 MB"},
		{16 * 1024 * 1024, "16 MB"},
		{512 * 1024, "512 KB"},
		{0, ""},
	}
	for _, tt := range tests {
		got := FormatCacheSize(tt.bytes)
		if got != tt.expected {
			t.Errorf("FormatCacheSize(%d) = %q; want %q", tt.bytes, got, tt.expected)
		}
	}
}

func TestGetL3CacheInfo(t *testing.T) {
	info := GetL3CacheInfo()
	t.Logf("Found %d L3 cache slices", len(info))
	for i, item := range info {
		t.Logf("L3[%d]: SizeBytes=%d (%s), Mask=0x%x, Cores=%v", i, item.SizeBytes, item.SizeFormatted, item.Mask, item.Cores)
	}
}
