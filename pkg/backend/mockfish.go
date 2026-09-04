// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
	"k8s.io/klog/v2"
)

// mockfishService implements BackendOperations using an in-memory topology
// for testing without real hardware.
type mockfishService struct {
	service       commonService
	mu            sync.Mutex
	topo          *MockTopology
	memoryRegions map[string]*MockMemoryRegion
	assignments   map[string][]string // memoryId -> []portId
}

// MockTopology is the JSON-loaded topology description.
type MockTopology struct {
	Appliances []MockAppliance `json:"appliances"`
}

// MockAppliance describes a single appliance in the mock topology.
type MockAppliance struct {
	ID          string      `json:"id"`
	SerialNum   string      `json:"serialNumber"`
	EnclosureSN string      `json:"enclosureSerialNumber"`
	Blades      []MockBlade `json:"blades"`
}

// MockBlade describes a single blade with resource blocks and ports.
type MockBlade struct {
	ID             string              `json:"id"`
	SerialNum      string              `json:"serialNumber"`
	Ports          []MockBladePort     `json:"ports"`
	CapacityMiB    int32               `json:"capacityMiB"`
	ResourceBlocks []MockResourceBlock `json:"resourceBlocks"`
}

// MockBladePort describes a CXL blade port.
type MockBladePort struct {
	ID       string `json:"id"`
	GCxlId   string `json:"gcxlId"`
	HostPort string `json:"hostPort"` // linked host port URI
}

// MockResourceBlock describes a pre-defined resource block.
type MockResourceBlock struct {
	ID                 string `json:"id"`
	CapacityMiB        int32  `json:"capacityMiB"`
	CompositionState   string `json:"compositionState"` // "Unused", "Composed", etc.
	Reserved           bool   `json:"reserved"`
	ChannelId          int32  `json:"channelId"`
	ChannelResourceIdx int32  `json:"channelResourceIdx"`
}

// MockMemoryRegion tracks an allocated memory region.
type MockMemoryRegion struct {
	MemoryId    string
	SizeMiB     int32
	ResourceIds []string
	Type        MemoryType
	PortId      string // primary port (for single-assign)
}

// mockfishTopologyEnv is the env var that points to the topology JSON file.
const mockfishTopologyEnv = "MOCK_BLADE_TOPOLOGY"

func init() {
	registerMockfishBackend()
}

// registerMockfishBackend adds "mockfish" to the valid backends list.
func registerMockfishBackend() {
	// ValidBackends lives in pkg/common; we register via the factory function
	// which already checks for MockfishServiceName.
}

// Default topology: 1 appliance, 1 blade with 128 GiB, 2 ports.
var defaultTopology = MockTopology{
	Appliances: []MockAppliance{
		{
			ID:          "appliance-001",
			SerialNum:   "APPL-SN-001",
			EnclosureSN: "ENC-SN-001",
			Blades: []MockBlade{
				{
					ID:          "blade-001",
					SerialNum:   "BLADE-SN-001",
					CapacityMiB: 131072, // 128 GiB
					Ports: []MockBladePort{
						{ID: "port-0", GCxlId: "CXL-SN-001", HostPort: "/cfm/v1/hosts/host-001/ports/port00-00"},
						{ID: "port-1", GCxlId: "CXL-SN-002", HostPort: "/cfm/v1/hosts/host-002/ports/port00-00"},
					},
				},
			},
		},
	},
}

// newMockfishService creates a mockfish backend from the topology config.
func newMockfishService(common commonService, topo *MockTopology) *mockfishService {
	return &mockfishService{
		service:       common,
		topo:          topo,
		memoryRegions: make(map[string]*MockMemoryRegion),
		assignments:   make(map[string][]string),
	}
}

// loadMockTopology loads topology from a JSON file, or returns the default.
// The file path can be specified via the MOCK_BLADE_TOPOLOGY environment variable.
func loadMockTopology() *MockTopology {
	path := os.Getenv(mockfishTopologyEnv)
	if path == "" {
		path = "mock-topology.json"
	}

	if path != "" {
		data, err := os.ReadFile(filepath.Clean(path))
		if err == nil {
			var topo MockTopology
			if err := json.Unmarshal(data, &topo); err == nil && len(topo.Appliances) > 0 {
				klog.InfoS("mockfish: loaded topology from file", "path", path)
				return &topo
			}
			klog.V(2).InfoS("mockfish: failed to parse topology file, using default", "path", path, "err", err)
		}
	}

	klog.InfoS("mockfish: using default topology")
	return &defaultTopology
}

