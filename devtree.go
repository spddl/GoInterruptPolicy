package main

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"unsafe"

	"github.com/tailscale/walk"
	"golang.org/x/sys/windows"
)

var (
	procCMLocateDevNode            = cfgmgr32.NewProc("CM_Locate_DevNodeW")
	procSetupDiGetClassDescription = modSetupapi.NewProc("SetupDiGetClassDescriptionW")

	classDescCache   = map[string]string{}
	classDescCacheMu sync.Mutex
)

// classDescription returns the localized description of a device class (e.g. "Network adapters" instead of "Net"),
// as shown by Device Manager. Empty if Windows does not know one.
func classDescription(classGUID string) string {
	if classGUID == "" {
		return ""
	}
	classDescCacheMu.Lock()
	defer classDescCacheMu.Unlock()
	if d, ok := classDescCache[classGUID]; ok {
		return d
	}
	var desc string
	if guid, err := windows.GUIDFromString(classGUID); err == nil {
		buf := make([]uint16, 256)
		var required uint32
		if r, _, _ := procSetupDiGetClassDescription.Call(uintptr(unsafe.Pointer(&guid)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&required))); r != 0 {
			desc = windows.UTF16ToString(buf)
		}
	}
	classDescCache[classGUID] = desc
	return desc
}

// policyState describes whether a node of the device tree can be given an interrupt policy.
type policyState int

const (
	stateNoInterrupt policyState = iota // no interrupt resource of its own
	stateExcluded                       // has an interrupt but is not offered (e.g. generic PCI device without a description)
	stateDisabled                       // configurable, but the device is disabled
	stateConfigurable
)

func (s policyState) marker() string {
	switch s {
	case stateConfigurable:
		return "●"
	case stateDisabled:
		return "◌"
	case stateExcluded:
		return "◐"
	}
	return "○"
}

func (s policyState) label() string {
	switch s {
	case stateConfigurable:
		return T("Interrupt policy can be configured")
	case stateDisabled:
		return T("Configurable, but the device is disabled")
	case stateExcluded:
		return T("Has an interrupt, but is not offered for configuration")
	}
	return T("No interrupt policy possible")
}

// devNodeInfo is a device from the Windows device list, whether or not it has an interrupt.
type devNodeInfo struct {
	DevInst   uint32
	Parent    uint32
	Name      string
	Class     string
	ClassGUID string
	DeviceID  string
	Service   string
	HasIRQ    bool
}

// viewMode is the selected view ("View" menu).
type viewMode int

const (
	viewList       viewMode = iota // table of devices with an interrupt
	viewConnection                 // tree by connection (device hierarchy)
	viewType                       // grouped by device class
	viewDriver                     // grouped by driver service
)

// TreeNode is a node of the device tree and implements walk.TreeItem.
type TreeNode struct {
	info     devNodeInfo
	state    policyState
	group    bool // pure group node (type/driver), not a device
	sub      int  // number of configurable devices below this node
	parent   *TreeNode
	children []*TreeNode
	icon     func() *walk.Icon
}

func (n *TreeNode) Text() string {
	var b strings.Builder
	if !n.group {
		b.WriteString(n.state.marker())
		b.WriteByte(' ')
	}
	b.WriteString(n.info.Name)
	if n.sub > 0 {
		fmt.Fprintf(&b, "  [%d]", n.sub)
	}
	return b.String()
}

func (n *TreeNode) Parent() walk.TreeItem {
	if n.parent == nil {
		return nil
	}
	return n.parent
}

func (n *TreeNode) ChildCount() int { return len(n.children) }

func (n *TreeNode) ChildAt(i int) walk.TreeItem { return n.children[i] }

func (n *TreeNode) HasChild() bool { return len(n.children) > 0 }

func (n *TreeNode) Image() any {
	if n.icon != nil {
		if ico := n.icon(); ico != nil {
			return ico
		}
	}
	return nil
}

func (n *TreeNode) configurable() bool {
	return !n.group && (n.state == stateConfigurable || n.state == stateDisabled)
}

type DevTreeModel struct {
	walk.TreeModelBase
	roots []*TreeNode
}

func (m *DevTreeModel) RootCount() int { return len(m.roots) }

func (m *DevTreeModel) RootAt(i int) walk.TreeItem { return m.roots[i] }

