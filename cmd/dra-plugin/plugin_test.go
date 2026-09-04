// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package draplugin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// newTestServer creates an HTTP test server that mimics cfm-service responses.
func newTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(handler)
}

func TestNewPlugin(t *testing.T) {
	t.Run("valid config", func(t *testing.T) {
		p, err := NewPlugin(PluginConfig{
			CFMServiceURL: "http://127.0.0.1:8080",
		})
		if err != nil {
			t.Fatalf("NewPlugin() unexpected error: %v", err)
		}
		if p == nil {
			t.Fatal("NewPlugin() returned nil plugin")
		}
		if p.deviceClassName != DefaultDeviceClassName {
			t.Errorf("expected default device class name, got %s", p.deviceClassName)
		}
		if p.reconcileTicker != DefaultReconcileInterval {
			t.Errorf("expected default reconcile interval, got %v", p.reconcileTicker)
		}
	})

	t.Run("empty URL returns error", func(t *testing.T) {
		_, err := NewPlugin(PluginConfig{})
		if err == nil {
			t.Error("expected error for empty CFMServiceURL")
		}
	})

	t.Run("custom config", func(t *testing.T) {
		p, err := NewPlugin(PluginConfig{
			CFMServiceURL:     "http://custom:9999",
			NodeName:          "node-001",
			DeviceClassName:   "custom.class",
			ReconcileInterval: 10,
		})
		if err != nil {
			t.Fatalf("NewPlugin() unexpected error: %v", err)
		}
		if p.nodeName != "node-001" {
			t.Errorf("expected nodeName node-001, got %s", p.nodeName)
		}
		if p.deviceClassName != "custom.class" {
			t.Errorf("expected deviceClassName custom.class, got %s", p.deviceClassName)
		}
	})
}

func TestParseDeviceName(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantAppl  string
		wantBlade string
		wantErr   bool
	}{
		{"valid", "appl-001/blade-001", "appl-001", "blade-001", false},
		{"empty string", "", "", "", true},
		{"single segment", "appl-001", "", "", true},
		{"too many segments", "a/b/c", "", "", true},
		{"empty appliance", "/blade-001", "", "", true},
		{"empty blade", "appl-001/", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appl, blade, err := parseDeviceName(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseDeviceName() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if appl != tt.wantAppl {
				t.Errorf("applianceID = %q, want %q", appl, tt.wantAppl)
			}
			if blade != tt.wantBlade {
				t.Errorf("bladeID = %q, want %q", blade, tt.wantBlade)
			}
		})
	}
}

func TestExtractHostIDFromLinkedPortUri(t *testing.T) {
	tests := []struct {
		name string
		uri  string
		want string
	}{
		{"valid uri", "/cfm/v1/hosts/host-001/ports/port-0", "host-001"},
		{"different host", "/cfm/v1/hosts/cxl-node-5/ports/gcxl-1", "cxl-node-5"},
		{"empty string", "", ""},
		{"no hosts segment", "/cfm/v1/appliances/appl-001", ""},
		{"hosts at end", "/cfm/v1/hosts", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractHostIDFromLinkedPortUri(tt.uri)
			if got != tt.want {
				t.Errorf("extractHostIDFromLinkedPortUri() = %q, want %q", got, tt.want)
			}
		})
	}
}

