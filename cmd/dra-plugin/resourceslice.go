// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package draplugin

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const (
	// DriverName is the DRA driver name used in ResourceSlices and allocations.
	DriverName = "cfm-dra-plugin.cxl.seagate.com"

	// CapacityName is the qualified name for the shared memory capacity attribute.
	// K8s DRA requires capacity names to be valid C identifiers:
	// [A-Za-z_][A-Za-z0-9_]* and must be at most 32 bytes.
	CapacityName resourcev1.QualifiedName = "cxl_seagate_shared_mem_mib"

	// ResourceSliceLabelType is a label key used to identify the type of device.
	ResourceSliceLabelType = "dra.cfm.seagate.com/type"

	// ResourceSliceTypeValue is the label value for CXL shared memory slices.
	ResourceSliceTypeValue = "cxl-shared-memory"

	// NodeSelectorKey is the node label key used to select CXL-capable nodes.
	NodeSelectorKey = "cxl.seagate.com/device"

	// HostnameLabelKey is the well-known node label carrying the node name. The
	// published slice's NodeSelector matches on it to scope the blade to exactly
	// the nodes cfm-service reports as connected to that blade's ports.
	HostnameLabelKey = "kubernetes.io/hostname"
)

// ResourceSliceManager publishes device topology to the K8s API so the
// scheduler can match ResourceClaims against available CXL shared memory.
type ResourceSliceManager struct {
	clientset  *kubernetes.Clientset
	driverName string
	plugin     *Plugin

	// CleanupSlicesOnExit makes Cleanup actually delete this driver's slices.
	// Off by default because slices are shared across DaemonSet pods.
	CleanupSlicesOnExit bool
}

// NewResourceSliceManager creates a new ResourceSliceManager.
func NewResourceSliceManager(clientset *kubernetes.Clientset, plugin *Plugin) *ResourceSliceManager {
	return &ResourceSliceManager{
		clientset:  clientset,
		driverName: DriverName,
		plugin:     plugin,
	}
}

// Publish queries cfm-service for devices and creates or updates ResourceSlices.
// Each blade becomes exactly one cluster-scoped ResourceSlice covering every node
// connected to that blade's ports.
//
// Every dra-plugin DaemonSet pod that can see a blade publishes the same slice
// for it: the name and spec are derived purely from cfm-service topology, so all
// pods compute a byte-identical object and the upsert converges instead of
// clobbering. This is why the slice must NOT be node-suffixed — a pool declaring
// ResourceSliceCount 1 with one slice per node is an invalid pool.
func (m *ResourceSliceManager) Publish(ctx context.Context) error {
	devices, err := m.plugin.GetResources(ctx)
	if err != nil {
		return fmt.Errorf("get resources: %w", err)
	}

	klog.V(2).InfoS("ResourceSliceManager: publishing slices", "deviceCount", len(devices))

	for _, dev := range devices {
		slice := m.buildResourceSlice(dev)
		if slice == nil {
			continue
		}
		if err := m.upsertResourceSlice(ctx, slice); err != nil {
			klog.ErrorS(err, "ResourceSliceManager: failed to upsert slice",
				"sliceName", slice.Name)
			return err
		}
		klog.V(3).InfoS("ResourceSliceManager: slice published",
			"sliceName", slice.Name, "pool", slice.Spec.Pool.Name,
			"nodes", dev.ConnectedNodes)
	}

	return nil
}

