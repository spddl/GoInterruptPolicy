package main

import (
	"reflect"
	"testing"
)

// multiSZ builds a REG_MULTI_SZ buffer from ASCII parts; nul controls the terminating NUL.
func multiSZ(parts ...string) []uint16 {
	var out []uint16
	for _, p := range parts {
		for _, r := range p {
			out = append(out, uint16(r))
		}
		out = append(out, 0)
	}
	return out
}

func TestSplitMultiSZ(t *testing.T) {
	cases := []struct {
		name string
		in   []uint16
		want []string
	}{
		{"two entries", append(multiSZ("PCI\\VEN_10DE", "PCI\\VEN"), 0), []string{"PCI\\VEN_10DE", "PCI\\VEN"}},
		{"single", append(multiSZ("A"), 0), []string{"A"}},
		{"no list terminator", multiSZ("A", "B"), []string{"A", "B"}},
		{"no final NUL at all", []uint16{'A', 0, 'B'}, []string{"A", "B"}},
		{"empty", []uint16{0}, nil},
		{"nothing", nil, nil},
	}
	for _, tc := range cases {
		if got := splitMultiSZ(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDeviceIconCache(t *testing.T) {
	const inst = 0xFFFF0001
	if _, ok := lookupDeviceIcon(inst); ok {
		t.Fatal("unexpected cache hit")
	}
	storeDeviceIcon(inst, 0) // a negative result is remembered as well
	if h, ok := lookupDeviceIcon(inst); !ok || h != 0 {
		t.Errorf("negative result not cached: %v %v", h, ok)
	}
	releaseDeviceIcons()
	if _, ok := lookupDeviceIcon(inst); ok {
		t.Error("cache must be empty after release")
	}
}

func TestHardwareIDsLive(t *testing.T) {
	infos := collectDevNodeInfos()
	found := 0
	for _, n := range infos {
		if ids, err := GetDevInstMultiString(n.DevInst, CM_DRP_HARDWAREID); err == nil && len(ids) > 0 {
			found++
		}
	}
	if len(infos) > 10 && found == 0 {
		t.Error("no hardware IDs found on any device")
	}
}
