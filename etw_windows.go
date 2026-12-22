package main

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ETW bindings (for structure and behavior see docs/etw-monitor.md, section "Verification results").

const etwSessionName = "GoInterruptPolicy-ETW"

var (
	modAdvapi32            = windows.NewLazySystemDLL("advapi32.dll")
	procStartTraceW        = modAdvapi32.NewProc("StartTraceW")
	procControlTraceW      = modAdvapi32.NewProc("ControlTraceW")
	procOpenTraceW         = modAdvapi32.NewProc("OpenTraceW")
	procProcessTrace       = modAdvapi32.NewProc("ProcessTrace")
	procCloseTrace         = modAdvapi32.NewProc("CloseTrace")
	errWmiInstanceNotFound = syscall.Errno(4201) // ERROR_WMI_INSTANCE_NOT_FOUND
)

const (
	etwRealTimeMode     = 0x00000100 // EVENT_TRACE_REAL_TIME_MODE
	etwSystemLoggerMode = 0x02000000 // EVENT_TRACE_SYSTEM_LOGGER_MODE

	etwFlagProcess   = 0x00000001 // EVENT_TRACE_FLAG_PROCESS
	etwFlagThread    = 0x00000002 // EVENT_TRACE_FLAG_THREAD
	etwFlagImageLoad = 0x00000004 // EVENT_TRACE_FLAG_IMAGE_LOAD
	etwFlagDPC       = 0x00000020 // EVENT_TRACE_FLAG_DPC
	etwFlagInterrupt = 0x00000040 // EVENT_TRACE_FLAG_INTERRUPT

	etwProcessTraceModeRealTime    = 0x00000100
	etwProcessTraceModeEventRecord = 0x10000000
	// Without this flag ETW delivers EVENT_RECORD.TimeStamp as FILETIME. InitialTime of the
	// PerfInfo events is QPC, however, so the duration would be meaningless.
	etwProcessTraceModeRawTimestamp = 0x00001000

	etwControlQuery = 0
	etwControlStop  = 1

	etwWnodeFlagTracedGUID = 0x00020000

	etwNameBytes = 1024 * 2 // ControlTrace requires room for the logger and file name (1024 WCHAR each)
)

// Provider GUIDs of the classic kernel events.
var (
	etwPerfInfoGUID = windows.GUID{Data1: 0xce1dbfb4, Data2: 0x137e, Data3: 0x4da6, Data4: [8]byte{0x87, 0xb0, 0x3f, 0x59, 0xaa, 0x10, 0x2c, 0xbc}}
	etwImageGUID    = windows.GUID{Data1: 0x2cb15d1d, Data2: 0x5fc1, Data3: 0x11d2, Data4: [8]byte{0xab, 0xe1, 0x00, 0xa0, 0xc9, 0x11, 0xf5, 0x18}}
)

type etwWnodeHeader struct {
	BufferSize        uint32
	ProviderID        uint32
	HistoricalContext uint64
	TimeStamp         int64
	GUID              windows.GUID
	ClientContext     uint32
	Flags             uint32
}

// etwTraceProperties corresponds to EVENT_TRACE_PROPERTIES (x64: 120 bytes).
type etwTraceProperties struct {
	Wnode               etwWnodeHeader
	BufferSize          uint32
	MinimumBuffers      uint32
	MaximumBuffers      uint32
	MaximumFileSize     uint32
	LogFileMode         uint32
	FlushTimer          uint32
	EnableFlags         uint32
	AgeLimit            int32
	NumberOfBuffers     uint32
	FreeBuffers         uint32
	EventsLost          uint32
	BuffersWritten      uint32
	LogBuffersLost      uint32
	RealTimeBuffersLost uint32
	LoggerThreadID      uintptr
	LogFileNameOffset   uint32
	LoggerNameOffset    uint32
}

type etwTraceHeader struct {
	Size          uint16
	FieldTypeFlag uint16
	Type          uint8
	Level         uint8
	Version       uint16
	ThreadID      uint32
	ProcessID     uint32
	TimeStamp     int64
	GUID          windows.GUID
	ProcessorTime uint64
}

type etwTrace struct {
	Header           etwTraceHeader
	InstanceID       uint32
	ParentInstanceID uint32
	ParentGUID       windows.GUID
	MofData          uintptr
	MofLength        uint32
	ClientContext    uint32
}

// etwLogfileHeader corresponds to TRACE_LOGFILE_HEADER (x64: 280 bytes).
type etwLogfileHeader struct {
	BufferSize         uint32
	Version            uint32
	ProviderVersion    uint32
	NumberOfProcessors uint32
	EndTime            int64
	TimerResolution    uint32
	MaximumFileSize    uint32
	LogFileMode        uint32
	BuffersWritten     uint32
	StartBuffers       uint32
	PointerSize        uint32
	EventsLost         uint32
	CpuSpeedInMHz      uint32
	LoggerName         uintptr // not a Go pointer: filled in by Windows (otherwise the stack copier aborts)
	LogFileName        uintptr
	TimeZone           [172]byte
	BootTime           int64
	PerfFreq           int64
	StartTime          int64
	ReservedFlags      uint32
	BuffersLost        uint32
}

