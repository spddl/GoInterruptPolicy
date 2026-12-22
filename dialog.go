package main

import (
	"fmt"
	"html"
	"log"
	"maps"
	"math"
	mbits "math/bits"
	"os/exec"
	"slices"
	"sort"
	"strings"

	"github.com/tailscale/walk"
	"github.com/tailscale/win"

	//lint:ignore ST1001 standard behavior tailscale/walk
	. "github.com/tailscale/walk/declarative"
)

type ComboBoxIntStruct struct {
	Enums int
	Name  string
}

type ComboBoxUintStruct struct {
	Enums uint32
	Name  string
}

func NewComboBoxModel(names []string) []*ComboBoxUintStruct {
	items := make([]*ComboBoxUintStruct, len(names))
	for i, n := range names {
		items[i] = &ComboBoxUintStruct{
			Enums: uint32(i),
			Name:  n,
		}
	}
	return items
}

type CheckBoxList struct {
	Widget            []Widget
	List              []*walk.CheckBox
	CoreIndex         int
	LatencyMatrix     *LatencyMatrix
	ActiveRefCore     int
	IsMeasuring       bool
	BtnMeasureLatency *walk.PushButton
	// Single: exactly one CPU selectable (radio buttons). With "Specified Processors" Windows only
	// honors masks with a single CPU, multiple CPUs fall back to CPU 0 (measured).
	Single bool
}

// setSingle switches between radio buttons (one CPU) and checkboxes (multiple CPUs).
// When switching to one CPU only the lowest selected CPU is kept.
func (c *CheckBoxList) setSingle(bits *Bits, single bool) {
	c.Single = single
	if single {
		first := -1
		for i := range c.List {
			if Has(*bits, CPUBits[i]) {
				first = i
				break
			}
		}
		*bits = ZeroBit
		if first >= 0 {
			*bits = CPUBits[first]
		}
	}
	style := uintptr(win.BS_AUTOCHECKBOX)
	if single {
		style = win.BS_RADIOBUTTON
	}
	for i, cb := range c.List {
		if cb == nil || cb.Handle() == 0 {
			continue
		}
		win.SendMessage(cb.Handle(), win.BM_SETSTYLE, style, 1)
		cb.SetChecked(Has(*bits, CPUBits[i]))
	}
}

// selectOnly selects exactly one CPU in radio button mode.
func (c *CheckBoxList) selectOnly(bits *Bits, cpu int) {
	*bits = CPUBits[cpu]
	for i, cb := range c.List {
		if cb != nil {
			cb.SetChecked(i == cpu)
		}
	}
}

func ListDevices(devices []Device) []*ComboBoxIntStruct {
	out := make([]*ComboBoxIntStruct, len(devices))
	for i := range devices {
		out[i] = &ComboBoxIntStruct{
			Enums: i,
			Name:  devices[i].DeviceDesc,
		}
	}

	return out
}

