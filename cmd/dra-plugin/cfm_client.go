// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

// Package draplugin implements a Kubernetes DRA plugin that communicates
// with cfm-service to allocate and deallocate CXL shared memory resources.
package draplugin

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CFMClient wraps HTTP operations against the cfm-service OpenAPI.
type CFMClient struct {
	baseURL    string
	httpClient *http.Client
}

// NewCFMClient creates a client that talks to the given cfm-service endpoint.
// If insecureSkipVerify is true, TLS certificate verification is disabled.
func NewCFMClient(baseURL string, insecureSkipVerify bool) *CFMClient {
	httpClient := &http.Client{
		Timeout: 60 * time.Second,
	}
	if insecureSkipVerify {
		httpClient.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
	}
	return &CFMClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: httpClient,
	}
}

// --- Request / Response types (mirror the OpenAPI spec schemas) ---

// ComposeMemoryRequest is the body for POST /cfm/v1/appliances/{aid}/blades/{bid}/memory.
type ComposeMemoryRequest struct {
	Port           *string  `json:"Port,omitempty"`
	MemorySizeMiB  int32    `json:"memorySizeMiB"`
	QoS            int32    `json:"QoS"`
	ShareCount     *int32   `json:"shareCount,omitempty"`
	CandidateHosts []string `json:"candidateHosts,omitempty"`
	ClaimUid       string   `json:"claimUid,omitempty"`
}

// MemoryRegion represents a composed memory region returned by cfm-service.
type MemoryRegion struct {
	Id                string            `json:"id,omitempty"`
	Status            string            `json:"status,omitempty"`
	Type              string            `json:"type,omitempty"`
	SizeMiB           int32             `json:"sizeMiB,omitempty"`
	Bandwidth         *int32            `json:"bandwidth,omitempty"`
	Latency           *int32            `json:"latency,omitempty"`
	MemoryApplianceId string            `json:"memoryApplianceId,omitempty"`
	MemoryBladeId     string            `json:"memoryBladeId,omitempty"`
	MappedHostList    []MappedHostEntry `json:"mappedHostList,omitempty"`
	AllocationId      string            `json:"allocationId,omitempty"`
}

// MappedHostEntry describes a single host's mapping in a shared allocation.
type MappedHostEntry struct {
	HostId      string `json:"hostId,omitempty"`
	BladePortId string `json:"bladePortId,omitempty"`
	HostPortId  string `json:"hostPortId,omitempty"`
	DaxDevice   string `json:"daxDevice,omitempty"`
	State       string `json:"state,omitempty"`
}

type memberItem struct {
	Uri string `json:"uri,omitempty"`
}

type collection struct {
	MemberCount int32        `json:"memberCount,omitempty"`
	Members     []memberItem `json:"members,omitempty"`
}

// Appliance represents a CMA appliance.
type Appliance struct {
	Id                      string     `json:"id,omitempty"`
	Status                  string     `json:"status,omitempty"`
	Blades                  memberItem `json:"blades,omitempty"`
	TotalMemoryAvailableMiB int32      `json:"totalMemoryAvailableMiB,omitempty"`
	TotalMemoryAllocatedMiB int32      `json:"totalMemoryAllocatedMiB,omitempty"`
}

// Blade represents a memory blade within an appliance.
type Blade struct {
	Id                      string     `json:"id,omitempty"`
	Status                  string     `json:"status,omitempty"`
	Ports                   memberItem `json:"ports,omitempty"`
	Memory                  memberItem `json:"memory,omitempty"`
	TotalMemoryAvailableMiB int32      `json:"totalMemoryAvailableMiB,omitempty"`
	TotalMemoryAllocatedMiB int32      `json:"totalMemoryAllocatedMiB,omitempty"`
}

// PortInformation describes a CXL port on a blade.
type PortInformation struct {
	Id            string `json:"id,omitempty"`
	LinkedPortUri string `json:"linkedPortUri,omitempty"`
	LinkStatus    string `json:"linkStatus,omitempty"`
}

