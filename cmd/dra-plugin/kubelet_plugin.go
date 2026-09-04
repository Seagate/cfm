// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package draplugin

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	apiruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
)

const (
	// prepareCDIWaitTimeout bounds how long PrepareResourceClaims waits for the
	// ClaimController to compose memory, materialize DAX, and write the CDI
	// device names into the ResourceClaim status. The kubelet may call
	// NodePrepareResources as soon as the pod is assigned — before the
	// controller (which reacts to the scheduler's allocation) has finished — so
	// we must wait for the CDI devices to appear or the container would start
	// with no DAX device injected.
	prepareCDIWaitTimeout = 90 * time.Second

	// prepareCDIWaitInterval is the poll interval while waiting for CDI devices.
	prepareCDIWaitInterval = 1500 * time.Millisecond
)

// CFMDRAPlugin implements kubeletplugin.DRAPlugin. The kubeletplugin helper
// (started via kubeletplugin.Start in main) wraps this implementation: it
// creates the kubelet plugin registration socket in the plugins-registry
// directory, performs the registration handshake so the kubelet learns about
// the driver, and serves the DRA node gRPC API (NodePrepareResources /
// NodeUnprepareResources), dispatching to the methods below.
//
// The CDI device IDs consumed here are written into the ResourceClaim status
// by the ClaimController when it composes memory via cfm-service.
type CFMDRAPlugin struct {
	clientset kubernetes.Interface
}

// NewCFMDRAPlugin creates a new kubeletplugin.DRAPlugin implementation. The
// clientset is used to re-read ResourceClaims while waiting for the controller
// to populate their CDI device status.
func NewCFMDRAPlugin(clientset kubernetes.Interface) *CFMDRAPlugin {
	return &CFMDRAPlugin{clientset: clientset}
}

// PrepareResourceClaims is invoked by the kubelet (via the helper) when a pod
// using one of this driver's ResourceClaims is scheduled onto the node. It
// translates the claim's allocation into the CDI devices the kubelet should
// inject into the container, waiting if necessary for the ClaimController to
// finish composing memory and writing the CDI device status.
func (p *CFMDRAPlugin) PrepareResourceClaims(
	ctx context.Context,
	claims []*resourcev1.ResourceClaim,
) (map[types.UID]kubeletplugin.PrepareResult, error) {
	result := make(map[types.UID]kubeletplugin.PrepareResult, len(claims))
	for _, claim := range claims {
		result[claim.UID] = p.prepareOne(ctx, claim)
	}
	return result, nil
}

// prepareOne builds the PrepareResult for a single ResourceClaim, waiting for
// the CDI device status to be populated before returning.
func (p *CFMDRAPlugin) prepareOne(ctx context.Context, claim *resourcev1.ResourceClaim) kubeletplugin.PrepareResult {
	logger := klog.FromContext(ctx)

	if claim.Status.Allocation == nil {
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("ResourceClaim %s/%s is not allocated", claim.Namespace, claim.Name),
		}
	}

	// The ClaimController composes memory and writes the CDI device names into
	// the claim status asynchronously, racing this call. Wait for the CDI
	// devices to appear, re-reading the claim from the API server.
	cdiByDevice := extractCDIDevices(logger, claim)
	if len(cdiByDevice) == 0 {
		cdiByDevice = p.waitForCDIDevices(ctx, logger, claim)
	}

	// Map each allocated device belonging to this driver to a kubeletplugin.Device.
	var devices []kubeletplugin.Device
	for _, r := range claim.Status.Allocation.Devices.Results {
		if r.Driver != DriverName {
			continue
		}
		devices = append(devices, kubeletplugin.Device{
			Requests:     []string{r.Request},
			PoolName:     r.Pool,
			DeviceName:   r.Device,
			CDIDeviceIDs: cdiByDevice[r.Pool+"/"+r.Device],
		})
	}

	total := 0
	for _, d := range devices {
		total += len(d.CDIDeviceIDs)
	}
	if total == 0 {
		logger.Info("PrepareResourceClaims: no CDI devices resolved (DAX may not have materialized); container will start without a /dev/dax device",
			"namespace", claim.Namespace, "name", claim.Name, "uid", claim.UID)
	} else {
		logger.V(2).Info("PrepareResourceClaims: claim prepared",
			"namespace", claim.Namespace, "name", claim.Name,
			"uid", claim.UID, "deviceCount", len(devices), "cdiDeviceCount", total)
	}

	return kubeletplugin.PrepareResult{Devices: devices}
}