// ensureResourceBlocks generates resource blocks if the blade has none defined.
// Resources are distributed across 8 channels (typical CMA blade topology).
func (m *mockfishService) ensureResourceBlocks(blade *MockBlade) {
	if len(blade.ResourceBlocks) > 0 {
		klog.InfoS("mockfish: blade already has resource blocks, skipping generation", "count", len(blade.ResourceBlocks))
		return
	}
	blockSize := int32(256)
	count := blade.CapacityMiB / blockSize
	if count <= 0 {
		count = 1
	}
	// Distribute resources across 2 channels to match the 2-port topology.
	// Each channel gets count/2 resources, indexed sequentially.
	numChannels := int32(2)
	blade.ResourceBlocks = make([]MockResourceBlock, 0, count)
	for i := int32(0); i < count; i++ {
		blade.ResourceBlocks = append(blade.ResourceBlocks, MockResourceBlock{
			ID:                 fmt.Sprintf("resource%03d", i),
			CapacityMiB:        blockSize,
			CompositionState:   RESOURCE_STATE_UNUSED,
			Reserved:           false,
			ChannelId:          i % numChannels,
			ChannelResourceIdx: i / numChannels,
		})
	}
	klog.InfoS("mockfish: generated resource blocks", "count", count, "channels", numChannels)
}

// getBlade returns the first blade in the topology.
func (m *mockfishService) getBlade() *MockBlade {
	if len(m.topo.Appliances) == 0 || len(m.topo.Appliances[0].Blades) == 0 {
		return nil
	}
	return &m.topo.Appliances[0].Blades[0]
}

// getAppliance returns the first appliance in the topology.
func (m *mockfishService) getAppliance() *MockAppliance {
	if len(m.topo.Appliances) == 0 {
		return nil
	}
	return &m.topo.Appliances[0]
}

// newMemoryId generates a unique memory region ID.
func newMemoryId() string {
	return "memory-" + uuid.New().String()[:12]
}

// ---- BackendOperations implementation ----

func (m *mockfishService) CreateSession(ctx context.Context, settings *ConfigurationSettings, req *CreateSessionRequest) (*CreateSessionResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: CreateSession ======")

	m.mu.Lock()
	defer m.mu.Unlock()

	blade := m.getBlade()
	if blade == nil {
		return &CreateSessionResponse{Status: "Failure"}, fmt.Errorf("mockfish: no blade in topology")
	}

	m.ensureResourceBlocks(blade)

	appliance := m.getAppliance()
	sessionId := uuid.New().String()

	return &CreateSessionResponse{
		SessionId:   sessionId,
		Status:      "Success",
		ChassisSN:   blade.SerialNum,
		EnclosureSN: appliance.EnclosureSN,
	}, nil
}

func (m *mockfishService) DeleteSession(ctx context.Context, settings *ConfigurationSettings, req *DeleteSessionRequest) (*DeleteSessionResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: DeleteSession ======")

	return &DeleteSessionResponse{
		SessionId: "mockfish-session",
		Status:    "Success",
	}, nil
}

func (m *mockfishService) GetMemoryResourceBlocks(ctx context.Context, settings *ConfigurationSettings, req *MemoryResourceBlocksRequest) (*MemoryResourceBlocksResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: GetMemoryResourceBlocks ======")

	m.mu.Lock()
	defer m.mu.Unlock()

	blade := m.getBlade()
	if blade == nil {
		return &MemoryResourceBlocksResponse{Status: "Failure"}, fmt.Errorf("mockfish: no blade")
	}

	ids := make([]string, 0, len(blade.ResourceBlocks))
	for _, rb := range blade.ResourceBlocks {
		ids = append(ids, rb.ID)
	}

	return &MemoryResourceBlocksResponse{
		MemoryResources: ids,
		Status:          "Success",
	}, nil
}