// buildDevTree builds the tree from the flat list. known contains the devices the application can
// configure (value true = disabled). With onlyConfigurable only configurable devices and branches
// containing them remain; match (optional) filters by search text, ancestors are kept.
// mode selects between the device hierarchy (viewConnection) and groups by class/driver.
func buildDevTree(infos []devNodeInfo, known map[uint32]bool, mode viewMode, onlyConfigurable bool, match func(*devNodeInfo) bool) []*TreeNode {
	nodes := make(map[uint32]*TreeNode, len(infos))
	order := make([]*TreeNode, 0, len(infos))
	for _, info := range infos {
		n := &TreeNode{info: info}
		if disabled, ok := known[info.DevInst]; ok {
			n.state = stateConfigurable
			if disabled {
				n.state = stateDisabled
			}
		} else if info.HasIRQ {
			n.state = stateExcluded
		}
		nodes[info.DevInst] = n
		order = append(order, n)
	}

	keepLeaf := func(n *TreeNode) bool {
		if onlyConfigurable && !n.configurable() {
			return false
		}
		return match == nil || match(&n.info)
	}

	if mode == viewType || mode == viewDriver {
		return groupDevTree(order, mode, keepLeaf)
	}

	var roots []*TreeNode
	for _, n := range order {
		if p, ok := nodes[n.info.Parent]; ok && n.info.Parent != n.info.DevInst {
			n.parent = p
			p.children = append(p.children, n)
		} else {
			roots = append(roots, n)
		}
	}

	var prune func(n *TreeNode) bool
	prune = func(n *TreeNode) bool {
		kept := n.children[:0]
		for _, c := range n.children {
			if prune(c) {
				kept = append(kept, c)
				n.sub += c.sub
				if c.configurable() {
					n.sub++
				}
			}
		}
		n.children = kept

		return len(kept) > 0 || keepLeaf(n)
	}

	kept := roots[:0]
	for _, r := range roots {
		if prune(r) {
			kept = append(kept, r)
		}
	}
	return kept
}

// groupDevTree sorts the devices into flat groups (class or driver service).
func groupDevTree(order []*TreeNode, mode viewMode, keep func(*TreeNode) bool) []*TreeNode {
	groups := map[string]*TreeNode{}
	var roots []*TreeNode
	for _, n := range order {
		if n.info.Parent == 0 || !keep(n) {
			continue // the root node ("PC") is not a device class
		}
		key := n.info.Class
		if mode == viewDriver {
			key = n.info.Service
		} else if desc := classDescription(n.info.ClassGUID); desc != "" {
			key = desc // localized name as in Device Manager
		}
		if key == "" {
			if mode == viewDriver {
				key = T("(no driver service)")
			} else {
				key = T("(unknown class)")
			}
		}
		g, ok := groups[strings.ToLower(key)]
		if !ok {
			g = &TreeNode{group: true, info: devNodeInfo{Name: key}}
			groups[strings.ToLower(key)] = g
			roots = append(roots, g)
		}
		n.parent = g
		g.children = append(g.children, n)
		if n.configurable() {
			g.sub++
		}
	}

	byName := func(list []*TreeNode) {
		sort.SliceStable(list, func(i, j int) bool {
			return strings.ToLower(list[i].info.Name) < strings.ToLower(list[j].info.Name)
		})
	}
	byName(roots)
	for _, g := range roots {
		byName(g.children)
	}
	return roots
}

// collectDevNodeInfos reads the complete device tree (present devices only) starting at the root.
func collectDevNodeInfos() []devNodeInfo {
	var root uint32
	if ret, _, _ := procCMLocateDevNode.Call(uintptr(unsafe.Pointer(&root)), 0, 0); ret != 0 {
		return nil
	}

	var infos []devNodeInfo
	var visit func(inst, parent uint32)
	visit = func(inst, parent uint32) {
		for {
			infos = append(infos, newDevNodeInfo(inst, parent))
			if child, err := GetChild(inst); err == nil {
				visit(child, inst)
			}
			next, err := GetSibling(inst)
			if err != nil {
				return
			}
			inst = next
		}
	}

	rootInfo := newDevNodeInfo(root, 0)
	if host, err := os.Hostname(); err == nil {
		rootInfo.Name = host
	}
	infos = append(infos, rootInfo)
	if child, err := GetChild(root); err == nil {
		visit(child, root)
	}
	return infos
}

func newDevNodeInfo(inst, parent uint32) devNodeInfo {
	info := devNodeInfo{DevInst: inst, Parent: parent}
	info.DeviceID, _ = GetDeviceID(inst)
	info.Class, _ = GetDevInstProperty(inst, CM_DRP_CLASS)
	info.ClassGUID, _ = GetDevInstProperty(inst, CM_DRP_CLASSGUID)
	for _, prop := range []uint32{CM_DRP_FRIENDLYNAME, CM_DRP_DEVICEDESC} {
		if v, err := GetDevInstProperty(inst, prop); err == nil && v != "" {
			info.Name = v
			break
		}
	}
	if info.Name == "" {
		info.Name = info.Class
	}
	if info.Name == "" {
		info.Name = info.DeviceID
	}
	info.Service, _ = GetDevInstProperty(inst, CM_DRP_SERVICE)
	info.HasIRQ, _, _ = DevNodeHasIRQ(inst)
	return info
}

// nodeProp is a labeled property of a device node for the details view.
type nodeProp struct{ Label, Value string }

