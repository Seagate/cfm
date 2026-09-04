// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package draplugin

import (
	"encoding/json"
	"testing"
)

func TestDeviceStatusDataSerialization(t *testing.T) {
	data := DeviceStatusData{
		APIVersion:   DeviceStatusAPIVersion,
		Kind:         DeviceStatusKind,
		AllocationID: "alloc-uuid-001",
		MemoryID:     "mem-001",
		SizeMiB:      65536,
		CDIDevices:   []string{"cxl.seagate.com/dax-host-001-0000-03-00-0"},
		MappedHosts: []MappedHostEntry{
			{HostId: "host-001", BladePortId: "port-0", DaxDevice: "0000:03:00.0", State: "ready"},
		},
	}

	bytes, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("failed to marshal DeviceStatusData: %v", err)
	}

	var decoded DeviceStatusData
	if err := json.Unmarshal(bytes, &decoded); err != nil {
		t.Fatalf("failed to unmarshal DeviceStatusData: %v", err)
	}

	if decoded.AllocationID != data.AllocationID {
		t.Errorf("AllocationID mismatch: got %q, want %q", decoded.AllocationID, data.AllocationID)
	}
	if decoded.MemoryID != data.MemoryID {
		t.Errorf("MemoryID mismatch: got %q, want %q", decoded.MemoryID, data.MemoryID)
	}
	if decoded.SizeMiB != data.SizeMiB {
		t.Errorf("SizeMiB mismatch: got %d, want %d", decoded.SizeMiB, data.SizeMiB)
	}
	if len(decoded.CDIDevices) != len(data.CDIDevices) {
		t.Errorf("CDIDevices count mismatch: got %d, want %d", len(decoded.CDIDevices), len(data.CDIDevices))
	}
	if decoded.CDIDevices[0] != data.CDIDevices[0] {
		t.Errorf("CDIDevices[0] mismatch: got %q, want %q", decoded.CDIDevices[0], data.CDIDevices[0])
	}
}

func TestNewClaimController(t *testing.T) {
	p, err := NewPlugin(PluginConfig{CFMServiceURL: "http://127.0.0.1:8080"})
	if err != nil {
		t.Fatalf("NewPlugin() error: %v", err)
	}

	ctrl := NewClaimController(nil, p.CFMClient(), "test-pod", "cfm-system", "test-node")
	if ctrl == nil {
		t.Fatal("NewClaimController() returned nil")
	}
	if ctrl.podName != "test-pod" {
		t.Errorf("expected podName test-pod, got %s", ctrl.podName)
	}
	if ctrl.namespace != "cfm-system" {
		t.Errorf("expected namespace cfm-system, got %s", ctrl.namespace)
	}
	if ctrl.nodeName != "test-node" {
		t.Errorf("expected nodeName test-node, got %s", ctrl.nodeName)
	}
}