// HostInformation describes a registered CXL host.
type HostInformation struct {
	Id     string     `json:"id,omitempty"`
	Socket HostSocket `json:"socket,omitempty"`
	Status string     `json:"status,omitempty"`
	Ports  memberItem `json:"ports,omitempty"`
	Memory memberItem `json:"memory,omitempty"`
}

// HostSocket contains connection details for a cxl-host daemon.
type HostSocket struct {
	IPAddress string `json:"ipAddress,omitempty"`
	Port      int32  `json:"port,omitempty"`
}

// MemoryResourceBlockCompositionStatus represents the composition status of a resource block.
type MemoryResourceBlockCompositionStatus struct {
	CompositionState string `json:"compositionState,omitempty"`
}

// MemoryResourceBlock represents an allocatable resource block on a blade.
type MemoryResourceBlock struct {
	Id                string                               `json:"id,omitempty"`
	CompositionStatus MemoryResourceBlockCompositionStatus `json:"compositionStatus,omitempty"`
	CapacityMiB       int32                                `json:"capacityMiB,omitempty"`
	IsAllocated       bool                                 `json:"-"`
	SizeMiB           int32                                `json:"-"`
	AllocatedMiB      int32                                `json:"-"`
	AvailableMiB      int32                                `json:"-"`
}

// UnmarshalJSON customizes deserialization to derive computed fields.
func (b *MemoryResourceBlock) UnmarshalJSON(data []byte) error {
	type rawBlock MemoryResourceBlock
	var raw rawBlock
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	b.Id = raw.Id
	b.CompositionStatus = raw.CompositionStatus
	b.CapacityMiB = raw.CapacityMiB
	b.SizeMiB = raw.CapacityMiB
	b.IsAllocated = raw.CompositionStatus.CompositionState != "Unused"
	if b.IsAllocated {
		b.AllocatedMiB = raw.CapacityMiB
	} else {
		b.AvailableMiB = raw.CapacityMiB
	}
	return nil
}

type cfmStatusMessage struct {
	Status  cfmStatusDetail `json:"status,omitempty"`
	Uri     string          `json:"uri,omitempty"`
	Details string          `json:"details,omitempty"`
}

