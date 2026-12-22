package main

import (
	"runtime"
	"testing"
)

func TestLatencyMatrixInit(t *testing.T) {
	// Test single core edge case
	res, err := MeasureCoreLatency(1, nil)
	if err != nil {
		t.Fatalf("MeasureCoreLatency(1) failed: %v", err)
	}
	if res.NumCores != 1 || res.Matrix[0][0] != 0 {
		t.Fatalf("Expected 1x1 zero matrix, got %+v", res)
	}
}

func TestQueryQPC(t *testing.T) {
	var freq int64
	if err := queryPerformanceFrequency(&freq); err != nil || freq <= 0 {
		t.Fatalf("queryPerformanceFrequency failed: freq=%d, err=%v", freq, err)
	}

	var start, end int64
	if err := queryPerformanceCounter(&start); err != nil {
		t.Fatalf("queryPerformanceCounter(start) failed: %v", err)
	}
	if err := queryPerformanceCounter(&end); err != nil {
		t.Fatalf("queryPerformanceCounter(end) failed: %v", err)
	}
	if end < start {
		t.Fatalf("QPC went backwards: start=%d, end=%d", start, end)
	}
}

func TestPinningAndLatency(t *testing.T) {
	procGetCurrentProcNum := libKernel32.NewProc("GetCurrentProcessorNumber")

	// Test pinning for core 0, 1, 2, 16
	testCores := []int{0, 1, 2, 15, 16, 17, 31}
	for _, c := range testCores {
		done := make(chan int)
		go func(targetCore int) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()

			if err := pinCurrentThread(targetCore); err != nil {
				t.Errorf("pinCurrentThread(%d) failed: %v", targetCore, err)
			}
			r, _, _ := procGetCurrentProcNum.Call()
			done <- int(r)
		}(c)
		actualCore := <-done
		t.Logf("Requested core: %d, Actual processor executing: %d", c, actualCore)
	}

	// Now measure real latencies between various pairs:
	var qpcFreq int64
	_ = queryPerformanceFrequency(&qpcFreq)

	pairs := [][2]int{
		{0, 1},   // HT siblings (same physical P-core)
		{0, 2},   // P-core to P-core
		{0, 15},  // P-core to P-core (last P-thread)
		{0, 16},  // P-core to E-core
		{0, 31},  // P-core to last E-core
		{16, 17}, // E-core to E-core (same 4-core cluster)
		{16, 20}, // E-core to E-core (different cluster)
	}

	for _, p := range pairs {
		lat, err := measurePairLatency(p[0], p[1], 300, 1000, qpcFreq)
		if err != nil {
			t.Errorf("measurePairLatency(%d, %d) failed: %v", p[0], p[1], err)
		} else {
			t.Logf("Latency (%d -> %d): %.2f ns (RoundTrip: %.2f ns)", p[0], p[1], lat, lat*2)
		}
	}
}
