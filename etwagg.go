package main

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/windows"
)

// Aggregation of the ETW PerfInfo events (ISR/DPC) per driver module and CPU.
// Used by the monitor process (realtime).

const (
	etwMaxCPU     = 256 // EVENT_RECORD.BufferContext.ProcessorNumber is one byte
	etwLiveWindow = 10  // length of the sliding window in seconds (ring of 1 s buckets)

	// Kernel images are located in the upper address space. User mode images (ASLR) must not
	// interfere with resolving routines.
	etwKernelBase = 0xFFFF800000000000

	etwUnknownModule = "unknown"
)

type etwKind uint8

const (
	etwISR etwKind = iota
	etwDPC
)

// PerfInfo opcodes (verified on build 26300, see docs/etw-monitor.md).
const (
	etwOpDPC         = 66 // classic DPC (did not occur in testing)
	etwOpISRMsg      = 50 // ISR for MSI/MSI-X, with MessageNumber
	etwOpISR         = 67 // ISR for line-based interrupts
	etwOpTimerDPC    = 68 // DPC (also includes regular driver DPCs)
	etwOpThreadedDPC = 69

	etwOpImageDCStart = 3
	etwOpImageLoad    = 10
	etwImageNameOff   = 56 // offset of the UTF-16 file name in the image event
)

// --- Histogram ---------------------------------------------------------------

const (
	etwHistSubBits = 3
	etwHistBuckets = 64 << etwHistSubBits
)

// etwHist is a log histogram (8 subdivisions per power of two, <13 % error),
// mergeable and without allocations on insert.
type etwHist struct {
	b   [etwHistBuckets]uint64
	n   uint64
	max uint64
}

func etwHistIndex(v uint64) int {
	if v < 1<<etwHistSubBits {
		return int(v)
	}
	e := bits.Len64(v) - 1
	sub := int(v>>(e-etwHistSubBits)) & (1<<etwHistSubBits - 1)
	return (e-etwHistSubBits+1)<<etwHistSubBits | sub
}

// etwHistUpper is the (exclusive) upper bound of the bucket.
func etwHistUpper(idx int) uint64 {
	if idx < 1<<etwHistSubBits {
		return uint64(idx) + 1
	}
	e := idx>>etwHistSubBits + etwHistSubBits - 1
	sub := uint64(idx & (1<<etwHistSubBits - 1))
	shift := uint(e - etwHistSubBits)
	return (1<<etwHistSubBits + sub + 1) << shift
}

func (h *etwHist) Add(v uint64) {
	h.b[etwHistIndex(v)]++
	h.n++
	if v > h.max {
		h.max = v
	}
}

func (h *etwHist) Merge(o *etwHist) {
	for i := range h.b {
		h.b[i] += o.b[i]
	}
	h.n += o.n
	h.max = max(h.max, o.max)
}

// Quantile returns the upper bucket bound for q (0..1), at most the observed maximum.
func (h *etwHist) Quantile(q float64) uint64 {
	if h.n == 0 {
		return 0
	}
	target := uint64(q*float64(h.n) + 0.5)
	if target < 1 {
		target = 1
	}
	var cum uint64
	for i, c := range &h.b {
		cum += c
		if cum >= target {
			return min(etwHistUpper(i), h.max)
		}
	}
	return h.max
}

// --- Sliding window ----------------------------------------------------------

type etwSecond struct {
	sec    int64
	events uint32
	busyNs uint64
}

type etwRing [etwLiveWindow]etwSecond

func (r *etwRing) add(sec int64, busyNs uint64) {
	s := &r[uint64(sec)%etwLiveWindow]
	if s.sec != sec {
		*s = etwSecond{sec: sec}
	}
	s.events++
	s.busyNs += busyNs
}

// sum adds up the buckets of the last window seconds up to and including now.
func (r *etwRing) sum(now int64, window int) (events, busyNs uint64) {
	for i := range r {
		if s := r[i]; s.sec > now-int64(window) && s.sec <= now && s.events != 0 {
			events += uint64(s.events)
			busyNs += s.busyNs
		}
	}
	return
}

// --- Statistics --------------------------------------------------------------

