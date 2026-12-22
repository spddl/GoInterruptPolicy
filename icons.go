package main

import (
	"errors"
	"sync"

	"github.com/tailscale/win"
	"golang.org/x/sys/windows"
)

var errNoDeviceIcon = errors.New("device has no icon")

// Device icons are loaded exactly once per DevInst. SetupDiLoadDeviceIcon returns an HICON that the
// caller must release with DestroyIcon; without this cache every rebuild of the view (search,
// view change, refresh) would create a new GDI handle. The cache owns the handles and releases
// them on exit (releaseDeviceIcons).
var deviceIcons = struct {
	sync.Mutex
	byInst map[uint32]windows.Handle // 0 = device has no icon (a negative result is remembered as well)
}{byInst: map[uint32]windows.Handle{}}

func lookupDeviceIcon(devInst uint32) (windows.Handle, bool) {
	deviceIcons.Lock()
	defer deviceIcons.Unlock()
	h, ok := deviceIcons.byInst[devInst]
	return h, ok
}

func storeDeviceIcon(devInst uint32, h windows.Handle) {
	deviceIcons.Lock()
	defer deviceIcons.Unlock()
	deviceIcons.byInst[devInst] = h
}

// releaseDeviceIcons destroys all cached icons. The handles must not be used afterwards;
// call it once the GUI has ended.
func releaseDeviceIcons() {
	deviceIcons.Lock()
	defer deviceIcons.Unlock()
	for inst, h := range deviceIcons.byInst {
		if h != 0 {
			win.DestroyIcon(win.HICON(h))
		}
		delete(deviceIcons.byInst, inst)
	}
}