// Cleanup deletes all ResourceSlices owned by this driver.
//
// Slices are shared by every DaemonSet pod, so a single pod exiting must not
// delete them — that would yank the pool out from under its peers and make
// pending claims unschedulable for a full reconcile interval. Deletion is
// therefore opt-in via CleanupSlicesOnExit, intended for tearing the whole
// driver down (the validate/demo cleanup scripts delete slices explicitly).
func (m *ResourceSliceManager) Cleanup(ctx context.Context) error {
	if !m.CleanupSlicesOnExit {
		klog.V(2).InfoS("ResourceSliceManager: leaving shared slices in place on exit " +
			"(set -cleanup-slices-on-exit to delete them)")
		return nil
	}

	slices, err := m.clientset.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{
		LabelSelector: ResourceSliceLabelType + "=" + ResourceSliceTypeValue,
	})
	if err != nil {
		return fmt.Errorf("list ResourceSlices: %w", err)
	}

	for _, s := range slices.Items {
		if s.Spec.Driver != m.driverName {
			continue
		}
		if err := m.clientset.ResourceV1().ResourceSlices().Delete(ctx, s.Name, metav1.DeleteOptions{}); err != nil {
			klog.ErrorS(err, "ResourceSliceManager: failed to delete slice", "sliceName", s.Name)
		} else {
			klog.V(2).InfoS("ResourceSliceManager: slice cleaned up", "sliceName", s.Name)
		}
	}
	return nil
}

func (m *ResourceSliceManager) buildResourceSlice(dev Device) *resourcev1.ResourceSlice {
	applianceID, bladeID, err := parseDeviceName(dev.Name)
	if err != nil {
		klog.ErrorS(err, "ResourceSliceManager: invalid device name", "deviceName", dev.Name)
		return nil
	}

	if len(dev.ConnectedNodes) == 0 {
		klog.V(2).InfoS("ResourceSliceManager: blade has no connected nodes, not publishing",
			"deviceName", dev.Name)
		return nil
	}

	safeApplianceID := sanitizeDNSLabel(applianceID)
	safeBladeID := sanitizeDNSLabel(bladeID)
	// One slice per blade, named only from (appliance, blade) so every DaemonSet
	// pod targets the same object. Deliberately NOT node-suffixed: a shared
	// memory region can be mapped to several blade ports at once, so a claim must
	// be allocatable for a pod on any connected node rather than pinned to
	// whichever node happened to publish first.
	sliceName := fmt.Sprintf("%s-%s-%s", m.driverName, safeApplianceID, safeBladeID)
	poolName := fmt.Sprintf("%s/%s", applianceID, bladeID)
	deviceName := fmt.Sprintf("%s-%s", safeApplianceID, safeBladeID)

	// Build device attributes
	attrs := make(map[resourcev1.QualifiedName]resourcev1.DeviceAttribute)
	if applianceID != "" {
		attrs["applianceId"] = resourcev1.DeviceAttribute{StringValue: &applianceID}
	}
	if bladeID != "" {
		attrs["bladeId"] = resourcev1.DeviceAttribute{StringValue: &bladeID}
	}

	// Build device capacity — capacity is in MiB, convert to bytes for Quantity
	availMiB := dev.Capacity[string(CapacityName)]
	capacity := map[resourcev1.QualifiedName]resourcev1.DeviceCapacity{
		CapacityName: {
			Value: *resource.NewQuantity(availMiB*1024*1024, resource.BinarySI),
		},
	}

	return &resourcev1.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: sliceName,
			Labels: map[string]string{
				ResourceSliceLabelType: ResourceSliceTypeValue,
			},
		},
		Spec: resourcev1.ResourceSliceSpec{
			Driver: m.driverName,
			// NodeSelector (mutually exclusive with NodeName/AllNodes) scopes the
			// slice to every node connected to this blade, so the scheduler may
			// place a claim's consumers on any of them. ConnectedNodes comes from
			// cfm-service port topology and is sorted by GetResources, keeping this
			// object byte-identical across DaemonSet pods.
			NodeSelector: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      HostnameLabelKey,
								Operator: corev1.NodeSelectorOpIn,
								Values:   dev.ConnectedNodes,
							},
						},
					},
				},
			},
			Pool: resourcev1.ResourcePool{
				Name: poolName,
				// Generation is filled in by upsertResourceSlice, which only bumps
				// it when the spec actually changes.
				ResourceSliceCount: 1,
			},
			Devices: []resourcev1.Device{
				{
					Name:       deviceName,
					Attributes: attrs,
					Capacity:   capacity,
				},
			},
		},
	}
}

