package main

import (
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestViewModeNamesRoundTrip(t *testing.T) {
	for _, m := range []viewMode{viewList, viewConnection, viewType, viewDriver} {
		if got := parseViewMode(viewModeName(m)); got != m {
			t.Errorf("round trip of %d gave %d", m, got)
		}
	}
	for _, bad := range []string{"", "tree", "LIST ", "99"} {
		if got := parseViewMode(bad); got != viewList {
			t.Errorf("parseViewMode(%q) = %d, want list", bad, got)
		}
	}
	if viewModeName(viewMode(42)) != "list" {
		t.Error("out-of-range mode must map to list")
	}
}

func TestLastViewPersistence(t *testing.T) {
	old := settingsKeyPath
	settingsKeyPath = `SOFTWARE\spddl\GoInterruptPolicyTest`
	defer func() {
		settingsKeyPath = old
		_ = registry.DeleteKey(registry.CURRENT_USER, `SOFTWARE\spddl\GoInterruptPolicyTest`)
	}()

	if got := ReadLastView(); got != viewList {
		t.Errorf("nothing stored: got %d, want list", got)
	}
	for _, m := range []viewMode{viewType, viewDriver, viewConnection, viewList} {
		if err := SaveLastView(m); err != nil {
			t.Fatal(err)
		}
		if got := ReadLastView(); got != m {
			t.Errorf("stored %d, read %d", m, got)
		}
	}
}

func TestNodeKeyAndFind(t *testing.T) {
	roots := buildDevTree(testInfos(), map[uint32]bool{3: false}, viewConnection, false, nil)
	gpu := roots[0].children[0].children[0]
	if k := nodeKey(gpu); k != "d:3" {
		t.Errorf("key = %q", k)
	}
	if got := findNodeByKey(roots, "d:3"); got != gpu {
		t.Errorf("find by key returned %+v", got)
	}
	if findNodeByKey(roots, "d:999") != nil {
		t.Error("unknown key must not be found")
	}

	// After a rebuild (new node objects) the same key finds the new node.
	rebuilt := buildDevTree(testInfos(), map[uint32]bool{3: false}, viewConnection, false, nil)
	if got := findNodeByKey(rebuilt, nodeKey(gpu)); got == nil || got == gpu {
		t.Errorf("selection must map to the new node object, got %+v", got)
	}

	groups := buildDevTree(testInfos(), nil, viewType, false, nil)
	if g := findNodeByKey(groups, "g:display"); g == nil || !g.group {
		t.Errorf("group key not found: %+v", g)
	}
}