type etwModuleStat struct {
	Name      string
	Count     [2]uint64 // per etwKind
	BusyNs    uint64
	CPUCount  [etwMaxCPU]uint64
	ISRCPU    [etwMaxCPU]uint64 // ISR events only, per CPU (only they are subject to the interrupt policy)
	CPUBusyNs [etwMaxCPU]uint64 // ISR+DPC time per CPU
	// CPUISRBusy is the ISR share of CPUBusyNs (DPC = CPUBusyNs - CPUISRBusy).
	CPUISRBusy [etwMaxCPU]uint64
	Hist       etwHist
	ring       etwRing
}

// etwVec identifies the interrupt source of an ISR event (from the event payload).
type etwVec struct {
	valid  bool
	vector uint16 // IDT vector
	msg    int32  // MSI message number, -1 for line-based interrupts
}

type etwVecKey struct {
	module string
	vector uint16
	msg    int32
}

// etwVecStat counts the ISRs of an interrupt source (module, vector, message) per CPU.
type etwVecStat struct {
	Count    uint64
	CPUCount [etwMaxCPU]uint64
}

// etwCkptMod is the cumulative state of a module per CPU at a point in time.
type etwCkptMod struct {
	isrBusy, dpcBusy, isrCnt, dpcCnt [etwMaxCPU]uint64
}

// etwCkpt is the cumulative state of all modules at the start of second sec. The difference
// to the current state is exactly what happened within the sliding window.
type etwCkpt struct {
	sec  int64
	mods map[string]*etwCkptMod
}

type etwCPUStat struct {
	Count  [2]uint64
	BusyNs [2]uint64
	ring   etwRing
}

type etwImage struct {
	base, size uint64
	module     string // file name, lower case
}

type etwAgg struct {
	mu     sync.Mutex
	freq   uint64 // QPC ticks per second
	images atomic.Pointer[[]etwImage]
	mods   map[string]*etwModuleStat
	cpus   [etwMaxCPU]etwCPUStat
	vecs   map[etwVecKey]*etwVecStat

	ckpts   [etwLiveWindow + 1]etwCkpt
	ckSec   int64
	ckValid bool

	lastSec    int64
	events     uint64
	unresolved uint64
}

func newEtwAgg() *etwAgg {
	a := &etwAgg{mods: map[string]*etwModuleStat{}, vecs: map[etwVecKey]*etwVecStat{}}
	empty := []etwImage{}
	a.images.Store(&empty)
	return a
}

// Reset discards all statistics and starts a new measurement. Frequency and kernel images are kept,
// otherwise routines could no longer be mapped to modules.
func (a *etwAgg) Reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mods = map[string]*etwModuleStat{}
	a.vecs = map[etwVecKey]*etwVecStat{}
	a.cpus = [etwMaxCPU]etwCPUStat{}
	a.ckpts = [etwLiveWindow + 1]etwCkpt{}
	a.ckValid = false
	a.events, a.unresolved = 0, 0
}

// SetFreq sets the QPC frequency (TRACE_LOGFILE_HEADER.PerfFreq).
func (a *etwAgg) SetFreq(freq uint64) {
	a.mu.Lock()
	a.freq = freq
	a.mu.Unlock()
}

// ticksToNs converts QPC ticks to nanoseconds without overflow.
func ticksToNs(ticks, freq uint64) uint64 {
	if freq == 0 {
		return 0
	}
	q, r := ticks/freq, ticks%freq
	return q*1e9 + r*1e9/freq
}

// AddImage registers a kernel image (copy-on-write; readers always see a consistent list).
func (a *etwAgg) AddImage(base, size uint64, fileName string) {
	if base < etwKernelBase || size == 0 {
		return
	}
	name := fileName
	if i := strings.LastIndexByte(name, '\\'); i >= 0 {
		name = name[i+1:]
	}
	im := etwImage{base: base, size: size, module: strings.ToLower(name)}

	old := *a.images.Load()
	next := make([]etwImage, 0, len(old)+1)
	for _, o := range old {
		if o.base < base+size && base < o.base+o.size { // overlaps: the old image was unloaded
			continue
		}
		next = append(next, o)
	}
	next = append(next, im)
	slices.SortFunc(next, func(x, y etwImage) int { return cmp.Compare(x.base, y.base) })
	a.images.Store(&next)
}

// Module returns the module name for the routine address, or etwUnknownModule.
func (a *etwAgg) Module(addr uint64) string {
	imgs := *a.images.Load()
	i, _ := slices.BinarySearchFunc(imgs, addr, func(im etwImage, addr uint64) int { return cmp.Compare(im.base, addr) })
	// i is the first entry with base >= addr; the candidate is the one before it (or i if equal).
	if i < len(imgs) && imgs[i].base == addr {
		return imgs[i].module
	}
	if i > 0 {
		if im := imgs[i-1]; addr < im.base+im.size {
			return im.module
		}
	}
	return etwUnknownModule
}

