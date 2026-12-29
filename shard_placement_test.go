package atomos

import (
	"fmt"
	"testing"
)

func TestManagedWeightedPlacement(t *testing.T) {
	node := func(name string, w uint32) PlacementNode {
		return PlacementNode{Node: name, Weight: w, Labels: map[string]string{"zone": "east"}, Ready: true, Elements: []string{"account"}}
	}
	a, b, c := node("one", 1), node("two", 3), node("three", 1)
	rule := PlacementRule{RequiredLabels: map[string]string{"zone": "east"}}
	wins := 0
	for s := uint32(0); s < 4096; s++ {
		first, e := RendezvousNode(s, "account", []PlacementNode{a, b}, rule)
		if e != nil {
			t.Fatal(e)
		}
		second, _ := RendezvousNode(s, "account", []PlacementNode{b, a}, rule)
		if first != second {
			t.Fatal("order changed placement")
		}
		added, _ := RendezvousNode(s, "account", []PlacementNode{c, b, a}, rule)
		if added != "three" && added != first {
			t.Fatal("unrelated shard moved")
		}
		if first == "two" {
			wins++
		}
	}
	if wins < 2920 || wins > 3240 {
		t.Fatal("unexpected weighted distribution", wins)
	}
	for i := 0; i < 5; i++ {
		bad := node(fmt.Sprint(i), 100)
		switch i {
		case 0:
			bad.Ready = false
		case 1:
			bad.Capacity = 1
			bad.Used = 1
		case 2:
			bad.Labels = nil
		case 3:
			bad.Elements = nil
		case 4:
			rule.PinnedNode = "one"
		}
		if _, e := RendezvousNode(0, "account", []PlacementNode{bad}, rule); e == nil {
			t.Fatal("admitted ineligible candidate", i)
		}
	}
}