// loadNodeProps reads the Windows properties of a device (even without an interrupt) for the details view.
// The labels are translated in describeNode.
func loadNodeProps(inst uint32) []nodeProp {
	var props []nodeProp
	detailLine := func(label, value string) {
		if value != "" {
			props = append(props, nodeProp{label, value})
		}
	}
	prop := func(p uint32) string {
		v, _ := GetDevInstProperty(inst, p)
		return v
	}

	detailLine("Description", prop(CM_DRP_DEVICEDESC))
	detailLine("Friendly Name", prop(CM_DRP_FRIENDLYNAME))
	detailLine("Manufacturer", prop(CM_DRP_MFG))
	detailLine("Class GUID", prop(CM_DRP_CLASSGUID))
	if ids, err := GetDevInstMultiString(inst, CM_DRP_HARDWAREID); err == nil {
		detailLine("Hardware ID", strings.Join(ids, "\r\n    "))
	}
	detailLine("Enumerator", prop(CM_DRP_ENUMERATOR_NAME))
	detailLine("Location", prop(CM_DRP_LOCATION_INFORMATION))
	detailLine("DevObj Name", prop(CM_DRP_PHYSICAL_DEVICE_OBJECT_NAME))
	if parent := GetParent(inst); parent != 0 {
		id, _ := GetDeviceID(parent)
		detailLine("Parent", id)
	}

	canDisable, isDisabled := QueryDevNodeState(inst)
	if isDisabled {
		detailLine("Status", T("disabled"))
	} else {
		detailLine("Status", T("enabled"))
	}
	if canDisable {
		detailLine("Can be disabled", T("yes"))
	} else {
		detailLine("Can be disabled", T("no"))
	}
	return props
}

// describeNode builds the details text for the right side of the tree views: everything known
// about the selected entry. props comes from loadNodeProps (nil for groups).
func describeNode(n *TreeNode, dev *Device, props []nodeProp) string {
	var b strings.Builder
	detailLine := func(label, value string) {
		if value != "" {
			fmt.Fprintf(&b, "%s:  %s\r\n", T(label), value)
		}
	}
	list := func(heading string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\r\n%s:\r\n", T(heading))
		for _, it := range items {
			fmt.Fprintf(&b, "  • %s\r\n", it)
		}
	}

	if n.group {
		fmt.Fprintf(&b, "%s\r\n\r\n", n.info.Name)
		fmt.Fprintf(&b, T("%d device(s) in this group, %d of them with a configurable interrupt policy.")+"\r\n", len(n.children), n.sub)
		members := make([]string, 0, len(n.children))
		for _, c := range n.children {
			members = append(members, c.state.marker()+" "+c.info.Name)
		}
		list("Devices", members)
		return b.String()
	}

	fmt.Fprintf(&b, "%s\r\n\r\n", n.state.label())
	switch n.state {
	case stateNoInterrupt:
		b.WriteString(T("This device has no interrupt resource of its own, so there is nothing to assign (MSI mode, affinity, priority). Only devices that are assigned an IRQ can receive a policy."))
		b.WriteString("\r\n")
	case stateExcluded:
		b.WriteString(T("The device has an interrupt resource, but it is a generic entry without a usable description and is therefore not offered in the device list."))
		b.WriteString("\r\n")
	}
	if n.sub > 0 {
		fmt.Fprintf(&b, "\r\n"+T("%d configurable device(s) below this entry.")+"\r\n", n.sub)
	}
	if dev != nil && dev.HasSharedIRQ {
		b.WriteString("\r\n⚠ ")
		b.WriteString(T("This device shares its IRQ with another device."))
		b.WriteString("\r\n")
	}

	b.WriteString("\r\n")
	detailLine("Name", n.info.Name)
	detailLine("Class", n.info.Class)
	detailLine("Driver service", n.info.Service)
	detailLine("Instance path", n.info.DeviceID)
	for _, p := range props {
		detailLine(p.Label, p.Value)
	}

	if dev != nil {
		b.WriteString("\r\n")
		detailLine("IRQ lanes", formatIRQLanes(dev.IRQLanes))
		detailLine("Interrupt type", interruptType(dev.InterruptTypeMap))
		switch dev.MsiSupported {
		case 0:
			detailLine("MSI mode", T("off"))
		case 1:
			detailLine("MSI mode", T("on"))
		default:
			detailLine("MSI mode", T("not available (the device does not support MSI)"))
		}
		if dev.MessageNumberLimit != 0 {
			detailLine("MSI Limit", fmt.Sprintf("%d", dev.MessageNumberLimit))
		}
		if dev.MaxMSILimit != 0 {
			detailLine("Max MSI Limit", fmt.Sprintf("%d", dev.MaxMSILimit))
		}
		detailLine("Device policy", devicePolicyName(dev.DevicePolicy))
		detailLine("Device Priority", devicePriorityName(dev.DevicePriority))
		detailLine("Specified Processor", formatCPUMask(dev.AssignmentSetOverride))

		attached := make([]string, 0, len(dev.Children))
		for _, ch := range dev.Children {
			name := ch.DisplayName
			if ch.Class != "" {
				name += " [" + ch.Class + "]"
			}
			attached = append(attached, name)
		}
		list("Connected devices", attached)
	}
	return b.String()
}