// record accounts for an ISR/DPC event without vector information. ts and initial are QPC ticks.
func (a *etwAgg) record(kind etwKind, cpu int, routine, ts, initial uint64) {
	a.recordVec(kind, cpu, routine, ts, initial, etwVec{})
}

// checkpoint stores the cumulative state at the start of second sec (caller holds a.mu).
func (a *etwAgg) checkpoint(sec int64) {
	slot := &a.ckpts[uint64(sec)%(etwLiveWindow+1)]
	slot.sec = sec
	if slot.mods == nil {
		slot.mods = make(map[string]*etwCkptMod, len(a.mods))
	}
	for name, m := range a.mods {
		cm := slot.mods[name]
		if cm == nil {
			cm = new(etwCkptMod)
			slot.mods[name] = cm
		}
		for cpu := range etwMaxCPU {
			cm.isrBusy[cpu] = m.CPUISRBusy[cpu]
			cm.dpcBusy[cpu] = m.CPUBusyNs[cpu] - m.CPUISRBusy[cpu]
			cm.isrCnt[cpu] = m.ISRCPU[cpu]
			cm.dpcCnt[cpu] = m.CPUCount[cpu] - m.ISRCPU[cpu]
		}
	}
}

// ckptFor returns the state before second label (the first checkpoint with sec >= label);
// nil means the window reaches back to the start and the baseline is zero (caller holds a.mu).
func (a *etwAgg) ckptFor(label int64) *etwCkpt {
	var best *etwCkpt
	for i := range a.ckpts {
		c := &a.ckpts[i]
		if c.mods == nil || c.sec < label || c.sec > a.lastSec {
			continue
		}
		if best == nil || c.sec < best.sec {
			best = c
		}
	}
	return best
}

// recordVec accounts for an ISR/DPC event. vec is only set for ISRs.
func (a *etwAgg) recordVec(kind etwKind, cpu int, routine, ts, initial uint64, vec etwVec) {
	module := a.Module(routine)

	a.mu.Lock()
	defer a.mu.Unlock()

	var ns uint64
	if ts > initial {
		ns = ticksToNs(ts-initial, a.freq)
	}
	var sec int64
	if a.freq != 0 {
		sec = int64(ts / a.freq)
	}
	if sec > a.lastSec {
		a.lastSec = sec
	}
	if cpu < 0 || cpu >= etwMaxCPU {
		cpu = 0
	}
	if !a.ckValid || sec > a.ckSec {
		a.checkpoint(sec)
		a.ckSec, a.ckValid = sec, true
	}

	m := a.mods[module]
	if m == nil {
		m = &etwModuleStat{Name: module}
		a.mods[module] = m
	}
	m.Count[kind]++
	m.BusyNs += ns
	m.CPUCount[cpu]++
	if kind == etwISR {
		m.ISRCPU[cpu]++
		m.CPUISRBusy[cpu] += ns
		if vec.valid {
			key := etwVecKey{module, vec.vector, vec.msg}
			vs := a.vecs[key]
			if vs == nil {
				vs = new(etwVecStat)
				a.vecs[key] = vs
			}
			vs.Count++
			vs.CPUCount[cpu]++
		}
	}
	m.CPUBusyNs[cpu] += ns
	m.Hist.Add(ns)
	m.ring.add(sec, ns)

	c := &a.cpus[cpu]
	c.Count[kind]++
	c.BusyNs[kind] += ns
	c.ring.add(sec, ns)

	a.events++
	if module == etwUnknownModule {
		a.unresolved++
	}
}

