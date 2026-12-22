package main

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

type LatencyMatrix struct {
	NumCores int
	Matrix   [][]float64 // Matrix[i][j] in nanoseconds (Round-Trip)
	Min      float64     // Min non-zero latency
	Max      float64     // Max latency
	Mean     float64     // Mean non-zero latency
	MinCross float64     // Min latency across distinct physical cores (> 18ns)
}

var (
	procSetThreadAffinityMask     = libKernel32.NewProc("SetThreadAffinityMask")
	procSetThreadGroupAffinity    = libKernel32.NewProc("SetThreadGroupAffinity")
	procQueryPerformanceCounter   = libKernel32.NewProc("QueryPerformanceCounter")
	procQueryPerformanceFrequency = libKernel32.NewProc("QueryPerformanceFrequency")
	procSetThreadPriority         = libKernel32.NewProc("SetThreadPriority")
	procSetPriorityClass          = libKernel32.NewProc("SetPriorityClass")
)

func queryPerformanceCounter(lpPerformanceCount *int64) error {
	r0, _, err := procQueryPerformanceCounter.Call(uintptr(unsafe.Pointer(lpPerformanceCount)))
	if r0 == 0 {
		return err
	}
	return nil
}

func queryPerformanceFrequency(lpFrequency *int64) error {
	r0, _, err := procQueryPerformanceFrequency.Call(uintptr(unsafe.Pointer(lpFrequency)))
	if r0 == 0 {
		return err
	}
	return nil
}

type groupAffinity struct {
	Mask     uintptr
	Group    uint16
	Reserved [3]uint16
}

// pinCurrentThread pins the calling OS thread to the given logical processor ID
func pinCurrentThread(coreID int) error {
	hThread := windows.CurrentThread()

	if coreID < 64 {
		mask := uintptr(1) << coreID
		r0, _, err := procSetThreadAffinityMask.Call(uintptr(hThread), mask)
		if r0 == 0 {
			return fmt.Errorf("SetThreadAffinityMask(%d) failed: %v", coreID, err)
		}
		return nil
	}

	// For systems with > 64 logical cores
	group := uint16(coreID / 64)
	bit := coreID % 64
	ga := groupAffinity{
		Mask:  uintptr(1) << bit,
		Group: group,
	}
	r0, _, err := procSetThreadGroupAffinity.Call(
		uintptr(hThread),
		uintptr(unsafe.Pointer(&ga)),
		0,
	)
	if r0 == 0 {
		return fmt.Errorf("SetThreadGroupAffinity(%d) failed: %v", coreID, err)
	}
	return nil
}

// measurePairLatency runs the atomic CAS ping-pong benchmark between coreA and coreB
func measurePairLatency(coreA, coreB int, numSamples, numRoundTrips int, qpcFreq int64) (float64, error) {
	const (
		flagPing int32 = 0
		flagPong int32 = 1
	)

	var flag int32 = flagPing
	var startBarrier sync.WaitGroup
	startBarrier.Add(2)

	var wg sync.WaitGroup
	wg.Add(2)

	totalRoundTrips := (numSamples + 1) * numRoundTrips // +1 warmup sample
	durations := make([]float64, numSamples+1)

	var pongErr, pingErr error

	// Pong worker
	go func() {
		defer wg.Done()
		runtime.LockOSThread() // no unlock: Go terminates the pinned realtime thread instead of reusing it

		// Set thread to time critical priority to avoid OS preemption
		procSetThreadPriority.Call(uintptr(windows.CurrentThread()), 15)

		if err := pinCurrentThread(coreB); err != nil {
			pongErr = err
			startBarrier.Done()
			return
		}

		startBarrier.Done()
		startBarrier.Wait()
		if pingErr != nil || pongErr != nil {
			return // without the other side the loop would spin forever
		}

		for i := 0; i < totalRoundTrips; i++ {
			for !atomic.CompareAndSwapInt32(&flag, flagPing, flagPong) {
				// Spin wait
			}
		}
	}()

	// Ping worker
	go func() {
		defer wg.Done()
		runtime.LockOSThread() // no unlock: Go terminates the pinned realtime thread instead of reusing it

		// Set thread to time critical priority to avoid OS preemption
		procSetThreadPriority.Call(uintptr(windows.CurrentThread()), 15)

		if err := pinCurrentThread(coreA); err != nil {
			pingErr = err
			startBarrier.Done()
			return
		}

		startBarrier.Done()
		startBarrier.Wait()
		if pingErr != nil || pongErr != nil {
			return // without the other side the loop would spin forever
		}

		// Warmup + sample measurement
		var start, end int64
		for s := 0; s <= numSamples; s++ {
			_ = queryPerformanceCounter(&start)
			for k := 0; k < numRoundTrips; k++ {
				for !atomic.CompareAndSwapInt32(&flag, flagPong, flagPing) {
					// Spin wait
				}
			}
			_ = queryPerformanceCounter(&end)

			ticks := end - start
			// ns = (ticks * 1,000,000,000) / (freq * roundTrips * 2.0) -> Exactly matches Rust CAS benchmark
			ns := (float64(ticks) * 1e9) / (float64(qpcFreq) * float64(numRoundTrips) * 2.0)
			durations[s] = ns
		}
	}()

	wg.Wait()

	if pongErr != nil {
		return 0, pongErr
	}
	if pingErr != nil {
		return 0, pingErr
	}

	// Discard the first warmup sample
	validSamples := durations[1:]
	sort.Float64s(validSamples)

	// Use the median of the samples to filter out OS scheduler noise
	median := validSamples[len(validSamples)/2]
	return median, nil
}

