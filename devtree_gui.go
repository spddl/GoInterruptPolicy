package main

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/tailscale/walk"
	"github.com/tailscale/win"
	"golang.org/x/sys/windows/registry"
)

// GUI part of the tree views (View menu): switching, rebuilding while keeping the selection,
// context menu and the saved view.

// settingsKeyPath is the registry key that also holds the window position.
var settingsKeyPath = `SOFTWARE\spddl\GoInterruptPolicy`

var viewModeNames = [...]string{viewList: "list", viewConnection: "connection", viewType: "type", viewDriver: "driver"}

func viewModeName(m viewMode) string {
	if int(m) >= 0 && int(m) < len(viewModeNames) {
		return viewModeNames[m]
	}
	return viewModeNames[viewList]
}

// parseViewMode only accepts valid names; anything else (including empty) yields the list view.
func parseViewMode(s string) viewMode {
	for m, name := range viewModeNames {
		if name == s {
			return viewMode(m)
		}
	}
	return viewList
}

// ReadLastView reads the last used view from the registry (list view if nothing is stored).
func ReadLastView() viewMode {
	k, err := registry.OpenKey(registry.CURRENT_USER, settingsKeyPath, registry.QUERY_VALUE)
	if err != nil {
		return viewList
	}
	defer k.Close()

	s, _, err := k.GetStringValue("LastView")
	if err != nil {
		return viewList
	}
	return parseViewMode(s)
}

// SaveLastView stores the selected view next to the window position.
func SaveLastView(m viewMode) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, settingsKeyPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue("LastView", viewModeName(m))
}

// treeViewState remembers per view what was expanded and selected, so that a rebuild
// (search, policy change, F5) does not lose the user's place.
type treeViewState struct {
	expanded map[string]bool
	selected string
}

// nodeKey identifies a node across rebuilds.
func nodeKey(n *TreeNode) string {
	if n.group {
		return "g:" + strings.ToLower(n.info.Name)
	}
	return "d:" + strconv.FormatUint(uint64(n.info.DevInst), 10)
}

func findNodeByKey(nodes []*TreeNode, key string) *TreeNode {
	for _, n := range nodes {
		if nodeKey(n) == key {
			return n
		}
		if f := findNodeByKey(n.children, key); f != nil {
			return f
		}
	}
	return nil
}

// setView switches the view ("View" menu): table, tree by connection, or groups by type/driver.
func (mw *MyMainWindow) setView(mode viewMode) {
	mw.view = mode
	mw.treeActive = mode != viewList
	for i, act := range mw.actView {
		if act != nil {
			act.SetChecked(viewMode(i) == mode)
		}
	}
	mw.listSplitter.SetVisible(!mw.treeActive)
	mw.treeSplitter.SetVisible(mw.treeActive)
	mw.cbOnlyConnected.SetVisible(!mw.treeActive)
	mw.cbOnlyConfig.SetVisible(mw.treeActive)
	mw.applyFilter()
	if mw.treeActive {
		mw.treeView.SetFocus()
	} else {
		mw.tv.SetFocus()
	}
	if err := SaveLastView(mode); err != nil {
		log.Println(err)
	}
}

// captureTreeState records the expanded nodes and the selection of the current tree.
func (mw *MyMainWindow) captureTreeState() {
	if mw.treeModel == nil {
		return
	}
	st := &treeViewState{expanded: map[string]bool{}}
	var visit func(nodes []*TreeNode)
	visit = func(nodes []*TreeNode) {
		for _, n := range nodes {
			if len(n.children) > 0 && mw.treeView.Expanded(n) {
				st.expanded[nodeKey(n)] = true
			}
			visit(n.children)
		}
	}
	visit(mw.treeModel.roots)
	if cur, ok := mw.treeView.CurrentItem().(*TreeNode); ok && cur != nil {
		st.selected = nodeKey(cur)
	}
	mw.treeStates[mw.treeModelView] = st
}

