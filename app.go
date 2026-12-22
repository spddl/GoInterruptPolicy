//go:generate goversioninfo -64

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/tailscale/walk"
	"github.com/tailscale/win"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	//lint:ignore ST1001 standard behavior tailscale/walk
	"github.com/tailscale/walk/declarative"
	. "github.com/tailscale/walk/declarative"
)

var cs CpuSets

type iconDpiKey struct {
	handle windows.Handle
	dpi    int
}

var procMonitorFromRect = windows.NewLazySystemDLL("user32.dll").NewProc("MonitorFromRect")

var iconCache = make(map[iconDpiKey]*walk.Icon)

func getDeviceIcon(handle windows.Handle, dpi int) *walk.Icon {
	if handle == 0 {
		return nil
	}
	if dpi <= 0 {
		dpi = 96
	}
	key := iconDpiKey{handle: handle, dpi: dpi}
	if ico, ok := iconCache[key]; ok {
		return ico
	}
	ico, err := walk.NewIconFromHICONForDPI(win.HICON(handle), dpi)
	if err != nil {
		return nil
	}
	iconCache[key] = ico
	return ico
}

var irqCounts = make(map[uint32]int)

func main() {
	if etwMonitorMode {
		os.Exit(runEtwMonitor())
	}

	if CLIMode {
		os.Exit(runCLI())
	}

	detachOwnConsole()

	// The manifest is set to "asInvoker" so that the command line can read without admin
	// rights. The GUI needs them and therefore restarts itself via the UAC prompt.
	if !isElevated() {
		if err := relaunchElevated(); err != nil && !errors.Is(err, windows.ERROR_CANCELLED) {
			walk.MsgBox(nil, "GoInterruptPolicy", "Admin rights are required: "+err.Error(), walk.MsgBoxIconError)
		}
		os.Exit(0)
	}

	cs.Init()

	var devices []Device
	devices, handle = FindAllDevices()
	defer SetupDiDestroyDeviceInfoList(handle)

	sortDevices(devices)

	updateIRQSharing(devices)

	var savePositionTimer *time.Timer // only accessed on the UI thread
	mw := &MyMainWindow{
		model:      &Model{items: devices},
		childModel: &ChildModel{},
		tv:         &walk.TableView{},
		allDevices: devices,
		treeStates: map[viewMode]*treeViewState{},
	}

	mainWindow := MainWindow{
		AssignTo: &mw.MainWindow,
		Title:    "GoInterruptPolicy - " + Version,
		Icon:     2,
		MinSize: Size{
			Width:  400,
			Height: 400,
		},
		Layout: VBox{
			MarginsZero: true,
			SpacingZero: true,
		},
		ToolBar: ToolBar{
			ButtonStyle: ToolBarButtonTextOnly,
			Items: []MenuItem{
				Menu{
					Text: T("&View"),
					Items: []MenuItem{
						Action{
							AssignTo:    &mw.actView[viewList],
							Text:        T("Interrupt devices (&list)"),
							Checkable:   true,
							Checked:     true,
							OnTriggered: func() { mw.setView(viewList) },
						},
						Separator{},
						Action{
							AssignTo:    &mw.actView[viewType],
							Text:        T("Devices by &type"),
							Checkable:   true,
							OnTriggered: func() { mw.setView(viewType) },
						},
						Action{
							AssignTo:    &mw.actView[viewConnection],
							Text:        T("Devices by &connection"),
							Checkable:   true,
							OnTriggered: func() { mw.setView(viewConnection) },
						},
						Action{
							AssignTo:    &mw.actView[viewDriver],
							Text:        T("Devices by &driver"),
							Checkable:   true,
							OnTriggered: func() { mw.setView(viewDriver) },
						},
					},
				},
				Action{
					AssignTo:    &mw.actMeasure,
					Text:        T("Start measurement"),
					OnTriggered: func() { mw.toggleMeasurement() },
				},
			},
		},
		Children: []Widget{
			Composite{
				Layout: HBox{Margins: Margins{Left: 6, Right: 6, Top: 4, Bottom: 4}},
				Children: []Widget{
					LineEdit{
						AssignTo:  &mw.lineEditSearch,
						CueBanner: T("Search (controllers, connected peripherals, manufacturers...)"),
						OnTextChanged: func() {
							mw.applyFilter()
						},
						OnKeyDown: func(key walk.Key) {
							switch key {
							case walk.KeyEscape:
								mw.lineEditSearch.SetText("")
								mw.tv.SetFocus()
							case walk.KeyReturn, walk.KeyDown:
								mw.tv.SetFocus()
							}
						},
					},
					CheckBox{
						AssignTo: &mw.cbOnlyConnected,
						Text:     T("Only with connected devices"),
						Checked:  true,
						OnClicked: func() {
							mw.applyFilter()
						},
					},
					CheckBox{
						AssignTo: &mw.cbOnlyConfig,
						Text:     T("Only branches with configurable devices"),
						Visible:  false,
						OnClicked: func() {
							mw.applyFilter()
						},
					},
				},
			},

			HSplitter{
				AssignTo: &mw.treeSplitter,
				Visible:  false,
				Children: []Widget{
					TreeView{
						AssignTo:      &mw.treeView,
						StretchFactor: 2,
						Model:         &DevTreeModel{},
						OnCurrentItemChanged: func() {
							mw.updateTreeDetails()
						},
						OnItemActivated: func() {
							mw.editTreeDevice()
						},
						OnMouseDown: func(x, y int, button walk.MouseButton) {
							mw.selectTreeItemAt(x, y, button)
						},
						ContextMenuItems: []MenuItem{
							Action{
								AssignTo:    &mw.actTreePolicy,
								Text:        T("&Device policy"),
								OnTriggered: func() { mw.editTreeDevice() },
							},
							Action{
								AssignTo:    &mw.actTreeToggle,
								Text:        T("&Disable device"),
								OnTriggered: func() { mw.toggleTreeDeviceState() },
							},
							Action{
								AssignTo:    &mw.actTreeProps,
								Text:        T("&Hardware properties"),
								OnTriggered: func() { mw.showTreeDeviceProperties() },
							},
							Action{
								AssignTo:    &mw.actTreeRegistry,
								Text:        T("&Registry parameters"),
								OnTriggered: func() { mw.openTreeDeviceRegistry() },
							},
							Action{
								AssignTo:    &mw.actTreeExport,
								Text:        T("&Export Registry Settings (.reg)"),
								OnTriggered: func() { mw.exportTreeDeviceRegistry() },
							},
							Action{
								AssignTo:    &mw.actTreeCopy,
								Text:        T("Copy Device Instance &Path"),
								OnTriggered: func() { mw.copyTreeDevicePath() },
							},
							Separator{},
							Action{
								Text:        T("&Refresh devices\tF5"),
								OnTriggered: func() { mw.refreshDevices() },
							},
						},
					},
					Composite{
						StretchFactor: 1,
						Layout:        VBox{MarginsZero: true},
						Children: []Widget{
							TextEdit{
								AssignTo: &mw.treeDetails,
								ReadOnly: true,
								VScroll:  true,
							},
							PushButton{
								AssignTo: &mw.btnTreePolicy,
								Text:     T("Edit interrupt policy..."),
								Enabled:  false,
								OnClicked: func() {
									mw.editTreeDevice()
								},
							},
						},
					},
				},
			},

			VSplitter{
				AssignTo: &mw.listSplitter,
				Children: []Widget{
					TableView{
						StretchFactor:       2,
						OnItemActivated:     mw.lb_ItemActivated,
						AlternatingRowBG:    true,
						ColumnsOrderable:    true,
						ColumnsSizable:      true,
						LastColumnStretched: true,
						MultiSelection:      true,
						ContextMenuItems: []MenuItem{
							Action{
								Text: T("&Device policy"),
								OnTriggered: func() {
									mw.openDevicePolicyDialog()
								},
							},

							Action{
								AssignTo: &mw.actToggleDevice,
								Text:     T("&Disable device"),
								OnTriggered: func() {
									idx := mw.tv.CurrentIndex()
									if dev := mw.itemAt(idx); dev != nil {
										mw.toggleDeviceState(dev)
									}
								},
							},

							Action{
								Text: T("&Hardware properties"),
								OnTriggered: func() {
									SelectedIndexes := mw.tv.SelectedIndexes()
									if len(SelectedIndexes) != 0 {
										for _, index := range SelectedIndexes {
											if d := mw.itemAt(index); d != nil {
												if id, err := d.getInstanceID(); err == nil {
													go showDeviceProperties(win.HWND(0), id)
												}
											}
										}
									}
								},
							},

							Action{
								Text: T("&Registry parameters"),
								OnTriggered: func() {
									index := mw.tv.CurrentIndex()
									if d := mw.itemAt(index); d != nil {
										OpenRegistry(mw.Form(), d.reg)
									}
								},
							},

							Action{
								Text: T("&Export Registry Settings (.reg)"),
								OnTriggered: func() {
									mw.exportSelectedRegistrySettings()
								},
							},

							Action{
								Text: T("Copy Device Instance &Path"),
								OnTriggered: func() {
									index := mw.tv.CurrentIndex()
									if d := mw.itemAt(index); d != nil && d.DeviceID != "" {
										walk.Clipboard().SetText(d.DeviceID)
									}
								},
							},

							Separator{},

							Action{
								Text: T("&Refresh devices\tF5"),
								OnTriggered: func() {
									mw.refreshDevices()
								},
							},
						},
						Model:    mw.model,
						AssignTo: &mw.tv,
						OnCurrentIndexChanged: func() {
							idx := mw.tv.CurrentIndex()
							if dev := mw.itemAt(idx); dev != nil {
								mw.updateChildView(dev)
								mw.updateActionStates(dev)
							}
						},
						OnSelectedIndexesChanged: func() {
							mw.updateStatusBar()
						},
						OnKeyUp: func(key walk.Key) {
							if mw.skipKeyJump && key == walk.KeyA {
								mw.skipKeyJump = false // releasing Ctrl+A must not replace the selection
								return
							}
							i := mw.tv.CurrentIndex()
							if i == -1 {
								i = 0
							}
							if mw.model != nil {
								for ; i < len(mw.model.items); i++ {
									item := &mw.model.items[i]
									if item.DeviceDesc != "" && key.String() == item.DeviceDesc[0:1] {
										if err := mw.tv.SetCurrentIndex(i); err != nil {
											log.Println(err)
										}
										return
									}
								}
							}
						},
						Columns: []TableViewColumn{
							{
								Name:  "DeviceDesc",
								Title: T("Name"),
								Width: 150,
								StyleCell: func(style *walk.CellStyle) {
									item := mw.itemAt(style.Row())
									if item == nil {
										return
									}
									if item.IsDisabled {
										style.TextColor = walk.RGB(140, 140, 140)
									}
									if item.IconHandle != 0 {
										style.Image = getDeviceIcon(item.IconHandle, mw.currentDPI())
									}
								},
							},
							{
								Name:  "FriendlyName",
								Title: T("Friendly Name"),
								Width: 150,
							},
							{
								Name:  "LocationInformation",
								Title: T("Location Info"),
								Width: 150,
							},
							{
								Name:      "MsiSupported",
								Title:     T("MSI Mode"),
								Width:     65,
								Alignment: AlignCenter,
								StyleCell: func(style *walk.CellStyle) {
									if item := mw.itemAt(style.Row()); item != nil {
										if item.IsDisabled {
											style.TextColor = walk.RGB(140, 140, 140)
										} else if item.HasSharedIRQ && item.MsiSupported != 1 {
											style.TextColor = walk.RGB(210, 40, 40)
										}
									}
								},
								FormatFunc: func(value any) string {
									switch value.(uint32) {
									case 0:
										return "✖"
									case 1:
										return "✔"
									}
									return ""
								},
							},
							{
								Name:  "DevicePolicy",
								Title: T("Device Policy"),
								Width: 110,
								FormatFunc: func(value any) string {
									return devicePolicyName(value.(uint32))
								},
							},
							{
								Name:  "AssignmentSetOverride",
								Title: T("Specified Processor"),
								Width: 120,
								FormatFunc: func(value any) string {
									return formatCPUMask(value.(Bits))
								},
								LessFunc: func(i, j int) bool {
									itemI, itemJ := mw.itemAt(i), mw.itemAt(j)
									if itemI == nil || itemJ == nil {
										return false
									}
									return itemI.AssignmentSetOverride < itemJ.AssignmentSetOverride
								},
							},
							{
								Name:  "DevicePriority",
								Title: T("Device Priority"),
								Width: 95,
								FormatFunc: func(value any) string {
									return devicePriorityName(value.(uint32))
								},
							},
							{
								Name:  "InterruptTypeMap",
								Title: T("Interrupt Type"),
								Width: 120,
								FormatFunc: func(value any) string {
									return interruptType(value.(Bits))
								},
								LessFunc: func(i, j int) bool {
									itemI, itemJ := mw.itemAt(i), mw.itemAt(j)
									if itemI == nil || itemJ == nil {
										return false
									}
									return itemI.InterruptTypeMap < itemJ.InterruptTypeMap
								},
							},
							{
								Name:  "MessageNumberLimit",
								Title: T("MSI Limit"),
								Width: 65,
								FormatFunc: func(value any) string {
									switch value.(uint32) {
									case 0:
										return ""
									default:
										return fmt.Sprintf("%d", value.(uint32))
									}
								},
							},
							{
								Name:  "MaxMSILimit",
								Title: T("Max MSI Limit"),
								Width: 85,
								FormatFunc: func(value any) string {
									switch value.(uint32) {
									case 0:
										return ""
									default:
										return fmt.Sprintf("%d", value.(uint32))
									}
								},
							},
							{
								Name:  "IRQLanes",
								Title: T("IRQ Lanes"),
								Width: 120,
								StyleCell: func(style *walk.CellStyle) {
									if item := mw.itemAt(style.Row()); item != nil {
										if item.IsDisabled {
											style.TextColor = walk.RGB(140, 140, 140)
										} else if color := item.IRQColor(); color != walk.Color(0) {
											style.TextColor = color
										}
									}
								},
								FormatFunc: func(value any) string {
									lanes, _ := value.([]uint32)
									return formatIRQLanes(lanes)
								},
								LessFunc: func(i, j int) bool {
									itemI, itemJ := mw.itemAt(i), mw.itemAt(j)
									if itemI == nil || itemJ == nil {
										return false
									}
									a := itemI.IRQLanes
									b := itemJ.IRQLanes
									if len(a) == 0 || len(b) == 0 {
										return len(a) < len(b)
									}
									return a[0] < b[0]
								},
							},
							{
								Name:  "DevObjName",
								Title: T("DevObj Name"),
								Width: 95,
							},
							{
								Name:  "DeviceID",
								Title: T("Device Instance Path"),
								Width: 260,
							},
						},
					},

					GroupBox{
						AssignTo:      &mw.childGroup,
						Title:         T("Connected Devices / Peripherals"),
						StretchFactor: 1,
						Layout:        VBox{MarginsZero: true},
						Children: []Widget{
							TableView{
								AssignTo:            &mw.childTv,
								Model:               mw.childModel,
								AlternatingRowBG:    true,
								ColumnsOrderable:    true,
								ColumnsSizable:      true,
								LastColumnStretched: true,
								OnCurrentIndexChanged: func() {
									mw.updateChildActionStates()
								},
								OnItemActivated: func() {
									idx := mw.childTv.CurrentIndex()
									if idx >= 0 && idx < len(mw.childModel.items) {
										item := mw.childModel.items[idx]
										if item.DeviceID != "" {
											go showDeviceProperties(win.HWND(0), item.DeviceID)
										}
									}
								},
								ContextMenuItems: []MenuItem{
									Action{
										AssignTo: &mw.actToggleChildDevice,
										Text:     T("&Disable device"),
										OnTriggered: func() {
											mw.toggleChildDeviceState()
										},
									},
									Action{
										Text: T("&Hardware properties"),
										OnTriggered: func() {
											idx := mw.childTv.CurrentIndex()
											if idx >= 0 && idx < len(mw.childModel.items) {
												item := mw.childModel.items[idx]
												if item.DeviceID != "" {
													go showDeviceProperties(win.HWND(0), item.DeviceID)
												}
											}
										},
									},
									Action{
										Text: T("&Registry parameters"),
										OnTriggered: func() {
											idx := mw.childTv.CurrentIndex()
											if idx >= 0 && idx < len(mw.childModel.items) {
												item := mw.childModel.items[idx]
												k, err := OpenDevInstRegistry(handle, item.DevInst)
												if err == nil {
													defer k.Close()
													OpenRegistry(mw.Form(), k)
												} else {
													walk.MsgBox(mw.Form(), T("Registry Error"), err.Error(), walk.MsgBoxIconError)
												}
											}
										},
									},
									Action{
										Text: T("Copy Device Instance &Path"),
										OnTriggered: func() {
											idx := mw.childTv.CurrentIndex()
											if idx >= 0 && idx < len(mw.childModel.items) {
												item := mw.childModel.items[idx]
												if item.DeviceID != "" {
													walk.Clipboard().SetText(item.DeviceID)
												}
											}
										},
									},
								},
								Columns: []TableViewColumn{
									{
										Name:  "DisplayName",
										Title: T("Device / Peripheral"),
										Width: 240,
										StyleCell: func(style *walk.CellStyle) {
											if style.Row() >= len(mw.childModel.items) {
												return
											}
											item := mw.childModel.items[style.Row()]
											if item.IsDisabled {
												style.TextColor = walk.RGB(140, 140, 140)
											}
											if item.IconHandle != 0 {
												style.Image = getDeviceIcon(item.IconHandle, mw.currentDPI())
											}
										},
									},
									{
										Name:  "Class",
										Title: T("Class"),
										Width: 120,
									},
									{
										Name:  "Mfg",
										Title: T("Manufacturer"),
										Width: 140,
									},
									{
										Name:  "FriendlyName",
										Title: T("Friendly Name"),
										Width: 160,
									},
									{
										Name:  "DeviceDesc",
										Title: T("Description"),
										Width: 220,
									},
									{
										Name:  "DeviceID",
										Title: T("Device Instance Path"),
										Width: 240,
									},
								},
							},
						},
					},
				},
			},
		},
		StatusBarItems: []StatusBarItem{
			{
				AssignTo: &mw.sbi,
				Text:     fmt.Sprintf(T("%d Devices"), len(devices)),
				Width:    180,
			},
			{
				AssignTo: &mw.sbiSelected,
				Width:    130,
			},
			{
				AssignTo: &mw.sbiReboot,
				Width:    320,
			},
			{
				AssignTo: &mw.sbiEtw,
				Width:    260,
			},
		},
		OnBoundsChanged: func() {
			const delay = 250 * time.Millisecond
			if savePositionTimer != nil {
				savePositionTimer.Reset(delay)
				return
			}
			savePositionTimer = time.AfterFunc(delay, func() {
				mw.Synchronize(func() {
					if win.IsIconic(mw.Handle()) {
						return // Windows reports -32000,-32000 when minimized
					}
					SaveLastPosition(mw.BoundsPixels())
				})
			})
		},
	}

	if savedBounds, err := ReadLastPosition(); err == nil {
		if savedBounds.Height != 0 && savedBounds.Width != 0 && isOnScreen(savedBounds) {
			mainWindow.Bounds = savedBounds
		}
	} else {
		mainWindow.Bounds.Height = 400
		mainWindow.Bounds.Width = 400
	}

	if err := mainWindow.Create(); err != nil {
		log.Println(err)
		return
	}

	actFind := walk.NewAction()
	actFind.SetShortcut(walk.Shortcut{Modifiers: walk.ModControl, Key: walk.KeyF})
	actFind.Triggered().Attach(func() {
		mw.lineEditSearch.SetFocus()
		mw.lineEditSearch.SetTextSelection(0, -1)
	})
	mw.ShortcutActions().Add(actFind)

	actSelectAll := walk.NewAction()
	actSelectAll.SetShortcut(walk.Shortcut{Modifiers: walk.ModControl, Key: walk.KeyA})
	actSelectAll.Triggered().Attach(func() {
		if !mw.lineEditSearch.Focused() {
			mw.skipKeyJump = mw.tv.Focused()
			mw.selectAllDevices()
		}
	})
	mw.ShortcutActions().Add(actSelectAll)

	actRefresh := walk.NewAction()
	actRefresh.SetShortcut(walk.Shortcut{Key: walk.KeyF5})
	actRefresh.Triggered().Attach(func() {
		mw.refreshDevices()
	})
	mw.ShortcutActions().Add(actRefresh)

	mw.stopMeasurementOnClose()

	lastHoverRow := -1
	mw.tv.MouseMove().Attach(func(x, y int, button walk.MouseButton) {
		row := mw.tv.IndexAt(x, y)
		if row == lastHoverRow {
			return
		}
		lastHoverRow = row
		if row >= 0 {
			if item := mw.itemAt(row); item != nil && item.HasSharedIRQ {
				partners := mw.sharedIRQPartners(item)
				if len(partners) > 0 {
					_ = mw.tv.SetToolTipText(T("Shared IRQ with:") + "\n• " + strings.Join(partners, "\n• "))
					return
				}
			}
		}
		_ = mw.tv.SetToolTipText("")
	})

	mw.applyFilter()

	var maxDeviceDesc int
	for i := range devices {
		newDeviceDesc := mw.TextWidthSize(devices[i].DeviceDesc)
		if maxDeviceDesc < newDeviceDesc {
			maxDeviceDesc = newDeviceDesc
		}
	}
	logicalDescWidth := mw.IntTo96DPI(maxDeviceDesc) + 32
	if logicalDescWidth < 180 {
		logicalDescWidth = 180
	} else if logicalDescWidth > 340 {
		logicalDescWidth = 340
	}
	mw.tv.Columns().At(0).SetWidth(logicalDescWidth)

	if mode := ReadLastView(); mode != viewList {
		mw.setView(mode)
	}

	mw.Show()
	if mw.treeActive {
		mw.treeView.SetFocus()
	} else {
		mw.tv.SetFocus()
	}
	mw.Run()
	releaseDeviceIcons()
}

