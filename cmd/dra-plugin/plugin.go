// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package draplugin

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/klog/v2"
)

const (
	// DefaultDeviceClassName is the DRA device class for CFM CXL shared memory.
	DefaultDeviceClassName = "cxl.seagate.com/cfm-shared-memory"

	// DefaultReconcileInterval is the default interval for reconciliation checks.
	DefaultReconcileInterval = 30 * time.Second
)

// PluginConfig holds the configuration for the DRA plugin.
type PluginConfig struct {
	CFMServiceURL      string
	NodeName           string
	DeviceClassName    string
	InsecureSkipVerify bool
	ReconcileInterval  time.Duration
}

// Plugin implements the Kubernetes DRA plugin logic for CFM shared memory.
// It discovers CXL memory capacity from cfm-service, allocates via the
// shared-memory DRA path, and tracks CDI device names for pod injection.
type Plugin struct {
	client          *CFMClient
	nodeName        string
	deviceClassName string
	reconcileTicker time.Duration

	mu          sync.Mutex
	allocations map[string]*allocationRecord // claimUID -> record

	reconcileStop chan struct{}
	reconcileDone chan struct{}
}

// allocationRecord tracks a single DRA allocation managed by this plugin.
type allocationRecord struct {
	UID            string
	Namespace      string
	ClaimName      string
	ApplianceID    string
	BladeID        string
	MemoryID       string
	AllocationID   string // CFM allocation UUID
	SizeMiB        int32
	CandidateNodes []string
	MappedHosts    []MappedHostEntry
}

// NewPlugin creates a new DRA plugin instance.
func NewPlugin(cfg PluginConfig) (*Plugin, error) {
	if cfg.CFMServiceURL == "" {
		return nil, fmt.Errorf("CFMServiceURL is required")
	}
	if cfg.DeviceClassName == "" {
		cfg.DeviceClassName = DefaultDeviceClassName
	}
	if cfg.ReconcileInterval == 0 {
		cfg.ReconcileInterval = DefaultReconcileInterval
	}

	return &Plugin{
		client:          NewCFMClient(cfg.CFMServiceURL, cfg.InsecureSkipVerify),
		nodeName:        cfg.NodeName,
		deviceClassName: cfg.DeviceClassName,
		reconcileTicker: cfg.ReconcileInterval,
		allocations:     make(map[string]*allocationRecord),
		reconcileStop:   make(chan struct{}),
		reconcileDone:   make(chan struct{}),
	}, nil
}

// CFMClient returns the underlying CFMClient for use by other components.
func (p *Plugin) CFMClient() *CFMClient {
	return p.client
}

// --- DRA Plugin Interface Methods ---

// Device represents a CXL shared memory device available for DRA allocation.
type Device struct {
	Name            string
	DeviceClassName string
	Attributes      map[string]string
	Capacity        map[string]int64
	ConnectedNodes  []string
}

// GetResources discovers available CXL shared memory capacity from cfm-service.
// It queries all appliances and blades, aggregates available memory, and returns
// a list of devices that the kubelet can place on this node.
func (p *Plugin) GetResources(ctx context.Context) ([]Device, error) {
	klog.V(2).InfoS("GetResources: querying cfm-service for available capacity")

	appliances, err := p.client.GetAppliances(ctx)
	if err != nil {
		return nil, fmt.Errorf("get appliances: %w", err)
	}

	var devices []Device

	for _, appl := range appliances {
		blades, err := p.client.GetBlades(ctx, appl.Id)
		if err != nil {
			klog.ErrorS(err, "GetResources: failed to get blades", "applianceId", appl.Id)
			continue
		}

		for _, blade := range blades {
			// Get resource blocks to compute available capacity
			blocks, err := p.client.GetMemoryResourceBlocks(ctx, appl.Id, blade.Id)
			if err != nil {
				klog.ErrorS(err, "GetResources: failed to get resource blocks", "bladeId", blade.Id)
				continue
			}

			// Aggregate available capacity from unallocated blocks
			var availableMiB int64
			for _, block := range blocks {
				if !block.IsAllocated {
					availableMiB += int64(block.SizeMiB)
				}
			}

			if availableMiB == 0 {
				continue
			}

			// Get connected hosts to determine which nodes can use this device
			ports, err := p.client.GetPorts(ctx, appl.Id, blade.Id)
			if err != nil {
				klog.ErrorS(err, "GetResources: failed to get ports", "bladeId", blade.Id)
				continue
			}

			// Build the list of connected node names from port LinkedPortUris.
			// Deduplicated and sorted: this list becomes the published
			// ResourceSlice's NodeSelector values, and every DaemonSet pod must
			// derive a byte-identical slice for the shared upsert to converge
			// instead of the pods rewriting each other's object forever.
			connectedNodes := sortedUniqueHostIDs(ports)

			// Only advertise this device if this node is connected (or if nodeName is empty)
			if p.nodeName != "" {
				nodeConnected := false
				for _, n := range connectedNodes {
					if n == p.nodeName {
						nodeConnected = true
						break
					}
				}
				if !nodeConnected {
					continue
				}
			}

			devices = append(devices, Device{
				Name:            fmt.Sprintf("%s/%s", appl.Id, blade.Id),
				DeviceClassName: p.deviceClassName,
				Attributes: map[string]string{
					"applianceId": appl.Id,
					"bladeId":     blade.Id,
					"portCount":   fmt.Sprintf("%d", len(ports)),
				},
				Capacity: map[string]int64{
					"cxl_seagate_shared_mem_mib": availableMiB,
				},
				ConnectedNodes: connectedNodes,
			})

			klog.V(3).InfoS("GetResources: device discovered",
				"device", devices[len(devices)-1].Name,
				"availableMiB", availableMiB,
				"connectedNodes", connectedNodes)
		}
	}

	klog.V(2).InfoS("GetResources: completed", "deviceCount", len(devices))
	return devices, nil
}