// rebuildTree rebuilds the device tree from the search text and filter and restores
// the expanded nodes and the selection.
func (mw *MyMainWindow) rebuildTree() {
	if mw.treeInfos == nil {
		mw.treeInfos = collectDevNodeInfos()
	}
	mw.captureTreeState()

	known := make(map[uint32]bool, len(mw.allDevices))
	for i := range mw.allDevices {
		known[mw.allDevices[i].Idata.DevInst] = mw.allDevices[i].IsDisabled
	}

	text := strings.ToLower(mw.lineEditSearch.Text())
	var match func(*devNodeInfo) bool
	if text != "" {
		match = func(n *devNodeInfo) bool {
			return strings.Contains(strings.ToLower(n.Name), text) ||
				strings.Contains(strings.ToLower(n.Class), text) ||
				strings.Contains(strings.ToLower(n.DeviceID), text)
		}
	}

	model := &DevTreeModel{roots: buildDevTree(mw.treeInfos, known, mw.view, mw.cbOnlyConfig.Checked(), match)}
	dpi := mw.currentDPI()
	var attachIcons func(nodes []*TreeNode)
	attachIcons = func(nodes []*TreeNode) {
		for _, n := range nodes {
			var ico *walk.Icon
			var loaded bool
			inst := n.info.DevInst
			n.icon = func() *walk.Icon {
				if !loaded {
					loaded = true
					if h, err := GetIconForDevInst(handle, inst); err == nil {
						ico = getDeviceIcon(h, dpi)
					}
					if ico == nil {
						ico = walk.IconApplication()
					}
				}
				return ico
			}
			attachIcons(n.children)
		}
	}
	attachIcons(model.roots)

	st := mw.treeStates[mw.view]
	mw.treeRebuilding = true // selection changes during the rebuild do not trigger a details update
	defer func() {
		mw.treeRebuilding = false
		mw.updateTreeDetails()
	}()

	if err := mw.treeView.SetModel(model); err != nil {
		log.Println(err)
		return
	}
	mw.treeModel, mw.treeModelView = model, mw.view

	filtering := mw.cbOnlyConfig.Checked() || text != ""
	switch {
	case filtering && mw.view == viewConnection:
		expandAll(mw.treeView, model.roots) // a filtered tree is small: show everything
	case st == nil:
		for _, r := range model.roots { // first build: expand the top level
			_ = mw.treeView.SetExpanded(r, true)
		}
	default:
		var restore func(nodes []*TreeNode)
		restore = func(nodes []*TreeNode) {
			for _, n := range nodes {
				if len(n.children) > 0 && st.expanded[nodeKey(n)] {
					_ = mw.treeView.SetExpanded(n, true)
				}
				restore(n.children)
			}
		}
		restore(model.roots)
	}

	var sel *TreeNode
	if st != nil {
		sel = findNodeByKey(model.roots, st.selected)
	}
	if sel == nil && len(model.roots) > 0 {
		sel = model.roots[0]
	}
	if sel != nil {
		_ = mw.treeView.SetCurrentItem(sel)
	}
	mw.sbi.SetText(fmt.Sprintf(T("%d Devices"), len(mw.allDevices)))
}

func expandAll(tv *walk.TreeView, nodes []*TreeNode) {
	for _, n := range nodes {
		if len(n.children) > 0 {
			_ = tv.SetExpanded(n, true)
			expandAll(tv, n.children)
		}
	}
}

// treeDevice returns the node and, if configurable, the corresponding device.
func (mw *MyMainWindow) treeDevice() (*TreeNode, *Device) {
	node, _ := mw.treeView.CurrentItem().(*TreeNode)
	if node == nil {
		return nil, nil
	}
	for i := range mw.allDevices {
		if mw.allDevices[i].Idata.DevInst == node.info.DevInst {
			return node, &mw.allDevices[i]
		}
	}
	return node, nil
}

func (mw *MyMainWindow) updateTreeDetails() {
	if mw.treeRebuilding {
		return
	}
	node, dev := mw.treeDevice()
	mw.updateTreeActions(node, dev)
	if node == nil {
		mw.treeDetails.SetText("")
		mw.btnTreePolicy.SetEnabled(false)
		return
	}
	var props []nodeProp
	if !node.group {
		props = loadNodeProps(node.info.DevInst)
	}
	mw.treeDetails.SetText(describeNode(node, dev, props))
	mw.btnTreePolicy.SetEnabled(dev != nil)
}

// updateTreeActions sets availability and labels of the context menu entries for the selected node.
func (mw *MyMainWindow) updateTreeActions(node *TreeNode, dev *Device) {
	isDevice := node != nil && !node.group
	mw.actTreePolicy.SetEnabled(dev != nil)
	mw.actTreeExport.SetEnabled(dev != nil)
	mw.actTreeProps.SetEnabled(isDevice && node.info.DeviceID != "")
	mw.actTreeRegistry.SetEnabled(isDevice)
	mw.actTreeCopy.SetEnabled(isDevice && node.info.DeviceID != "")

	if !isDevice || node.parent == nil {
		// Groups and the root node ("PC") cannot be disabled.
		mw.actTreeToggle.SetText(T("&Disable device"))
		mw.actTreeToggle.SetEnabled(false)
		return
	}
	canDisable, isDisabled := QueryDevNodeState(node.info.DevInst)
	if isDisabled {
		mw.actTreeToggle.SetText(T("&Enable device"))
		mw.actTreeToggle.SetEnabled(true)
	} else {
		mw.actTreeToggle.SetText(T("&Disable device"))
		mw.actTreeToggle.SetEnabled(canDisable)
	}
}