func ReadLastPosition() (declarative.Rectangle, error) {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `SOFTWARE\spddl\GoInterruptPolicy`, registry.QUERY_VALUE)
	if err != nil {
		k.Close()
		return declarative.Rectangle{}, err
	}
	defer k.Close()

	s, _, err := k.GetStringValue("LastPosition")
	if err != nil {
		return declarative.Rectangle{}, err
	}

	boundsSlice := strings.Split(s, ",")
	if len(boundsSlice) != 4 {
		return declarative.Rectangle{}, nil
	}

	return declarative.Rectangle{
		X:      stringToInt(boundsSlice[0]),
		Y:      stringToInt(boundsSlice[1]),
		Width:  stringToInt(boundsSlice[2]),
		Height: stringToInt(boundsSlice[3]),
	}, nil
}

// isOnScreen reports whether the rectangle (pixels) lies on a connected monitor.
func isOnScreen(r declarative.Rectangle) bool {
	rect := win.RECT{Left: int32(r.X), Top: int32(r.Y), Right: int32(r.X + r.Width), Bottom: int32(r.Y + r.Height)}
	ret, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&rect)), 0) // MONITOR_DEFAULTTONULL
	return ret != 0
}

func SaveLastPosition(pos walk.Rectangle) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, `SOFTWARE\spddl\GoInterruptPolicy`, registry.WRITE)
	if err != nil {
		k.Close()
		return err
	}
	defer k.Close()

	if err = k.SetStringValue("LastPosition", fmt.Sprintf("%d,%d,%d,%d", pos.X, pos.Y, pos.Width, pos.Height)); err != nil {
		return err
	}
	return nil
}