// AllocateRequest represents a DRA allocation request from the kubelet.
type AllocateRequest struct {
	UID            string
	Namespace      string
	ClaimName      string
	DeviceName     string   // "applianceID/bladeID"
	CandidateNodes []string // node names that can access this device
	SizeMiB        int32    // requested memory size in MiB
	QoS            int32    // quality of service (1, 2, 4, or 8)
}

// AllocateResponse is returned to the kubelet after a successful allocation.
type AllocateResponse struct {
	ClaimUID       string
	MemoryID       string
	AllocationID   string
	SizeMiB        int32
	CDIDevices     string // comma-separated CDI device names
	ContainerEdits []ContainerEdit
}

// ContainerEdit describes edits to apply to a container for device access.
type ContainerEdit struct {
	Env []EnvEntry
}

// EnvEntry is a key-value pair for container environment variables.
type EnvEntry struct {
	Name  string
	Value string
}

// Allocate handles a DRA allocation request by calling cfm-service to compose
// memory with the shared-memory DRA path.
func (p *Plugin) Allocate(ctx context.Context, req AllocateRequest) (*AllocateResponse, error) {
	klog.V(2).InfoS("Allocate",
		"claimUID", req.UID, "namespace", req.Namespace, "claimName", req.ClaimName,
		"deviceName", req.DeviceName, "sizeMiB", req.SizeMiB)

	p.mu.Lock()
	defer p.mu.Unlock()

	// Check for duplicate claim
	if _, exists := p.allocations[req.UID]; exists {
		return nil, fmt.Errorf("claim %s already allocated", req.UID)
	}

	// Parse appliance and blade from the device name
	applianceID, bladeID, err := parseDeviceName(req.DeviceName)
	if err != nil {
		return nil, fmt.Errorf("invalid device name %q: %w", req.DeviceName, err)
	}

	// Determine share count from the number of candidate nodes
	shareCount := int32(len(req.CandidateNodes))
	if shareCount <= 0 {
		shareCount = 1
	}

	// Default QoS if not specified
	qos := req.QoS
	if qos <= 0 {
		qos = 1
	}

	// Build the compose request
	cfmReq := ComposeMemoryRequest{
		MemorySizeMiB:  req.SizeMiB,
		QoS:            qos,
		ShareCount:     &shareCount,
		CandidateHosts: req.CandidateNodes,
		ClaimUid:       req.UID,
	}

	// Call cfm-service to compose memory
	region, err := p.client.ComposeMemory(ctx, applianceID, bladeID, cfmReq)
	if err != nil {
		return nil, fmt.Errorf("cfm-service ComposeMemory: %w", err)
	}

	// Record the allocation
	record := &allocationRecord{
		UID:            req.UID,
		Namespace:      req.Namespace,
		ClaimName:      req.ClaimName,
		ApplianceID:    applianceID,
		BladeID:        bladeID,
		MemoryID:       region.Id,
		AllocationID:   region.AllocationId,
		SizeMiB:        region.SizeMiB,
		CandidateNodes: req.CandidateNodes,
		MappedHosts:    region.MappedHostList,
	}
	p.allocations[req.UID] = record

	klog.V(2).InfoS("Allocate: success",
		"claimUID", req.UID, "memoryId", region.Id,
		"allocationId", region.AllocationId, "shareCount", shareCount)

	// Build CDI device list from mapped hosts using the CDI allocator
	cdiAlloc := NewCDIAllocator(p.client)
	cdiDevices := cdiAlloc.ResolveCDIDevices(region.MappedHostList)
	cdiDeviceNames := cdiAlloc.BuildCDIDeviceString(cdiDevices)

	// Build container edits with CDI device names and allocation metadata
	containerEdits := cdiAlloc.BuildContainerEdits(cdiDevices, region.AllocationId, region.Id, region.SizeMiB)

	return &AllocateResponse{
		ClaimUID:       req.UID,
		MemoryID:       region.Id,
		AllocationID:   region.AllocationId,
		SizeMiB:        region.SizeMiB,
		CDIDevices:     cdiDeviceNames,
		ContainerEdits: containerEdits,
	}, nil
}