func (m *mockfishService) GetMemoryResourceBlockStatuses(ctx context.Context, settings *ConfigurationSettings, req *MemoryResourceBlockStatusesRequest) (*MemoryResourceBlockStatusesResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: GetMemoryResourceBlockStatuses ======")

	m.mu.Lock()
	defer m.mu.Unlock()

	blade := m.getBlade()
	if blade == nil {
		return &MemoryResourceBlockStatusesResponse{Status: "Failure"}, fmt.Errorf("mockfish: no blade")
	}

	statuses := make(map[string]MemoryResourceBlockCompositionStatus)
	for _, rb := range blade.ResourceBlocks {
		state := ResourceUnused
		switch rb.CompositionState {
		case RESOURCE_STATE_COMPOSED:
			state = ResourceComposed
		case RESOURCE_STATE_RESERVED:
			state = ResourceReserved
		case RESOURCE_STATE_UNAVAILABLE:
			state = ResourceUnavailable
		case RESOURCE_STATE_FAILED:
			state = ResourceFailed
		}
		statuses[rb.ID] = MemoryResourceBlockCompositionStatus{
			CompositionState:     state,
			MaxCompositions:      1,
			NumberOfCompositions: 0,
		}
	}

	return &MemoryResourceBlockStatusesResponse{
		CompositionStatuses: statuses,
		Status:              "Success",
	}, nil
}

func (m *mockfishService) GetMemoryResourceBlockById(ctx context.Context, settings *ConfigurationSettings, req *MemoryResourceBlockByIdRequest) (*MemoryResourceBlockByIdResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: GetMemoryResourceBlockById ======", "resourceId", req.ResourceId)

	m.mu.Lock()
	defer m.mu.Unlock()

	blade := m.getBlade()
	if blade == nil {
		return &MemoryResourceBlockByIdResponse{Status: "Failure"}, fmt.Errorf("mockfish: no blade")
	}

	for _, rb := range blade.ResourceBlocks {
		if rb.ID == req.ResourceId {
			state := ResourceUnused
			switch rb.CompositionState {
			case RESOURCE_STATE_COMPOSED:
				state = ResourceComposed
			case RESOURCE_STATE_RESERVED:
				state = ResourceReserved
			case RESOURCE_STATE_UNAVAILABLE:
				state = ResourceUnavailable
			case RESOURCE_STATE_FAILED:
				state = ResourceFailed
			}

			return &MemoryResourceBlockByIdResponse{
				MemoryResourceBlock: MemoryResourceBlock{
					Id:          rb.ID,
					CapacityMiB: rb.CapacityMiB,
					CompositionStatus: MemoryResourceBlockCompositionStatus{
						CompositionState:     state,
						MaxCompositions:      1,
						NumberOfCompositions: 0,
					},
					MemoryType:         "DDR5",
					MemoryDeviceType:   "Sync",
					Manufacturer:       "Seagate",
					OperatingSpeedMhz:  5600,
					RankCount:          8,
					DataWidthBits:      64,
					SerialNumber:       fmt.Sprintf("SN-%s", rb.ID),
					PartNumber:         "SG-MR-" + rb.ID,
					ChannelId:          rb.ChannelId,
					ChannelResourceIdx: rb.ChannelResourceIdx,
				},
				Status: "Success",
			}, nil
		}
	}

	return &MemoryResourceBlockByIdResponse{Status: "Failure"}, fmt.Errorf("resource block %s not found", req.ResourceId)
}

func (m *mockfishService) AllocateMemoryByResource(ctx context.Context, settings *ConfigurationSettings, req *AllocateMemoryByResourceRequest) (*AllocateMemoryByResourceResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: AllocateMemoryByResource ======", "resourceIds", req.MemoryResoureIds)

	m.mu.Lock()
	defer m.mu.Unlock()

	blade := m.getBlade()
	if blade == nil {
		return &AllocateMemoryByResourceResponse{Status: "Failure"}, fmt.Errorf("mockfish: no blade")
	}

	totalMiB := int32(0)
	var validIds []string
	resourceMap := make(map[string]*MockResourceBlock)
	for _, rb := range blade.ResourceBlocks {
		resourceMap[rb.ID] = &rb
	}

	for _, rid := range req.MemoryResoureIds {
		rb, ok := resourceMap[rid]
		if !ok {
			return &AllocateMemoryByResourceResponse{Status: "Failure"},
				fmt.Errorf("resource block %s not found", rid)
		}
		if rb.CompositionState == RESOURCE_STATE_COMPOSED {
			return &AllocateMemoryByResourceResponse{Status: "Failure"},
				fmt.Errorf("resource block %s already composed", rid)
		}
		totalMiB += rb.CapacityMiB
		validIds = append(validIds, rid)
	}

	for _, rid := range validIds {
		resourceMap[rid].CompositionState = RESOURCE_STATE_COMPOSED
	}

	memoryId := newMemoryId()
	m.memoryRegions[memoryId] = &MockMemoryRegion{
		MemoryId:    memoryId,
		SizeMiB:     totalMiB,
		ResourceIds: validIds,
		Type:        MEMORYTYPE_MEMORY_TYPE_REGION,
	}
	m.assignments[memoryId] = []string{}

	logger.V(2).Info("mockfish: allocated memory", "memoryId", memoryId, "sizeMiB", totalMiB, "resources", len(validIds))

	return &AllocateMemoryByResourceResponse{
		SizeMiB:  totalMiB,
		MemoryId: memoryId,
		Status:   "Success",
	}, nil
}

