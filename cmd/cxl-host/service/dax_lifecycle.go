// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package cxl_host

import (
	"fmt"
	"sync"

	"k8s.io/klog/v2"
)

// DaxAllocation tracks the state of a single DAX materialization.
type DaxAllocation struct {
	AllocationID  string
	DaxDevicePath string
	RegionPath    string
	DeviceNames   []string // created dax device basenames
	CdiDeviceName string
	IsDcd         bool
	State         string // "materializing", "ready", "releasing", "released", "failed"
}

// DaxLifecycle orchestrates DAX device creation, CDI spec generation, and
// teardown. It coordinates between the DAX splitter, DCD manager, and CDI
// manager based on device capabilities.
type DaxLifecycle struct {
	splitter    DaxSplitter
	dcdManager  DcdManager
	cdiManager  CdiManager
	allocations map[string]*DaxAllocation
	mu          sync.Mutex
}

// NewDaxLifecycle creates a new DAX lifecycle manager.
func NewDaxLifecycle(splitter DaxSplitter, dcdManager DcdManager, cdiManager CdiManager) *DaxLifecycle {
	return &DaxLifecycle{
		splitter:    splitter,
		dcdManager:  dcdManager,
		cdiManager:  cdiManager,
		allocations: make(map[string]*DaxAllocation),
	}
}

// MaterializeDAXRequest contains the parameters for DAX materialization.
type MaterializeDAXRequest struct {
	AllocationID string `json:"allocationId"` // Allocation UUID from cfm-service
	SizeBytes    int64  `json:"sizeBytes"`    // Desired isolated DAX capacity
	BaseOffset   int64  `json:"baseOffset"`   // Offset within the CXL memory region (0 if none)
	DaxRegion    string `json:"daxRegion"`    // Target DAX region sysfs path
	CxlBdf       string `json:"cxlBdf"`       // CXL device BDF for DCD capability check
}

// UnmaterializeDAXRequest contains the parameters for DAX unmaterialization.
type UnmaterializeDAXRequest struct {
	AllocationID string `json:"allocationId"` // Allocation UUID to tear down
}

// Materialize creates an isolated DAX device for the given allocation.
// It selects the DCD path if the device supports it, otherwise falls back
// to sysfs-based DAX region splitting.
func (l *DaxLifecycle) Materialize(req MaterializeDAXRequest) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Re-entrant materialize: if a stale entry exists (e.g. from a failed
	// unmaterialize), drop it and materialize again. The sysfs resize/rebind
	// and CDI spec write are safe to repeat.
	if existing, exists := l.allocations[req.AllocationID]; exists {
		klog.V(2).InfoS("Materialize: replacing stale allocation entry, re-materializing",
			"allocationID", req.AllocationID, "state", existing.State)
		delete(l.allocations, req.AllocationID)
	}

	var devicePath string
	var deviceNames []string
	var regionPath string
	var isDcd bool

	// Check if the device has DCD support.
	if req.CxlBdf != "" && l.dcdManager.IsDcdSupported(req.CxlBdf) {
		// DCD path.
		var err error
		devicePath, err = l.dcdManager.CreateCapacity(req.DaxRegion, req.BaseOffset, req.SizeBytes)
		if err != nil {
			return fmt.Errorf("DCD create capacity: %w", err)
		}
		isDcd = true
		regionPath, _ = resolveRegionPath(req.DaxRegion)
	} else {
		// Sysfs DAX splitting path.
		sizes := []int64{req.SizeBytes}
		devices, resolvedRegionPath, err := l.splitter.Split(req.DaxRegion, req.BaseOffset, sizes)
		if err != nil {
			return fmt.Errorf("DAX split: %w", err)
		}

		if len(devices) == 0 {
			return fmt.Errorf("no DAX devices created")
		}

		// Use the last device from the split result (newly created or last-resized).
		// The /dev character-device path is what the CDI spec bind-mounts.
		devicePath = "/dev/" + devices[len(devices)-1]
		deviceNames = []string{devices[len(devices)-1]}
		regionPath = resolvedRegionPath
	}

	// Generate CDI spec.
	cdiName, err := l.cdiManager.GenerateSpec(req.AllocationID, devicePath, req.SizeBytes)
	if err != nil {
		// Rollback: destroy the DAX device.
		if isDcd {
			_ = l.dcdManager.DestroyCapacity(devicePath)
		} else {
			_ = l.splitter.Destroy(regionPath, deviceNames)
		}
		return fmt.Errorf("generate CDI spec: %w", err)
	}

	// Store allocation state.
	l.allocations[req.AllocationID] = &DaxAllocation{
		AllocationID:  req.AllocationID,
		DaxDevicePath: devicePath,
		RegionPath:    regionPath,
		DeviceNames:   deviceNames,
		CdiDeviceName: cdiName,
		IsDcd:         isDcd,
		State:         "ready",
	}

	return nil
}

// Unmaterialize tears down a previously materialized DAX allocation.
// It removes the CDI spec, destroys the DAX device, and cleans up state.
func (l *DaxLifecycle) Unmaterialize(allocationID string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	alloc, exists := l.allocations[allocationID]
	if !exists {
		return nil // idempotent: no such allocation
	}

	if alloc.State == "released" {
		return nil // idempotent: already released
	}

	alloc.State = "releasing"

	// 1. Remove CDI spec.
	if err := l.cdiManager.RemoveSpec(allocationID); err != nil {
		alloc.State = "failed"
		return fmt.Errorf("remove CDI spec: %w", err)
	}

	// 2. Destroy DAX device.
	if alloc.IsDcd {
		if err := l.dcdManager.DestroyCapacity(alloc.DaxDevicePath); err != nil {
			alloc.State = "failed"
			return fmt.Errorf("DCD destroy capacity: %w", err)
		}
	} else {
		if err := l.splitter.Destroy(alloc.RegionPath, alloc.DeviceNames); err != nil {
			alloc.State = "failed"
			return fmt.Errorf("DAX destroy: %w", err)
		}
	}

	// 3. Clean up state.
	alloc.State = "released"
	delete(l.allocations, allocationID)

	return nil
}

// GetAllocation returns the allocation state for the given ID.
func (l *DaxLifecycle) GetAllocation(allocationID string) (*DaxAllocation, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	alloc, ok := l.allocations[allocationID]
	return alloc, ok
}