// Deallocate tears down a DRA allocation by calling cfm-service to free the memory.
func (p *Plugin) Deallocate(ctx context.Context, claimUID string) error {
	klog.V(2).InfoS("Deallocate", "claimUID", claimUID)

	p.mu.Lock()
	record, exists := p.allocations[claimUID]
	if !exists {
		p.mu.Unlock()
		return fmt.Errorf("claim %s not found", claimUID)
	}
	delete(p.allocations, claimUID)
	p.mu.Unlock()

	// Call cfm-service to free the memory
	_, err := p.client.FreeMemory(ctx, record.ApplianceID, record.BladeID, record.MemoryID)
	if err != nil {
		klog.ErrorS(err, "Deallocate: failed to free memory from cfm-service",
			"memoryId", record.MemoryID, "allocationId", record.AllocationID)
		return fmt.Errorf("cfm-service FreeMemory: %w", err)
	}

	klog.V(2).InfoS("Deallocate: success",
		"claimUID", claimUID, "memoryId", record.MemoryID, "allocationId", record.AllocationID)
	return nil
}

// Reconcile periodically checks that local allocation state matches cfm-service.
// It runs in a goroutine until StopReconcile is called.
func (p *Plugin) Reconcile(ctx context.Context) {
	klog.V(2).InfoS("Reconcile: starting reconciliation loop",
		"interval", p.reconcileTicker)

	defer close(p.reconcileDone)

	ticker := time.NewTicker(p.reconcileTicker)
	defer ticker.Stop()

	for {
		select {
		case <-p.reconcileStop:
			klog.V(2).InfoS("Reconcile: stopping reconciliation loop")
			return
		case <-ticker.C:
			p.reconcileOnce(ctx)
		case <-ctx.Done():
			klog.V(2).InfoS("Reconcile: context done, stopping")
			return
		}
	}
}

func (p *Plugin) reconcileOnce(ctx context.Context) {
	klog.V(4).InfoS("Reconcile: running reconciliation check")

	p.mu.Lock()
	defer p.mu.Unlock()

	for uid, record := range p.allocations {
		// Verify the memory region still exists in cfm-service
		_, err := p.client.GetMemoryRegion(ctx, record.ApplianceID, record.BladeID, record.MemoryID)
		if err != nil {
			klog.ErrorS(err, "Reconcile: memory region not found in cfm-service, removing local record",
				"claimUID", uid, "memoryId", record.MemoryID)
			delete(p.allocations, uid)
		}
	}
}

// StopReconcile signals the reconciliation loop to stop and waits for it to exit.
func (p *Plugin) StopReconcile() {
	close(p.reconcileStop)
	<-p.reconcileDone
}

// --- Helpers ---

// parseDeviceName parses "applianceID/bladeID" from a device name.
func parseDeviceName(name string) (applianceID, bladeID string, err error) {
	parts := strings.Split(name, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("expected format applianceID/bladeID, got %q", name)
	}
	return parts[0], parts[1], nil
}

// sortedUniqueHostIDs extracts the CFM host IDs linked to a blade's ports,
// deduplicated and sorted. Host IDs equal the K8s node names because cxl-hosts
// are registered with customId set to the node name.
func sortedUniqueHostIDs(ports []PortInformation) []string {
	seen := make(map[string]struct{}, len(ports))
	var out []string
	for _, port := range ports {
		if port.LinkedPortUri == "" {
			continue
		}
		hostID := extractHostIDFromLinkedPortUri(port.LinkedPortUri)
		if hostID == "" {
			continue
		}
		if _, dup := seen[hostID]; dup {
			continue
		}
		seen[hostID] = struct{}{}
		out = append(out, hostID)
	}
	sort.Strings(out)
	return out
}

// extractHostIDFromLinkedPortUri extracts the host ID from a LinkedPortUri
// like "/cfm/v1/hosts/host-001/ports/port-0".
func extractHostIDFromLinkedPortUri(uri string) string {
	parts := strings.Split(uri, "/")
	// Format: ["", "cfm", "v1", "hosts", "host-001", "ports", "port-0"]
	for i, part := range parts {
		if part == "hosts" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func joinStrings(strs []string, sep string) string {
	if len(strs) == 0 {
		return ""
	}
	result := strs[0]
	for i := 1; i < len(strs); i++ {
		result += sep + strs[i]
	}
	return result
}
