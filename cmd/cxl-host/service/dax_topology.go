// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package cxl_host

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"k8s.io/klog/v2"
)

// normalizeBDF strips the "0000:" domain prefix from a PCI BDF so that
// "0000:15:00.0" becomes "15:00.0". This matches the short BDF format
// produced by BDtoBDF() from URL-safe chunk IDs (e.g. "15-00" → "15:00.0"),
// ensuring daxRegionMap lookups succeed.
func normalizeBDF(bdf string) string {
	return strings.TrimPrefix(bdf, "0000:")
}

// DiscoverDaxRegions builds a map of CXL device BDF → DAX region sysfs path
// by walking the CXL bus topology under /sys/bus/cxl/. It returns an empty map
// on systems without CXL devices.
func DiscoverDaxRegions() map[string]string {
	result := make(map[string]string)

	memDevBDFs := discoverCxlMemDeviceBDFs()
	if len(memDevBDFs) == 0 {
		klog.InfoS("No CXL mem devices on /sys/bus/cxl/devices, trying hmem fallback")
		return discoverDaxRegionsFromHmem()
	}

	regionBDFMap := discoverCxlRegionToBDFs(memDevBDFs)

	for regionName, bdfList := range regionBDFMap {
		daxRegionPath := getCxlRegionDaxRegionPath(regionName)
		if daxRegionPath == "" {
			continue
		}
		for _, bdf := range bdfList {
			result[normalizeBDF(bdf)] = daxRegionPath
		}
	}

	// Fallback: for any CXL memory device not mapped above, try direct sysfs matching.
	for bdf := range memDevBDFs {
		nbdf := normalizeBDF(bdf)
		if result[nbdf] != "" {
			continue
		}
		if path := fallbackDaxRegionForBDF(bdf); path != "" {
			result[nbdf] = path
		}
	}

	// Last-resort: if there's exactly one CXL memory device and one DAX region, map them.
	if len(result) == 0 && len(memDevBDFs) == 1 {
		singleDaxRegion := getSingleDaxRegion()
		if singleDaxRegion != "" {
			for bdf := range memDevBDFs {
				result[normalizeBDF(bdf)] = singleDaxRegion
				break
			}
		}
	}

	return result
}

// getSingleDaxRegion returns the DAX region sysfs path for the first region
// with a valid dax_region symlink. Used as a last-resort fallback for flat
// CXL topologies.
func getSingleDaxRegion() string {
	members, err := os.ReadDir("/sys/bus/cxl/devices")
	if err != nil {
		return ""
	}

	for _, m := range members {
		if !strings.HasPrefix(m.Name(), "region") {
			continue
		}
		if path := getCxlRegionDaxRegionPath(m.Name()); path != "" {
			return path
		}
	}

	return ""
}

// discoverCxlMemDeviceBDFs scans /sys/bus/cxl/devices/mem{N} and extracts
// the PCI BDF from the dev symlink. Returns a map of BDF → mem device name.
func discoverCxlMemDeviceBDFs() map[string]string {
	result := make(map[string]string)
	members, err := os.ReadDir("/sys/bus/cxl/devices")
	if err != nil {
		return result
	}

	for _, m := range members {
		if !strings.HasPrefix(m.Name(), "mem") {
			continue
		}
		devLink := filepath.Join("/sys/bus/cxl/devices", m.Name(), "dev")
		target, err := filepath.EvalSymlinks(devLink)
		if err != nil {
			continue
		}
		// The symlink target contains the PCI BDF in the path, e.g.:
		// /sys/devices/pci0000:14/0000:14:02.0/0000:15:00.0/mem0/dev
		bdf := extractBDFFromPath(target)
		if bdf != "" {
			result[bdf] = m.Name()
		}
	}

	return result
}

