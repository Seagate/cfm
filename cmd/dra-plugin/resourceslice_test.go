// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package draplugin

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestSanitizeDNSLabel(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"valid label", "my-appliance-001", "my-appliance-001"},
		{"with slashes", "appl-001/blade-001", "appl-001-blade-001"},
		{"with underscores", "my_appliance", "my-appliance"},
		{"with dots", "my.appliance.001", "my-appliance-001"},
		{"with uppercase", "My-Appliance-001", "my-appliance-001"},
		{"with spaces", "my appliance", "my-appliance"},
		{"trailing dash", "my-appliance-", "my-appliance"},
		{"empty string", "", ""},
		{"too long", "a-very-long-string-that-exceeds-the-sixty-three-character-limit-for-dns-labels", "a-very-long-string-that-exceeds-the-sixty-three-character-limit"},
		{"special chars", "appl@001#blade", "appl-001-blade"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeDNSLabel(tt.input)
			if got != tt.want {
				t.Errorf("sanitizeDNSLabel(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestNewResourceSliceManager(t *testing.T) {
	p, err := NewPlugin(PluginConfig{CFMServiceURL: "http://127.0.0.1:8080"})
	if err != nil {
		t.Fatalf("NewPlugin() error: %v", err)
	}

	mgr := NewResourceSliceManager(nil, p)
	if mgr == nil {
		t.Fatal("NewResourceSliceManager() returned nil")
	}
	if mgr.driverName != DriverName {
		t.Errorf("expected driverName %s, got %s", DriverName, mgr.driverName)
	}
}

func TestResourceSliceConstants(t *testing.T) {
	if DriverName != "cfm-dra-plugin.cxl.seagate.com" {
		t.Errorf("unexpected DriverName: %s", DriverName)
	}
	if ResourceSliceLabelType != "dra.cfm.seagate.com/type" {
		t.Errorf("unexpected ResourceSliceLabelType: %s", ResourceSliceLabelType)
	}
	if ResourceSliceTypeValue != "cxl-shared-memory" {
		t.Errorf("unexpected ResourceSliceTypeValue: %s", ResourceSliceTypeValue)
	}
	if NodeSelectorKey != "cxl.seagate.com/device" {
		t.Errorf("unexpected NodeSelectorKey: %s", NodeSelectorKey)
	}
	if HostnameLabelKey != "kubernetes.io/hostname" {
		t.Errorf("unexpected HostnameLabelKey: %s", HostnameLabelKey)
	}
}

// A blade's slice must be cluster-scoped over every connected node, and named
// without a node suffix, so all DaemonSet pods converge on one object and a
// shared claim can back pods on more than one node.
func TestBuildResourceSliceIsClusterScoped(t *testing.T) {
	p, err := NewPlugin(PluginConfig{CFMServiceURL: "http://127.0.0.1:8080", NodeName: "node-b"})
	if err != nil {
		t.Fatalf("NewPlugin() error: %v", err)
	}
	mgr := NewResourceSliceManager(nil, p)

	dev := Device{
		Name:           "appliance-001/blade-001",
		Capacity:       map[string]int64{string(CapacityName): 524288},
		ConnectedNodes: []string{"node-a", "node-b"},
	}

	slice := mgr.buildResourceSlice(dev)
	if slice == nil {
		t.Fatal("buildResourceSlice() returned nil for a connected blade")
	}

	// Name must not vary by node, or each DaemonSet pod would publish its own
	// slice into a pool that declares ResourceSliceCount 1.
	wantName := DriverName + "-appliance-001-blade-001"
	if slice.Name != wantName {
		t.Errorf("slice name = %q, want %q", slice.Name, wantName)
	}
	if slice.Spec.NodeName != nil {
		t.Errorf("expected NodeName to be unset, got %q", *slice.Spec.NodeName)
	}
	if slice.Spec.Pool.ResourceSliceCount != 1 {
		t.Errorf("ResourceSliceCount = %d, want 1", slice.Spec.Pool.ResourceSliceCount)
	}
	// Generation is assigned by the upsert, not the builder.
	if slice.Spec.Pool.Generation != 0 {
		t.Errorf("Generation = %d, want 0 (assigned at upsert)", slice.Spec.Pool.Generation)
	}

	if slice.Spec.NodeSelector == nil || len(slice.Spec.NodeSelector.NodeSelectorTerms) != 1 {
		t.Fatalf("expected exactly one NodeSelector term, got %+v", slice.Spec.NodeSelector)
	}
	exprs := slice.Spec.NodeSelector.NodeSelectorTerms[0].MatchExpressions
	if len(exprs) != 1 {
		t.Fatalf("expected exactly one match expression, got %+v", exprs)
	}
	if exprs[0].Key != HostnameLabelKey {
		t.Errorf("match expression key = %q, want %q", exprs[0].Key, HostnameLabelKey)
	}
	if exprs[0].Operator != corev1.NodeSelectorOpIn {
		t.Errorf("match expression operator = %q, want In", exprs[0].Operator)
	}
	if len(exprs[0].Values) != 2 || exprs[0].Values[0] != "node-a" || exprs[0].Values[1] != "node-b" {
		t.Errorf("match expression values = %v, want [node-a node-b]", exprs[0].Values)
	}
}

func TestBuildResourceSliceSkipsUnconnectedBlade(t *testing.T) {
	p, err := NewPlugin(PluginConfig{CFMServiceURL: "http://127.0.0.1:8080", NodeName: "node-a"})
	if err != nil {
		t.Fatalf("NewPlugin() error: %v", err)
	}
	mgr := NewResourceSliceManager(nil, p)

	// A blade with no connected hosts has no valid NodeSelector, so publishing it
	// would advertise capacity no pod could ever reach.
	slice := mgr.buildResourceSlice(Device{
		Name:     "appliance-001/blade-001",
		Capacity: map[string]int64{string(CapacityName): 524288},
	})
	if slice != nil {
		t.Errorf("expected nil slice for blade with no connected nodes, got %+v", slice)
	}
}
