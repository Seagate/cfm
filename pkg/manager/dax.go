// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

// cxlHostClient manages an authenticated HTTP session with a cxl-host daemon.
// It is used by the DAX lifecycle functions to POST MaterializeDAX /
// UnmaterializeDAX action endpoints on the host side.
type cxlHostClient struct {
	baseURL string
	token   string
	client  *http.Client
}

// ---- Redfish response types for cxl-host topology discovery ----

type rfCollection struct {
	Members []struct {
		OdataID string `json:"@odata.id"`
	} `json:"Members"`
}

type rfMemoryDomain struct {
	ID   string `json:"Id"`
	Name string `json:"Name"`
}

// rfMemoryChunk is a minimal Redfish MemoryChunk response for reading OEM data.
type rfMemoryChunk struct {
	Id  string                 `json:"Id"`
	Oem map[string]interface{} `json:"Oem,omitempty"`
}

// ---- cxl-host client construction ----

func newCxlHostClient(protocol, ip string, port uint16) *cxlHostClient {
	return &cxlHostClient{
		baseURL: fmt.Sprintf("%s://%s:%d", protocol, ip, port),
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// login authenticates with the cxl-host SessionService.
func (c *cxlHostClient) login(ctx context.Context, username, password string) error {
	body := map[string]interface{}{
		"UserName": username,
		"Password": password,
	}
	resp, err := c.doJSON(ctx, http.MethodPost, "/redfish/v1/SessionService/Sessions", body)
	if err != nil {
		return fmt.Errorf("cxl-host login: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("cxl-host login: HTTP %d: %s", resp.StatusCode, string(b))
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("cxl-host login decode: %w", err)
	}
	if tok, ok := result["Password"].(string); ok {
		c.token = tok
		return nil
	}
	return fmt.Errorf("cxl-host login: no Password token in response")
}

// doJSON performs an authenticated HTTP request with JSON body.
func (c *cxlHostClient) doJSON(ctx context.Context, method, path string, body interface{}) (*http.Response, error) {
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = strings.NewReader(string(b))
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("X-Auth-Token", c.token)
	}

	return c.client.Do(req)
}

// getJSON performs a GET and decodes the JSON response into v.
func (c *cxlHostClient) getJSON(ctx context.Context, path string, v interface{}) error {
	resp, err := c.doJSON(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("cxl-host GET %s: HTTP %d: %s", path, resp.StatusCode, string(b))
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// postAction performs a POST with a JSON body and expects a 204 No Content.
func (c *cxlHostClient) postAction(ctx context.Context, path string, body interface{}) error {
	resp, err := c.doJSON(ctx, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("cxl-host POST %s: HTTP %d: %s", path, resp.StatusCode, string(b))
	}
	return nil
}

// discoverChassis returns the first chassis ID from the cxl-host.
func (c *cxlHostClient) discoverChassis(ctx context.Context) (string, error) {
	var coll rfCollection
	if err := c.getJSON(ctx, "/redfish/v1/Chassis", &coll); err != nil {
		return "", err
	}
	if len(coll.Members) == 0 {
		return "", fmt.Errorf("no chassis found on cxl-host")
	}
	return strings.TrimPrefix(coll.Members[0].OdataID, "/redfish/v1/Chassis/"), nil
}

// discoverPortBDF queries the cxl-host Redfish Port resource to find the
// CXL device BDF linked to the given host port ID. It reads the
// Oem.Seagate.PcieDeviceBdf extension. Returns an empty string if the port
// has no BDF mapping (e.g. synthetic fallback ports).
func (c *cxlHostClient) discoverPortBDF(ctx context.Context, hostPortId string) (string, error) {
	var port struct {
		Oem map[string]interface{} `json:"Oem,omitempty"`
	}
	path := fmt.Sprintf("/redfish/v1/Fabrics/CXL/Switches/%s/Ports/%s", "Switch1", hostPortId)
	if err := c.getJSON(ctx, path, &port); err != nil {
		return "", fmt.Errorf("discover port %s: %w", hostPortId, err)
	}
	if oem := port.Oem; oem != nil {
		if seagate, ok := oem["Seagate"].(map[string]interface{}); ok {
			if bdf, ok := seagate["PcieDeviceBdf"].(string); ok {
				return bdf, nil
			}
		}
	}
	return "", nil
}

// findCXLChunkPath returns the CXL memory chunk path for the target BDF.
// If targetBDF is non-empty, it selects the chunk whose ID matches the
// URL-safe encoding of that BDF. Otherwise it falls back to the first chunk.
// It also reads the chunk details to extract the DAX region path from the
// Seagate OEM extension, returning (domainID, chunkID, daxRegion, cxlBdf).
func (c *cxlHostClient) findCXLChunkPath(ctx context.Context, chassisID, targetBDF string) (domainID, chunkID, daxRegion, cxlBdf string, err error) {
	var domainsColl rfCollection
	if err := c.getJSON(ctx, fmt.Sprintf("/redfish/v1/Chassis/%s/MemoryDomains", chassisID), &domainsColl); err != nil {
		return "", "", "", "", err
	}

	// URL-safe encoding of the target BDF for matching against chunk IDs.
	targetBD := ""
	if targetBDF != "" {
		targetBD = strings.ReplaceAll(strings.Split(targetBDF, ".")[0], ":", "-")
	}

	for _, m := range domainsColl.Members {
		var md rfMemoryDomain
		if err := c.getJSON(ctx, m.OdataID, &md); err != nil {
			continue
		}
		// Match on the domain ID or Name, not the full OdataID (which may
		// contain "cxl" in the chassis name, e.g. "cxl-host-linux").
		if strings.Contains(strings.ToLower(md.ID), "cxl") || strings.Contains(strings.ToLower(md.Name), "cxl") {
			var chunksColl rfCollection
			if err := c.getJSON(ctx, m.OdataID+"/MemoryChunks", &chunksColl); err != nil {
				return "", "", "", "", err
			}
			if len(chunksColl.Members) == 0 {
				return "", "", "", "", fmt.Errorf("no memory chunks in CXL domain %s", md.ID)
			}

			// Select the matching chunk.
			var selected string
			if targetBD != "" {
				for _, cm := range chunksColl.Members {
					parts := strings.Split(cm.OdataID, "/")
					if len(parts) >= 9 && parts[8] == targetBD {
						selected = cm.OdataID
						break
					}
				}
				if selected == "" {
					klog.V(1).InfoS("dax: no chunk matched target BDF, falling back to first chunk",
						"targetBDF", targetBDF, "targetBD", targetBD)
					selected = chunksColl.Members[0].OdataID
				}
			} else {
				selected = chunksColl.Members[0].OdataID
			}

			// Extract IDs from path: /redfish/v1/Chassis/{id}/MemoryDomains/{domain}/MemoryChunks/{chunk}
			parts := strings.Split(selected, "/")
			if len(parts) < 9 {
				return "", "", "", "", fmt.Errorf("invalid chunk path: %s", selected)
			}
			domainID = parts[6]
			chunkID = parts[8]
			cxlBdf = strings.ReplaceAll(chunkID, "-", ":") + ".0"

			// Read chunk details to extract DAX region from OEM extension.
			var chunk rfMemoryChunk
			if err := c.getJSON(ctx, selected, &chunk); err == nil {
				if oem, ok := chunk.Oem["Seagate"].(map[string]interface{}); ok {
					if dr, ok := oem["DaxRegionPath"].(string); ok {
						daxRegion = dr
					}
				}
			}

			return domainID, chunkID, daxRegion, cxlBdf, nil
		}
	}
	return "", "", "", "", fmt.Errorf("no CXL memory domain found on chassis %s", chassisID)
}

// ---- Public DAX lifecycle functions ----

// MaterializeDAX triggers a DAX region materialization on the cxl-host daemon
// associated with the given host. It discovers the chassis and CXL memory chunk
// topology via the cxl-host Redfish API, then POSTs the MaterializeDAX action.
//
// The hostPortId parameter specifies the host-side port ID. If non-empty, the
// function queries the cxl-host Port OEM extension to resolve the target CXL
// device BDF. Pass an empty string to fall back to the first available chunk.
// Returns the resolved CXL BDF for later UnmaterializeDAX.
func MaterializeDAX(ctx context.Context, host *Host, hostPortId, allocationId string, sizeBytes, baseOffset int64) (resolvedBdf string, err error) {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("dax: MaterializeDAX", "hostId", host.Id, "allocationId", allocationId, "sizeBytes", sizeBytes, "hostPortId", hostPortId)

	if host == nil {
		return "", fmt.Errorf("dax: host is nil")
	}

	creds := host.creds
	if creds == nil {
		return "", fmt.Errorf("dax: host %s has no credentials", host.Id)
	}

	c := newCxlHostClient(creds.Protocol, creds.IpAddress, uint16(creds.Port))
	if err := c.login(ctx, creds.Username, creds.Password); err != nil {
		return "", fmt.Errorf("dax: login to cxl-host %s:%d failed: %w", creds.IpAddress, creds.Port, err)
	}

	chassisID, err := c.discoverChassis(ctx)
	if err != nil {
		return "", fmt.Errorf("dax: discover chassis failed: %w", err)
	}

	// Resolve target BDF from the host port if provided.
	targetBDF := ""
	if hostPortId != "" {
		targetBDF, err = c.discoverPortBDF(ctx, hostPortId)
		if err != nil {
			logger.V(1).Info("dax: could not resolve port BDF, falling back to first chunk",
				"hostPortId", hostPortId, "err", err)
		} else if targetBDF != "" {
			logger.V(2).Info("dax: resolved port to BDF", "hostPortId", hostPortId, "bdf", targetBDF)
		}
	}

	domainID, chunkID, _, resolvedBdf, err := c.findCXLChunkPath(ctx, chassisID, targetBDF)
	if err != nil {
		return "", fmt.Errorf("dax: find CXL chunk failed: %w", err)
	}

	actionPath := fmt.Sprintf("/redfish/v1/Chassis/%s/MemoryDomains/%s/MemoryChunks/%s/Actions/CxlHost.MaterializeDAX",
		chassisID, domainID, chunkID)

	reqBody := map[string]interface{}{
		"allocationId": allocationId,
		"sizeBytes":    sizeBytes,
		"baseOffset":   baseOffset,
	}

	if err := c.postAction(ctx, actionPath, reqBody); err != nil {
		return "", fmt.Errorf("dax: MaterializeDAX action failed: %w", err)
	}

	logger.V(2).Info("dax: MaterializeDAX succeeded", "hostId", host.Id, "allocationId", allocationId, "sizeBytes", sizeBytes, "chunk", chunkID, "resolvedBdf", resolvedBdf)
	return resolvedBdf, nil
}

// UnmaterializeDAX triggers a DAX region unmaterialization on the cxl-host
// daemon associated with the given host. The cxlBdf parameter selects the
// correct MemoryChunk for the target device.
func UnmaterializeDAX(ctx context.Context, host *Host, cxlBdf, allocationId string) error {
	logger := klog.FromContext(ctx)
	logger.V(2).Info("dax: UnmaterializeDAX", "hostId", host.Id, "allocationId", allocationId, "cxlBdf", cxlBdf)

	if host == nil {
		return fmt.Errorf("dax: host is nil")
	}

	creds := host.creds
	if creds == nil {
		return fmt.Errorf("dax: host %s has no credentials", host.Id)
	}

	c := newCxlHostClient(creds.Protocol, creds.IpAddress, uint16(creds.Port))
	if err := c.login(ctx, creds.Username, creds.Password); err != nil {
		return fmt.Errorf("dax: login to cxl-host %s:%d failed: %w", creds.IpAddress, creds.Port, err)
	}

	chassisID, err := c.discoverChassis(ctx)
	if err != nil {
		return fmt.Errorf("dax: discover chassis failed: %w", err)
	}

	domainID, chunkID, _, _, err := c.findCXLChunkPath(ctx, chassisID, cxlBdf)
	if err != nil {
		return fmt.Errorf("dax: find CXL chunk failed: %w", err)
	}

	actionPath := fmt.Sprintf("/redfish/v1/Chassis/%s/MemoryDomains/%s/MemoryChunks/%s/Actions/CxlHost.UnmaterializeDAX",
		chassisID, domainID, chunkID)

	reqBody := map[string]interface{}{
		"allocationId": allocationId,
	}

	if err := c.postAction(ctx, actionPath, reqBody); err != nil {
		return fmt.Errorf("dax: UnmaterializeDAX action failed: %w", err)
	}

	logger.V(2).Info("dax: UnmaterializeDAX succeeded", "hostId", host.Id, "allocationId", allocationId)
	return nil
}
