// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package manager

import (
	"testing"

	"cfm/pkg/openapi"
)

func TestParseHostPortUri(t *testing.T) {
	tests := []struct {
		name     string
		uri      string
		wantHost string
		wantPort string
		wantErr  bool
	}{
		{
			name:     "valid URI",
			uri:      "/cfm/v1/hosts/host-001/ports/port-0",
			wantHost: "host-001",
			wantPort: "port-0",
			wantErr:  false,
		},
		{
			name:     "valid URI with complex IDs",
			uri:      "/cfm/v1/hosts/cxl-host-abc-123/ports/cxl_port_1",
			wantHost: "cxl-host-abc-123",
			wantPort: "cxl_port_1",
			wantErr:  false,
		},
		{
			name:    "empty string",
			uri:     "",
			wantErr: true,
		},
		{
			name:    "missing segments",
			uri:     "/cfm/v1/hosts/host-001",
			wantErr: true,
		},
		{
			name:    "too few segments",
			uri:     "/cfm/v1/hosts",
			wantErr: true,
		},
		{
			name:     "trailing slash",
			uri:      "/cfm/v1/hosts/host-001/ports/port-0/",
			wantHost: "host-001",
			wantPort: "port-0",
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostId, portId, err := parseHostPortUri(tt.uri)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseHostPortUri() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if hostId != tt.wantHost {
				t.Errorf("parseHostPortUri() hostId = %v, want %v", hostId, tt.wantHost)
			}
			if portId != tt.wantPort {
				t.Errorf("parseHostPortUri() portId = %v, want %v", portId, tt.wantPort)
			}
		})
	}
}

func TestSharedmemSolve(t *testing.T) {
	// Create mock hosts with ports
	host1 := &Host{
		Id:    "host-001",
		Ports: map[string]*CxlHostPort{"port-0": {Id: "port-0"}},
	}
	host2 := &Host{
		Id:    "host-002",
		Ports: map[string]*CxlHostPort{"port-0": {Id: "port-0"}},
	}
	hosts := []*Host{host1, host2}

	// Create a mock blade with ports that link to our hosts
	blade := &Blade{
		Id:    "blade-001",
		Ports: make(map[string]*CxlBladePort),
	}

	// Set up ports with LinkedPortUri
	port0 := &CxlBladePort{
		Id: "port-0",
		details: openapi.PortInformation{
			Id:            "port-0",
			LinkedPortUri: "/cfm/v1/hosts/host-001/ports/port-0",
		},
		cacheUpdated: true,
	}
	port1 := &CxlBladePort{
		Id: "port-1",
		details: openapi.PortInformation{
			Id:            "port-1",
			LinkedPortUri: "/cfm/v1/hosts/host-002/ports/port-0",
		},
		cacheUpdated: true,
	}
	blade.Ports["port-0"] = port0
	blade.Ports["port-1"] = port1

	t.Run("basic solve with 2 hosts", func(t *testing.T) {
		req := SharedmemRequest{
			MemorySizeMiB: 65536,
			Qos:           1,
			ShareCount:    2,
		}

		resp, err := SharedmemSolve(req, blade, hosts)
		if err != nil {
			t.Fatalf("SharedmemSolve() unexpected error: %v", err)
		}

		if len(resp.BladePortIds) != 2 {
			t.Errorf("expected 2 blade ports, got %d", len(resp.BladePortIds))
		}

		if len(resp.Hosts) != 2 {
			t.Errorf("expected 2 hosts, got %d", len(resp.Hosts))
		}

		if resp.AllocationID == "" {
			t.Error("expected non-empty AllocationID")
		}
	})

	t.Run("solve with candidate host filter", func(t *testing.T) {
		req := SharedmemRequest{
			MemorySizeMiB:  65536,
			Qos:            1,
			ShareCount:     1,
			CandidateHosts: []string{"host-001"},
		}

		resp, err := SharedmemSolve(req, blade, hosts)
		if err != nil {
			t.Fatalf("SharedmemSolve() unexpected error: %v", err)
		}

		if len(resp.BladePortIds) != 1 {
			t.Errorf("expected 1 blade port, got %d", len(resp.BladePortIds))
		}

		host, ok := resp.Hosts[resp.BladePortIds[0]]
		if !ok || host.Id != "host-001" {
			t.Errorf("expected host-001, got %v", host)
		}
	})

	t.Run("shareCount exceeds available ports", func(t *testing.T) {
		req := SharedmemRequest{
			MemorySizeMiB: 65536,
			Qos:           1,
			ShareCount:    5,
		}

		_, err := SharedmemSolve(req, blade, hosts)
		if err == nil {
			t.Error("expected error when shareCount exceeds available ports")
		}
	})

	t.Run("no connected hosts", func(t *testing.T) {
		emptyBlade := &Blade{
			Id:    "blade-empty",
			Ports: make(map[string]*CxlBladePort),
		}

		req := SharedmemRequest{
			MemorySizeMiB: 65536,
			Qos:           1,
			ShareCount:    1,
		}

		_, err := SharedmemSolve(req, emptyBlade, hosts)
		if err == nil {
			t.Error("expected error when no connected hosts")
		}
	})

	t.Run("candidate hosts with no match", func(t *testing.T) {
		req := SharedmemRequest{
			MemorySizeMiB:  65536,
			Qos:            1,
			ShareCount:     1,
			CandidateHosts: []string{"host-999"},
		}

		_, err := SharedmemSolve(req, blade, hosts)
		if err == nil {
			t.Error("expected error when candidate hosts don't match")
		}
	})

	// When shareCount is smaller than the number of connected hosts, the
	// first candidate's port must be selected — otherwise DAX would be
	// materialized on a host that is not running the workload.
	t.Run("selection honours candidate host order", func(t *testing.T) {
		for _, first := range []string{"host-001", "host-002"} {
			req := SharedmemRequest{
				MemorySizeMiB:  65536,
				Qos:            1,
				ShareCount:     1,
				CandidateHosts: []string{first, "host-001", "host-002"},
			}

			resp, err := SharedmemSolve(req, blade, hosts)
			if err != nil {
				t.Fatalf("SharedmemSolve() unexpected error: %v", err)
			}
			if len(resp.BladePortIds) != 1 {
				t.Fatalf("expected 1 blade port, got %d", len(resp.BladePortIds))
			}
			got := resp.Hosts[resp.BladePortIds[0]]
			if got == nil || got.Id != first {
				t.Errorf("candidate order %v: expected host %s to be selected, got %v",
					req.CandidateHosts, first, got)
			}
		}
	})
}

