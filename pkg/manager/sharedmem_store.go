// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package manager

import (
	"fmt"
	"sync"

	"k8s.io/klog/v2"
)

// sharedmemStore is a package-level singleton that tracks shared memory allocations.
// It provides Reserve/Commit/Release lifecycle management and conflict detection.
type sharedmemStore struct {
	mu          sync.Mutex
	allocations map[string]*SharedmemAllocation // allocationUUID -> allocation
	byClaimUid  map[string]string               // claimUid -> allocationUUID
	byHostId    map[string][]string             // hostId -> []allocationUUID
}

var sharedmemStoreInstance *sharedmemStore

func init() {
	sharedmemStoreInstance = &sharedmemStore{
		allocations: make(map[string]*SharedmemAllocation),
		byClaimUid:  make(map[string]string),
		byHostId:    make(map[string][]string),
	}
}

// SharedmemStoreInstance returns the package-level shared memory store singleton.
func SharedmemStoreInstance() *sharedmemStore {
	return sharedmemStoreInstance
}

// Reserve adds a new allocation to the store.
// Returns an error if the allocation UUID already exists or if a claimUid conflict is detected.
func (s *sharedmemStore) Reserve(alloc *SharedmemAllocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Check for duplicate allocation UUID
	if _, exists := s.allocations[alloc.AllocationID]; exists {
		return fmt.Errorf("allocation %s already exists", alloc.AllocationID)
	}

	// Check for claimUid conflict
	if alloc.ClaimUid != "" {
		if existingId, exists := s.byClaimUid[alloc.ClaimUid]; exists {
			return fmt.Errorf("claimUid %s is already reserved by allocation %s", alloc.ClaimUid, existingId)
		}
		s.byClaimUid[alloc.ClaimUid] = alloc.AllocationID
	}

	// Check for host conflicts — a host already allocated to a different claim
	for _, ha := range alloc.MappedHosts {
		existingAllocIds, ok := s.byHostId[ha.HostId]
		if ok {
			for _, existingId := range existingAllocIds {
				existing := s.allocations[existingId]
				if existing != nil && existing.ClaimUid != "" && existing.ClaimUid != alloc.ClaimUid {
					return fmt.Errorf("host %s is already allocated to claim %s (conflicts with new claim %s)",
						ha.HostId, existing.ClaimUid, alloc.ClaimUid)
				}
			}
		}
	}

	// Store the allocation
	s.allocations[alloc.AllocationID] = alloc

	// Index by host
	for _, ha := range alloc.MappedHosts {
		s.byHostId[ha.HostId] = append(s.byHostId[ha.HostId], alloc.AllocationID)
	}

	klog.V(2).InfoS("sharedmemStore: allocation reserved", "allocationId", alloc.AllocationID, "claimUid", alloc.ClaimUid, "shareCount", alloc.ShareCount)
	return nil
}

// Commit transitions all host allocations to "committed" state.
func (s *sharedmemStore) Commit(allocUUID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	alloc, ok := s.allocations[allocUUID]
	if !ok {
		return fmt.Errorf("allocation %s not found", allocUUID)
	}

	for i := range alloc.MappedHosts {
		alloc.MappedHosts[i].State = "committed"
	}

	klog.V(2).InfoS("sharedmemStore: allocation committed", "allocationId", allocUUID)
	return nil
}

// Release removes the allocation entry entirely, cleaning up all indexes.
func (s *sharedmemStore) Release(allocUUID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	alloc, ok := s.allocations[allocUUID]
	if !ok {
		return fmt.Errorf("allocation %s not found", allocUUID)
	}

	klog.V(4).InfoS("sharedmemStore: Release", "allocationId", allocUUID, "claimUid", alloc.ClaimUid)

	// Remove from claim UID index
	if alloc.ClaimUid != "" {
		delete(s.byClaimUid, alloc.ClaimUid)
	}

	// Remove from host ID index
	for _, ha := range alloc.MappedHosts {
		ids := s.byHostId[ha.HostId]
		newIds := make([]string, 0, len(ids))
		for _, id := range ids {
			if id != allocUUID {
				newIds = append(newIds, id)
			}
		}
		if len(newIds) > 0 {
			s.byHostId[ha.HostId] = newIds
		} else {
			delete(s.byHostId, ha.HostId)
		}
	}

	// Remove the allocation
	delete(s.allocations, allocUUID)

	klog.V(2).InfoS("sharedmemStore: allocation released", "allocationId", allocUUID)
	return nil
}

// GetByAllocationId returns the allocation by its UUID.
func (s *sharedmemStore) GetByAllocationId(allocUUID string) (*SharedmemAllocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	alloc, ok := s.allocations[allocUUID]
	if !ok {
		return nil, fmt.Errorf("allocation %s not found", allocUUID)
	}
	return alloc, nil
}

// GetByClaimUid returns the allocation by its Kubernetes ResourceClaim UID.
func (s *sharedmemStore) GetByClaimUid(claimUid string) (*SharedmemAllocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	allocId, ok := s.byClaimUid[claimUid]
	if !ok {
		return nil, fmt.Errorf("claimUid %s not found", claimUid)
	}

	alloc, ok := s.allocations[allocId]
	if !ok {
		return nil, fmt.Errorf("allocation %s not found for claimUid %s", allocId, claimUid)
	}
	return alloc, nil
}

// GetByHostId returns all allocations that involve a specific host.
// Used for conflict detection when a new allocation targets a host.
func (s *sharedmemStore) GetByHostId(hostId string) ([]*SharedmemAllocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	allocIds, ok := s.byHostId[hostId]
	if !ok {
		return []*SharedmemAllocation{}, nil
	}

	result := make([]*SharedmemAllocation, 0, len(allocIds))
	for _, id := range allocIds {
		if alloc, exists := s.allocations[id]; exists {
			result = append(result, alloc)
		}
	}
	return result, nil
}