type ChildModel struct {
	items []ChildInfo
}

func (m *ChildModel) Items() any {
	return m.items
}

type MyMainWindow struct {
	*walk.MainWindow
	tv                   *walk.TableView
	model                *Model
	childTv              *walk.TableView
	childModel           *ChildModel
	childGroup           *walk.GroupBox
	sbi                  *walk.StatusBarItem
	sbiSelected          *walk.StatusBarItem
	sbiReboot            *walk.StatusBarItem
	needReboot           bool
	restartPopup         bool
	skipKeyJump          bool
	allDevices           []Device
	lineEditSearch       *walk.LineEdit
	cbOnlyConnected      *walk.CheckBox
	actToggleDevice      *walk.Action
	actToggleChildDevice *walk.Action
	actMeasure           *walk.Action
	sbiEtw               *walk.StatusBarItem
	etwRunning           bool

	// Tree views (switched via the "View" menu in the toolbar)
	listSplitter  *walk.Splitter
	treeSplitter  *walk.Splitter
	treeView      *walk.TreeView
	treeDetails   *walk.TextEdit
	btnTreePolicy *walk.PushButton
	cbOnlyConfig  *walk.CheckBox
	actView       [4]*walk.Action // entries of the "View" menu, index = viewMode
	view          viewMode
	treeInfos     []devNodeInfo // cached device list, discarded on refresh
	treeActive    bool

	treeModel      *DevTreeModel // tree currently shown
	treeModelView  viewMode      // view that treeModel belongs to
	treeStates     map[viewMode]*treeViewState
	treeRebuilding bool

	// Context menu of the tree views
	actTreePolicy   *walk.Action
	actTreeToggle   *walk.Action
	actTreeProps    *walk.Action
	actTreeRegistry *walk.Action
	actTreeExport   *walk.Action
	actTreeCopy     *walk.Action
}

