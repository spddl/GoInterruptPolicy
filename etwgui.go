package main

import (
	"log"

	"github.com/tailscale/walk"
	"golang.org/x/sys/windows"
)

// GUI part of the ETW monitor: toolbar button and process lifecycle. The measured values are shown
// exclusively in the live console of the monitor process.

// toggleMeasurement starts or stops the measurement.
func (mw *MyMainWindow) toggleMeasurement() {
	if mw.etwRunning {
		// Stop the session by name → ProcessTrace in the monitor returns → the monitor exits.
		if err := etwStopSession(); err != nil {
			log.Println(err)
		}
		mw.actMeasure.SetEnabled(false)
		mw.sbiEtw.SetText(T("Measurement: stopping ..."))
		return
	}

	_ = etwStopSession() // orphaned session with the same name
	proc, err := startEtwMonitor()
	if err != nil {
		walk.MsgBox(mw.Form(), T("Measurement"), err.Error(), walk.MsgBoxIconError)
		return
	}

	mw.etwRunning = true
	mw.setMeasureText(T("Stop measurement"))
	mw.sbiEtw.SetText(T("Measurement running ..."))

	go func() {
		_, _ = windows.WaitForSingleObject(proc, windows.INFINITE)
		_ = windows.CloseHandle(proc)
		// Sessions outlive the process (e.g. after a kill): always stop it ourselves.
		if err := etwStopSession(); err != nil {
			log.Println(err)
		}
		mw.Synchronize(mw.finishMeasurement)
	}()
}

func (mw *MyMainWindow) finishMeasurement() {
	mw.etwRunning = false
	mw.setMeasureText(T("Start measurement"))
	mw.actMeasure.SetEnabled(true)
	mw.sbiEtw.SetText("")
}

// setMeasureText changes the text of the toolbar button.
func (mw *MyMainWindow) setMeasureText(text string) {
	mw.actMeasure.SetText(text)
}

// stopMeasurementOnClose ends a running measurement when the GUI is closed.
func (mw *MyMainWindow) stopMeasurementOnClose() {
	mw.Closing().Attach(func(canceled *bool, reason walk.CloseReason) {
		if mw.etwRunning {
			_ = etwStopSession()
		}
	})
}
