// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package manager

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"k8s.io/klog/v2"

	"cfm/pkg/openapi"
)

// SharedmemAllocation tracks a shared memory allocation across multiple hosts.
type SharedmemAllocation struct {
	AllocationID string
	MemoryId     string
	BladeId      string
	ApplianceId  string
	ShareCount   int32
	ClaimUid     string
	MappedHosts  []SharedmemHostAllocation
}

// SharedmemHostAllocation tracks the per-host state of a shared allocation.
type SharedmemHostAllocation struct {
	HostId      string
	BladePortId string
	HostPortId  string
	DaxDevice   string
	State       string // "requested", "reserved", "committed", "materializing", "ready", "releasing", "released", "failed"
}

// SharedmemRequest is the input to the shared memory solver.
type SharedmemRequest struct {
	MemorySizeMiB  int32
	Qos            openapi.Qos
	ShareCount     int32
	CandidateHosts []string
	ClaimUid       string
}

// SharedmemSolveResponse is the output of the shared memory solver.
type SharedmemSolveResponse struct {
	BladePortIds []string
	Hosts        map[string]*Host // bladePortId -> Host
	AllocationID string
}

// SharedmemSolve selects blade ports and connected hosts for a shared memory allocation.
// It filters by candidate hosts if provided, then selects shareCount ports from the available pool.
func SharedmemSolve(req SharedmemRequest, blade *Blade, hosts []*Host) (*SharedmemSolveResponse, error) {
	if req.ShareCount <= 0 {
		req.ShareCount = 1
	}

	// Build port->host map from connected hosts
	portToHost := findConnectedHosts(blade, hosts)

	if len(portToHost) == 0 {
		return nil, fmt.Errorf("no connected hosts found for blade %s", blade.Id)
	}

	// Filter to candidate hosts if specified
	if len(req.CandidateHosts) > 0 {
		candidateSet := make(map[string]bool, len(req.CandidateHosts))
		for _, h := range req.CandidateHosts {
			candidateSet[h] = true
		}

		filtered := make(map[string]*Host)
		for portId, host := range portToHost {
			if candidateSet[host.Id] {
				filtered[portId] = host
			}
		}
		portToHost = filtered
	}

	if len(portToHost) == 0 {
		return nil, fmt.Errorf("no connected hosts match candidate hosts %v for blade %s", req.CandidateHosts, blade.Id)
	}

	// Order the surviving ports before selecting, so selection is deterministic
	// and honours the caller's host priority. Ports are taken in CandidateHosts
	// order first, then any remaining ports sorted by ID.
	ports := orderPortsByCandidateHosts(portToHost, req.CandidateHosts)

	if int32(len(ports)) < req.ShareCount {
		return nil, fmt.Errorf("only %d port(s) available but shareCount=%d for blade %s", len(ports), req.ShareCount, blade.Id)
	}

	selectedPorts := ports[:req.ShareCount]
	selectedHosts := make(map[string]*Host)
	for _, portId := range selectedPorts {
		selectedHosts[portId] = portToHost[portId]
	}

	return &SharedmemSolveResponse{
		BladePortIds: selectedPorts,
		Hosts:        selectedHosts,
		AllocationID: uuid.New().String(),
	}, nil
}

// orderPortsByCandidateHosts returns the port IDs of portToHost ordered by the
// position of their host in candidateHosts, with any port whose host is not named
// in candidateHosts appended afterwards in sorted order. Ports belonging to the
// same host keep a stable (sorted) relative order.
func orderPortsByCandidateHosts(portToHost map[string]*Host, candidateHosts []string) []string {
	remaining := make([]string, 0, len(portToHost))
	for portId := range portToHost {
		remaining = append(remaining, portId)
	}
	sort.Strings(remaining)

	ordered := make([]string, 0, len(remaining))
	taken := make(map[string]bool, len(remaining))

	for _, hostId := range candidateHosts {
		for _, portId := range remaining {
			if taken[portId] {
				continue
			}
			if host := portToHost[portId]; host != nil && host.Id == hostId {
				ordered = append(ordered, portId)
				taken[portId] = true
			}
		}
	}

	for _, portId := range remaining {
		if !taken[portId] {
			ordered = append(ordered, portId)
		}
	}

	return ordered
}

// findConnectedHosts maps blade port IDs to connected host objects by matching
// each port's LinkedPortUri against registered host URIs.
func findConnectedHosts(blade *Blade, hosts []*Host) map[string]*Host {
	result := make(map[string]*Host)

	for portId, port := range blade.Ports {
		// Use the cached LinkedPortUri directly to avoid deviceCache host lookup
		// which would overwrite it. If not cached, try GetDetails as fallback.
		linkedUri := port.details.LinkedPortUri
		if linkedUri == "" {
			details, err := port.GetDetails(context.Background())
			if err != nil {
				continue
			}
			linkedUri = details.LinkedPortUri
		}
		if linkedUri == "" {
			continue
		}

		hostId, hostPortId, err := parseHostPortUri(linkedUri)
		if err != nil {
			klog.V(4).Info("sharedmem: failed to parse LinkedPortUri", "portId", portId, "uri", linkedUri, "err", err)
			continue
		}

		// Find the matching host
		for _, host := range hosts {
			if host.Id == hostId {
				// Verify the host has this port
				if _, ok := host.Ports[hostPortId]; ok {
					result[portId] = host
					break
				}
			}
		}
	}

	return result
}

// parseHostPortUri parses a CFM host port URI like "/cfm/v1/hosts/{hostId}/ports/{portId}"
// Returns (hostId, portId) or an error if the format is invalid.
func parseHostPortUri(uri string) (string, string, error) {
	// Expected format: /cfm/v1/hosts/{hostId}/ports/{portId}
	parts := strings.Split(strings.Trim(uri, "/"), "/")
	// parts: ["cfm", "v1", "hosts", hostId, "ports", portId]
	if len(parts) < 6 || parts[2] != "hosts" || parts[4] != "ports" {
		return "", "", fmt.Errorf("invalid host port URI format: %s", uri)
	}
	return parts[3], parts[5], nil
}
