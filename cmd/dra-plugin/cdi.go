// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package draplugin

import (
	"context"
	"fmt"
	"strings"
)

// CDI device class prefix for CFM CXL shared memory devices.
const CDIClassName = "cxl.seagate.com/cfm-shared-memory"

// CDIKind is the CDI "kind" (<vendor>/<class>) that cxl-host uses when it
// writes the DAX device's CDI spec. It MUST match CdiVendorClass in
// cmd/cxl-host/service/cdi_manager.go.
const CDIKind = "cxl.seagate.com/dax"

// CDIDeviceName returns the fully-qualified CDI device name for a composed
// memory region. cxl-host names the DAX device in its CDI spec by the same
// memory/allocation ID, so both sides resolve to the identical qualified name
// "<CDIKind>=<memoryId>" that the kubelet passes to the container runtime.
func CDIDeviceName(memoryId string) string {
	return CDIKind + "=" + memoryId
}

// CDIAllocator handles CDI (Container Device Interface) device discovery
// and injection for CXL shared memory allocations.
//
// The DRA plugin reads CDI device names from mappedHostList[].daxDevice
// returned by cfm-service's ComposeMemory DRA path, and injects them
// via DRA DeviceContainerEdits so that containers can access the DAX devices.
type CDIAllocator struct {
	client *CFMClient
}

// NewCDIAllocator creates a CDI allocator that uses the given CFM client.
func NewCDIAllocator(client *CFMClient) *CDIAllocator {
	return &CDIAllocator{client: client}
}

// CDIDevice represents a CDI device that can be injected into a container.
type CDIDevice struct {
	Name       string // CDI name, e.g. "cxl.seagate.com/dax-001"
	DaxPath    string // Host path to the DAX device, e.g. "/dev/dax0.0"
	HostID     string // The CXL host that owns this device
	BladePort  string // The blade port this device is mapped to
	APIVersion string // CDI API version
	Vendor     string // CDI vendor
	Class      string // CDI class
}

// ResolveCDIDevices takes the mappedHostList from a cfm-service MemoryRegion
// and resolves each daxDevice entry into CDI device specifications.
//
// The daxDevice field from cfm-service contains the CXL BDF (bus:device:function)
// which is mapped to a CDI device name using the format:
//
//	cxl.seagate.com/dax-{hostID}-{bdfWithDashes}
func (a *CDIAllocator) ResolveCDIDevices(mappedHosts []MappedHostEntry) []CDIDevice {
	if len(mappedHosts) == 0 {
		return nil
	}

	devices := make([]CDIDevice, 0, len(mappedHosts))
	for _, mh := range mappedHosts {
		if mh.DaxDevice == "" {
			continue
		}

		cdiName := bdfToCDIName(mh.DaxDevice, mh.HostId)

		devices = append(devices, CDIDevice{
			Name:       cdiName,
			DaxPath:    mh.DaxDevice,
			HostID:     mh.HostId,
			BladePort:  mh.BladePortId,
			APIVersion: "cdi.k8s.io/v1",
			Vendor:     "cxl.seagate.com",
			Class:      CDIClassName,
		})
	}
	return devices
}

// BuildCDIDeviceString returns a comma-separated list of CDI device names
// suitable for injection as the CDI_DEVICES environment variable.
func (a *CDIAllocator) BuildCDIDeviceString(devices []CDIDevice) string {
	if len(devices) == 0 {
		return ""
	}
	names := make([]string, len(devices))
	for i, d := range devices {
		names[i] = d.Name
	}
	return joinStrings(names, ",")
}

// BuildContainerEdits generates the container edits for a DRA allocation,
// including CDI device names and CFM allocation metadata as environment variables.
func (a *CDIAllocator) BuildContainerEdits(devices []CDIDevice, allocationID, memoryID string, sizeMiB int32) []ContainerEdit {
	if len(devices) == 0 {
		return nil
	}

	cdiDevicesStr := a.BuildCDIDeviceString(devices)

	return []ContainerEdit{
		{
			Env: []EnvEntry{
				{Name: "CDI_DEVICES", Value: cdiDevicesStr},
				{Name: "CFM_ALLOCATION_ID", Value: allocationID},
				{Name: "CFM_MEMORY_ID", Value: memoryID},
				{Name: "CFM_MEMORY_SIZE_MIB", Value: fmt.Sprintf("%d", sizeMiB)},
			},
		},
	}
}

// VerifyCDIDevices checks that the CDI devices from a previous allocation
// are still available by querying cfm-service for the memory region.
func (a *CDIAllocator) VerifyCDIDevices(ctx context.Context, applianceID, bladeID, memoryID string) ([]MappedHostEntry, error) {
	region, err := a.client.GetMemoryRegion(ctx, applianceID, bladeID, memoryID)
	if err != nil {
		return nil, fmt.Errorf("get memory region: %w", err)
	}
	return region.MappedHostList, nil
}

// bdfToCDIName converts a CXL BDF string like "0000:03:00.0" to a CDI device name
// like "cxl.seagate.com/dax-host-001-0000-03-00-0".
func bdfToCDIName(bdf, hostID string) string {
	// Replace colons and dots with dashes for a valid CDI name
	safeBDF := strings.ReplaceAll(bdf, ":", "-")
	safeBDF = strings.ReplaceAll(safeBDF, ".", "-")
	return fmt.Sprintf("cxl.seagate.com/dax-%s-%s", hostID, safeBDF)
}