// upsertResourceSlice creates or updates a ResourceSlice, converging on the
// desired spec without fighting the other DaemonSet pods that publish the same
// object. The pool generation is bumped only when the spec content actually
// changes, so a steady-state cluster performs no writes at all and concurrent
// publishers cannot ratchet the generation against each other.
func (m *ResourceSliceManager) upsertResourceSlice(ctx context.Context, desired *resourcev1.ResourceSlice) error {
	rsClient := m.clientset.ResourceV1().ResourceSlices()

	// Bounded manual loop rather than client-go's RetryOnConflict helper: a lost
	// Create race surfaces as AlreadyExists, not Conflict, and both need the same
	// "re-read and try again" handling.
	const maxAttempts = 5
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		existing, getErr := rsClient.Get(ctx, desired.Name, metav1.GetOptions{})

		if apierrors.IsNotFound(getErr) {
			create := desired.DeepCopy()
			create.Spec.Pool.Generation = 1
			if _, createErr := rsClient.Create(ctx, create, metav1.CreateOptions{}); createErr != nil {
				if apierrors.IsAlreadyExists(createErr) {
					// Another publisher created it between our Get and Create.
					lastErr = createErr
					continue
				}
				return fmt.Errorf("create ResourceSlice %s: %w", desired.Name, createErr)
			}
			return nil
		}
		if getErr != nil {
			return fmt.Errorf("get ResourceSlice %s: %w", desired.Name, getErr)
		}

		// Compare with the existing generation carried over, so an unchanged spec
		// compares equal and we skip the write entirely.
		want := desired.Spec
		want.Pool.Generation = existing.Spec.Pool.Generation
		if apiequality.Semantic.DeepEqual(existing.Spec, want) &&
			existing.Labels[ResourceSliceLabelType] == desired.Labels[ResourceSliceLabelType] {
			klog.V(4).InfoS("ResourceSliceManager: slice already up to date",
				"sliceName", desired.Name, "generation", existing.Spec.Pool.Generation)
			return nil
		}

		update := existing.DeepCopy()
		if update.Labels == nil {
			update.Labels = map[string]string{}
		}
		for k, v := range desired.Labels {
			update.Labels[k] = v
		}
		update.Spec = desired.Spec
		update.Spec.Pool.Generation = existing.Spec.Pool.Generation + 1

		if _, updateErr := rsClient.Update(ctx, update, metav1.UpdateOptions{}); updateErr != nil {
			if apierrors.IsConflict(updateErr) {
				// Someone else updated it first; re-read and reassess. Their write
				// may already be what we wanted, in which case the next iteration
				// short-circuits on the equality check above.
				lastErr = updateErr
				continue
			}
			return fmt.Errorf("update ResourceSlice %s: %w", desired.Name, updateErr)
		}
		return nil
	}

	return fmt.Errorf("upsert ResourceSlice %s: gave up after %d attempts: %w",
		desired.Name, maxAttempts, lastErr)
}

// sanitizeDNSLabel converts a string to a valid DNS label by replacing
// invalid characters with dashes and truncating to 63 characters.
func sanitizeDNSLabel(s string) string {
	// Lowercase first
	s = strings.ToLower(s)
	// Replace invalid characters with dashes
	out := dnsLabelRegex.ReplaceAllString(s, "-")
	// Truncate to 63 characters (DNS label max)
	if len(out) > 63 {
		out = out[:63]
	}
	// Remove trailing dashes
	out = strings.TrimRight(out, "-")
	return out
}

// dnsLabelRegex matches characters that are not valid in a DNS label.
var dnsLabelRegex = regexp.MustCompile(`[^a-z0-9-]`)