func TestOrderPortsByCandidateHosts(t *testing.T) {
	hostA := &Host{Id: "node-a"}
	hostB := &Host{Id: "node-b"}
	hostC := &Host{Id: "node-c"}

	portToHost := map[string]*Host{
		"port-0": hostA,
		"port-1": hostB,
		"port-2": hostC,
	}

	tests := []struct {
		name           string
		candidateHosts []string
		want           []string
	}{
		{
			name:           "no candidates falls back to sorted port order",
			candidateHosts: nil,
			want:           []string{"port-0", "port-1", "port-2"},
		},
		{
			name:           "candidate host first",
			candidateHosts: []string{"node-c"},
			want:           []string{"port-2", "port-0", "port-1"},
		},
		{
			name:           "full candidate order respected",
			candidateHosts: []string{"node-b", "node-c", "node-a"},
			want:           []string{"port-1", "port-2", "port-0"},
		},
		{
			name:           "unknown candidates ignored",
			candidateHosts: []string{"node-zz", "node-b"},
			want:           []string{"port-1", "port-0", "port-2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := orderPortsByCandidateHosts(portToHost, tt.candidateHosts)
			if len(got) != len(tt.want) {
				t.Fatalf("orderPortsByCandidateHosts() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("orderPortsByCandidateHosts() = %v, want %v", got, tt.want)
				}
			}
		})
	}
}

func TestSharedmemStoreReserveCommitRelease(t *testing.T) {
	// Reset the store for testing
	sharedmemStoreInstance = &sharedmemStore{
		allocations: make(map[string]*SharedmemAllocation),
		byClaimUid:  make(map[string]string),
		byHostId:    make(map[string][]string),
	}

	t.Run("full lifecycle", func(t *testing.T) {
		alloc := &SharedmemAllocation{
			AllocationID: "alloc-001",
			MemoryId:     "memory-001",
			BladeId:      "blade-001",
			ApplianceId:  "appliance-001",
			ShareCount:   2,
			ClaimUid:     "claim-001",
			MappedHosts: []SharedmemHostAllocation{
				{HostId: "host-001", BladePortId: "port-0", State: "requested"},
				{HostId: "host-002", BladePortId: "port-1", State: "requested"},
			},
		}

		// Reserve
		if err := sharedmemStoreInstance.Reserve(alloc); err != nil {
			t.Fatalf("Reserve() unexpected error: %v", err)
		}

		// Verify it's stored
		got, err := sharedmemStoreInstance.GetByAllocationId("alloc-001")
		if err != nil {
			t.Fatalf("GetByAllocationId() unexpected error: %v", err)
		}
		if got.AllocationID != "alloc-001" {
			t.Errorf("expected alloc-001, got %s", got.AllocationID)
		}

		// Commit
		if err := sharedmemStoreInstance.Commit("alloc-001"); err != nil {
			t.Fatalf("Commit() unexpected error: %v", err)
		}

		got, _ = sharedmemStoreInstance.GetByAllocationId("alloc-001")
		for i, ha := range got.MappedHosts {
			if ha.State != "committed" {
				t.Errorf("host %d state = %s, want committed", i, ha.State)
			}
		}

		// Release
		if err := sharedmemStoreInstance.Release("alloc-001"); err != nil {
			t.Fatalf("Release() unexpected error: %v", err)
		}

		// Verify it's gone
		_, err = sharedmemStoreInstance.GetByAllocationId("alloc-001")
		if err == nil {
			t.Error("expected error after Release")
		}
	})

	t.Run("duplicate allocation UUID", func(t *testing.T) {
		alloc := &SharedmemAllocation{
			AllocationID: "alloc-dup",
			MappedHosts: []SharedmemHostAllocation{
				{HostId: "host-001"},
			},
		}

		if err := sharedmemStoreInstance.Reserve(alloc); err != nil {
			t.Fatalf("first Reserve() unexpected error: %v", err)
		}

		// Same UUID should fail
		alloc2 := &SharedmemAllocation{
			AllocationID: "alloc-dup",
			MappedHosts: []SharedmemHostAllocation{
				{HostId: "host-002"},
			},
		}
		err := sharedmemStoreInstance.Reserve(alloc2)
		if err == nil {
			t.Error("expected error for duplicate allocation UUID")
		}

		// Clean up
		sharedmemStoreInstance.Release("alloc-dup")
	})

	t.Run("duplicate host across allocations with different claims", func(t *testing.T) {
		alloc1 := &SharedmemAllocation{
			AllocationID: "alloc-host-1",
			ClaimUid:     "claim-A",
			MappedHosts: []SharedmemHostAllocation{
				{HostId: "host-001"},
			},
		}

		alloc2 := &SharedmemAllocation{
			AllocationID: "alloc-host-2",
			ClaimUid:     "claim-B",
			MappedHosts: []SharedmemHostAllocation{
				{HostId: "host-001"}, // same host, different claim
			},
		}

		if err := sharedmemStoreInstance.Reserve(alloc1); err != nil {
			t.Fatalf("first Reserve() unexpected error: %v", err)
		}

		err := sharedmemStoreInstance.Reserve(alloc2)
		if err == nil {
			t.Error("expected error for duplicate host across different claims")
		}

		// Clean up
		sharedmemStoreInstance.Release("alloc-host-1")
	})
}