// extractBDFFromPath extracts the PCI BDF (e.g. "0000:15:00.0") from a sysfs path.
func extractBDFFromPath(path string) string {
	// The path contains directories like "0000:15:00.0"
	parts := strings.Split(path, "/")
	for i := len(parts) - 2; i >= 1; i-- {
		// Look for the mem{N} directory, the parent is the BDF
		if strings.HasPrefix(parts[i], "mem") {
			bdf := parts[i-1]
			if strings.Count(bdf, ":") == 2 && strings.Contains(bdf, ".") {
				return bdf
			}
		}
	}
	// Fallback: find the last component that looks like a BDF
	for i := len(parts) - 1; i >= 1; i-- {
		if strings.Count(parts[i], ":") == 2 && strings.Contains(parts[i], ".") {
			return parts[i]
		}
	}
	return ""
}

// discoverCxlRegionToBDFs maps each CXL region to its member BDFs by
// tracing the region → decoder → CXL memory device chain.
func discoverCxlRegionToBDFs(memDevBDFs map[string]string) map[string][]string {
	result := make(map[string][]string)
	members, err := os.ReadDir("/sys/bus/cxl/devices")
	if err != nil {
		return result
	}

	for _, m := range members {
		if !strings.HasPrefix(m.Name(), "region") {
			continue
		}
		regionPath := filepath.Join("/sys/bus/cxl/devices", m.Name())
		bdfList := resolveRegionBDFs(regionPath, m.Name(), memDevBDFs)
		if len(bdfList) > 0 {
			result[m.Name()] = bdfList
		}
	}

	return result
}

// resolveRegionBDFs traces a CXL region's decoder chain to find member BDFs.
func resolveRegionBDFs(regionPath, regionName string, memDevBDFs map[string]string) []string {
	var bdfs []string
	seenBDF := make(map[string]bool)

	// Read interleave_ways to know how many targets to expect.
	ways := 1
	if data, err := os.ReadFile(filepath.Join(regionPath, "interleave_ways")); err == nil {
		fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &ways)
	}

	// Collect all target decoders for this region.
	for i := 0; i < ways; i++ {
		targetFile := filepath.Join(regionPath, fmt.Sprintf("target%d", i))
		targetData, err := os.ReadFile(targetFile)
		if err != nil {
			continue
		}
		targetName := strings.TrimSpace(string(targetData))

		// Trace the decoder chain down to a CXL memory device.
		bdf := traceDecoderToMemDevice(targetName, memDevBDFs)
		if bdf != "" && !seenBDF[bdf] {
			seenBDF[bdf] = true
			bdfs = append(bdfs, bdf)
		}
	}

	// Fallback: if we couldn't trace through decoders, try matching by
	// looking at the region's access entries which point to CXL memory devices.
	if len(bdfs) == 0 {
		for i := 0; i < ways; i++ {
			accessFile := filepath.Join(regionPath, fmt.Sprintf("access%d", i))
			entries, err := os.ReadDir(accessFile)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				// access entries are symlinks to decoder regions under mem devices
				link := filepath.Join(accessFile, entry.Name())
				target, err := filepath.EvalSymlinks(link)
				if err != nil {
					continue
				}
				// The target path contains the mem device name
				for memName, bdf := range memDevBDFs {
					_ = bdf // already have the BDF from memDevBDFs
					if strings.Contains(target, memName) && !seenBDF[bdf] {
						seenBDF[bdf] = true
						bdfs = append(bdfs, bdf)
					}
				}
			}
		}
	}

	// Final fallback: if still no BDFs found, try to match by NUMA node.
	if len(bdfs) == 0 {
		bdfs = matchRegionByNuma(regionName, memDevBDFs)
	}

	return bdfs
}