func (m *mockfishService) AssignMemory(ctx context.Context, settings *ConfigurationSettings, req *AssignMemoryRequest) (*AssignMemoryResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: AssignMemory ======", "memoryId", req.MemoryId, "portId", req.PortId)

	m.mu.Lock()
	defer m.mu.Unlock()

	mr, ok := m.memoryRegions[req.MemoryId]
	if !ok {
		return &AssignMemoryResponse{Status: "Failure"}, fmt.Errorf("memory region %s not found", req.MemoryId)
	}

	blade := m.getBlade()
	portFound := false
	for _, p := range blade.Ports {
		if p.ID == req.PortId {
			portFound = true
			break
		}
	}
	if !portFound && req.PortId != "" {
		return &AssignMemoryResponse{Status: "Failure"}, fmt.Errorf("port %s not found", req.PortId)
	}

	m.assignments[req.MemoryId] = append(m.assignments[req.MemoryId], req.PortId)
	mr.PortId = req.PortId

	return &AssignMemoryResponse{Status: "Success"}, nil
}

func (m *mockfishService) UnassignMemory(ctx context.Context, settings *ConfigurationSettings, req *UnassignMemoryRequest) (*UnassignMemoryResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: UnassignMemory ======", "memoryId", req.MemoryId, "portId", req.PortId)

	m.mu.Lock()
	defer m.mu.Unlock()

	assignments, ok := m.assignments[req.MemoryId]
	if !ok {
		return &UnassignMemoryResponse{Status: "Success"}, nil
	}

	newAssignments := make([]string, 0, len(assignments))
	for _, p := range assignments {
		if p != req.PortId {
			newAssignments = append(newAssignments, p)
		}
	}
	m.assignments[req.MemoryId] = newAssignments

	return &UnassignMemoryResponse{Status: "Success"}, nil
}

func (m *mockfishService) FreeMemoryById(ctx context.Context, settings *ConfigurationSettings, req *FreeMemoryRequest) (*FreeMemoryResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: FreeMemoryById ======", "memoryId", req.MemoryId)

	m.mu.Lock()
	defer m.mu.Unlock()

	mr, ok := m.memoryRegions[req.MemoryId]
	if !ok {
		return &FreeMemoryResponse{Status: "Success"}, nil
	}

	blade := m.getBlade()
	resourceMap := make(map[string]*MockResourceBlock)
	for i := range blade.ResourceBlocks {
		resourceMap[blade.ResourceBlocks[i].ID] = &blade.ResourceBlocks[i]
	}

	for _, rid := range mr.ResourceIds {
		if rb, ok := resourceMap[rid]; ok {
			rb.CompositionState = RESOURCE_STATE_UNUSED
			rb.Reserved = false
		}
	}

	delete(m.memoryRegions, req.MemoryId)
	delete(m.assignments, req.MemoryId)

	return &FreeMemoryResponse{Status: "Success"}, nil
}

func (m *mockfishService) GetMemory(ctx context.Context, settings *ConfigurationSettings, req *GetMemoryRequest) (*GetMemoryResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: GetMemory ======")

	m.mu.Lock()
	defer m.mu.Unlock()

	ids := make([]string, 0, len(m.memoryRegions))
	for id := range m.memoryRegions {
		ids = append(ids, id)
	}

	return &GetMemoryResponse{
		MemoryIds: ids,
		Status:    "Success",
	}, nil
}

func (m *mockfishService) GetMemoryById(ctx context.Context, settings *ConfigurationSettings, req *GetMemoryByIdRequest) (*GetMemoryByIdResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: GetMemoryById ======", "memoryId", req.MemoryId)

	m.mu.Lock()
	defer m.mu.Unlock()

	mr, ok := m.memoryRegions[req.MemoryId]
	if !ok {
		return &GetMemoryByIdResponse{Status: "Failure"}, fmt.Errorf("memory region %s not found", req.MemoryId)
	}

	portId := mr.PortId
	if len(m.assignments[req.MemoryId]) > 0 {
		portId = m.assignments[req.MemoryId][0]
	}

	return &GetMemoryByIdResponse{
		MemoryRegion: TypeMemoryRegion{
			MemoryId:  mr.MemoryId,
			PortId:    portId,
			Type:      mr.Type,
			SizeMiB:   mr.SizeMiB,
			Bandwidth: 50,
			Latency:   100,
		},
		Status: "Success",
	}, nil
}