// Connected node names become the published slice's NodeSelector values, which
// every DaemonSet pod must derive identically for the shared upsert to converge.
func TestSortedUniqueHostIDs(t *testing.T) {
	tests := []struct {
		name  string
		ports []PortInformation
		want  []string
	}{
		{
			name:  "no ports",
			ports: nil,
			want:  nil,
		},
		{
			name: "sorted and deduplicated",
			ports: []PortInformation{
				{LinkedPortUri: "/cfm/v1/hosts/node-b/ports/port-0"},
				{LinkedPortUri: "/cfm/v1/hosts/node-a/ports/port-0"},
				{LinkedPortUri: "/cfm/v1/hosts/node-b/ports/port-1"},
			},
			want: []string{"node-a", "node-b"},
		},
		{
			name: "unlinked and unparsable ports skipped",
			ports: []PortInformation{
				{LinkedPortUri: ""},
				{LinkedPortUri: "/cfm/v1/bogus/node-x"},
				{LinkedPortUri: "/cfm/v1/hosts/node-a/ports/port-0"},
			},
			want: []string{"node-a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sortedUniqueHostIDs(tt.ports)
			if len(got) != len(tt.want) {
				t.Fatalf("sortedUniqueHostIDs() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("sortedUniqueHostIDs() = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestJoinStrings(t *testing.T) {
	tests := []struct {
		name string
		strs []string
		sep  string
		want string
	}{
		{"empty", []string{}, ",", ""},
		{"single", []string{"a"}, ",", "a"},
		{"multiple", []string{"a", "b", "c"}, ",", "a,b,c"},
		{"different sep", []string{"x", "y"}, "|", "x|y"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := joinStrings(tt.strs, tt.sep)
			if got != tt.want {
				t.Errorf("joinStrings() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAllocateDuplicateClaim(t *testing.T) {
	// Create a mock server that returns a successful compose response
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"mem-001","sizeMiB":1024,"allocationId":"alloc-uuid-001"}`))
	})
	defer server.Close()

	p, err := NewPlugin(PluginConfig{CFMServiceURL: server.URL})
	if err != nil {
		t.Fatalf("NewPlugin() error: %v", err)
	}

	ctx := context.Background()

	// First allocation should succeed
	resp1, err := p.Allocate(ctx, AllocateRequest{
		UID:            "claim-001",
		Namespace:      "default",
		ClaimName:      "test-claim",
		DeviceName:     "appl-001/blade-001",
		SizeMiB:        1024,
		CandidateNodes: []string{"host-001", "host-002"},
	})
	if err != nil {
		t.Fatalf("first Allocate() failed: %v", err)
	}
	if resp1.ClaimUID != "claim-001" {
		t.Errorf("expected claimUID claim-001, got %s", resp1.ClaimUID)
	}

	// Second allocation with same UID should fail
	_, err = p.Allocate(ctx, AllocateRequest{
		UID:            "claim-001",
		Namespace:      "default",
		ClaimName:      "test-claim",
		DeviceName:     "appl-001/blade-001",
		SizeMiB:        1024,
		CandidateNodes: []string{"host-001"},
	})
	if err == nil {
		t.Error("expected error for duplicate claim UID")
	}
}

func TestDeallocateUnknownClaim(t *testing.T) {
	p, err := NewPlugin(PluginConfig{CFMServiceURL: "http://127.0.0.1:8080"})
	if err != nil {
		t.Fatalf("NewPlugin() error: %v", err)
	}

	err = p.Deallocate(context.Background(), "nonexistent-claim")
	if err == nil {
		t.Error("expected error for unknown claim UID")
	}
}

func TestBDFToCDIName(t *testing.T) {
	tests := []struct {
		bdf    string
		hostID string
		want   string
	}{
		{"0000:03:00.0", "host-001", "cxl.seagate.com/dax-host-001-0000-03-00-0"},
		{"0000:81:00.3", "cxl-node-5", "cxl.seagate.com/dax-cxl-node-5-0000-81-00-3"},
	}

	for _, tt := range tests {
		t.Run(tt.bdf, func(t *testing.T) {
			got := bdfToCDIName(tt.bdf, tt.hostID)
			if got != tt.want {
				t.Errorf("bdfToCDIName() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCDIAllocatorResolveCDIDevices(t *testing.T) {
	alloc := NewCDIAllocator(nil)

	mappedHosts := []MappedHostEntry{
		{HostId: "host-001", BladePortId: "port-0", DaxDevice: "0000:03:00.0", State: "ready"},
		{HostId: "host-002", BladePortId: "port-1", DaxDevice: "0000:04:00.0", State: "ready"},
		{HostId: "host-003", BladePortId: "port-2", DaxDevice: "", State: "failed"},
	}

	devices := alloc.ResolveCDIDevices(mappedHosts)
	if len(devices) != 2 {
		t.Fatalf("expected 2 CDI devices (skipping empty daxDevice), got %d", len(devices))
	}

	if devices[0].Name != "cxl.seagate.com/dax-host-001-0000-03-00-0" {
		t.Errorf("unexpected CDI device name: %s", devices[0].Name)
	}
	if devices[1].HostID != "host-002" {
		t.Errorf("unexpected host ID: %s", devices[1].HostID)
	}

	// Verify empty list
	empty := alloc.ResolveCDIDevices(nil)
	if empty == nil {
		// nil is acceptable for empty input
	} else if len(empty) != 0 {
		t.Errorf("expected nil or empty for nil input, got %d devices", len(empty))
	}
}

func TestCDIAllocatorBuildCDIDeviceString(t *testing.T) {
	alloc := NewCDIAllocator(nil)

	devices := []CDIDevice{
		{Name: "cxl.seagate.com/dax-host-001-0000-03-00-0"},
		{Name: "cxl.seagate.com/dax-host-002-0000-04-00-0"},
	}

	got := alloc.BuildCDIDeviceString(devices)
	want := "cxl.seagate.com/dax-host-001-0000-03-00-0,cxl.seagate.com/dax-host-002-0000-04-00-0"
	if got != want {
		t.Errorf("BuildCDIDeviceString() = %q, want %q", got, want)
	}

	// Empty devices
	if alloc.BuildCDIDeviceString(nil) != "" {
		t.Error("expected empty string for nil devices")
	}
}

func TestPluginReconcileStops(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":"mem-001","sizeMiB":1024}`))
	})
	defer server.Close()

	p, err := NewPlugin(PluginConfig{
		CFMServiceURL:     server.URL,
		ReconcileInterval: 1, // 1 second for fast test
	})
	if err != nil {
		t.Fatalf("NewPlugin() error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go p.Reconcile(ctx)

	// Stop the reconcile loop and wait for it to finish
	p.StopReconcile()
	// If we reach here, the reconcile loop stopped properly
}

func TestCFMClientParseErrorResponse(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"status":{"code":404,"message":"not found"},"details":"blade not registered"}`))
	})
	defer server.Close()

	client := NewCFMClient(server.URL, false)

	_, err := client.GetAppliances(context.Background())
	if err == nil {
		t.Error("expected error for 404 response")
	}
}