// traceDecoderToMemDevice follows a decoder name down to a CXL memory device.
func traceDecoderToMemDevice(decoderName string, memDevBDFs map[string]string) string {
	decoderPath := filepath.Join("/sys/bus/cxl/devices", decoderName)

	// Build a reverse map: mem device name → BDF
	memToBDF := make(map[string]string)
	for bdf, memName := range memDevBDFs {
		memToBDF[memName] = bdf
	}

	// Walk the decoder tree to find leaf endpoints that point to mem devices.
	// The decoder hierarchy: decoder → port → endpoint → decoder → ... → mem{N}
	var walk func(path string) string
	walk = func(path string) string {
		entries, err := os.ReadDir(path)
		if err != nil {
			return ""
		}
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, "target") {
				// Read the target name
				targetData, err := os.ReadFile(filepath.Join(path, name))
				if err != nil {
					continue
				}
				target := strings.TrimSpace(string(targetData))
				// Check if the target is a mem device
				if strings.HasPrefix(target, "mem") {
					return memToBDF[target]
				}
				// Recurse into the target decoder
				targetPath := filepath.Join("/sys/bus/cxl/devices", target)
				if bdf := walk(targetPath); bdf != "" {
					return bdf
				}
			}
		}
		return ""
	}

	return walk(decoderPath)
}

// matchRegionByNuma tries to match a region to BDFs via NUMA node affinity.
func matchRegionByNuma(regionName string, memDevBDFs map[string]string) []string {
	regionPath := filepath.Join("/sys/bus/cxl/devices", regionName)

	// Read the region's NUMA node from the dax_region target_node.
	daxRegionPath := filepath.Join(regionPath, "dax_region")
	targetNodeFile := filepath.Join(daxRegionPath, "..", "dax_region0", "dax0.0", "target_node")
	if _, err := os.Stat(targetNodeFile); err != nil {
		// Try the CXL dax_region0 path
		daxRegion0 := filepath.Join(regionPath, "dax_region0")
		entries, err := os.ReadDir(daxRegion0)
		if err != nil {
			return nil
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "dax") && !strings.Contains(e.Name(), "region") {
				targetNodeFile = filepath.Join(daxRegion0, e.Name(), "target_node")
				break
			}
		}
	}

	data, err := os.ReadFile(targetNodeFile)
	if err != nil {
		return nil
	}
	numaNode := strings.TrimSpace(string(data))
	if numaNode == "" {
		return nil
	}

	// Match mem devices by NUMA node.
	var bdfs []string
	for memName, bdf := range memDevBDFs {
		memNumaFile := filepath.Join("/sys/bus/cxl/devices", memName, "numa_node")
		memNumaData, err := os.ReadFile(memNumaFile)
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(memNumaData)) == numaNode {
			bdfs = append(bdfs, bdf)
		}
	}

	return bdfs
}

// getCxlRegionDaxRegionPath returns the DAX region sysfs path for a CXL region.
// It handles both direct symlink and nested dax_region{N} sysfs topologies.
func getCxlRegionDaxRegionPath(regionName string) string {
	regionPath := filepath.Join("/sys/bus/cxl/devices", regionName)

	daxRegionLink := filepath.Join(regionPath, "dax_region")
	if target, err := filepath.EvalSymlinks(daxRegionLink); err == nil {
		if _, err := os.Stat(filepath.Join(target, "id")); err == nil {
			return target
		}
	}

	// Try nested topology: {region}/dax_region{N}/dax_region/
	// Return the dax_region{N} directory (parent of dax_region/)
	entries, err := os.ReadDir(regionPath)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "dax_region") {
			continue
		}
		nestedDir := filepath.Join(regionPath, e.Name())
		nestedDaxRegion := filepath.Join(nestedDir, "dax_region")
		if _, err := os.Stat(nestedDaxRegion); err == nil {
			if _, err := os.Stat(filepath.Join(nestedDaxRegion, "id")); err == nil {
				// Return the parent of dax_region/ (i.e., the dax_region{N} dir)
				resolved, _ := filepath.EvalSymlinks(nestedDir)
				return resolved
			}
		}
	}

	return ""
}

