package main

import "testing"

func testInfos() []devNodeInfo {
	return []devNodeInfo{
		{DevInst: 1, Parent: 0, Name: "PC"},
		{DevInst: 2, Parent: 1, Name: "PCI Bus"},
		{DevInst: 3, Parent: 2, Name: "GPU", Class: "Display", Service: "gpudrv", HasIRQ: true},
		{DevInst: 4, Parent: 3, Name: "Monitor", Class: "Monitor"},
		{DevInst: 5, Parent: 2, Name: "Bridge", HasIRQ: true},
		{DevInst: 6, Parent: 1, Name: "ACPI"},
	}
}

func TestBuildDevTreeStates(t *testing.T) {
	roots := buildDevTree(testInfos(), map[uint32]bool{3: false}, viewConnection, false, nil)
	if len(roots) != 1 || roots[0].info.Name != "PC" {
		t.Fatalf("unexpected roots: %v", roots)
	}
	bus := roots[0].children[0]
	gpu, bridge := bus.children[0], bus.children[1]
	if gpu.state != stateConfigurable || bridge.state != stateExcluded ||
		gpu.children[0].state != stateNoInterrupt || bus.state != stateNoInterrupt {
		t.Errorf("states: gpu=%v bridge=%v monitor=%v bus=%v", gpu.state, bridge.state, gpu.children[0].state, bus.state)
	}
	if roots[0].sub != 1 || bus.sub != 1 {
		t.Errorf("sub counts: root=%d bus=%d", roots[0].sub, bus.sub)
	}
}

func TestBuildDevTreeDisabled(t *testing.T) {
	roots := buildDevTree(testInfos(), map[uint32]bool{3: true}, viewConnection, false, nil)
	gpu := roots[0].children[0].children[0]
	if gpu.state != stateDisabled || !gpu.configurable() {
		t.Errorf("state=%v", gpu.state)
	}
}

func TestBuildDevTreeOnlyConfigurable(t *testing.T) {
	roots := buildDevTree(testInfos(), map[uint32]bool{3: false}, viewConnection, true, nil)
	if len(roots) != 1 || len(roots[0].children) != 1 {
		t.Fatalf("ACPI branch should be pruned: %+v", roots[0].children)
	}
	bus := roots[0].children[0]
	if len(bus.children) != 1 || bus.children[0].info.Name != "GPU" {
		t.Errorf("only GPU should remain below bus")
	}
}

func TestBuildDevTreeSearchKeepsAncestors(t *testing.T) {
	match := func(n *devNodeInfo) bool { return n.Name == "Monitor" }
	roots := buildDevTree(testInfos(), nil, viewConnection, false, match)
	if len(roots) != 1 {
		t.Fatalf("roots=%d", len(roots))
	}
	n := roots[0]
	for _, want := range []string{"PCI Bus", "GPU", "Monitor"} {
		if len(n.children) != 1 || n.children[0].info.Name != want {
			t.Fatalf("expected %q in chain, got %+v", want, n.children)
		}
		n = n.children[0]
	}
}

func TestCollectDevNodeInfosLive(t *testing.T) {
	infos := collectDevNodeInfos()
	if len(infos) < 10 {
		t.Skipf("only %d devices", len(infos))
	}
	if infos[0].Parent != 0 {
		t.Errorf("first node must be root")
	}
}

func TestBuildDevTreeGroups(t *testing.T) {
	known := map[uint32]bool{3: false}
	roots := buildDevTree(testInfos(), known, viewType, false, nil)
	var names []string
	for _, g := range roots {
		if !g.group {
			t.Fatalf("%s is not a group", g.info.Name)
		}
		names = append(names, g.info.Name)
	}
	if len(roots) != 3 || names[0] != "(unknown class)" || names[1] != "Display" || names[2] != "Monitor" {
		t.Errorf("groups by type: %v", names)
	}
	if roots[1].sub != 1 || len(roots[1].children) != 1 || roots[1].children[0].parent != roots[1] {
		t.Errorf("Display group wrong: %+v", roots[1])
	}

	roots = buildDevTree(testInfos(), known, viewDriver, true, nil)
	if len(roots) != 1 || roots[0].info.Name != "gpudrv" {
		t.Errorf("only configurable by driver: %+v", roots)
	}
}