func (mw *MyMainWindow) editTreeDevice() {
	if _, dev := mw.treeDevice(); dev != nil {
		c := *dev
		mw.runPolicyDialog([]*Device{&c})
	}
}

// selectTreeItemAt selects the entry under the mouse pointer so that the context menu acts on it.
func (mw *MyMainWindow) selectTreeItemAt(x, y int, button walk.MouseButton) {
	if button != walk.RightButton {
		return
	}
	if item := mw.treeView.ItemAt(x, y); item != nil {
		_ = mw.treeView.SetCurrentItem(item)
	}
}

func (mw *MyMainWindow) toggleTreeDeviceState() {
	node, dev := mw.treeDevice()
	if node == nil || node.group {
		return
	}
	if dev != nil {
		mw.toggleDeviceState(dev) // device with an interrupt: same procedure as in the list
		return
	}
	canDisable, isDisabled := QueryDevNodeState(node.info.DevInst)
	if mw.switchDeviceState(node.info.Name, node.info.DeviceID, isDisabled, canDisable, nil) {
		mw.refreshDevices() // re-read states and interrupt resources
	}
}

func (mw *MyMainWindow) showTreeDeviceProperties() {
	if node, _ := mw.treeDevice(); node != nil && node.info.DeviceID != "" {
		go showDeviceProperties(win.HWND(0), node.info.DeviceID)
	}
}

func (mw *MyMainWindow) openTreeDeviceRegistry() {
	node, _ := mw.treeDevice()
	if node == nil || node.group {
		return
	}
	k, err := OpenDevInstRegistry(handle, node.info.DevInst)
	if err != nil {
		walk.MsgBox(mw.Form(), T("Registry Error"), err.Error(), walk.MsgBoxIconError)
		return
	}
	defer k.Close()
	OpenRegistry(mw.Form(), k)
}

func (mw *MyMainWindow) exportTreeDeviceRegistry() {
	if _, dev := mw.treeDevice(); dev != nil {
		exportRegFile(mw.Form(), []Device{*dev}, nil)
	}
}

func (mw *MyMainWindow) copyTreeDevicePath() {
	if node, _ := mw.treeDevice(); node != nil && node.info.DeviceID != "" {
		_ = walk.Clipboard().SetText(node.info.DeviceID)
	}
}

// switchDeviceState enables or disables a device via its instance ID, with confirmation and messages.
// afterChange runs after switching and before the success message. Returns true if the state was changed.
func (mw *MyMainWindow) switchDeviceState(name, deviceID string, isDisabled, canDisable bool, afterChange func()) bool {
	if deviceID == "" {
		walk.MsgBox(mw.Form(), T("Error"), T("Device ID is missing."), walk.MsgBoxIconError)
		return false
	}

	enable := isDisabled
	errTitle := T("Enable Device Error")
	doneText := T("Device '%s' successfully enabled.")
	if !enable {
		if !canDisable {
			walk.MsgBox(mw.Form(), T("Notice"), T("This device cannot be disabled (it is marked as non-disableable by the system)."), walk.MsgBoxIconWarning)
			return false
		}
		if walk.MsgBox(mw.Form(), T("Disable Device"), fmt.Sprintf(T("Disabling this device will cause it to stop functioning.\n\nAre you sure you want to disable:\n%s\n(%s)?"), name, deviceID), walk.MsgBoxYesNo|walk.MsgBoxIconWarning) != win.IDYES {
			return false
		}
		errTitle = T("Disable Device Error")
		doneText = T("Device '%s' successfully disabled.")
	}

	if err := ChangeDeviceStateByID(deviceID, enable); err != nil {
		if !strings.Contains(err.Error(), "reboot") {
			walk.MsgBox(mw.Form(), errTitle, err.Error(), walk.MsgBoxIconError)
			return false
		}
		mw.needReboot = true
		mw.updateRebootStatus()
		walk.MsgBox(mw.Form(), T("Notice"), err.Error(), walk.MsgBoxIconWarning)
	}
	time.Sleep(250 * time.Millisecond)
	if afterChange != nil {
		afterChange()
	}
	walk.MsgBox(mw.Form(), T("Notice"), fmt.Sprintf(doneText, name), walk.MsgBoxIconInformation)
	return true
}