// fallbackDaxRegionForBDF tries to find a DAX region for a BDF by matching
// the CXL device's memory base address against DAX region address ranges.
func fallbackDaxRegionForBDF(bdf string) string {
	// Build a map of DAX region paths → their parent CXL region names
	daxRegions := discoverDaxRegionsFromSysfs()

	// For each DAX region, check if the parent CXL region contains this BDF
	for daxPath, regionName := range daxRegions {
		regionPath := filepath.Join("/sys/bus/cxl/devices", regionName)
		bdfList := resolveRegionBDFs(regionPath, regionName, discoverCxlMemDeviceBDFs())
		for _, rbdf := range bdfList {
			if rbdf == bdf {
				return daxPath
			}
		}
	}

	return ""
}

// discoverDaxRegionsFromSysfs scans for dax_region directories under CXL regions.
// Handles both direct symlink and nested dax_region{N} topologies.
func discoverDaxRegionsFromSysfs() map[string]string {
	result := make(map[string]string)
	members, err := os.ReadDir("/sys/bus/cxl/devices")
	if err != nil {
		return result
	}

	for _, m := range members {
		if !strings.HasPrefix(m.Name(), "region") {
			continue
		}
		if path := getCxlRegionDaxRegionPath(m.Name()); path != "" {
			result[path] = m.Name()
		}
	}

	return result
}

// hmemDaxRegion represents an hmem-backed DAX region discovered from sysfs.
type hmemDaxRegion struct {
	path     string
	numaNode int
}

// discoverCxlBDFsFromPCI scans PCI sysfs for devices with CXL Memory Device
// class (0x0502xx) and returns their BDFs.
func discoverCxlBDFsFromPCI() []string {
	var bdfs []string
	entries, err := os.ReadDir("/sys/devices")
	if err != nil {
		return bdfs
	}

	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "pci") {
			continue
		}
		bdfs = append(bdfs, findCxlDevicesInPCIBus(filepath.Join("/sys/devices", e.Name()))...)
	}

	return bdfs
}

// findCxlDevicesInPCIBus recursively walks a PCI bus sysfs tree looking for
// devices with class 0x0502xx (CXL Memory Device).
func findCxlDevicesInPCIBus(busPath string) []string {
	var bdfs []string
	entries, err := os.ReadDir(busPath)
	if err != nil {
		return bdfs
	}

	for _, e := range entries {
		entryPath := filepath.Join(busPath, e.Name())
		// Check if this is a PCI device (has a class file and BDF-like name).
		if strings.Count(e.Name(), ":") == 2 && strings.Contains(e.Name(), ".") {
			classData, err := os.ReadFile(filepath.Join(entryPath, "class"))
			if err == nil {
				classHex := strings.TrimSpace(string(classData))
				// PCI class 0x0502xx = CXL Memory Device.
				if strings.HasPrefix(strings.ToLower(classHex), "0x0502") {
					bdfs = append(bdfs, e.Name())
				}
			}
		}
		// Recurse into subdirectories (e.g., bridge devices).
		if e.IsDir() {
			bdfs = append(bdfs, findCxlDevicesInPCIBus(entryPath)...)
		}
	}

	return bdfs
}

// discoverHmemDaxRegions scans /sys/devices/platform/ for hmem.{N} devices
// and returns their DAX region sysfs paths.
func discoverHmemDaxRegions() []hmemDaxRegion {
	var regions []hmemDaxRegion
	entries, err := os.ReadDir("/sys/devices/platform")
	if err != nil {
		return regions
	}

	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "hmem.") {
			continue
		}
		hmemPath := filepath.Join("/sys/devices/platform", e.Name())
		daxRegionPath := filepath.Join(hmemPath, "dax_region")

		// Verify this is a valid dax_region directory.
		if _, err := os.Stat(filepath.Join(daxRegionPath, "id")); err != nil {
			continue
		}

		// Resolve the symlink to get the actual sysfs path.
		resolved, err := filepath.EvalSymlinks(daxRegionPath)
		if err != nil {
			resolved = daxRegionPath
		}

		// Read NUMA node for matching.
		numa := -1
		numaData, err := os.ReadFile(filepath.Join(hmemPath, "numa_node"))
		if err == nil {
			numa, _ = strconv.Atoi(strings.TrimSpace(string(numaData)))
		}

		regions = append(regions, hmemDaxRegion{
			path:     resolved,
			numaNode: numa,
		})
	}

	return regions
}

