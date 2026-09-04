// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package cxl_host

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// PMD_SIZE is the minimum alignment for DAX device sizes (2 MiB).
	PMDSize = 2 * 1024 * 1024

	// SysfsDaxBusPath is the sysfs path for DAX devices.
	SysfsDaxBusPath = "/sys/bus/dax/devices"
)

// DaxSplitter defines the interface for splitting DAX regions into isolated
// sub-devices. The kernel API only allocates by capacity, so if the desired
// region has an offset, a dummy "pad" device must be created first.
type DaxSplitter interface {
	// Split creates isolated DAX sub-devices from a region.
	// sizes is the list of capacities in bytes. If BaseOffset > 0, a dummy
	// pad device of size BaseOffset is created first so that subsequent
	// devices are allocated after the offset.
	// Returns the device basenames (e.g. "dax0.1") of the created/modified
	// DAX devices (excluding the pad device if one was created), and the
	// resolved dax_region sysfs path.
	Split(inputPath string, baseOffset int64, sizes []int64) ([]string, string, error)

	// Destroy shrinks and deletes the named DAX sub-devices.
	// deviceNames are the basename of the dax devices, e.g. "dax0.1".
	Destroy(regionPath string, deviceNames []string) error
}

// SysfsDaxSplitter reads and writes sysfs to manage DAX region splitting.
type SysfsDaxSplitter struct{}

// FakeDaxSplitter is a no-op implementation for CI/testing.
type FakeDaxSplitter struct {
	CreatedDevices []string
}

// --- SysfsDaxSplitter implementation ---

// Split implements the sysfs-based DAX splitting algorithm from split_dax.sh.
func (s *SysfsDaxSplitter) Split(inputPath string, baseOffset int64, sizes []int64) ([]string, string, error) {
	// 1. Resolve region path.
	regionPath, err := resolveRegionPath(inputPath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve region path: %w", err)
	}

	// 2. Pre-flight checks.
	regionID, err := readRegionId(regionPath)
	if err != nil {
		return nil, "", fmt.Errorf("read region id: %w", err)
	}

	regionTotal, err := readRegionSize(regionPath)
	if err != nil {
		return nil, "", fmt.Errorf("read region size: %w", err)
	}

	_ = regionTotal // used for validation below

	// 3. Validate sizes.
	totalRequested := baseOffset
	for _, sz := range sizes {
		if sz%PMDSize != 0 {
			return nil, "", fmt.Errorf("size %d is not PMD_SIZE-aligned (must be multiple of %d)", sz, PMDSize)
		}
		totalRequested += sz
	}

	if totalRequested > regionTotal {
		return nil, "", fmt.Errorf("total requested %d exceeds region size %d", totalRequested, regionTotal)
	}

	// 4. Build the full size list: pad device (if offset > 0) + requested sizes.
	allSizes := []int64{}
	if baseOffset > 0 {
		if baseOffset%PMDSize != 0 {
			return nil, "", fmt.Errorf("base offset %d is not PMD_SIZE-aligned", baseOffset)
		}
		allSizes = append(allSizes, baseOffset) // pad device
	}
	allSizes = append(allSizes, sizes...)

	// 5. Discover existing child devices.
	existingDevs, err := discoverDevices(regionID)
	if err != nil {
		return nil, "", fmt.Errorf("discover devices: %w", err)
	}

	// 6. Unbind drivers if needed.
	if err := unbindDrivers(existingDevs); err != nil {
		return nil, "", fmt.Errorf("unbind drivers: %w", err)
	}

	// 7. Execution plan.
	createdDevices, err := executeSplit(regionPath, regionID, existingDevs, allSizes)
	if err != nil {
		return nil, "", fmt.Errorf("execute split: %w", err)
	}

	// 8. If we created a pad device, exclude it from the result.
	result := createdDevices
	if baseOffset > 0 && len(result) > 0 {
		result = result[1:] // skip the pad device
	}

	// 9. Rebind the resulting device(s) to device_dax so their /dev/daxN.M
	// character nodes are (re)created. The split had to unbind the driver in
	// order to resize/create devices; without rebinding there is no device
	// node for the CDI spec to bind-mount into the container.
	if err := bindDriver(result); err != nil {
		return nil, "", fmt.Errorf("bind device_dax: %w", err)
	}

	return result, regionPath, nil
}