// etwTraceLogfile corresponds to EVENT_TRACE_LOGFILEW (x64: 448 bytes).
type etwTraceLogfile struct {
	LogFileName         *uint16
	LoggerName          *uint16
	CurrentTime         int64
	BuffersRead         uint32
	ProcessTraceMode    uint32
	CurrentEvent        etwTrace
	LogfileHeader       etwLogfileHeader
	BufferCallback      uintptr
	BufferSize          uint32
	Filled              uint32
	EventsLost          uint32
	EventRecordCallback uintptr
	IsKernelTrace       uint32
	Context             uintptr
}

type etwEventDescriptor struct {
	ID      uint16
	Version uint8
	Channel uint8
	Level   uint8
	Opcode  uint8
	Task    uint16
	Keyword uint64
}

type etwEventHeader struct {
	Size            uint16
	HeaderType      uint16
	Flags           uint16
	EventProperty   uint16
	ThreadID        uint32
	ProcessID       uint32
	TimeStamp       int64
	ProviderID      windows.GUID
	EventDescriptor etwEventDescriptor
	ProcessorTime   uint64
	ActivityID      windows.GUID
}

// etwEventRecord corresponds to EVENT_RECORD (x64: 112 bytes).
type etwEventRecord struct {
	EventHeader       etwEventHeader
	ProcessorNumber   uint8 // BufferContext.ProcessorNumber
	Alignment         uint8
	LoggerID          uint16
	ExtendedDataCount uint16
	UserDataLength    uint16
	ExtendedData      uintptr
	UserData          uintptr
	UserContext       uintptr
}

// Payload returns the event's user data (not copied, only valid inside the callback).
func (ev *etwEventRecord) Payload() []byte {
	if ev.UserData == 0 || ev.UserDataLength == 0 {
		return nil
	}
	// UserData points into an ETW buffer (not Go memory); going through the address of the field
	// avoids the vet warning "possible misuse of unsafe.Pointer".
	return unsafe.Slice(*(**byte)(unsafe.Pointer(&ev.UserData)), int(ev.UserDataLength))
}

// etwSessionStats holds the counters available via ControlTrace(QUERY).
type etwSessionStats struct {
	EventsLost          uint32
	BuffersWritten      uint32
	LogBuffersLost      uint32
	RealTimeBuffersLost uint32
}

// etwPropsBuffer returns a buffer with EVENT_TRACE_PROPERTIES including room for the names.
func etwPropsBuffer(logFile string) ([]byte, *etwTraceProperties) {
	sz := int(unsafe.Sizeof(etwTraceProperties{}))
	buf := make([]byte, sz+2*etwNameBytes)
	p := (*etwTraceProperties)(unsafe.Pointer(&buf[0]))
	p.Wnode.BufferSize = uint32(len(buf))
	p.Wnode.Flags = etwWnodeFlagTracedGUID
	p.LoggerNameOffset = uint32(sz)
	p.LogFileNameOffset = uint32(sz + etwNameBytes)

	name, _ := windows.UTF16FromString(etwSessionName)
	for i, c := range name {
		binary.LittleEndian.PutUint16(buf[sz+i*2:], c)
	}
	if logFile != "" {
		file, _ := windows.UTF16FromString(logFile)
		for i, c := range file {
			binary.LittleEndian.PutUint16(buf[sz+etwNameBytes+i*2:], c)
		}
	}
	return buf, p
}

// etwEnablePrivilege enables SeSystemProfilePrivilege (required for kernel sessions).
func etwEnablePrivilege() error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()

	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, windows.StringToUTF16Ptr("SeSystemProfilePrivilege"), &luid); err != nil {
		return err
	}
	tp := windows.Tokenprivileges{PrivilegeCount: 1}
	tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
	return windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil)
}

// etwStopSession stops the session by name. A session that does not exist is not an error.
func etwStopSession() error {
	buf, _ := etwPropsBuffer("")
	name, _ := windows.UTF16PtrFromString(etwSessionName)
	r, _, _ := procControlTraceW.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&buf[0])), etwControlStop)
	if r != 0 && syscall.Errno(r) != errWmiInstanceNotFound {
		return fmt.Errorf("ControlTrace(STOP): %w", syscall.Errno(r))
	}
	return nil
}

// etwQuerySession returns the counters of the running session.
func etwQuerySession() (etwSessionStats, error) {
	buf, p := etwPropsBuffer("")
	name, _ := windows.UTF16PtrFromString(etwSessionName)
	r, _, _ := procControlTraceW.Call(0, uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&buf[0])), etwControlQuery)
	if r != 0 {
		return etwSessionStats{}, fmt.Errorf("ControlTrace(QUERY): %w", syscall.Errno(r))
	}
	return etwSessionStats{p.EventsLost, p.BuffersWritten, p.LogBuffersLost, p.RealTimeBuffersLost}, nil
}

