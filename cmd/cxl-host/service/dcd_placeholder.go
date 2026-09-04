// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package cxl_host

import "errors"

// ErrDcdNotImplemented is returned by the DCD placeholder when the actual
// CXL 3.0+ Dynamic Capacity Device implementation is not yet available.
var ErrDcdNotImplemented = errors.New("DCD (Dynamic Capacity Device) support not yet implemented")

// DcdManager defines the interface for CXL 3.0+ Dynamic Capacity Device
// operations. DCD-capable devices use the kernel's DCD subsystem instead of
// sysfs DAX region splitting to create isolated capacity windows.
type DcdManager interface {
	// CreateCapacity creates an isolated capacity window on a DCD device.
	// devicePath is the sysfs path to the DCD device.
	// offset and size define the window within the device's address space.
	// Returns the device path that containers can mmap.
	CreateCapacity(devicePath string, offset int64, size int64) (string, error)

	// DestroyCapacity removes a previously created capacity window.
	DestroyCapacity(windowPath string) error

	// IsDcdSupported checks if the given CXL device (identified by BDF)
	// has Dynamic Capacity Device capability.
	IsDcdSupported(bdf string) bool
}

// DcdPlaceholder is a stub implementation that always reports DCD as
// unsupported. Replace with a real implementation when the DCD sysfs
// interface is available.
type DcdPlaceholder struct{}

// NewDcdPlaceholder creates a new DCD placeholder instance.
func NewDcdPlaceholder() DcdManager {
	return &DcdPlaceholder{}
}

func (p *DcdPlaceholder) IsDcdSupported(bdf string) bool {
	return false
}

func (p *DcdPlaceholder) CreateCapacity(devicePath string, offset int64, size int64) (string, error) {
	return "", ErrDcdNotImplemented
}

func (p *DcdPlaceholder) DestroyCapacity(windowPath string) error {
	return ErrDcdNotImplemented
}