// Destroy shrinks and deletes the named DAX sub-devices.
// The kernel requires that the original device (lowest index) cannot be deleted
// while other devices exist. Destroy shrinks devices to 0, deletes non-original
// devices (highest index first), and restores the original to full region size
// if it was the last remaining device.
func (s *SysfsDaxSplitter) Destroy(regionPath string, deviceNames []string) error {
	// Read the region size so we can restore the original device if needed.
	regionSize, err := readRegionSize(regionPath)
	if err != nil {
		return fmt.Errorf("read region size: %w", err)
	}

	// Find the original device (lowest index).
	originalDev := deviceNames[0]
	for _, dev := range deviceNames {
		if extractDeviceIndex(dev) < extractDeviceIndex(originalDev) {
			originalDev = dev
		}
	}

	// Build a set of devices to destroy.
	toDestroy := make(map[string]bool)
	for _, dev := range deviceNames {
		toDestroy[dev] = true
	}

	// Sort in reverse order so we delete highest index first.
	sorted := make([]string, len(deviceNames))
	copy(sorted, deviceNames)
	sort.Sort(sort.Reverse(sort.StringSlice(sorted)))

	for _, devName := range sorted {
		devDir := filepath.Join(SysfsDaxBusPath, devName)

		// Shrink to 0.
		if err := writeSysfsFile(filepath.Join(devDir, "size"), "0"); err != nil {
			return fmt.Errorf("shrink %s: %w", devName, err)
		}

		// Skip the original device — we handle it below.
		if devName == originalDev {
			continue
		}

		// Delete non-original device.
		if err := writeSysfsFile(filepath.Join(regionPath, "dax_region", "delete"), devName); err != nil {
			return fmt.Errorf("delete %s: %w", devName, err)
		}
	}

	// If the original device was in the destroy list, check if we need to
	// restore it to full region size.
	if toDestroy[originalDev] {
		// Discover current devices to check if any remain.
		regionID, err := readRegionId(regionPath)
		if err != nil {
			return fmt.Errorf("read region id for restore check: %w", err)
		}

		remaining, err := discoverDevices(regionID)
		if err != nil {
			return fmt.Errorf("discover devices for restore check: %w", err)
		}

		// If only the original device remains, restore it to full region size.
		if len(remaining) == 1 && remaining[0] == originalDev {
			originalDir := filepath.Join(SysfsDaxBusPath, originalDev)
			if err := writeSysfsFile(filepath.Join(originalDir, "size"), fmt.Sprintf("%d", regionSize)); err != nil {
				return fmt.Errorf("restore %s to region size: %w", originalDev, err)
			}
		}
		// If other devices remain, the original device stays at size 0.
		// The space is effectively freed for the remaining allocations.
	}

	return nil
}

// --- FakeDaxSplitter implementation ---

func (f *FakeDaxSplitter) Split(inputPath string, baseOffset int64, sizes []int64) ([]string, string, error) {
	devices := make([]string, 0, len(sizes))
	for i := range sizes {
		devices = append(devices, fmt.Sprintf("dax0.%d", i))
	}
	f.CreatedDevices = append(f.CreatedDevices, devices...)
	regionPath, _ := resolveRegionPath(inputPath)
	if regionPath == "" {
		regionPath = inputPath
	}
	return devices, regionPath, nil
}

func (f *FakeDaxSplitter) Destroy(regionPath string, deviceNames []string) error {
	return nil
}

// --- Internal helper functions ---

// resolveRegionPath resolves a dax device or region path to its dax_region sysfs path.
// The returned path is the directory that contains the "dax_region" subdirectory.
func resolveRegionPath(inputPath string) (string, error) {
	if inputPath == "" {
		return "", fmt.Errorf("empty input path")
	}

	// Check if it's already a region device.
	if info, err := os.Stat(filepath.Join(inputPath, "dax_region")); err == nil && info.IsDir() {
		return inputPath, nil
	}

	// Resolve the real sysfs path.
	realDev, err := filepath.EvalSymlinks(inputPath)
	if err != nil {
		return "", fmt.Errorf("eval symlinks: %w", err)
	}

	// Walk up the sysfs tree to find the parent dax_region directory.
	tmp := realDev
	for tmp != "/" && tmp != "." {
		if info, err := os.Stat(filepath.Join(tmp, "dax_region")); err == nil && info.IsDir() {
			return tmp, nil
		}
		parent := filepath.Dir(tmp)
		if parent == tmp {
			break // prevent infinite loop (e.g. filepath.Dir(".") == ".")
		}
		tmp = parent
	}

	return "", fmt.Errorf("cannot find parent dax_region for: %s", inputPath)
}