// Handle processes an ETW event in the callback. No allocations in the normal case.
func (a *etwAgg) Handle(ev *etwEventRecord) {
	h := &ev.EventHeader
	switch h.ProviderID {
	case etwPerfInfoGUID:
		var kind etwKind
		switch h.EventDescriptor.Opcode {
		case etwOpISRMsg, etwOpISR:
			kind = etwISR
		case etwOpDPC, etwOpTimerDPC, etwOpThreadedDPC:
			kind = etwDPC
		default:
			return
		}
		d := ev.Payload()
		if len(d) < 16 {
			return
		}
		var vec etwVec
		if kind == etwISR && len(d) >= 19 {
			// Layout: ... ReturnValue u8 @16, Vector u16 @17, for opcode 50 additionally MessageNumber u32 @20
			vec = etwVec{valid: true, vector: binary.LittleEndian.Uint16(d[17:]), msg: -1}
			if h.EventDescriptor.Opcode == etwOpISRMsg && len(d) >= 24 {
				vec.msg = int32(binary.LittleEndian.Uint32(d[20:]))
			}
		}
		a.recordVec(kind, int(ev.ProcessorNumber), binary.LittleEndian.Uint64(d[8:]), uint64(h.TimeStamp), binary.LittleEndian.Uint64(d), vec)
	case etwImageGUID:
		if op := h.EventDescriptor.Opcode; op != etwOpImageDCStart && op != etwOpImageLoad {
			return
		}
		d := ev.Payload()
		if len(d) <= etwImageNameOff {
			return
		}
		name := windows.UTF16ToString(utf16Slice(d[etwImageNameOff:]))
		a.AddImage(binary.LittleEndian.Uint64(d), binary.LittleEndian.Uint64(d[8:]), name)
	}
}

func utf16Slice(b []byte) []uint16 {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return u
}

// --- Snapshot for display and evaluation ---------------------------------------

type etwModuleRow struct {
	Name         string
	ISR, DPC     uint64
	RatePerSec   float64 // events/s in the sliding window
	BusyShare    float64 // CPU time used in the window, 1.0 = one full CPU
	P99Ns, MaxNs uint64
	CPUCount     []uint64 // events per CPU since the start (length = highest CPU+1)
	ISRCPU       []uint64 // ISR events only, per CPU (same length as CPUCount)
	TopCPU       int
	TopShare     float64 // share of the events on TopCPU (0..1)
}

// etwContrib describes how much a module (as ISR or DPC) contributes to the load of a CPU.
type etwContrib struct {
	Module    string
	Kind      etwKind
	BusyShare float64 // share of the CPU time in the window (0..1)
	Events    uint64  // events in the window
	Vector    string  // ISR only: interrupt source, e.g. "vec 0x63 msg 0"
}

type etwCPURow struct {
	CPU                int
	ISRShare, DPCShare float64      // share of the CPU time in the window (0..1)
	ISRCount, DPCCount uint64       // since the start
	Why                []etwContrib // largest contributors in the window
}

// etwVectorRow is an ISR source (module, vector, message) with events per CPU since the start.
type etwVectorRow struct {
	Module   string
	Vector   uint16
	Msg      int32 // -1: not MSI
	Count    uint64
	CPUCount []uint64
}

type etwSnapshot struct {
	Modules    []etwModuleRow // by BusyShare, descending
	CPUs       []etwCPURow
	Vectors    []etwVectorRow
	Events     uint64
	Unresolved uint64
}

// etwVecLabel formats an interrupt source, e.g. "vec 0x63 msg 0" or "vec 0xb0".
func etwVecLabel(vector uint16, msg int32) string {
	if msg < 0 {
		return fmt.Sprintf("vec %#x", vector)
	}
	return fmt.Sprintf("vec %#x msg %d", vector, msg)
}

// topVector names the interrupt source of a module with the most ISRs on this CPU (caller holds a.mu).
func (a *etwAgg) topVector(module string, cpu int) string {
	var bestKey etwVecKey
	var best uint64
	n := 0
	for k, vs := range a.vecs {
		if k.module != module || vs.CPUCount[cpu] == 0 {
			continue
		}
		n++
		if c := vs.CPUCount[cpu]; c > best || (c == best && (k.vector < bestKey.vector || (k.vector == bestKey.vector && k.msg < bestKey.msg))) {
			best, bestKey = c, k
		}
	}
	if n == 0 {
		return ""
	}
	s := etwVecLabel(bestKey.vector, bestKey.msg)
	if n > 1 {
		s += fmt.Sprintf(" +%d more", n-1)
	}
	return s
}

