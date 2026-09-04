// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package cxl_host

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

const (
	// DefaultCdiSpecDir is the default directory for CDI spec files. It must be
	// one of the directories the container runtime scans for CDI specs
	// (containerd's cdi_spec_dirs = ["/etc/cdi", "/var/run/cdi"]). The runtime
	// scans these directories non-recursively, so specs must live directly in
	// them — NOT in a "devices" subdirectory.
	DefaultCdiSpecDir = "/var/run/cdi"

	// CdiVendorClass is the CDI "kind" (<vendor>/<class>) for CFM DAX devices.
	// The fully-qualified CDI device name is "<CdiVendorClass>=<allocationID>".
	CdiVendorClass = "cxl.seagate.com/dax"

	// CdiSpecVersion is the CDI spec schema version. 0.6.0 is widely supported
	// by container runtimes that enable CDI.
	CdiSpecVersion = "0.6.0"
)

// CdiManager generates and manages CDI (Container Device Interface) spec
// JSON files for container injection of DAX devices.
type CdiManager interface {
	// GenerateSpec creates a CDI spec for the given DAX device.
	// Returns the CDI device name.
	GenerateSpec(allocationID string, daxDevicePath string, sizeBytes int64) (string, error)
	// RemoveSpec deletes the CDI spec file.
	RemoveSpec(allocationID string) error
}

// cdiManager is the internal implementation of CdiManager.
type cdiManager struct {
	specDir string
}

// NewCdiManager creates a new CDI manager with the given spec directory.
func NewCdiManager(specDir string) CdiManager {
	return &cdiManager{specDir: specDir}
}

// CDI spec structures (per CDI spec v0.8+).

type cdiSpec struct {
	CdiVersion string      `json:"cdiVersion"`
	Kind       string      `json:"kind"`
	Devices    []cdiDevice `json:"devices"`
}

type cdiDevice struct {
	Name           string            `json:"name"`
	ContainerEdits cdiContainerEdits `json:"containerEdits"`
}

type cdiContainerEdits struct {
	DeviceNodes []cdiDeviceNode `json:"deviceNodes"`
	// Env holds "NAME=VALUE" entries the container runtime injects into any
	// container that requests this CDI device.
	Env []string `json:"env,omitempty"`
}

type cdiDeviceNode struct {
	HostPath string `json:"hostPath,omitempty"`
	Path     string `json:"path,omitempty"`
}

// GenerateSpec creates a CDI spec for the given DAX device.
// Writes to specDir/{allocationID}.json.
func (c *cdiManager) GenerateSpec(allocationID string, daxDevicePath string, sizeBytes int64) (string, error) {
	if err := os.MkdirAll(c.specDir, 0o755); err != nil {
		return "", fmt.Errorf("create CDI spec directory: %w", err)
	}

	// Expose the DAX device path and region geometry as environment variables
	// the runtime injects alongside the device node:
	//   CXL_DAX_DEVICE      character-device path (e.g. /dev/dax0.0)
	//   CXL_DAX_SIZE        region size in bytes
	//   CXL_DAX_OFFSET      mmap offset; always 0
	//   CFM_MEMORY_SIZE_MIB region size in MiB
	//   CFM_ALLOCATION_ID   the allocation ID backing this device
	env := []string{
		"CXL_DAX_DEVICE=" + daxDevicePath,
		fmt.Sprintf("CXL_DAX_SIZE=%d", sizeBytes),
		"CXL_DAX_OFFSET=0",
		fmt.Sprintf("CFM_MEMORY_SIZE_MIB=%d", sizeBytes/(1024*1024)),
		"CFM_ALLOCATION_ID=" + allocationID,
	}

	spec := cdiSpec{
		CdiVersion: CdiSpecVersion,
		Kind:       CdiVendorClass,
		Devices: []cdiDevice{
			{
				Name: allocationID,
				ContainerEdits: cdiContainerEdits{
					DeviceNodes: []cdiDeviceNode{
						{
							HostPath: daxDevicePath,
							Path:     daxDevicePath,
						},
					},
					Env: env,
				},
			},
		},
	}

	data, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal CDI spec: %w", err)
	}

	specPath := filepath.Join(c.specDir, allocationID+".json")
	if err := os.WriteFile(specPath, data, 0o644); err != nil {
		return "", fmt.Errorf("write CDI spec: %w", err)
	}

	return CdiVendorClass + "=" + allocationID, nil
}

// RemoveSpec deletes the CDI spec file for the given allocation.
func (c *cdiManager) RemoveSpec(allocationID string) error {
	specPath := filepath.Join(c.specDir, allocationID+".json")
	if err := os.Remove(specPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove CDI spec: %w", err)
	}
	return nil
}