func showDeviceListDialog(owner walk.Form, title string, items []ChildInfo) {
	var dlg *walk.Dialog
	var closePB *walk.PushButton
	var tv *walk.TableView

	model := &ChildModel{items: items}

	d := Dialog{
		AssignTo:      &dlg,
		Title:         title,
		Icon:          2,
		DefaultButton: &closePB,
		CancelButton:  &closePB,
		MinSize:       Size{Width: 480, Height: 240},
		Size:          Size{Width: 640, Height: 360},
		Layout:        VBox{Margins: Margins{Left: 10, Top: 10, Right: 10, Bottom: 10}},
		Children: []Widget{
			TableView{
				AssignTo:            &tv,
				Model:               model,
				AlternatingRowBG:    true,
				ColumnsOrderable:    true,
				ColumnsSizable:      true,
				LastColumnStretched: true,
				OnItemActivated: func() {
					idx := tv.CurrentIndex()
					if idx >= 0 && idx < len(items) {
						item := items[idx]
						if item.DeviceID != "" {
							go showDeviceProperties(win.HWND(0), item.DeviceID)
						}
					}
				},
				ContextMenuItems: []MenuItem{
					Action{
						Text: T("Copy Device Instance &Path"),
						OnTriggered: func() {
							idx := tv.CurrentIndex()
							if idx >= 0 && idx < len(items) {
								item := items[idx]
								if item.DeviceID != "" {
									walk.Clipboard().SetText(item.DeviceID)
								}
							}
						},
					},
					Action{
						Text: T("Copy Device &Name"),
						OnTriggered: func() {
							idx := tv.CurrentIndex()
							if idx >= 0 && idx < len(items) {
								item := items[idx]
								name := item.DisplayName
								if name == "" {
									name = item.DeviceDesc
								}
								if name != "" {
									walk.Clipboard().SetText(name)
								}
							}
						},
					},
					Action{
						Text: T("Show &Properties"),
						OnTriggered: func() {
							idx := tv.CurrentIndex()
							if idx >= 0 && idx < len(items) {
								item := items[idx]
								if item.DeviceID != "" {
									go showDeviceProperties(win.HWND(0), item.DeviceID)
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
							if style.Row() >= len(items) {
								return
							}
							item := items[style.Row()]
							if item.IsDisabled {
								style.TextColor = walk.RGB(140, 140, 140)
							}
							if item.IconHandle != 0 && dlg != nil {
								style.Image = getDeviceIcon(item.IconHandle, dlg.DPI())
							}
						},
					},
					{
						Name:  "Class",
						Title: T("Class"),
						Width: 100,
					},
					{
						Name:  "Mfg",
						Title: T("Manufacturer"),
						Width: 130,
					},
					{
						Name:  "DeviceID",
						Title: T("Device Instance Path"),
						Width: 260,
					},
				},
			},
			Composite{
				Layout: HBox{MarginsZero: true},
				Children: []Widget{
					Label{
						Text: fmt.Sprintf(T("Total: %d device(s) • Double-click for Properties"), len(items)),
					},
					HSpacer{},
					PushButton{
						AssignTo:  &closePB,
						Text:      T("Close"),
						OnClicked: func() { dlg.Accept() },
					},
				},
			},
		},
	}

	if err := d.Create(owner); err == nil {
		dlg.Run()
	}
}

func truncateText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > maxLen {
		return string(r[:maxLen-1]) + "…"
	}
	return s
}

func RunDialog(owner walk.Form, devices []Device) (int, Device, error) {
	var dlg *walk.Dialog
	var db *walk.DataBinder
	var acceptPB, cancelPB *walk.PushButton
	var contentComposite, bottomComposite *walk.Composite
	var scrollView *walk.ScrollView
	var cpuArrayComView *walk.Composite
	var devicePolicyCB, devicePriorityCB, openRegistryCB, openDeviceManagerCB *walk.ComboBox
	var MsiSupportedCB *walk.CheckBox
	var deviceMessageNumberLimitNE *walk.NumberEdit
	var checkBoxList = new(CheckBoxList)
	var multiCPUBtn *walk.PushButton
	var multiPresetsComposite *walk.Composite
	var title string
	var DevObjName, DeviceDesc, LocationInformation, DeviceIDList []string

	for i := range devices {
		DevObjName = append(DevObjName, devices[i].DevObjName)
		DeviceDesc = append(DeviceDesc, devices[i].DeviceDesc)
		DeviceIDList = append(DeviceIDList, devices[i].DeviceID)
		if devices[i].LocationInformation == "" {
			LocationInformation = append(LocationInformation, "N/A")
		} else {
			LocationInformation = append(LocationInformation, devices[i].LocationInformation)
		}
	}

	var allConnectedChildren []ChildInfo
	for i := range devices {
		if len(devices[i].Children) > 0 {
			for _, child := range devices[i].Children {
				found := false
				for _, existing := range allConnectedChildren {
					if (child.DeviceID != "" && child.DeviceID == existing.DeviceID) ||
						(child.DisplayName != "" && child.DisplayName == existing.DisplayName && child.DevInst == existing.DevInst) {
						found = true
						break
					}
				}
				if !found {
					allConnectedChildren = append(allConnectedChildren, child)
				}
			}
		} else if devices[i].ConnectedDevices != "" {
			for _, p := range strings.Split(devices[i].ConnectedDevices, ", ") {
				p = strings.TrimSpace(p)
				if p != "" {
					found := false
					for _, existing := range allConnectedChildren {
						if existing.DisplayName == p {
							found = true
							break
						}
					}
					if !found {
						allConnectedChildren = append(allConnectedChildren, ChildInfo{
							DisplayName: p,
						})
					}
				}
			}
		}
	}

	var allConnectedNames []string
	for _, child := range allConnectedChildren {
		name := strings.TrimSpace(child.DisplayName)
		if name == "" {
			name = strings.TrimSpace(child.DeviceDesc)
		}
		if name != "" {
			allConnectedNames = append(allConnectedNames, name)
		}
	}

	var connectedLabelText string
	var connectedDisplayText string
	var connectedTooltip string

	if count := len(allConnectedNames); count > 0 {
		if count > 2 {
			connectedLabelText = fmt.Sprintf(T("Connected (%d):"), count)
			connectedTooltip = fmt.Sprintf(T("%d Connected Devices:\n%s"), count, strings.Join(allConnectedNames, ", "))
		} else {
			connectedLabelText = "Connected:"
			connectedTooltip = strings.Join(allConnectedNames, ", ")
		}

		switch count {
		case 1:
			connectedDisplayText = html.EscapeString(truncateText(allConnectedNames[0], 60))
		case 2:
			connectedDisplayText = fmt.Sprintf("%s, %s",
				html.EscapeString(truncateText(allConnectedNames[0], 35)),
				html.EscapeString(truncateText(allConnectedNames[1], 35)),
			)
		default:
			p1 := html.EscapeString(truncateText(allConnectedNames[0], 32))
			p2 := html.EscapeString(truncateText(allConnectedNames[1], 32))
			connectedDisplayText = fmt.Sprintf(T("%s, %s … <a href=\"view_all\">(+%d more)</a>"), p1, p2, count-2)
		}
	}

	if len(devices) == 1 {
		title = fmt.Sprintf(T("Device Policy - %s"), devices[0].DeviceDesc)
	} else {
		title = fmt.Sprintf(T("Device Policy - %d devices"), len(devices))
	}

	device := &Device{
		DevObjName:            strings.Join(DevObjName, ", "),
		DeviceDesc:            strings.Join(DeviceDesc, ", "),
		DeviceID:              strings.Join(DeviceIDList, ", "),
		LocationInformation:   strings.Join(LocationInformation, ", "),
		ConnectedDevices:      strings.Join(allConnectedNames, ", "),
		DevicePolicy:          FindCommonValue(devices, 32, func(d *Device) uint32 { return d.DevicePolicy }),   // Empty
		DevicePriority:        FindCommonValue(devices, 32, func(d *Device) uint32 { return d.DevicePriority }), // Empty
		AssignmentSetOverride: FindCommonValue(devices, 0, func(d *Device) Bits { return d.AssignmentSetOverride }),
		MsiSupported:          FindCommonValue(devices, MSI_Tristate, func(d *Device) uint32 { return d.MsiSupported }), // Tristate
		MessageNumberLimit:    FindCommonValue(devices, msiLimitMixed, func(d *Device) uint32 { return d.MessageNumberLimit }),
		InterruptTypeMap:      FindCommonValue(devices, 0, func(d *Device) Bits { return d.InterruptTypeMap }),
		MaxMSILimit:           FindCommonValue(devices, 0, func(d *Device) uint32 { return d.MaxMSILimit }),
	}

	msiLimit := device.MessageNumberLimit // displayed value; 0 = no limit
	if msiLimit == msiLimitMixed {
		msiLimit = 0
	}
	masksDiffer := slices.ContainsFunc(devices, func(d Device) bool { return d.AssignmentSetOverride != devices[0].AssignmentSetOverride })

	// Existing masks with multiple CPUs stay visible (multi mode), otherwise radio buttons.
	checkBoxList.Single = mbits.OnesCount64(uint64(device.AssignmentSetOverride)) <= 1

	hasSharedConflict := false
	for i := range devices {
		if devices[i].HasSharedIRQ && devices[i].MsiSupported != MSI_On {
			hasSharedConflict = true
			break
		}
	}

	selectedItems := make([]ChildInfo, len(devices))
	for i := range devices {
		dev := &devices[i]
		selectedItems[i] = ChildInfo{
			DisplayName:  dev.DeviceDesc,
			DeviceDesc:   dev.DeviceDesc,
			FriendlyName: dev.FriendlyName,
			Class:        dev.Class,
			DeviceID:     dev.DeviceID,
			IconHandle:   dev.IconHandle,
			IsDisabled:   dev.IsDisabled,
		}
	}

	var metadataWidgets []Widget
	if len(devices) == 1 {
		metadataWidgets = []Widget{
			Label{Text: T("Name:")},
			TextLabel{
				ToolTipText: DeviceDesc[0],
				Text:        Bind("device.DeviceDesc == '' ? 'N/A' : device.DeviceDesc"),
			},
			Label{Text: T("Location Info:")},
			TextLabel{
				ToolTipText: LocationInformation[0],
				Text:        Bind("device.LocationInformation == '' ? 'N/A' : device.LocationInformation"),
			},
			Label{Text: T("DevObj Name:")},
			TextLabel{
				ToolTipText: DevObjName[0],
				Text:        Bind("device.DevObjName == '' ? 'N/A' : device.DevObjName"),
			},
			Label{Text: T("Instance Path:")},
			TextLabel{
				ToolTipText: DeviceIDList[0],
				Text:        Bind("device.DeviceID == '' ? 'N/A' : device.DeviceID"),
			},
		}
	} else {
		var nameDisplayText string
		if len(devices) == 2 {
			nameDisplayText = fmt.Sprintf(T("%s, %s … <a href=\"view_selected\">[Details]</a>"),
				html.EscapeString(truncateText(DeviceDesc[0], 28)),
				html.EscapeString(truncateText(DeviceDesc[1], 28)),
			)
		} else {
			nameDisplayText = fmt.Sprintf(T("%s, %s … <a href=\"view_selected\">(+%d more)</a>"),
				html.EscapeString(truncateText(DeviceDesc[0], 28)),
				html.EscapeString(truncateText(DeviceDesc[1], 28)),
				len(devices)-2,
			)
		}

		locationDisplayText := LocationInformation[0]
		for _, loc := range LocationInformation[1:] {
			if loc != LocationInformation[0] {
				locationDisplayText = fmt.Sprintf(T("<Multiple locations (%d)>"), len(devices))
				break
			}
		}

		devObjDisplayText := DevObjName[0]
		for _, obj := range DevObjName[1:] {
			if obj != DevObjName[0] {
				devObjDisplayText = fmt.Sprintf(T("<Multiple devices (%d)>"), len(devices))
				break
			}
		}

		instancePathDisplayText := fmt.Sprintf(T("<Multiple instance paths (%d)> <a href=\"view_selected\">[Details]</a>"), len(devices))

		metadataWidgets = []Widget{
			Label{Text: fmt.Sprintf(T("Name (%d):"), len(devices))},
			LinkLabel{
				ToolTipText: strings.Join(DeviceDesc, "\n"),
				Text:        nameDisplayText,
				OnLinkActivated: func(link *walk.LinkLabelLink) {
					if link.URL() == "view_selected" {
						showDeviceListDialog(dlg, fmt.Sprintf(T("Selected Devices (%d)"), len(devices)), selectedItems)
					}
				},
			},
			Label{Text: T("Location Info:")},
			TextLabel{
				ToolTipText: strings.Join(LocationInformation, "\n"),
				Text:        locationDisplayText,
			},
			Label{Text: T("DevObj Name:")},
			TextLabel{
				ToolTipText: strings.Join(DevObjName, "\n"),
				Text:        devObjDisplayText,
			},
			Label{Text: T("Instance Path:")},
			LinkLabel{
				ToolTipText: strings.Join(DeviceIDList, "\n"),
				Text:        instancePathDisplayText,
				OnLinkActivated: func(link *walk.LinkLabelLink) {
					if link.URL() == "view_selected" {
						showDeviceListDialog(dlg, fmt.Sprintf(T("Selected Devices (%d)"), len(devices)), selectedItems)
					}
				},
			},
		}
	}

	metadataWidgets = append(metadataWidgets,
		Label{
			Text:    connectedLabelText,
			Visible: len(allConnectedChildren) > 0,
		},
		LinkLabel{
			ToolTipText: connectedTooltip,
			Text:        connectedDisplayText,
			Visible:     len(allConnectedChildren) > 0,
			OnLinkActivated: func(link *walk.LinkLabelLink) {
				if link.URL() == "view_all" {
					showDeviceListDialog(dlg, fmt.Sprintf(T("Connected Devices (%d)"), len(allConnectedChildren)), allConnectedChildren)
				}
			},
		},
	)

	d := Dialog{
		AssignTo:      &dlg,
		Title:         title,
		Icon:          2,
		DefaultButton: &acceptPB,
		CancelButton:  &cancelPB,
		FixedSize:     false,
		MinSize: Size{
			Width:  360,
			Height: 260,
		},
		DataBinder: DataBinder{
			AssignTo:       &db,
			Name:           "device",
			DataSource:     device,
			ErrorPresenter: ToolTipErrorPresenter{},
		},
		Layout: VBox{
			MarginsZero: true,
		},
		Functions: map[string]func(args ...any) (any, error){
			"checkIrqPolicy": func(args ...any) (any, error) {
				for _, v := range NewComboBoxModel([]string{T("Undefined"), T("Low"), T("Normal"), T("High")}) {
					if v.Enums == args[0].(uint32) {
						return v.Name, nil
					}
				}
				return "", nil
			},
			"viewAsHex": func(args ...any) (any, error) {
				if args[0].(Bits) == ZeroBit {
					return "N/A", nil
				}
				bits := args[0].(Bits)
				var result []string
				for bit, cpu := range CPUMap {
					if Has(bit, bits) {
						result = append(result, cpu)
					}
				}
				return strings.Join(result, ", "), nil
			},
			"eq": func(args ...any) (any, error) {
				if len(args) != 2 {
					return false, nil
				}
				switch v := args[0].(type) {
				case float64:
					if v == args[1].(float64) {
						return true, nil
					}
				case Bits:
					if v == Bits(args[1].(float64)) {
						return true, nil
					}
				default:
					log.Printf("I don't know about type %T!\n", v)
				}

				return false, nil
			},
		},
		Children: []Widget{
			ScrollView{
				AssignTo: &scrollView,
				Layout:   VBox{MarginsZero: true},
				Children: []Widget{
					Composite{
						AssignTo: &contentComposite,
						Layout:   VBox{},
						Children: []Widget{
							Composite{
								Layout: Grid{
									Columns:   2,
									Alignment: AlignHNearVCenter,
								},
								Children: metadataWidgets,
							},

							Composite{
								Visible:    hasSharedConflict,
								Background: SolidColorBrush{Color: walk.RGB(255, 243, 205)},
								Layout:     VBox{Margins: Margins{Left: 10, Right: 10, Top: 8, Bottom: 8}},
								Children: []Widget{
									Label{
										Text:      T("⚠ IRQ Sharing Detected: This device shares a line-based interrupt with another controller.\nEnabling MSI Mode is strongly recommended to eliminate latency spikes and audio dropouts."),
										TextColor: walk.RGB(133, 100, 4),
										Font:      Font{Bold: true},
									},
								},
							},

							GroupBox{
								Title:   T("Message Signaled-Based Interrupts"),
								Visible: device.MsiSupported != MSI_Invalid,
								Layout:  Grid{Columns: 1},
								Children: []Widget{

									CheckBox{
										AssignTo:       &MsiSupportedCB,
										Name:           "MsiSupported",
										Text:           T("MSI Mode:"),
										TextOnLeftSide: true,
										Tristate:       device.MsiSupported == MSI_Tristate,
										Checked:        device.MsiSupported == MSI_On,
										OnClicked: func() {
											if MsiSupportedCB.Checked() {
												device.MsiSupported = MSI_On
												deviceMessageNumberLimitNE.SetEnabled(true)
											} else {
												device.MsiSupported = MSI_Off
												deviceMessageNumberLimitNE.SetEnabled(false)
											}
										},
									},

									Composite{
										Layout: Grid{
											Columns:     3,
											MarginsZero: true,
										},
										Children: []Widget{
											LinkLabel{
												Text: T("MSI Limit") + `: <a href="https://forums.guru3d.com/threads/windows-line-based-vs-message-signaled-based-interrupts-msi-tool.378044/">?</a>`,
												OnLinkActivated: func(link *walk.LinkLabelLink) {
													// https://stackoverflow.com/a/12076082
													exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", link.URL()).Start()
												},
											},
											NumberEdit{
												SpinButtonsVisible: true,
												AssignTo:           &deviceMessageNumberLimitNE,
												MinSize:            Size{Width: 80, Height: 0},
												MaxSize:            Size{Width: 100, Height: 0},
												Enabled:            device.MsiSupported == MSI_On,
												MinValue:           0,
												MaxValue:           max(hasMsiX(device.InterruptTypeMap), float64(msiLimit)),
												ToolTipText:        T("0 = no limit"),
												OnValueChanged: func() {
													device.MessageNumberLimit = uint32(deviceMessageNumberLimitNE.Value())
												},
											},
											HSpacer{},
										},
									},

									Label{
										Text: "Interrupt Type: " + interruptType(device.InterruptTypeMap),
									},

									Label{
										Text: Bind("device.MaxMSILimit == 0 ? '' : 'Max MSI Limit: ' + device.MaxMSILimit"),
									},
								},
							},

							GroupBox{
								Title:  T("Advanced Policies"),
								Layout: VBox{},
								Children: []Widget{
									Composite{
										Layout: Grid{
											Columns:     2,
											MarginsZero: true,
										},
										Children: []Widget{
											LinkLabel{
												Text: T("Device Priority") + `: <a href="https://docs.microsoft.com/en-us/windows-hardware/drivers/ddi/miniport/ne-miniport-_irq_priority">?</a>`,
												OnLinkActivated: func(link *walk.LinkLabelLink) {
													// https://stackoverflow.com/a/12076082
													exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", link.URL()).Start()
												},
											},
											ComboBox{
												AssignTo:      &devicePriorityCB,
												Value:         device.DevicePriority,
												BindingMember: "Enums",
												DisplayMember: "Name",
												Model:         NewComboBoxModel([]string{T("Undefined"), T("Low"), T("Normal"), T("High")}),
												OnCurrentIndexChanged: func() {
													device.DevicePriority = uint32(devicePriorityCB.CurrentIndex())
												},
											},

											LinkLabel{
												Text: T("Device Policy") + `: <a href="https://docs.microsoft.com/en-us/windows-hardware/drivers/ddi/miniport/ne-miniport-_irq_device_policy">?</a>`,
												OnLinkActivated: func(link *walk.LinkLabelLink) {
													// https://stackoverflow.com/a/12076082
													exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", link.URL()).Start()
												},
											},
											ComboBox{
												AssignTo:      &devicePolicyCB,
												Value:         device.DevicePolicy,
												BindingMember: "Enums",
												DisplayMember: "Name",
												Model: NewComboBoxModel([]string{
													"IrqPolicyMachineDefault",
													"IrqPolicyAllCloseProcessors",
													"IrqPolicyOneCloseProcessor",
													"IrqPolicyAllProcessorsInMachine",
													"IrqPolicySpecifiedProcessors",
													"IrqPolicySpreadMessagesAcrossAllProcessors",
												}),
												OnCurrentIndexChanged: func() {
													currentIndex := uint32(devicePolicyCB.CurrentIndex())
													if device.DevicePolicy == currentIndex {
														return
													}

													device.DevicePolicy = currentIndex
													cpuArrayComView.SetVisible(device.DevicePolicy == 4)
													dlg.Synchronize(func() {
														adjustDialogSizeToContent(dlg, scrollView, contentComposite, cpuArrayComView)
													})
												},
											},
										},
									},

									Composite{
										AssignTo: &cpuArrayComView,
										Layout:   VBox{MarginsZero: true},
										Visible:  Bind("device.DevicePolicy == 4"), // IrqPolicySpecifiedProcessors
										Children: []Widget{
											Composite{
												Layout: HBox{
													MarginsZero: true,
												},
												Children: checkBoxList.create(&device.AssignmentSetOverride),
											},
											GroupBox{
												Title:  T("Specified Processors:"),
												Layout: HBox{},
												Children: []Widget{
													PushButton{
														AssignTo:    &multiCPUBtn,
														Text:        T("Allow multiple CPUs (experimental)"),
														ToolTipText: "Windows only honored \"Specified Processors\" with exactly one CPU in the mask on tested systems; with several CPUs the interrupt fell back to CPU 0. Verify the result with the ETW monitor.",
														Visible:     checkBoxList.Single,
														OnClicked: func() {
															checkBoxList.setSingle(&device.AssignmentSetOverride, false)
															multiCPUBtn.SetVisible(false)
															multiPresetsComposite.SetVisible(true)
															dlg.Synchronize(func() {
																adjustDialogSizeToContent(dlg, scrollView, contentComposite, cpuArrayComView)
															})
														},
													},
													Composite{
														AssignTo: &multiPresetsComposite,
														Visible:  !checkBoxList.Single,
														Layout:   HBox{MarginsZero: true},
														Children: []Widget{
															PushButton{
																Text:        T("All On"),
																ToolTipText: T("Select all logical processors."),
																OnClicked: func() {
																	checkBoxList.allOn(&device.AssignmentSetOverride)
																},
															},

															PushButton{
																Text:        T("All Off"),
																ToolTipText: T("Deselect all processors (clear affinity mask)."),
																OnClicked: func() {
																	checkBoxList.allOff(&device.AssignmentSetOverride)
																},
															},

															PushButton{
																Text:        T("HT Off"),
																ToolTipText: T("Deselect secondary SMT / Hyperthreading threads."),
																Visible:     cs.HyperThreading,
																OnClicked: func() {
																	checkBoxList.htOff(&device.AssignmentSetOverride)
																},
															},

															PushButton{
																Text:        "P-Core Only",
																ToolTipText: T("Assign affinity exclusively to Performance cores."),
																Visible:     cs.EfficiencyClass,
																OnClicked: func() {
																	checkBoxList.pCoreOnly(&device.AssignmentSetOverride)
																},
															},

															PushButton{
																Text:        "E-Core Only",
																ToolTipText: T("Assign affinity exclusively to Efficiency cores."),
																Visible:     cs.EfficiencyClass,
																OnClicked: func() {
																	checkBoxList.eCoreOnly(&device.AssignmentSetOverride)
																},
															},

															PushButton{
																Text:        checkBoxList.LastLevelCacheButtonName(0),
																ToolTipText: checkBoxList.LastLevelCacheButtonToolTip(0),
																Visible:     cs.LastLevelCache,
																OnClicked: func() {
																	checkBoxList.LLC(&device.AssignmentSetOverride, 0)
																},
															},

															PushButton{
																Text:        checkBoxList.LastLevelCacheButtonName(1),
																ToolTipText: checkBoxList.LastLevelCacheButtonToolTip(1),
																Visible:     cs.LastLevelCache,
																OnClicked: func() {
																	checkBoxList.LLC(&device.AssignmentSetOverride, 1)
																},
															},

															PushButton{
																Text:        T("Invert Selection"),
																ToolTipText: T("Invert current processor selection."),
																OnClicked: func() {
																	checkBoxList.invert(&device.AssignmentSetOverride)
																},
															},
														},
													},

													HSpacer{},

													PushButton{
														AssignTo:    &checkBoxList.BtnMeasureLatency,
														Text:        T("Measure Latency"),
														ToolTipText: T("Benchmark inter-core communication latency to identify optimal core affinity."),
														OnClicked: func() {
															checkBoxList.measureLatency(dlg)
														},
													},
												},
											},
										},
									},
								},
							},

							GroupBox{
								Title:  T("Registry"),
								Layout: HBox{},

								Children: []Widget{
									PushButton{
										Text:    T("Open Device"),
										Visible: len(devices) == 1,
										OnClicked: func() {
											OpenRegistry(dlg.Form(), devices[0].reg)
										},
									},

									Label{
										Visible: len(devices) != 1,
										Text:    T("Open Device:"),
									},
									ComboBox{
										ToolTipText:   T("Open Device"),
										AssignTo:      &openRegistryCB,
										Visible:       len(devices) != 1,
										BindingMember: "Enums",
										DisplayMember: "Name",
										Model:         ListDevices(devices),
										OnCurrentIndexChanged: func() {
											i := openRegistryCB.CurrentIndex()
											if i < 0 || i >= len(devices) {
												return
											}
											OpenRegistry(dlg, devices[i].reg)
										},
									},

									PushButton{
										Text: T("Export Registry Settings"),
										OnClicked: func() {
											// transfer the current widget values into `device` without closing the dialog
											if err := db.Submit(); err != nil {
												walk.MsgBox(dlg, T("Error"), err.Error(), walk.MsgBoxIconError)
												return
											}
											exportRegFile(dlg, devices, device)
										},
									},
									HSpacer{},
								},
							},

							GroupBox{
								Title:  T("Device Manager"),
								Layout: HBox{},
								Children: []Widget{
									PushButton{
										Visible: len(devices) == 1,
										Text:    T("Open Device"),
										OnClicked: func() {
											if id, err := devices[0].getInstanceID(); err == nil {
												showDeviceProperties(dlg.Handle(), id)
											}
										},
									},

									Label{
										Visible: len(devices) != 1,
										Text:    T("Open Device:"),
									},
									ComboBox{
										ToolTipText:   T("Open Device"),
										AssignTo:      &openDeviceManagerCB,
										Visible:       len(devices) != 1,
										BindingMember: "Enums",
										DisplayMember: "Name",
										Model:         ListDevices(devices),
										OnCurrentIndexChanged: func() {
											i := openDeviceManagerCB.CurrentIndex()
											if i < 0 || i >= len(devices) {
												return
											}
											if id, err := devices[i].getInstanceID(); err == nil {
												showDeviceProperties(dlg.Handle(), id)
											}
										},
									},

									HSpacer{},
								},
							},
						},
					},
				},
			},
			Composite{
				AssignTo: &bottomComposite,
				Layout: HBox{
					Margins: Margins{Left: 9, Top: 4, Right: 9, Bottom: 9},
				},
				Children: []Widget{
					HSpacer{},
					PushButton{
						AssignTo: &acceptPB,
						Text:     T("OK"),
						OnClicked: func() {
							// Differing masks are kept without a selection, provided every device has one.
							noCPU := device.AssignmentSetOverride == ZeroBit && (!masksDiffer ||
								slices.ContainsFunc(devices, func(d Device) bool { return d.AssignmentSetOverride == ZeroBit }))
							if device.DevicePolicy == 4 && noCPU {
								walk.MsgBox(dlg, T("Invalid Option"), T("The affinity mask must contain at least one processor."), walk.MsgBoxIconError)
							} else {
								if err := db.Submit(); err != nil {
									return
								}
								dlg.Accept()
							}
						},
					},
					PushButton{
						AssignTo:  &cancelPB,
						Text:      T("Cancel"),
						OnClicked: func() { dlg.Cancel() },
					},
				},
			},
		},
	}

	if err := d.Create(owner); err != nil {
		return 0, *device, err
	}
	if msiLimit != 0 { // otherwise the value stays unchanged (including msiLimitMixed)
		if err := deviceMessageNumberLimitNE.SetValue(float64(msiLimit)); err != nil {
			log.Println(err)
		}
	}
	if checkBoxList.Single {
		checkBoxList.setSingle(&device.AssignmentSetOverride, true)
	}

	dlg.Starting().Once(func() {
		dlg.Synchronize(func() {
			adjustDialogSizeToContent(dlg, scrollView, contentComposite, cpuArrayComView)
		})
	})

	returnCode := dlg.Run()
	return returnCode, *device, nil
}

func updateContentWidth(sv *walk.ScrollView, content *walk.Composite) {
	if sv == nil || content == nil {
		return
	}
	viewW := sv.ClientBoundsPixels().Width
	if viewW <= 0 {
		return
	}
	minW := content.MinSizeHint().Width
	targetW := viewW
	if targetW < minW {
		targetW = minW
	}

	if parent := content.Parent(); parent != nil {
		if parent.WidthPixels() != targetW {
			parent.SetWidthPixels(targetW)
		}
	}
	if content.WidthPixels() != targetW {
		content.SetWidthPixels(targetW)
		content.RequestLayout()
	}
}

func adjustDialogSizeToContent(dlg *walk.Dialog, sv *walk.ScrollView, content *walk.Composite, cpuView *walk.Composite) {
	if dlg == nil || content == nil || sv == nil {
		return
	}

	if win.IsZoomed(dlg.Handle()) {
		updateContentWidth(sv, content)
		return
	}

	content.RequestLayout()
	contentSize := content.MinSizeHint()

	dlgBounds := dlg.BoundsPixels()
	svClient := sv.ClientBoundsPixels()

	overheadW := dlgBounds.Width - svClient.Width
	overheadH := dlgBounds.Height - svClient.Height

	dpi := uint32(dlg.DPI())
	if overheadW <= 0 {
		overheadW = int(win.GetSystemMetricsForDpi(win.SM_CXFRAME, dpi))*2 + 16
	}
	if overheadH <= 0 {
		overheadH = int(win.GetSystemMetricsForDpi(win.SM_CYFRAME, dpi))*2 +
			int(win.GetSystemMetricsForDpi(win.SM_CYCAPTION, dpi)) + 55
	}

	neededW := contentSize.Width + overheadW + 4
	neededH := contentSize.Height + overheadH + 6

	if neededW < 360 {
		neededW = 360
	}
	if neededH < 260 {
		neededH = 260
	}

	maxAllowedW := int(720 * float64(dpi) / 96.0)
	if cpuView != nil && cpuView.Visible() {
		cpuW := cpuView.MinSizeHint().Width + overheadW + 24
		if cpuW > maxAllowedW {
			maxAllowedW = cpuW
		}
	}
	if neededW > maxAllowedW {
		neededW = maxAllowedW
	}

	scrW := int(win.GetSystemMetrics(win.SM_CXSCREEN)) - 40
	scrH := int(win.GetSystemMetrics(win.SM_CYSCREEN)) - 80
	if scrW > 0 && neededW > scrW {
		neededW = scrW
	}
	if scrH > 0 && neededH > scrH {
		neededH = scrH
	}

	_ = dlg.SetSizePixels(walk.Size{Width: neededW, Height: neededH})
	updateContentWidth(sv, content)
}

func EffName(efficiencyClass int) string {
	var title string
	if isIntel() && cs.EfficiencyClass {
		if efficiencyClass != maxEffClass() {
			title = "E-Cores"
		} else {
			title = "P-Cores"
		}
	} else { // AMD
		title = fmt.Sprintf("EfficiencyClass %d", efficiencyClass)
	}
	return title
}

func (c *CheckBoxList) createThreads(bits *Bits, threads []int, info string) []Widget {
	var widgets []Widget
	for _, threadValue := range threads {
		tv := threadValue
		local_CPUBits := CPUBits[tv]
		c.List[tv] = new(walk.CheckBox)
		widgets = append(widgets, CheckBox{
			Text:        fmt.Sprintf("Thread %d", tv),
			ToolTipText: fmt.Sprintf("%s\nThread: %d", info, tv),
			AssignTo:    &c.List[tv],
			Checked:     Has(*bits, local_CPUBits),
			OnClicked: func() {
				if c.Single {
					c.selectOnly(bits, tv)
					return
				}
				*bits = Toggle(local_CPUBits, *bits)
			},
			OnMouseMove: func(x, y int, button walk.MouseButton) {
				if c.LatencyMatrix != nil && c.ActiveRefCore != tv {
					c.updateLatencyHover(tv)
				}
			},
		})
	}
	return widgets
}

func (c *CheckBoxList) createCore(bits *Bits, coreIdx int, threads []int, info string) Widget {
	info += fmt.Sprintf("\nCore: %d", coreIdx)
	threadWidgets := c.createThreads(bits, threads, info)

	refThread := -1
	if len(threads) > 0 {
		refThread = threads[0]
	}

	children := make([]Widget, len(threadWidgets)+1)
	copy(children, threadWidgets)
	children[len(threadWidgets)] = HSpacer{}

	return GroupBox{
		Title: fmt.Sprintf("Core %d", coreIdx),
		Layout: VBox{
			Margins: CalculateMargins(len(threadWidgets)),
		},
		OnMouseMove: func(x, y int, button walk.MouseButton) {
			if refThread >= 0 && c.LatencyMatrix != nil && c.ActiveRefCore != refThread {
				c.updateLatencyHover(refThread)
			}
		},
		Children: children,
	}
}

func (c *CheckBoxList) createEffClass(bits *Bits, effIdx, effLen int, cores [][]int, info string) Widget {
	var coreWidgets []Widget
	info += fmt.Sprintf("\nEff: %d", effIdx)
	for coreIdx, threads := range cores {
		if len(threads) == 0 {
			continue
		}
		_ = coreIdx
		coreWidgets = append(coreWidgets, c.createCore(bits, c.CoreIndex, threads, info))
		c.CoreIndex++
	}

	cols := mathCeilInInt(len(coreWidgets), cs.CoreGroups[effIdx].Rows)
	if effLen == 1 {
		return Composite{
			StretchFactor: 1,
			Layout: Grid{
				MarginsZero: true,
				Columns:     cols,
			},
			Children: coreWidgets,
		}
	}

	return GroupBox{
		Title:         EffName(effIdx),
		StretchFactor: 1,
		Layout: Grid{
			Columns: cols,
		},
		Children: coreWidgets,
	}
}

func (c *CheckBoxList) createCCD(bits *Bits, ccdIdx, ccdLen int, ccd CcdItem, info string) Widget {
	var ccdThreads []int
	for _, cores := range ccd.Eff.Nums {
		for _, threads := range cores {
			ccdThreads = append(ccdThreads, threads...)
		}
	}
	cacheSize := GetL3CacheSizeForThreads(ccdThreads)
	if cacheSize == "" {
		cacheSize = GetL3CacheSizeForCCD(ccdIdx)
	}

	var sizeSuffix string
	if cacheSize != "" {
		sizeSuffix = fmt.Sprintf(" (%s L3)", cacheSize)
		info += fmt.Sprintf("CCD: %d (%s L3)", ccdIdx, cacheSize)
	} else {
		info += fmt.Sprintf("CCD: %d", ccdIdx)
	}

	var title string
	if isAMD() {
		title = fmt.Sprintf("CCD %d%s", ccdIdx, sizeSuffix)
	} else {
		title = fmt.Sprintf("LLC %d%s", ccdIdx, sizeSuffix)
	}

	var llcToolTip string
	if cacheSize != "" {
		llcToolTip = fmt.Sprintf("L3 Cache: %s\n%s", cacheSize, ToolTipTextLastLevelCache)
	} else {
		llcToolTip = ToolTipTextLastLevelCache
	}

	if len(ccd.Eff.Nums) == 1 {
		for i := range ccd.Eff.Nums {
			cores := ccd.Eff.Nums[i]
			var coreWidgets []Widget
			info += fmt.Sprintf("\nEff: %d", i)
			for _, threads := range cores {
				if len(threads) == 0 {
					continue
				}
				coreWidgets = append(coreWidgets, c.createCore(bits, c.CoreIndex, threads, info))
				c.CoreIndex++
			}
			cols := mathCeilInInt(len(coreWidgets), cs.CoreGroups[i].Rows)
			return GroupBox{
				Title:         title,
				ToolTipText:   llcToolTip,
				StretchFactor: 1,
				Layout: Grid{
					Columns: cols,
				},
				Children: coreWidgets,
			}
		}
	}

	var effWidgets []Widget
	for _, i := range ccd.Eff.classes() {
		effWidgets = append(effWidgets, c.createEffClass(bits, i, len(ccd.Eff.Nums), ccd.Eff.Nums[i], info))
	}

	if ccdLen == 1 && title == "" {
		return Composite{
			StretchFactor: 1,
			Layout: HBox{
				MarginsZero: true,
			},
			Children: effWidgets,
		}
	}

	return GroupBox{
		Title:         title,
		ToolTipText:   llcToolTip,
		StretchFactor: 1,
		Layout:        HBox{MarginsZero: true},
		Children:      effWidgets,
	}
}

func (checkboxlist *CheckBoxList) create(bits *Bits) []Widget {
	checkboxlist.List = make([]*walk.CheckBox, len(cs.CPU))
	checkboxlist.ActiveRefCore = -1
	var partNUMA []Widget
	for numaIdx, numa := range cs.CoreLayout.Numa {
		var numaInfo string
		if cs.NumaNode {
			numaInfo = fmt.Sprintf("NUMA: %d\n", numaIdx)
		}
		var partCache []Widget
		ccdIdx := 0
		for _, ccd := range numa.Ccd {
			if ccd.Eff.isNil() {
				continue
			}

			partCache = append(partCache, checkboxlist.createCCD(bits, ccdIdx, len(numa.Ccd), ccd, numaInfo))
			ccdIdx++
		}

		if len(cs.CoreLayout.Numa) == 1 {
			return partCache
		}

		partNUMA = append(partNUMA, GroupBox{
			Title:       fmt.Sprintf("NUMA %d", numaIdx),
			ToolTipText: ToolTipTextNumaNode,
			Layout:      HBox{},
			Children:    partCache,
		})
	}

	return partNUMA
}

func (checkboxlist *CheckBoxList) allOn(bits *Bits) {
	for i := 0; i < len(checkboxlist.List); i++ {
		*bits = Set(CPUBits[i], *bits)
		checkboxlist.List[i].SetChecked(true)
	}
}
func (checkboxlist *CheckBoxList) allOff(bits *Bits) {
	for i := 0; i < len(checkboxlist.List); i++ {
		checkboxlist.List[i].SetChecked(false)
	}
	*bits = Bits(0)
}

func (checkboxlist *CheckBoxList) invert(bits *Bits) {
	for i := 0; i < len(checkboxlist.List); i++ {
		*bits = Toggle(CPUBits[i], *bits)
		checkboxlist.List[i].SetChecked(Has(CPUBits[i], *bits))
	}
}

func (checkboxlist *CheckBoxList) htOff(bits *Bits) {
	for _, numa := range cs.CoreLayout.Numa {
		for _, ccd := range numa.Ccd {
			for _, i := range ccd.Eff.classes() {
				if cores, ok := ccd.Eff.Nums[i]; ok {
					for _, threads := range cores {
						if len(threads) > 0 {
							for i := 1; i < len(threads); i++ {
								checkboxlist.List[threads[i]].SetChecked(false)
								if Has(CPUBits[threads[i]], *bits) {
									*bits = Toggle(CPUBits[threads[i]], *bits)
								}
							}
						}
					}
				}
			}
		}
	}
}

func (checkboxlist *CheckBoxList) pCoreOnly(bits *Bits) {
	checkboxlist.selectCores(bits, true)
}

func (checkboxlist *CheckBoxList) eCoreOnly(bits *Bits) {
	checkboxlist.selectCores(bits, false)
}

// selectCores selects only the P-cores (highest efficiency class) or only all other cores.
func (checkboxlist *CheckBoxList) selectCores(bits *Bits, performance bool) {
	for _, c := range cs.CPU {
		cpu := int(c.LogicalProcessorIndex)
		on := (int(c.EfficiencyClass) == maxEffClass()) == performance
		if on {
			*bits = Set(*bits, CPUBits[cpu])
		} else {
			*bits = Clear(*bits, CPUBits[cpu])
		}
		checkboxlist.List[cpu].SetChecked(on)
	}
}

// maxEffClass is the highest efficiency class (P-cores). Some CPUs have more than two classes (LP E-cores).
func maxEffClass() int {
	var highest byte
	for _, c := range cs.CPU {
		highest = max(highest, c.EfficiencyClass)
	}
	return int(highest)
}

// classes returns the existing efficiency classes in descending order; they are not necessarily contiguous from 0.
func (item *EffFields) classes() []int {
	return slices.SortedFunc(maps.Keys(item.Nums), func(a, b int) int { return b - a })
}

func (checkboxlist *CheckBoxList) LastLevelCacheName(llcCount int) string {
	var sizeSuffix string
	if size := GetL3CacheSizeForCCD(llcCount); size != "" {
		sizeSuffix = fmt.Sprintf(" (%s L3)", size)
	}
	if isAMD() {
		return fmt.Sprintf("CCD %d%s", llcCount, sizeSuffix)
	}
	return fmt.Sprintf("LLC %d%s", llcCount, sizeSuffix)
}

func (checkboxlist *CheckBoxList) LastLevelCacheButtonName(llcCount int) string {
	if isAMD() {
		return fmt.Sprintf("CCD %d", llcCount)
	}
	return fmt.Sprintf("LLC %d", llcCount)
}

func (checkboxlist *CheckBoxList) LastLevelCacheButtonToolTip(llcCount int) string {
	name := "CCD"
	if !isAMD() {
		name = "LLC"
	}
	if size := GetL3CacheSizeForCCD(llcCount); size != "" {
		return fmt.Sprintf(T("Assign affinity to processors sharing this cache complex (%s %d, %s L3)."), name, llcCount, size)
	}
	return fmt.Sprintf(T("Assign affinity to processors sharing this cache complex (%s %d)."), name, llcCount)
}

func (checkboxlist *CheckBoxList) LLC(bits *Bits, idx int) {
	for _, numa := range cs.CoreLayout.Numa {
		ccdIdx := 0
		for _, ccd := range numa.Ccd {
			if ccd.Eff.isNil() {
				continue
			}
			for _, i := range ccd.Eff.classes() {
				if cores, ok := ccd.Eff.Nums[i]; ok {
					for _, CoreValue := range cores {
						for _, ThreadIdx := range CoreValue {
							if ccdIdx == idx {
								checkboxlist.List[ThreadIdx].SetChecked(true)
								*bits = Set(CPUBits[ThreadIdx], *bits)
							} else if Has(CPUBits[ThreadIdx], *bits) {
								checkboxlist.List[ThreadIdx].SetChecked(false)
								*bits = Toggle(CPUBits[ThreadIdx], *bits)
							}
						}
					}
				}
			}
			ccdIdx += 1
		}
	}
}

// https://learn.microsoft.com/en-us/windows-hardware/drivers/kernel/enabling-message-signaled-interrupts-in-the-registry
func hasMsiX(b Bits) float64 {
	if Has(b, Bits(4)) {
		return 2048 // MSIX
	}
	return 16 // MSI
}

func interruptType(b Bits) string {
	if b == ZeroBit {
		return ""
	}
	var types []string
	for bit, name := range InterruptTypeMap {
		if Has(b, bit) {
			types = append(types, name)
		}
	}
	sort.Strings(types)
	return strings.Join(types, ", ")
}

func CalculateMargins(value int) Margins {
	if cs.MaxThreadsPerCore == value {
		return Margins{
			Left:   9,
			Top:    9,
			Right:  9,
			Bottom: 9,
		}
	}
	part := (11.75 * float64(cs.MaxThreadsPerCore) / float64(value))
	return Margins{
		Left:   9,
		Top:    int(math.Floor(part)),
		Right:  9,
		Bottom: int(math.Ceil(part)),
	}
}

func FindCommonValue[T comparable](devices []Device, defaultValue T, selector func(*Device) T) T {
	if len(devices) == 0 {
		return defaultValue
	}

	firstValue := selector(&devices[0])
	for i := 1; i < len(devices); i++ {
		if selector(&devices[i]) != firstValue {
			return defaultValue
		}
	}

	return firstValue
}

func getLatencyColor(lat, minLat, maxLat float64) walk.Color {
	if lat < 16.0 {
		// SMT / Hyperthreading sibling on same physical core
		return walk.RGB(220, 225, 255)
	}

	if maxLat <= minLat {
		return walk.RGB(190, 240, 190)
	}
	t := (lat - minLat) / (maxLat - minLat)
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}

	var r, g, b byte
	if t <= 0.5 {
		f := t / 0.5
		r = byte(185.0 + 70.0*f)
		g = byte(240.0 + 10.0*f)
		b = byte(185.0 - 15.0*f)
	} else {
		f := (t - 0.5) / 0.5
		r = 255
		g = byte(250.0 - 70.0*f)
		b = byte(170.0 + 15.0*f)
	}
	return walk.RGB(r, g, b)
}