// getPCIDeviceNumaNode reads the numa_node file for a PCI device given its BDF.
func getPCIDeviceNumaNode(bdf string) int {
	// Search for the device under /sys/devices/pci*/
	entries, err := os.ReadDir("/sys/devices")
	if err != nil {
		return -1
	}

	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "pci") {
			continue
		}
		if numa := findPCIDeviceNuma(filepath.Join("/sys/devices", e.Name()), bdf); numa >= 0 {
			return numa
		}
	}

	return -1
}

// findPCIDeviceNuma recursively searches a PCI bus tree for a device with the
// given BDF and returns its NUMA node.
func findPCIDeviceNuma(dir, bdf string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return -1
	}

	for _, e := range entries {
		if e.Name() == bdf {
			numaData, err := os.ReadFile(filepath.Join(dir, e.Name(), "numa_node"))
			if err == nil {
				numa, _ := strconv.Atoi(strings.TrimSpace(string(numaData)))
				return numa
			}
			return -1
		}
		if e.IsDir() {
			if numa := findPCIDeviceNuma(filepath.Join(dir, e.Name()), bdf); numa >= 0 {
				return numa
			}
		}
	}

	return -1
}

// discoverDaxRegionsFromHmem discovers BDF → DAX region mappings when the CXL
// bus has no mem{N} entries by scanning PCI sysfs for CXL Memory Device class
// entries and matching them against hmem-backed DAX regions.
func discoverDaxRegionsFromHmem() map[string]string {
	result := make(map[string]string)

	cxlBDFs := discoverCxlBDFsFromPCI()
	if len(cxlBDFs) == 0 {
		klog.InfoS("hmem fallback: no CXL PCI devices found")
		return result
	}
	klog.InfoS("hmem fallback: found CXL PCI devices", "bdfs", cxlBDFs)

	hmemDaxRegions := discoverHmemDaxRegions()
	if len(hmemDaxRegions) == 0 {
		klog.InfoS("hmem fallback: no hmem DAX regions found")
		return result
	}
	klog.InfoS("hmem fallback: found hmem DAX regions", "count", len(hmemDaxRegions))

	// Step 3: Map CXL BDFs to hmem DAX regions.
	// If there's a 1:1 mapping, pair them directly.
	// If there are multiple BDFs and one hmem region, map all BDFs to it.
	// If there are multiple hmem regions, match by NUMA node.
	if len(cxlBDFs) == 1 && len(hmemDaxRegions) == 1 {
		// Simplest case: one CXL device, one hmem region.
		for _, bdf := range cxlBDFs {
			result[normalizeBDF(bdf)] = hmemDaxRegions[0].path
		}
		return result
	}

	// Multiple BDFs, single hmem region — map all to it.
	if len(hmemDaxRegions) == 1 {
		for _, bdf := range cxlBDFs {
			result[normalizeBDF(bdf)] = hmemDaxRegions[0].path
		}
		return result
	}

	// Multiple hmem regions — try NUMA-based matching.
	for _, bdf := range cxlBDFs {
		numa := getPCIDeviceNumaNode(bdf)
		matched := false
		for _, hr := range hmemDaxRegions {
			if hr.numaNode == numa {
				result[normalizeBDF(bdf)] = hr.path
				matched = true
				break
			}
		}
		if !matched && len(hmemDaxRegions) > 0 {
			// No NUMA match — fall back to first region.
			result[normalizeBDF(bdf)] = hmemDaxRegions[0].path
		}
	}

	return result
}