func (mw *MyMainWindow) updateRebootStatus() {
	if mw.sbiReboot == nil {
		return
	}
	if mw.needReboot {
		mw.sbiReboot.SetText(T("⚠ Restart / Reboot required to apply changes"))
	} else {
		mw.sbiReboot.SetText("")
	}
}

func (mw *MyMainWindow) currentDPI() int {
	if mw != nil && mw.tv != nil && mw.tv.Handle() != 0 {
		return mw.tv.DPI()
	}
	if mw != nil && mw.MainWindow != nil && mw.Handle() != 0 {
		return mw.DPI()
	}
	return 96
}

func (d *Device) IRQColor() walk.Color {
	if d.HasSharedIRQ && d.MsiSupported != 1 {
		return walk.RGB(210, 40, 40) // Red for line-based shared IRQ conflict
	} else if d.HasSharedIRQ {
		return walk.RGB(190, 110, 0) // Orange for MSI shared IRQ
	}
	return walk.Color(0)
}

func (mw *MyMainWindow) itemAt(row int) *Device {
	if mw.model != nil && row >= 0 && row < len(mw.model.items) {
		return &mw.model.items[row]
	}
	if m, ok := mw.tv.Model().(*Model); ok && row >= 0 && row < len(m.items) {
		return &m.items[row]
	}
	return nil
}