const (
	REALTIME_PRIORITY_CLASS = 0x00000100
	NORMAL_PRIORITY_CLASS   = 0x00000020
)

// MeasureCoreLatency measures the full N x N core-to-core latency matrix
func MeasureCoreLatency(numCores int, onProgress func(done, total int)) (*LatencyMatrix, error) {
	if numCores <= 1 {
		return &LatencyMatrix{
			NumCores: numCores,
			Matrix:   [][]float64{{0}},
			Min:      0,
			Max:      0,
			Mean:     0,
		}, nil
	}

	var qpcFreq int64
	if err := queryPerformanceFrequency(&qpcFreq); err != nil || qpcFreq <= 0 {
		return nil, errors.New("QueryPerformanceFrequency failed")
	}

	// Elevate process priority to REALTIME during measurement, restore when done
	procSetPriorityClass.Call(uintptr(windows.CurrentProcess()), REALTIME_PRIORITY_CLASS)
	defer procSetPriorityClass.Call(uintptr(windows.CurrentProcess()), NORMAL_PRIORITY_CLASS)

	totalPairs := (numCores * (numCores - 1)) / 2
	donePairs := 0

	matrix := make([][]float64, numCores)
	for i := range matrix {
		matrix[i] = make([]float64, numCores)
	}

	const (
		numSamples    = 100
		numRoundTrips = 1000
	)

	minVal := math.MaxFloat64
	minCross := math.MaxFloat64
	maxVal := 0.0
	var sumVal float64
	countVal := 0

	for i := 0; i < numCores; i++ {
		matrix[i][i] = 0.0
		for j := i + 1; j < numCores; j++ {
			lat, err := measurePairLatency(i, j, numSamples, numRoundTrips, qpcFreq)
			if err != nil {
				return nil, fmt.Errorf("error measuring latency between core %d and %d: %w", i, j, err)
			}

			matrix[i][j] = lat
			matrix[j][i] = lat

			if lat > 0 {
				if lat < minVal {
					minVal = lat
				}
				if lat >= 16.0 && lat < minCross {
					minCross = lat
				}
				if lat > maxVal {
					maxVal = lat
				}
				sumVal += lat
				countVal++
			}

			donePairs++
			if onProgress != nil {
				onProgress(donePairs, totalPairs)
			}
		}
	}

	if minCross == math.MaxFloat64 {
		minCross = minVal
	}

	var meanVal float64
	if countVal > 0 {
		meanVal = sumVal / float64(countVal)
	}

	return &LatencyMatrix{
		NumCores: numCores,
		Matrix:   matrix,
		Min:      minVal,
		Max:      maxVal,
		Mean:     meanVal,
		MinCross: minCross,
	}, nil
}