type cfmStatusDetail struct {
	Code    int32  `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// --- API methods ---

// ComposeMemory sends a POST to /cfm/v1/appliances/{aid}/blades/{bid}/memory.
func (c *CFMClient) ComposeMemory(ctx context.Context, applianceID, bladeID string, req ComposeMemoryRequest) (*MemoryRegion, error) {
	url := fmt.Sprintf("%s/cfm/v1/appliances/%s/blades/%s/memory", c.baseURL, applianceID, bladeID)

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal compose request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute compose request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var region MemoryRegion
	if err := json.NewDecoder(resp.Body).Decode(&region); err != nil {
		return nil, fmt.Errorf("decode compose response: %w", err)
	}
	return &region, nil
}

// FreeMemory sends a DELETE to /cfm/v1/appliances/{aid}/blades/{bid}/memory/{memoryId}.
func (c *CFMClient) FreeMemory(ctx context.Context, applianceID, bladeID, memoryID string) (*MemoryRegion, error) {
	url := fmt.Sprintf("%s/cfm/v1/appliances/%s/blades/%s/memory/%s", c.baseURL, applianceID, bladeID, memoryID)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute free request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var region MemoryRegion
	if err := json.NewDecoder(resp.Body).Decode(&region); err != nil {
		return nil, fmt.Errorf("decode free response: %w", err)
	}
	return &region, nil
}

// GetAppliances returns the list of registered appliances.
func (c *CFMClient) GetAppliances(ctx context.Context) ([]Appliance, error) {
	coll, err := c.getCollection(ctx, "/cfm/v1/appliances")
	if err != nil {
		return nil, err
	}

	appliances := make([]Appliance, 0, coll.MemberCount)
	for _, m := range coll.Members {
		id := extractIDFromURI(m.Uri)
		appl, err := c.getApplianceByID(ctx, id)
		if err != nil {
			continue
		}
		appliances = append(appliances, *appl)
	}
	return appliances, nil
}

func (c *CFMClient) getApplianceByID(ctx context.Context, applianceID string) (*Appliance, error) {
	url := fmt.Sprintf("%s/cfm/v1/appliances/%s", c.baseURL, applianceID)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute get appliance: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var appl Appliance
	if err := json.NewDecoder(resp.Body).Decode(&appl); err != nil {
		return nil, fmt.Errorf("decode appliance: %w", err)
	}
	return &appl, nil
}

// GetBlades returns the list of blades for a given appliance.
func (c *CFMClient) GetBlades(ctx context.Context, applianceID string) ([]Blade, error) {
	coll, err := c.getCollection(ctx, fmt.Sprintf("/cfm/v1/appliances/%s/blades", applianceID))
	if err != nil {
		return nil, err
	}

	blades := make([]Blade, 0, coll.MemberCount)
	for _, m := range coll.Members {
		id := extractIDFromURI(m.Uri)
		blk, err := c.getBladeByID(ctx, applianceID, id)
		if err != nil {
			continue
		}
		blades = append(blades, *blk)
	}
	return blades, nil
}

func (c *CFMClient) getBladeByID(ctx context.Context, applianceID, bladeID string) (*Blade, error) {
	url := fmt.Sprintf("%s/cfm/v1/appliances/%s/blades/%s", c.baseURL, applianceID, bladeID)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute get blade: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var blk Blade
	if err := json.NewDecoder(resp.Body).Decode(&blk); err != nil {
		return nil, fmt.Errorf("decode blade: %w", err)
	}
	return &blk, nil
}

// GetPorts returns the list of ports for a given blade.
func (c *CFMClient) GetPorts(ctx context.Context, applianceID, bladeID string) ([]PortInformation, error) {
	coll, err := c.getCollection(ctx, fmt.Sprintf("/cfm/v1/appliances/%s/blades/%s/ports", applianceID, bladeID))
	if err != nil {
		return nil, err
	}

	ports := make([]PortInformation, 0, coll.MemberCount)
	for _, m := range coll.Members {
		id := extractIDFromURI(m.Uri)
		port, err := c.getPortByID(ctx, applianceID, bladeID, id)
		if err != nil {
			continue
		}
		ports = append(ports, *port)
	}
	return ports, nil
}

func (c *CFMClient) getPortByID(ctx context.Context, applianceID, bladeID, portID string) (*PortInformation, error) {
	url := fmt.Sprintf("%s/cfm/v1/appliances/%s/blades/%s/ports/%s", c.baseURL, applianceID, bladeID, portID)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute get port: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var port PortInformation
	if err := json.NewDecoder(resp.Body).Decode(&port); err != nil {
		return nil, fmt.Errorf("decode port: %w", err)
	}
	return &port, nil
}

// GetHosts returns the list of registered CXL hosts.
func (c *CFMClient) GetHosts(ctx context.Context) ([]HostInformation, error) {
	coll, err := c.getCollection(ctx, "/cfm/v1/hosts")
	if err != nil {
		return nil, err
	}

	hosts := make([]HostInformation, 0, coll.MemberCount)
	for _, m := range coll.Members {
		id := extractIDFromURI(m.Uri)
		host, err := c.getHostByID(ctx, id)
		if err != nil {
			continue
		}
		hosts = append(hosts, *host)
	}
	return hosts, nil
}

func (c *CFMClient) getHostByID(ctx context.Context, hostID string) (*HostInformation, error) {
	url := fmt.Sprintf("%s/cfm/v1/hosts/%s", c.baseURL, hostID)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute get host: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var host HostInformation
	if err := json.NewDecoder(resp.Body).Decode(&host); err != nil {
		return nil, fmt.Errorf("decode host: %w", err)
	}
	return &host, nil
}

// GetMemoryResourceBlocks returns the resource blocks for a given blade.
func (c *CFMClient) GetMemoryResourceBlocks(ctx context.Context, applianceID, bladeID string) ([]MemoryResourceBlock, error) {
	coll, err := c.getCollection(ctx, fmt.Sprintf("/cfm/v1/appliances/%s/blades/%s/resources", applianceID, bladeID))
	if err != nil {
		return nil, err
	}

	blocks := make([]MemoryResourceBlock, 0, coll.MemberCount)
	for _, m := range coll.Members {
		id := extractIDFromURI(m.Uri)
		block, err := c.getMemoryResourceBlockByID(ctx, applianceID, bladeID, id)
		if err != nil {
			continue
		}
		blocks = append(blocks, *block)
	}
	return blocks, nil
}

func (c *CFMClient) getMemoryResourceBlockByID(ctx context.Context, applianceID, bladeID, blockID string) (*MemoryResourceBlock, error) {
	url := fmt.Sprintf("%s/cfm/v1/appliances/%s/blades/%s/resources/%s", c.baseURL, applianceID, bladeID, blockID)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute get resource block: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var block MemoryResourceBlock
	if err := json.NewDecoder(resp.Body).Decode(&block); err != nil {
		return nil, fmt.Errorf("decode resource block: %w", err)
	}
	return &block, nil
}

// GetMemoryRegion retrieves a specific memory region by ID.
func (c *CFMClient) GetMemoryRegion(ctx context.Context, applianceID, bladeID, memoryID string) (*MemoryRegion, error) {
	url := fmt.Sprintf("%s/cfm/v1/appliances/%s/blades/%s/memory/%s", c.baseURL, applianceID, bladeID, memoryID)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute get memory region: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var region MemoryRegion
	if err := json.NewDecoder(resp.Body).Decode(&region); err != nil {
		return nil, fmt.Errorf("decode memory region: %w", err)
	}
	return &region, nil
}

// --- Helpers ---

func (c *CFMClient) getCollection(ctx context.Context, path string) (*collection, error) {
	url := c.baseURL + path

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, c.parseErrorResponse(resp)
	}

	var coll collection
	if err := json.NewDecoder(resp.Body).Decode(&coll); err != nil {
		return nil, fmt.Errorf("decode collection: %w", err)
	}
	return &coll, nil
}

// CFMAPIError is a typed error carrying the HTTP status returned by cfm-service,
// so callers can distinguish e.g. a missing resource (404) from transient
// failures without string matching.
type CFMAPIError struct {
	StatusCode int
	Code       int32
	Message    string
	Details    string
	Body       string
}

func (e *CFMAPIError) Error() string {
	return fmt.Sprintf("cfm-service error: status=%d code=%d message=%s details=%s body=%s",
		e.StatusCode, e.Code, e.Message, e.Details, e.Body)
}

// IsNotFound reports whether err is a cfm-service error with HTTP 404 or 410,
// i.e. the referenced resource no longer exists.
func IsNotFound(err error) bool {
	var apiErr *CFMAPIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusGone
	}
	return false
}

// IsConflict reports whether err is a cfm-service error with HTTP 409, which
// ComposeMemory returns when a region already exists for the request's claimUid.
// Callers treat that as "somebody (possibly a previous incarnation of this pod)
// already composed this claim" rather than as a failure to retry from scratch.
func IsConflict(err error) bool {
	var apiErr *CFMAPIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusConflict
	}
	return false
}

func (c *CFMClient) parseErrorResponse(resp *http.Response) error {
	var status cfmStatusMessage
	body, _ := io.ReadAll(resp.Body)
	if len(body) > 0 {
		_ = json.Unmarshal(body, &status)
	}
	return &CFMAPIError{
		StatusCode: resp.StatusCode,
		Code:       status.Status.Code,
		Message:    status.Status.Message,
		Details:    status.Details,
		Body:       string(body),
	}
}

// extractIDFromURI extracts the last segment from a URI like "/cfm/v1/appliances/appl-001".
func extractIDFromURI(uri string) string {
	parts := strings.Split(uri, "/")
	if len(parts) == 0 {
		return uri
	}
	return parts[len(parts)-1]
}