func (c *CheckBoxList) updateLatencyHover(refCore int) {
	if c.LatencyMatrix == nil || refCore < 0 || refCore >= c.LatencyMatrix.NumCores {
		return
	}
	c.ActiveRefCore = refCore
	minLat := c.LatencyMatrix.MinCross
	maxLat := c.LatencyMatrix.Max

	for i := 0; i < len(c.List) && i < c.LatencyMatrix.NumCores; i++ {
		cb := c.List[i]
		if cb == nil {
			continue
		}

		var color walk.Color
		if i == refCore {
			cb.SetText(fmt.Sprintf("Thread %d [Ref]", i))
			color = walk.RGB(200, 230, 255) // Soft Blue for Ref
		} else {
			lat := c.LatencyMatrix.Matrix[refCore][i]
			cb.SetText(fmt.Sprintf("Thread %d (%.1fns)", i, lat))
			color = getLatencyColor(lat, minLat, maxLat)
		}

		brush, err := walk.NewSolidColorBrush(color)
		if err == nil {
			cb.SetBackground(brush)
		}
	}
}

func (checkboxlist *CheckBoxList) measureLatency(dlg *walk.Dialog) {
	if checkboxlist.BtnMeasureLatency == nil || checkboxlist.IsMeasuring {
		return
	}
	checkboxlist.IsMeasuring = true
	checkboxlist.BtnMeasureLatency.SetEnabled(false)
	checkboxlist.BtnMeasureLatency.SetText(T("Measuring..."))

	numCores := len(cs.CPU)
	go func() {
		matrix, err := MeasureCoreLatency(numCores, func(done, total int) {
			dlg.Synchronize(func() {
				if checkboxlist.BtnMeasureLatency != nil {
					checkboxlist.BtnMeasureLatency.SetText(fmt.Sprintf(T("Measuring %d%%"), (done*100)/total))
				}
			})
		})

		dlg.Synchronize(func() {
			checkboxlist.IsMeasuring = false
			if checkboxlist.BtnMeasureLatency != nil {
				checkboxlist.BtnMeasureLatency.SetText(T("Measure Latency"))
				checkboxlist.BtnMeasureLatency.SetEnabled(true)
			}
			if err != nil {
				walk.MsgBox(dlg, T("Latency Benchmark Error"), err.Error(), walk.MsgBoxIconError)
				return
			}
			checkboxlist.LatencyMatrix = matrix
			checkboxlist.ActiveRefCore = -1
			checkboxlist.updateLatencyHover(0)
		})
	}()
}