// waitForCDIDevices polls the API server for the claim until its device status
// contains CDI device names for this driver, or the timeout elapses. Returns
// the pool/device -> CDI device IDs map (possibly empty on timeout).
func (p *CFMDRAPlugin) waitForCDIDevices(ctx context.Context, logger klog.Logger, claim *resourcev1.ResourceClaim) map[string][]string {
	if p.clientset == nil {
		return map[string][]string{}
	}

	deadline := time.Now().Add(prepareCDIWaitTimeout)
	ticker := time.NewTicker(prepareCDIWaitInterval)
	defer ticker.Stop()

	logger.V(2).Info("PrepareResourceClaims: waiting for CDI devices in claim status",
		"namespace", claim.Namespace, "name", claim.Name, "uid", claim.UID)

	for {
		select {
		case <-ctx.Done():
			logger.Error(ctx.Err(), "PrepareResourceClaims: context cancelled while waiting for CDI devices",
				"namespace", claim.Namespace, "name", claim.Name)
			return map[string][]string{}
		case <-ticker.C:
			fresh, err := p.clientset.ResourceV1().ResourceClaims(claim.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
			if err != nil {
				logger.V(3).Info("PrepareResourceClaims: re-read claim failed, retrying", "err", err.Error())
			} else if fresh.UID == claim.UID {
				if cdi := extractCDIDevices(logger, fresh); len(cdi) > 0 {
					logger.V(2).Info("PrepareResourceClaims: CDI devices became available",
						"namespace", claim.Namespace, "name", claim.Name)
					return cdi
				}
			}
			if time.Now().After(deadline) {
				logger.Info("PrepareResourceClaims: timed out waiting for CDI devices",
					"namespace", claim.Namespace, "name", claim.Name, "timeout", prepareCDIWaitTimeout)
				return map[string][]string{}
			}
		}
	}
}

// extractCDIDevices collects the CDI device IDs per allocated device
// (<pool>/<device>) from the claim's device status, for this driver only.
func extractCDIDevices(logger klog.Logger, claim *resourcev1.ResourceClaim) map[string][]string {
	cdiByDevice := make(map[string][]string)
	for _, ds := range claim.Status.Devices {
		if ds.Driver != DriverName || ds.Data == nil || ds.Data.Raw == nil {
			continue
		}
		var data DeviceStatusData
		if err := json.Unmarshal(ds.Data.Raw, &data); err != nil {
			logger.Error(err, "PrepareResourceClaims: failed to unmarshal device status data",
				"pool", ds.Pool, "device", ds.Device)
			continue
		}
		if len(data.CDIDevices) == 0 {
			continue
		}
		key := ds.Pool + "/" + ds.Device
		cdiByDevice[key] = append(cdiByDevice[key], data.CDIDevices...)
	}
	return cdiByDevice
}

// UnprepareResourceClaims is invoked by the kubelet when the pod is removed.
// Node-local preparation created no persistent state (memory is freed by the
// ClaimController on claim deletion), so this simply acknowledges each claim.
func (p *CFMDRAPlugin) UnprepareResourceClaims(
	ctx context.Context,
	claims []kubeletplugin.NamespacedObject,
) (map[types.UID]error, error) {
	result := make(map[types.UID]error, len(claims))
	for _, c := range claims {
		klog.V(3).InfoS("UnprepareResourceClaims: unpreparing claim",
			"namespace", c.Namespace, "name", c.Name, "uid", c.UID)
		result[c.UID] = nil
	}
	return result, nil
}

// HandleError is called by the helper for background errors (e.g. ResourceSlice
// publishing). Log and continue; recoverable errors are retried by the helper.
func (p *CFMDRAPlugin) HandleError(ctx context.Context, err error, msg string) {
	apiruntime.HandleErrorWithContext(ctx, err, msg)
}