func TestSharedmemStoreGetByClaimUid(t *testing.T) {
	// Reset the store
	sharedmemStoreInstance = &sharedmemStore{
		allocations: make(map[string]*SharedmemAllocation),
		byClaimUid:  make(map[string]string),
		byHostId:    make(map[string][]string),
	}

	alloc := &SharedmemAllocation{
		AllocationID: "alloc-claim-001",
		ClaimUid:     "claim-uid-001",
		MappedHosts: []SharedmemHostAllocation{
			{HostId: "host-001"},
		},
	}

	if err := sharedmemStoreInstance.Reserve(alloc); err != nil {
		t.Fatalf("Reserve() unexpected error: %v", err)
	}

	got, err := sharedmemStoreInstance.GetByClaimUid("claim-uid-001")
	if err != nil {
		t.Fatalf("GetByClaimUid() unexpected error: %v", err)
	}
	if got.AllocationID != "alloc-claim-001" {
		t.Errorf("expected alloc-claim-001, got %s", got.AllocationID)
	}

	// Non-existent claim
	_, err = sharedmemStoreInstance.GetByClaimUid("nonexistent")
	if err == nil {
		t.Error("expected error for non-existent claimUid")
	}

	// Clean up
	sharedmemStoreInstance.Release("alloc-claim-001")
}

func TestSharedmemStoreGetByHostId(t *testing.T) {
	// Reset the store
	sharedmemStoreInstance = &sharedmemStore{
		allocations: make(map[string]*SharedmemAllocation),
		byClaimUid:  make(map[string]string),
		byHostId:    make(map[string][]string),
	}

	alloc1 := &SharedmemAllocation{
		AllocationID: "alloc-host-test-1",
		MappedHosts: []SharedmemHostAllocation{
			{HostId: "host-001"},
		},
	}

	alloc2 := &SharedmemAllocation{
		AllocationID: "alloc-host-test-2",
		MappedHosts: []SharedmemHostAllocation{
			{HostId: "host-001"},
			{HostId: "host-002"},
		},
	}

	if err := sharedmemStoreInstance.Reserve(alloc1); err != nil {
		t.Fatalf("Reserve(alloc1) error: %v", err)
	}
	if err := sharedmemStoreInstance.Reserve(alloc2); err != nil {
		t.Fatalf("Reserve(alloc2) error: %v", err)
	}

	// host-001 should have 2 allocations
	results, err := sharedmemStoreInstance.GetByHostId("host-001")
	if err != nil {
		t.Fatalf("GetByHostId(host-001) error: %v", err)
	}
	if len(results) != 2 {
		t.Errorf("expected 2 allocations for host-001, got %d", len(results))
	}

	// host-002 should have 1 allocation
	results, err = sharedmemStoreInstance.GetByHostId("host-002")
	if err != nil {
		t.Fatalf("GetByHostId(host-002) error: %v", err)
	}
	if len(results) != 1 {
		t.Errorf("expected 1 allocation for host-002, got %d", len(results))
	}

	// host-999 should have 0 allocations
	results, err = sharedmemStoreInstance.GetByHostId("host-999")
	if err != nil {
		t.Fatalf("GetByHostId(host-999) error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 allocations for host-999, got %d", len(results))
	}

	// Clean up
	sharedmemStoreInstance.Release("alloc-host-test-1")
	sharedmemStoreInstance.Release("alloc-host-test-2")
}