// etwStartSession starts the system logger session (realtime only, no file is written).
// An orphaned session with the same name is stopped first.
func etwStartSession() error {
	if err := etwEnablePrivilege(); err != nil {
		return fmt.Errorf("SeSystemProfilePrivilege: %w", err)
	}
	if err := etwStopSession(); err != nil {
		return err
	}

	buf, p := etwPropsBuffer("")
	// Must be a fresh GUID: with SystemTraceControlGuid, StartTrace fails in
	// system logger mode with ERROR_INVALID_PARAMETER.
	guid, err := windows.GenerateGUID()
	if err != nil {
		return err
	}
	p.Wnode.GUID = guid
	p.Wnode.ClientContext = 1 // QPC timestamps
	p.BufferSize = 256        // KB
	p.MinimumBuffers = 64
	p.MaximumBuffers = 128
	p.FlushTimer = 1 // seconds: deliver realtime buffers after 1 s at the latest
	p.LogFileMode = etwRealTimeMode | etwSystemLoggerMode
	p.EnableFlags = etwFlagDPC | etwFlagInterrupt | etwFlagProcess | etwFlagThread | etwFlagImageLoad

	var h uint64
	name, _ := windows.UTF16PtrFromString(etwSessionName)
	r, _, _ := procStartTraceW.Call(uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&buf[0])))
	if r != 0 {
		return fmt.Errorf("StartTrace: %w", syscall.Errno(r))
	}
	return nil
}

// etwHandler is called by the callback, which is created only once (one trace at a time per process).
var etwHandler atomic.Pointer[func(*etwEventRecord)]

var etwCallback = windows.NewCallback(func(ev *etwEventRecord) uintptr {
	if h := etwHandler.Load(); h != nil {
		(*h)(ev)
	}
	return 0
})

var (
	etwPinMu  sync.Mutex
	etwPinned = map[any]struct{}{}
)

// etwPin keeps heap objects reachable (and thus makes the compiler treat them as escaping)
// for as long as Windows holds pointers to them.
func etwPin(objs ...any) {
	etwPinMu.Lock()
	for _, o := range objs {
		etwPinned[o] = struct{}{}
	}
	etwPinMu.Unlock()
}

func etwUnpin(objs ...any) {
	etwPinMu.Lock()
	for _, o := range objs {
		delete(etwPinned, o)
	}
	etwPinMu.Unlock()
}

// etwConsume opens the realtime trace of the session and processes
// it in its own goroutine. The result (including TRACE_LOGFILE_HEADER) is sent on the
// returned channel once ProcessTrace returns. onOpen is called with the header after OpenTrace
// (PerfFreq among others), before any events arrive.
func etwConsume(handler func(*etwEventRecord), onOpen func(etwLogfileHeader)) <-chan etwConsumeResult {
	done := make(chan etwConsumeResult, 1)
	etwHandler.Store(&handler)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		// Windows keeps lf and handle for the entire ProcessTrace call. The callback runs on
		// this goroutine's stack and may grow it (Go then moves the stack). Therefore
		// both are allocated on the heap and held via etwPinned.
		lfp := new(etwTraceLogfile)
		handlep := new(uint64)
		etwPin(lfp, handlep)
		defer etwUnpin(lfp, handlep)
		lf := lfp
		lf.EventRecordCallback = etwCallback
		name, _ := windows.UTF16PtrFromString(etwSessionName)
		lf.LoggerName = name
		lf.ProcessTraceMode = etwProcessTraceModeRealTime | etwProcessTraceModeEventRecord | etwProcessTraceModeRawTimestamp

		h, _, e := procOpenTraceW.Call(uintptr(unsafe.Pointer(lf)))
		if h == ^uintptr(0) || h == 0xFFFFFFFF { // INVALID_PROCESSTRACE_HANDLE
			done <- etwConsumeResult{Err: fmt.Errorf("OpenTrace: %w", e)}
			return
		}
		if onOpen != nil {
			onOpen(lf.LogfileHeader)
		}

		*handlep = uint64(h)
		r, _, _ := procProcessTrace.Call(uintptr(unsafe.Pointer(handlep)), 1, 0, 0)
		procCloseTrace.Call(h)

		res := etwConsumeResult{Header: lf.LogfileHeader, EventsLost: lf.EventsLost}
		if r != 0 {
			res.Err = fmt.Errorf("ProcessTrace: %w", syscall.Errno(r))
		}
		done <- res
	}()
	return done
}

type etwConsumeResult struct {
	Header     etwLogfileHeader // updated after ProcessTrace (EventsLost, BuffersLost, EndTime)
	EventsLost uint32
	Err        error
}