// Snapshot returns a copy of the current values; window is the window length in seconds (max. etwLiveWindow).
func (a *etwAgg) Snapshot(window int) etwSnapshot {
	window = min(max(window, 1), etwLiveWindow)

	a.mu.Lock()
	defer a.mu.Unlock()

	snap := etwSnapshot{Events: a.events, Unresolved: a.unresolved}
	maxCPU := -1
	for _, m := range a.mods {
		row := etwModuleRow{Name: m.Name, ISR: m.Count[etwISR], DPC: m.Count[etwDPC], P99Ns: m.Hist.Quantile(0.99), MaxNs: m.Hist.max}
		ev, busy := m.ring.sum(a.lastSec, window)
		row.RatePerSec = float64(ev) / float64(window)
		row.BusyShare = float64(busy) / (float64(window) * 1e9)

		top := -1
		var total uint64
		last := -1
		for cpu, c := range &m.CPUCount {
			if c == 0 {
				continue
			}
			total += c
			last = cpu
			if top < 0 || c > m.CPUCount[top] {
				top = cpu
			}
		}
		if top >= 0 {
			row.CPUCount = slices.Clone(m.CPUCount[:last+1])
			row.ISRCPU = slices.Clone(m.ISRCPU[:last+1])
			row.TopCPU = top
			row.TopShare = float64(m.CPUCount[top]) / float64(total)
			maxCPU = max(maxCPU, last)
		}
		snap.Modules = append(snap.Modules, row)
	}
	slices.SortFunc(snap.Modules, func(x, y etwModuleRow) int {
		if c := cmp.Compare(y.BusyShare, x.BusyShare); c != 0 {
			return c
		}
		return cmp.Compare(y.ISR+y.DPC, x.ISR+x.DPC)
	})

	for cpu := range a.cpus {
		c := &a.cpus[cpu]
		if c.Count[etwISR]+c.Count[etwDPC] == 0 {
			continue
		}
		maxCPU = max(maxCPU, cpu)
	}
	// Baseline of the window: the difference to the current state is exactly the window.
	base := a.ckptFor(a.lastSec - int64(window) + 1)
	windowNs := float64(window) * 1e9
	for cpu := 0; cpu <= maxCPU; cpu++ {
		c := &a.cpus[cpu]
		row := etwCPURow{CPU: cpu, ISRCount: c.Count[etwISR], DPCCount: c.Count[etwDPC]}

		var isrNs, dpcNs uint64
		var contribs []etwContrib
		for name, m := range a.mods {
			var o etwCkptMod
			if base != nil {
				if cm := base.mods[name]; cm != nil {
					o = *cm
				}
			}
			dIsrNs := m.CPUISRBusy[cpu] - o.isrBusy[cpu]
			dDpcNs := m.CPUBusyNs[cpu] - m.CPUISRBusy[cpu] - o.dpcBusy[cpu]
			dIsrCnt := m.ISRCPU[cpu] - o.isrCnt[cpu]
			dDpcCnt := m.CPUCount[cpu] - m.ISRCPU[cpu] - o.dpcCnt[cpu]
			isrNs += dIsrNs
			dpcNs += dDpcNs
			if dIsrCnt > 0 {
				contribs = append(contribs, etwContrib{Module: name, Kind: etwISR, BusyShare: float64(dIsrNs) / windowNs, Events: dIsrCnt})
			}
			if dDpcCnt > 0 {
				contribs = append(contribs, etwContrib{Module: name, Kind: etwDPC, BusyShare: float64(dDpcNs) / windowNs, Events: dDpcCnt})
			}
		}
		row.ISRShare = float64(isrNs) / windowNs
		row.DPCShare = float64(dpcNs) / windowNs

		slices.SortFunc(contribs, func(x, y etwContrib) int {
			if d := cmp.Compare(y.BusyShare, x.BusyShare); d != 0 {
				return d
			}
			if d := cmp.Compare(y.Events, x.Events); d != 0 {
				return d
			}
			return cmp.Compare(x.Module, y.Module)
		})
		row.Why = contribs[:min(len(contribs), 4)]
		for i := range row.Why {
			if row.Why[i].Kind == etwISR {
				row.Why[i].Vector = a.topVector(row.Why[i].Module, cpu)
			}
		}
		snap.CPUs = append(snap.CPUs, row)
	}

	for k, vs := range a.vecs {
		last := -1
		for cpu, n := range &vs.CPUCount {
			if n != 0 {
				last = cpu
			}
		}
		snap.Vectors = append(snap.Vectors, etwVectorRow{Module: k.module, Vector: k.vector, Msg: k.msg, Count: vs.Count, CPUCount: slices.Clone(vs.CPUCount[:last+1])})
	}
	slices.SortFunc(snap.Vectors, func(x, y etwVectorRow) int {
		return cmp.Or(cmp.Compare(x.Module, y.Module), cmp.Compare(x.Vector, y.Vector), cmp.Compare(x.Msg, y.Msg))
	})
	return snap
}