// readRegionId reads the dax_region/id file.
func readRegionId(regionPath string) (string, error) {
	data, err := os.ReadFile(filepath.Join(regionPath, "dax_region", "id"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// readRegionSize reads the dax_region/size file.
func readRegionSize(regionPath string) (int64, error) {
	data, err := os.ReadFile(filepath.Join(regionPath, "dax_region", "size"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
}

// discoverDevices finds all dax<ID>.<N> devices under /sys/bus/dax/devices/.
func discoverDevices(regionID string) ([]string, error) {
	pattern := filepath.Join(SysfsDaxBusPath, "dax"+regionID+".*")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}

	devs := make([]string, 0, len(matches))
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && info.IsDir() {
			devs = append(devs, filepath.Base(m))
		}
	}

	// Sort numerically by the .N part.
	sort.Slice(devs, func(i, j int) bool {
		ni := extractDeviceIndex(devs[i])
		nj := extractDeviceIndex(devs[j])
		return ni < nj
	})

	return devs, nil
}

// extractDeviceIndex extracts the numeric index from "dax0.3" -> 3.
func extractDeviceIndex(devName string) int {
	parts := strings.Split(devName, ".")
	if len(parts) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(parts[1])
	return n
}

// DeviceDaxDriver is the DAX character-device driver. Binding a DAX device to
// it (re)creates the device's /dev/daxN.M node for user-space mmap access.
const DeviceDaxDriver = "device_dax"

// bindDriver binds the named DAX devices to the device_dax driver so their
// /dev/daxN.M character nodes exist. Devices already bound are skipped.
func bindDriver(devNames []string) error {
	bindPath := filepath.Join(SysfsDaxBusPath, "..", "drivers", DeviceDaxDriver, "bind")
	bound := false
	for _, devName := range devNames {
		// Skip devices that already have a driver bound.
		if _, err := os.Stat(filepath.Join(SysfsDaxBusPath, devName, "driver")); err == nil {
			continue
		}
		if err := writeSysfsFile(bindPath, devName); err != nil {
			return fmt.Errorf("bind %s to %s: %w", devName, DeviceDaxDriver, err)
		}
		bound = true
	}
	if bound {
		// Give the kernel a moment to create the /dev nodes.
		time.Sleep(200 * time.Millisecond)
	}
	return nil
}

// unbindDrivers unbinds any driver bound to the given DAX devices.
func unbindDrivers(devNames []string) error {
	for _, devName := range devNames {
		driverLink := filepath.Join(SysfsDaxBusPath, devName, "driver")
		target, err := filepath.EvalSymlinks(driverLink)
		if errors.Is(err, os.ErrNotExist) {
			continue // no driver bound
		}
		if err != nil {
			return fmt.Errorf("read driver link for %s: %w", devName, err)
		}

		drvName := filepath.Base(target)
		unbindPath := filepath.Join(SysfsDaxBusPath, "..", "drivers", drvName, "unbind")
		if err := writeSysfsFile(unbindPath, devName); err != nil {
			return fmt.Errorf("unbind %s from %s: %w", devName, drvName, err)
		}
	}
	return nil
}

// executeSplit performs the actual DAX device creation/resizing.
// Returns device basenames (e.g. "dax0.1").
func executeSplit(regionPath, regionID string, existingDevs []string, sizes []int64) ([]string, error) {
	count := len(sizes)

	// Remove extra devices if existing count > desired count.
	if len(existingDevs) > count {
		for i := len(existingDevs) - 1; i >= count; i-- {
			devName := existingDevs[i]
			devDir := filepath.Join(SysfsDaxBusPath, devName)

			// Shrink to 0.
			if err := writeSysfsFile(filepath.Join(devDir, "size"), "0"); err != nil {
				return nil, fmt.Errorf("shrink extra device %s: %w", devName, err)
			}

			// Delete.
			if err := writeSysfsFile(filepath.Join(regionPath, "dax_region", "delete"), devName); err != nil {
				return nil, fmt.Errorf("delete extra device %s: %w", devName, err)
			}
		}
		existingDevs = existingDevs[:count]
	}

	// Resize existing devices.
	for i := 0; i < len(existingDevs); i++ {
		devName := existingDevs[i]
		targetSize := sizes[i]
		devDir := filepath.Join(SysfsDaxBusPath, devName)

		if err := writeSysfsFile(filepath.Join(devDir, "size"), fmt.Sprintf("%d", targetSize)); err != nil {
			return nil, fmt.Errorf("resize %s: %w", devName, err)
		}
	}

	// Create new devices.
	for i := len(existingDevs); i < count; i++ {
		targetSize := sizes[i]

		// Create new device.
		if err := writeSysfsFile(filepath.Join(regionPath, "dax_region", "create"), "1"); err != nil {
			return nil, fmt.Errorf("create new device: %w", err)
		}

		// Brief pause to let the kernel create the device.
		time.Sleep(100 * time.Millisecond)

		// Find the newly created device (highest index).
		newDev, err := findNewDevice(regionID, existingDevs)
		if err != nil {
			return nil, fmt.Errorf("find new device: %w", err)
		}

		existingDevs = append(existingDevs, newDev)

		// Set size.
		if err := writeSysfsFile(filepath.Join(SysfsDaxBusPath, newDev, "size"), fmt.Sprintf("%d", targetSize)); err != nil {
			return nil, fmt.Errorf("set size on new device %s: %w", newDev, err)
		}
	}

	// Return basenames.
	return existingDevs, nil
}

// findNewDevice discovers the newly created DAX device after a create call.
func findNewDevice(regionID string, knownDevs []string) (string, error) {
	pattern := filepath.Join(SysfsDaxBusPath, "dax"+regionID+".*")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", err
	}

	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && info.IsDir() {
			devName := filepath.Base(m)
			isKnown := false
			for _, kd := range knownDevs {
				if kd == devName {
					isKnown = true
					break
				}
			}
			if !isKnown {
				return devName, nil
			}
		}
	}

	return "", errors.New("failed to detect new device after create")
}

// writeSysfsFile writes a string to a sysfs file.
func writeSysfsFile(path string, value string) error {
	return os.WriteFile(path, []byte(value), 0o644)
}