func (m *mockfishService) GetPorts(ctx context.Context, settings *ConfigurationSettings, req *GetPortsRequest) (*GetPortsResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: GetPorts ======")

	m.mu.Lock()
	defer m.mu.Unlock()

	blade := m.getBlade()
	if blade == nil {
		return &GetPortsResponse{Status: "Failure"}, fmt.Errorf("mockfish: no blade")
	}

	ids := make([]string, 0, len(blade.Ports))
	for _, p := range blade.Ports {
		ids = append(ids, p.ID)
	}

	return &GetPortsResponse{
		PortIds: ids,
		Status:  "Success",
	}, nil
}

func (m *mockfishService) GetPortDetails(ctx context.Context, settings *ConfigurationSettings, req *GetPortDetailsRequest) (*GetPortDetailsResponse, error) {
	logger := klog.FromContext(ctx)
	logger.V(4).Info("====== mockfish: GetPortDetails ======", "portId", req.PortId)

	m.mu.Lock()
	defer m.mu.Unlock()

	blade := m.getBlade()
	if blade == nil {
		return &GetPortDetailsResponse{Status: "Failure"}, fmt.Errorf("mockfish: no blade")
	}

	for _, p := range blade.Ports {
		if p.ID == req.PortId {
			return &GetPortDetailsResponse{
				PortInformation: PortInformation{
					Id:               p.ID,
					GCxlId:           p.GCxlId,
					LinkedPortUri:    p.HostPort,
					PortProtocol:     "CXL",
					PortMedium:       "Copper",
					CurrentSpeedGbps: 16,
					StatusHealth:     "OK",
					StatusState:      "Enabled",
					Width:            1,
					LinkStatus:       "Active",
					LinkState:        "Linked",
				},
				Status: "Success",
			}, nil
		}
	}

	return &GetPortDetailsResponse{Status: "Failure"}, fmt.Errorf("port %s not found", req.PortId)
}

func (m *mockfishService) GetBackendInfo(ctx context.Context) *GetBackendInfoResponse {
	return &GetBackendInfoResponse{
		BackendName: MockfishServiceName,
		Version:     m.service.version,
		SessionId:   "mockfish-session",
	}
}

func (m *mockfishService) GetBackendStatus(ctx context.Context) *GetBackendStatusResponse {
	return &GetBackendStatusResponse{
		FoundRootService: true,
		FoundSession:     true,
		SessionId:        "mockfish-session",
		RedfishSessionId: "mockfish-redfish-session",
	}
}

// ---- Stub implementations for operations not needed by testing ----

func (m *mockfishService) AllocateMemory(ctx context.Context, settings *ConfigurationSettings, req *AllocateMemoryRequest) (*AllocateMemoryResponse, error) {
	return &AllocateMemoryResponse{Status: "Failure"}, fmt.Errorf("mockfish: AllocateMemory not implemented, use AllocateMemoryByResource")
}

func (m *mockfishService) GetHostPortPcieDevices(ctx context.Context, settings *ConfigurationSettings, req *GetPortsRequest) (*GetPortsResponse, error) {
	return &GetPortsResponse{PortIds: []string{"00-00"}, Status: "Success"}, nil
}

func (m *mockfishService) GetHostPortSnById(ctx context.Context, settings *ConfigurationSettings, req *GetHostPortSnByIdRequest) (*GetHostPortSnByIdResponse, error) {
	return &GetHostPortSnByIdResponse{SerialNumber: "", Status: "Success"}, nil
}

func (m *mockfishService) GetMemoryDevices(ctx context.Context, settings *ConfigurationSettings, req *GetMemoryDevicesRequest) (*GetMemoryDevicesResponse, error) {
	return &GetMemoryDevicesResponse{DeviceIdMap: map[string][]string{}, Status: "Success"}, nil
}

func (m *mockfishService) GetMemoryDeviceDetails(ctx context.Context, settings *ConfigurationSettings, req *GetMemoryDeviceDetailsRequest) (*GetMemoryDeviceDetailsResponse, error) {
	return &GetMemoryDeviceDetailsResponse{Status: "Success"}, nil
}