func (mw *MyMainWindow) updateActionStates(dev *Device) {
	if mw.actToggleDevice == nil || dev == nil {
		return
	}
	if dev.IsDisabled {
		mw.actToggleDevice.SetText(T("&Enable device"))
		mw.actToggleDevice.SetEnabled(true)
	} else {
		mw.actToggleDevice.SetText(T("&Disable device"))
		mw.actToggleDevice.SetEnabled(dev.CanDisable)
	}
}

func (mw *MyMainWindow) updateChildActionStates() {
	if mw.actToggleChildDevice == nil {
		return
	}
	idx := mw.childTv.CurrentIndex()
	if idx < 0 || idx >= len(mw.childModel.items) {
		mw.actToggleChildDevice.SetEnabled(false)
		return
	}
	item := mw.childModel.items[idx]
	if item.IsDisabled {
		mw.actToggleChildDevice.SetText(T("&Enable device"))
		mw.actToggleChildDevice.SetEnabled(true)
	} else {
		mw.actToggleChildDevice.SetText(T("&Disable device"))
		mw.actToggleChildDevice.SetEnabled(item.CanDisable)
	}
}

func (mw *MyMainWindow) toggleDeviceState(dev *Device) {
	if dev == nil {
		return
	}

	if dev.IsDisabled {
		if err := setDeviceState(dev, true); err != nil {
			if strings.Contains(err.Error(), "reboot") {
				mw.needReboot = true
				mw.updateRebootStatus()
				walk.MsgBox(mw.Form(), T("Notice"), err.Error(), walk.MsgBoxIconWarning)
			} else {
				walk.MsgBox(mw.Form(), T("Enable Device Error"), err.Error(), walk.MsgBoxIconError)
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
		canDisable, isDisabled := QueryDevNodeState(dev.Idata.DevInst)
		dev.CanDisable = canDisable
		dev.IsDisabled = isDisabled
		hasIRQ, irqs, err := DevNodeHasIRQ(dev.Idata.DevInst)
		if err == nil && hasIRQ {
			dev.IRQLanes = irqs
		}
		for i := range mw.allDevices {
			if mw.allDevices[i].Idata.DevInst == dev.Idata.DevInst {
				mw.allDevices[i] = *dev
				break
			}
		}
		updateIRQSharing(mw.allDevices)
		mw.applyFilter()
		walk.MsgBox(mw.Form(), T("Notice"), fmt.Sprintf(T("Device '%s' successfully enabled."), dev.DeviceDesc), walk.MsgBoxIconInformation)
	} else {
		if !dev.CanDisable {
			walk.MsgBox(mw.Form(), T("Notice"), T("This device cannot be disabled (it is marked as non-disableable by the system)."), walk.MsgBoxIconWarning)
			return
		}

		if walk.MsgBox(mw.Form(), T("Disable Device"), fmt.Sprintf(T("Disabling this device will cause it to stop functioning.\n\nAre you sure you want to disable:\n%s\n(%s)?"), dev.DeviceDesc, dev.DevObjName), walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != win.IDYES {
			return
		}

		if err := setDeviceState(dev, false); err != nil {
			if strings.Contains(err.Error(), "reboot") {
				mw.needReboot = true
				mw.updateRebootStatus()
				walk.MsgBox(mw.Form(), T("Notice"), err.Error(), walk.MsgBoxIconWarning)
			} else {
				walk.MsgBox(mw.Form(), T("Disable Device Error"), err.Error(), walk.MsgBoxIconError)
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
		canDisable, isDisabled := QueryDevNodeState(dev.Idata.DevInst)
		dev.CanDisable = canDisable
		dev.IsDisabled = isDisabled
		dev.IRQLanes = nil
		for i := range mw.allDevices {
			if mw.allDevices[i].Idata.DevInst == dev.Idata.DevInst {
				mw.allDevices[i] = *dev
				break
			}
		}
		updateIRQSharing(mw.allDevices)
		mw.applyFilter()
		walk.MsgBox(mw.Form(), T("Notice"), fmt.Sprintf(T("Device '%s' successfully disabled."), dev.DeviceDesc), walk.MsgBoxIconInformation)
	}
}

func setDeviceState(dev *Device, enable bool) error {
	var state DICS_STATE
	if enable {
		state = DICS_ENABLE
	} else {
		state = DICS_DISABLE
	}

	propChangeParams := PropChangeParams{
		ClassInstallHeader: *MakeClassInstallHeader(DIF_PROPERTYCHANGE),
		StateChange:        state,
		Scope:              DICS_FLAG_GLOBAL,
		HwProfile:          0,
	}

	if err := SetupDiSetClassInstallParams(handle, &dev.Idata, &propChangeParams.ClassInstallHeader, uint32(unsafe.Sizeof(propChangeParams))); err != nil {
		return fmt.Errorf("SetupDiSetClassInstallParams: %w", err)
	}

	if err := SetupDiCallClassInstaller(DIF_PROPERTYCHANGE, handle, &dev.Idata); err != nil {
		return fmt.Errorf("SetupDiCallClassInstaller: %w", err)
	}

	params, err := SetupDiGetDeviceInstallParams(handle, &dev.Idata)
	if err == nil && params.Flags&DI_NEEDREBOOT != 0 {
		return fmt.Errorf("device state changed, but requires a system reboot to take effect")
	}
	return nil
}

func (mw *MyMainWindow) applyFilter() {
	if mw.treeActive {
		mw.rebuildTree()
		return
	}
	var text string
	if mw.lineEditSearch != nil {
		text = strings.ToLower(mw.lineEditSearch.Text())
	}
	onlyConnected := false
	if mw.cbOnlyConnected != nil {
		onlyConnected = mw.cbOnlyConnected.Checked()
	}

	var newDevices []Device
	for i := range mw.allDevices {
		if onlyConnected && len(mw.allDevices[i].Children) == 0 {
			continue
		}
		if text != "" {
			if !strings.Contains(strings.ToLower(mw.allDevices[i].DeviceDesc), text) &&
				!strings.Contains(strings.ToLower(mw.allDevices[i].DevObjName), text) &&
				!strings.Contains(strings.ToLower(mw.allDevices[i].Class), text) &&
				!strings.Contains(strings.ToLower(mw.allDevices[i].LocationInformation), text) &&
				!strings.Contains(strings.ToLower(mw.allDevices[i].FriendlyName), text) &&
				!strings.Contains(strings.ToLower(mw.allDevices[i].DeviceID), text) &&
				!strings.Contains(mw.allDevices[i].ChildSearchText, text) {
				continue
			}
		}
		newDevices = append(newDevices, mw.allDevices[i])
	}

	mw.model = &Model{items: newDevices}
	mw.tv.SetModel(mw.model)
	mw.updateStatusBar()
	currIdx := mw.tv.CurrentIndex()
	switch {
	case currIdx >= 0 && currIdx < len(newDevices):
		mw.updateChildView(&newDevices[currIdx])
		mw.updateActionStates(&newDevices[currIdx])
	case len(newDevices) > 0:
		mw.updateChildView(&newDevices[0])
		mw.updateActionStates(&newDevices[0])
	default:
		mw.updateChildView(nil)
		if mw.actToggleDevice != nil {
			mw.actToggleDevice.SetEnabled(false)
		}
	}
	mw.updateRebootStatus()
}

func updateIRQSharing(devs []Device) {
	irqCounts = make(map[uint32]int)
	for i := range devs {
		for _, lane := range devs[i].IRQLanes {
			if lane == 0 {
				continue // IRQ 0 is unassigned/dummy in PCI; not a real shared IRQ
			}
			irqCounts[lane]++
		}
	}
	for i := range devs {
		devs[i].HasSharedIRQ = false
		for _, lane := range devs[i].IRQLanes {
			if lane != 0 && irqCounts[lane] > 1 {
				devs[i].HasSharedIRQ = true
				break
			}
		}
	}
}

func (mw *MyMainWindow) sharedIRQPartners(item *Device) []string {
	if item == nil || !item.HasSharedIRQ {
		return nil
	}
	var partners []string
	for _, lane := range item.IRQLanes {
		if lane == 0 || irqCounts[lane] <= 1 {
			continue
		}
		for i := range mw.allDevices {
			other := &mw.allDevices[i]
			if other.Idata.DevInst == item.Idata.DevInst {
				continue
			}
			for _, oLane := range other.IRQLanes {
				if oLane == lane {
					var laneStr string
					if lane > 0x80000000 {
						laneStr = fmt.Sprintf("-%d", 0x100000000-uint64(lane))
					} else {
						laneStr = fmt.Sprintf("%d", lane)
					}
					name := fmt.Sprintf("%s (IRQ %s)", other.DeviceDesc, laneStr)
					if other.LocationInformation != "" && other.LocationInformation != "N/A" {
						name = fmt.Sprintf("%s [%s] (IRQ %s)", other.DeviceDesc, other.LocationInformation, laneStr)
					}
					if !slices.Contains(partners, name) {
						partners = append(partners, name)
					}
				}
			}
		}
	}
	return partners
}

func (mw *MyMainWindow) updateChildView(dev *Device) {
	if mw.childTv == nil {
		return
	}
	var sharedNote string
	if dev != nil && dev.HasSharedIRQ {
		partners := mw.sharedIRQPartners(dev)
		if len(partners) > 0 {
			sharedNote = "  |  ⚠ Shared IRQ with: " + strings.Join(partners, "; ")
		}
	}

	if dev == nil || len(dev.Children) == 0 {
		mw.childModel.items = nil
		mw.childTv.SetModel(mw.childModel)
		if mw.childGroup != nil {
			if dev == nil {
				mw.childGroup.SetTitle(T("Connected Devices / Peripherals: None"))
			} else {
				mw.childGroup.SetTitle(fmt.Sprintf(T("Connected Devices (%s): None directly attached%s"), dev.DeviceDesc, sharedNote))
			}
		}
		mw.updateChildActionStates()
		return
	}

	mw.childModel.items = dev.Children
	mw.childTv.SetModel(mw.childModel)
	if mw.childGroup != nil {
		mw.childGroup.SetTitle(fmt.Sprintf(T("Connected Devices (%d attached to %s)%s"), len(dev.Children), dev.DeviceDesc, sharedNote))
	}
	mw.updateChildActionStates()
}

func (mw *MyMainWindow) toggleChildDeviceState() {
	idx := mw.childTv.CurrentIndex()
	if idx < 0 || idx >= len(mw.childModel.items) {
		return
	}
	item := mw.childModel.items[idx]
	parentDev := mw.itemAt(mw.tv.CurrentIndex())

	mw.switchDeviceState(item.DisplayName, item.DeviceID, item.IsDisabled, item.CanDisable, func() {
		if parentDev != nil {
			mw.refreshParentChildren(parentDev)
		}
	})
}

func (mw *MyMainWindow) refreshParentChildren(parentDev *Device) {
	children, _ := CollectChildrenForDevInst(handle, parentDev.Idata.DevInst)
	parentDev.Children = children
	parentDev.UpdateConnectedDevices()
	for i := range mw.allDevices {
		if mw.allDevices[i].Idata.DevInst == parentDev.Idata.DevInst {
			mw.allDevices[i].Children = children
			mw.allDevices[i].ConnectedDevices = parentDev.ConnectedDevices
			mw.allDevices[i].ChildSearchText = parentDev.ChildSearchText
			break
		}
	}
	mw.updateChildView(parentDev)
}

func (mw *MyMainWindow) updateStatusBar() {
	if mw.sbi == nil {
		return
	}
	visibleCount := 0
	if mw.model != nil {
		visibleCount = len(mw.model.items)
	}
	totalCount := len(mw.allDevices)

	if visibleCount == totalCount {
		mw.sbi.SetText(fmt.Sprintf(T("%d Devices"), totalCount))
	} else {
		mw.sbi.SetText(fmt.Sprintf(T("Filtered: %d / %d Devices"), visibleCount, totalCount))
	}

	if mw.sbiSelected != nil && mw.tv != nil {
		n := len(mw.tv.SelectedIndexes())
		switch n {
		case 0:
			mw.sbiSelected.SetText("")
		case 1:
			mw.sbiSelected.SetText(T("1 selected"))
		default:
			mw.sbiSelected.SetText(fmt.Sprintf(T("%d selected"), n))
		}
	}
}

func (mw *MyMainWindow) selectAllDevices() {
	if mw.model == nil || len(mw.model.items) == 0 {
		return
	}
	all := make([]int, len(mw.model.items))
	for i := range all {
		all[i] = i
	}
	_ = mw.tv.SetSelectedIndexes(all)
	mw.updateStatusBar()
}

func (mw *MyMainWindow) exportSelectedRegistrySettings() {
	selectedIndexes := mw.tv.SelectedIndexes()
	if len(selectedIndexes) == 0 {
		if idx := mw.tv.CurrentIndex(); idx >= 0 {
			selectedIndexes = []int{idx}
		}
	}

	deviceList := make([]Device, 0, len(selectedIndexes))
	for _, selectionIndex := range selectedIndexes {
		if item := mw.itemAt(selectionIndex); item != nil {
			deviceList = append(deviceList, *item)
		}
	}
	exportRegFile(mw.Form(), deviceList, nil)
}

func (mw *MyMainWindow) openDevicePolicyDialog() {
	selectedIndexes := mw.tv.SelectedIndexes()
	if len(selectedIndexes) == 0 {
		idx := mw.tv.CurrentIndex()
		if idx >= 0 {
			selectedIndexes = []int{idx}
		} else {
			return
		}
	}

	devices := make([]*Device, 0, len(selectedIndexes))
	for _, selectionIndex := range selectedIndexes {
		if item := mw.itemAt(selectionIndex); item != nil {
			devices = append(devices, item)
		}
	}
	mw.runPolicyDialog(devices)
}

// runPolicyDialog opens the policy dialog for the devices and applies the result.
func (mw *MyMainWindow) runPolicyDialog(devices []*Device) {
	deviceList := make([]Device, 0, len(devices))
	for _, item := range devices {
		if item.IsDisabled {
			walk.MsgBox(mw.Form(), T("Device Disabled"), fmt.Sprintf(T("'%s' is currently disabled.\nEnable the device to configure its interrupt policy."), item.DeviceDesc), walk.MsgBoxIconInformation)
			return
		}
		deviceList = append(deviceList, *item)
	}
	if len(deviceList) == 0 {
		return
	}

	result, d, err := RunDialog(mw, deviceList)
	if err != nil {
		log.Print(err)
		return
	}
	if result == 0 || result == win.IDCANCEL {
		return
	}

	mw.restartPopup = true
	for _, item := range devices {
		// With a mixed selection d contains placeholders: only apply what was actually chosen to each device.
		want := applyDialogSettings(item, &d)
		mw.SetNewDevice(item, &want)
	}

	updateIRQSharing(mw.allDevices)
	mw.applyFilter()
}

// sortDevices sorts the devices by name.
func sortDevices(devices []Device) {
	sort.SliceStable(devices, func(i, j int) bool {
		return devices[i].DeviceDesc < devices[j].DeviceDesc
	})
}

func (mw *MyMainWindow) refreshDevices() {
	newDevs, newHandle := FindAllDevices()
	if newDevs == nil {
		_ = SetupDiDestroyDeviceInfoList(newHandle)
		return
	}
	sortDevices(newDevs)
	for i := range mw.allDevices {
		if mw.allDevices[i].reg != 0 {
			_ = mw.allDevices[i].reg.Close()
		}
	}
	if handle != 0 {
		_ = SetupDiDestroyDeviceInfoList(handle)
	}
	handle = newHandle
	mw.allDevices = newDevs
	mw.treeInfos = nil
	updateIRQSharing(mw.allDevices)
	mw.applyFilter()
}

func (mw *MyMainWindow) lb_ItemActivated() {
	mw.openDevicePolicyDialog()
}

// SetNewDevice writes the changed settings to the registry, verifies them and offers to restart
// the device. Afterwards orgItem and mw.allDevices always reflect the actual state.
func (mw *MyMainWindow) SetNewDevice(orgItem *Device, newItem *Device) {
	defer func() {
		for i := range mw.allDevices {
			if mw.allDevices[i].Idata.DevInst == orgItem.Idata.DevInst {
				mw.allDevices[i] = *orgItem
				break
			}
		}
	}()

	msiChanged := orgItem.MsiSupported != newItem.MsiSupported || orgItem.MessageNumberLimit != newItem.MessageNumberLimit
	affinityChanged := orgItem.DevicePolicy != newItem.DevicePolicy || orgItem.DevicePriority != newItem.DevicePriority || orgItem.AssignmentSetOverride != newItem.AssignmentSetOverride
	if !msiChanged && !affinityChanged {
		return
	}

	if msiChanged {
		orgItem.setMSIMode(newItem)
	}
	if affinityChanged {
		orgItem.setAffinityPolicy(newItem)
	}

	orgItem.readPolicy()
	if (msiChanged && !sameMSI(orgItem, newItem)) || (affinityChanged && !sameAffinity(orgItem, newItem)) {
		walk.MsgBox(mw.Form(), T("Registry Error"), orgItem.DeviceDesc+"\n\nThe registry does not contain the expected values after writing.", walk.MsgBoxIconError)
		return
	}

	if !mw.restartPopup {
		mw.needReboot = true
		mw.updateRebootStatus()
		return
	}

	switch walk.MsgBox(mw.Form(), T("Restart Device?"), fmt.Sprintf(T("Your changes will not take effect until the device is restarted.\n\nWould you like to attempt to restart the device now?\n\n%s\n%s"), orgItem.DeviceDesc, orgItem.DevObjName), walk.MsgBoxYesNoCancel|walk.MsgBoxIconQuestion) {
	case win.IDCANCEL:
		mw.restartPopup = false
		fallthrough
	case win.IDNO:
		mw.needReboot = true
		mw.updateRebootStatus()
	case win.IDYES:
		rebootRequired, err := restartDevice(orgItem)
		if err != nil || rebootRequired {
			text := T("Device could not be restarted. Changes will take effect the next time you reboot.")
			if err != nil {
				text += "\n\n" + err.Error()
			}
			mw.needReboot = true
			mw.updateRebootStatus()
			walk.MsgBox(mw.Form(), T("Notice"), text, walk.MsgBoxIconWarning)
			return
		}
		walk.MsgBox(mw.Form(), T("Notice"), T("Device successfully restarted."), walk.MsgBoxIconInformation)
		time.Sleep(150 * time.Millisecond)
		if hasIRQ, irqs, err := DevNodeHasIRQ(orgItem.Idata.DevInst); err == nil && hasIRQ {
			orgItem.IRQLanes = irqs
		}
	}
}

// sameMSI compares the MSI settings; the limit only counts while MSI is enabled.
func sameMSI(a, b *Device) bool {
	return a.MsiSupported == b.MsiSupported && (a.MsiSupported != MSI_On || a.MessageNumberLimit == b.MessageNumberLimit)
}

// sameAffinity compares policy and priority; the CPU mask only counts for "Specified Processors".
func sameAffinity(a, b *Device) bool {
	return a.DevicePolicy == b.DevicePolicy && a.DevicePriority == b.DevicePriority &&
		(a.DevicePolicy != IrqPolicySpecifiedProcessors || a.AssignmentSetOverride == b.AssignmentSetOverride)
}

func (mw *MyMainWindow) TextWidthSize(text string) int {
	canvas, err := (*mw.tv).CreateCanvas()
	if err != nil {
		return 0
	}
	defer canvas.Dispose()

	bounds, _, err := canvas.MeasureTextPixels(text, (*mw.tv).Font(), walk.Rectangle{Width: 9999999}, walk.TextCalcRect)
	if err != nil {
		return 0
	}

	return bounds.Size().Width
}

type Model struct {
	// walk.SortedReflectTableModelBase
	items []Device
}

func (m *Model) Items() any {
	return m.items
}

func sortNumbers(data []string) ([]string, error) {
	var lastErr error
	sort.Slice(data, func(i, j int) bool {
		a, err := strconv.ParseInt(data[i], 10, 64)
		if err != nil {
			lastErr = err
			return false
		}
		b, err := strconv.ParseInt(data[j], 10, 64)
		if err != nil {
			lastErr = err
			return false
		}
		return a < b
	})
	return data, lastErr
}

func stringToInt(s string) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		log.Println(err)
		return 0
	}
	return v
}

// https://docs.microsoft.com/en-us/windows-hardware/drivers/kernel/interrupt-affinity-and-priority
func devicePolicyName(policy uint32) string {
	switch policy {
	case IrqPolicyMachineDefault: // 0x00
		return T("Default")
	case IrqPolicyAllCloseProcessors: // 0x01
		return T("All Close Proc")
	case IrqPolicyOneCloseProcessor: // 0x02
		return T("One Close Proc")
	case IrqPolicyAllProcessorsInMachine: // 0x03
		return T("All Proc in Machine")
	case IrqPolicySpecifiedProcessors: // 0x04
		return T("Specified Proc")
	case IrqPolicySpreadMessagesAcrossAllProcessors: // 0x05
		return T("Spread Messages Across All Proc")
	default:
		return fmt.Sprintf("%d", policy)
	}
}

func formatIRQLanes(lanes []uint32) string {
	var b strings.Builder
	for i, line := range lanes {
		if i != 0 {
			b.WriteString(", ")
		}
		if line > 0x80000000 {
			fmt.Fprintf(&b, "-%d", 0x100000000-uint64(line))
		} else {
			fmt.Fprintf(&b, "%d", line)
		}
		if line != 0 && irqCounts[line] > 1 {
			b.WriteString(" (Shared)")
		}
	}
	return b.String()
}

// formatCPUMask lists the CPUs set in the mask ("0,2,4"); empty if none is set.
func formatCPUMask(bits Bits) string {
	if bits == ZeroBit {
		return ""
	}
	var result []string
	for bit, cpu := range CPUMap {
		if Has(bit, bits) {
			result = append(result, cpu)
		}
	}

	result, err := sortNumbers(result)
	if err != nil {
		log.Println(err)
	}
	return strings.Join(result, ",")
}

func devicePriorityName(priority uint32) string {
	switch priority {
	case 0:
		return T("Undefined")
	case 1:
		return T("Low")
	case 2:
		return T("Normal")
	case 3:
		return T("High")
	default:
		return fmt.Sprintf("%d", priority)
	}
}
