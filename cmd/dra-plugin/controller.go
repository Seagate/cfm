// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

package draplugin

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
)

const (
	// AnnotationCapacityMiB is the annotation key for requested capacity in MiB.
	AnnotationCapacityMiB = "dra.cfm.seagate.com/capacity-mib"

	// AnnotationShareCount is the annotation key for the number of sharing hosts.
	AnnotationShareCount = "dra.cfm.seagate.com/share-count"

	// AnnotationQoS is the annotation key for the QoS level.
	AnnotationQoS = "dra.cfm.seagate.com/qos"

	// AnnotationOwner is the annotation used for DaemonSet pod ownership.
	AnnotationOwner = "dra.cfm.seagate.com/owner"

	// DeviceStatusKind is the kind field in the device status RawExtension.
	DeviceStatusKind = "CFMDeviceStatus"

	// DeviceStatusAPIVersion is the API version in the device status RawExtension.
	DeviceStatusAPIVersion = "cfm.seagate.com/v1"

	// FinalizerName is the finalizer the controller adds to a ResourceClaim it
	// composes memory for. It keeps the claim object (and our allocation
	// metadata) alive after a delete until the region is freed, so the free
	// survives a dra-plugin restart or downtime during deletion.
	FinalizerName = "dra.cfm.seagate.com/free-memory"

	// AnnotationAllocation stores the JSON free parameters (allocationInfo) so
	// teardown can free the region from the claim object alone — without the
	// in-memory record (lost on restart) or status.devices (which the built-in
	// resourceclaim controller may clear on deletion).
	AnnotationAllocation = "dra.cfm.seagate.com/allocation"

	// podNodeWaitTimeout bounds how long reconcile waits for the consuming pod
	// to be bound to a node (the scheduler binds it shortly after allocating the
	// claim). podNodeWaitInterval is the poll interval.
	podNodeWaitTimeout  = 30 * time.Second
	podNodeWaitInterval = 1 * time.Second

	// claimResyncPeriod re-delivers every ResourceClaim to the informer handlers
	// periodically. This retries a teardown whose FreeMemory call failed
	// transiently (e.g. cfm-service briefly unreachable) and re-reconciles
	// allocations after a restart.
	claimResyncPeriod = 60 * time.Second

	// maxTeardownAttempts bounds how many times teardown retries a failing
	// FreeMemory before removing the finalizer anyway, so a permanently failing
	// free never wedges claim deletion.
	maxTeardownAttempts = 5
)

// controllerAllocationRecord tracks a single DRA allocation managed by the controller.
type controllerAllocationRecord struct {
	UID          string
	Namespace    string
	ClaimName    string
	ApplianceID  string
	BladeID      string
	MemoryID     string
	AllocationID string
	SizeMiB      int32
	NodeName     string
}

// ClaimController watches ResourceClaims and triggers cfm-service allocation
// when claims are allocated by the scheduler.
type ClaimController struct {
	cfmClient *CFMClient
	clientset *kubernetes.Clientset
	podName   string
	namespace string
	nodeName  string

	mu               sync.Mutex
	allocations      map[string]*controllerAllocationRecord // claimUID -> record
	teardownAttempts map[string]int                         // claimUID -> failed free count

	stopCh  chan struct{}
	started bool
}

// NewClaimController creates a new ClaimController. nodeName is the node this
// plugin instance runs on; the controller only composes memory for claims that
// have a consumer pod scheduled here, and then only if it wins the owner
// annotation compare-and-set — so exactly one instance composes each claim and
// the DAX is materialized on a node that actually runs one of its containers.
func NewClaimController(clientset *kubernetes.Clientset, cfmClient *CFMClient, podName, namespace, nodeName string) *ClaimController {
	return &ClaimController{
		cfmClient:        cfmClient,
		clientset:        clientset,
		podName:          podName,
		namespace:        namespace,
		nodeName:         nodeName,
		allocations:      make(map[string]*controllerAllocationRecord),
		teardownAttempts: make(map[string]int),
		stopCh:           make(chan struct{}),
	}
}

// Start begins watching ResourceClaims and processing events.
func (c *ClaimController) Start(ctx context.Context) {
	if c.started {
		return
	}
	c.started = true

	klog.V(2).InfoS("ClaimController: starting", "pod", c.podName)

	factory := informers.NewSharedInformerFactory(c.clientset, claimResyncPeriod)
	claimInformer := factory.Resource().V1().ResourceClaims().Informer()

	claimInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { c.handleEvent(ctx, obj) },
		UpdateFunc: func(oldObj, newObj interface{}) { c.handleEvent(ctx, newObj) },
		DeleteFunc: func(obj interface{}) { c.handleDelete(ctx, obj) },
	})

	go claimInformer.Run(c.stopCh)

	if !cache.WaitForCacheSync(c.stopCh, claimInformer.HasSynced) {
		klog.ErrorS(nil, "ClaimController: failed to sync informer cache")
		return
	}

	klog.V(2).InfoS("ClaimController: informer synced, watching for claims")

	// Block until stop signal
	<-c.stopCh
	klog.V(2).InfoS("ClaimController: stopped")
}

// Stop signals the controller to stop watching.
func (c *ClaimController) Stop() {
	close(c.stopCh)
}

func (c *ClaimController) handleEvent(ctx context.Context, obj interface{}) {
	claim, ok := obj.(*resourcev1.ResourceClaim)
	if !ok {
		klog.ErrorS(nil, "ClaimController: object is not a ResourceClaim")
		return
	}

	// A claim being deleted keeps its object (and our finalizer) until we free
	// the composed region and remove the finalizer. Handle that first so a
	// delete is never missed — the informer's periodic resync and its initial
	// list after a restart both re-deliver the still-terminating claim here.
	if claim.DeletionTimestamp != nil {
		c.teardown(ctx, claim)
		return
	}

	if claim.Status.Allocation == nil {
		klog.V(4).InfoS("ClaimController: claim has no allocation yet, skipping",
			"namespace", claim.Namespace, "name", claim.Name)
		return
	}

	c.mu.Lock()
	if _, exists := c.allocations[string(claim.UID)]; exists {
		c.mu.Unlock()
		klog.V(4).InfoS("ClaimController: claim already allocated, skipping",
			"namespace", claim.Namespace, "name", claim.Name)
		return
	}
	c.mu.Unlock()

	klog.V(2).InfoS("ClaimController: processing claim allocation",
		"namespace", claim.Namespace, "name", claim.Name, "uid", claim.UID)

	if err := c.reconcile(ctx, claim); err != nil {
		klog.ErrorS(err, "ClaimController: reconcile failed",
			"namespace", claim.Namespace, "name", claim.Name)
	}
}

func (c *ClaimController) handleDelete(ctx context.Context, obj interface{}) {
	claim, ok := obj.(*resourcev1.ResourceClaim)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			return
		}
		claim, ok = tombstone.Obj.(*resourcev1.ResourceClaim)
		if !ok {
			return
		}
	}

	klog.V(2).InfoS("ClaimController: handling claim deletion",
		"namespace", claim.Namespace, "name", claim.Name, "uid", claim.UID)

	// Fast path: an in-memory record exists (this pod composed the region and
	// has not restarted since). Only the owning node records the allocation, so
	// this naturally gates the free to a single instance.
	c.mu.Lock()
	record, exists := c.allocations[string(claim.UID)]
	if exists {
		delete(c.allocations, string(claim.UID))
	}
	c.mu.Unlock()

	if exists {
		c.freeMemory(ctx, record.ApplianceID, record.BladeID, record.MemoryID, record.AllocationID)
		return
	}

	// Slow path: no in-memory record. This happens when the dra-plugin pod
	// restarted or was redeployed between allocation and deletion, which would
	// otherwise leak the composed region. Reconstruct the free parameters from
	// the claim's device status, which the owning node persisted at allocation
	// time, and gate on the recorded node name so exactly one instance frees.
	applianceID, bladeID, memoryID, allocationID, nodeName, found := freeParamsFromStatus(claim)
	if !found {
		klog.V(4).InfoS("ClaimController: deleted claim has no CFM device status, nothing to free",
			"namespace", claim.Namespace, "name", claim.Name)
		return
	}
	if nodeName != "" && nodeName != c.nodeName {
		klog.V(4).InfoS("ClaimController: deleted claim owned by another node, skipping free",
			"namespace", claim.Namespace, "name", claim.Name, "owner", nodeName, "thisNode", c.nodeName)
		return
	}

	klog.V(2).InfoS("ClaimController: freeing memory from persisted status (no in-memory record)",
		"namespace", claim.Namespace, "name", claim.Name, "memoryId", memoryID)
	c.freeMemory(ctx, applianceID, bladeID, memoryID, allocationID)
}

// freeMemory calls cfm-service FreeMemory and logs the outcome. It returns the
// error (nil on success) so callers that manage a finalizer can decide whether
// to retry; a not-found error means the region is already gone and is treated
// as success.
func (c *ClaimController) freeMemory(ctx context.Context, applianceID, bladeID, memoryID, allocationID string) error {
	if _, err := c.cfmClient.FreeMemory(ctx, applianceID, bladeID, memoryID); err != nil {
		if IsNotFound(err) {
			klog.V(2).InfoS("ClaimController: memory already freed",
				"memoryId", memoryID, "allocationId", allocationID)
			return nil
		}
		klog.ErrorS(err, "ClaimController: failed to free memory on claim deletion",
			"memoryId", memoryID, "allocationId", allocationID)
		return err
	}
	klog.V(2).InfoS("ClaimController: memory freed on claim deletion",
		"memoryId", memoryID, "allocationId", allocationID)
	return nil
}

// freeParamsFromStatus reconstructs the FreeMemory parameters from a claim's
// persisted device status. It returns found=false when the claim carries no
// CFM device status for this driver (e.g. it was never composed).
func freeParamsFromStatus(claim *resourcev1.ResourceClaim) (applianceID, bladeID, memoryID, allocationID, nodeName string, found bool) {
	for _, ds := range claim.Status.Devices {
		if ds.Driver != DriverName || ds.Data == nil || len(ds.Data.Raw) == 0 {
			continue
		}
		var data DeviceStatusData
		if err := json.Unmarshal(ds.Data.Raw, &data); err != nil {
			continue
		}
		if data.MemoryID == "" {
			continue
		}
		a, b, err := parseDeviceName(ds.Pool)
		if err != nil {
			continue
		}
		return a, b, data.MemoryID, data.AllocationID, data.NodeName, true
	}
	return "", "", "", "", "", false
}

// allocationInfo is the free-memory metadata persisted in the AnnotationAllocation
// annotation so teardown can free the region from the claim object alone.
type allocationInfo struct {
	ApplianceID  string `json:"applianceId"`
	BladeID      string `json:"bladeId"`
	MemoryID     string `json:"memoryId"`
	AllocationID string `json:"allocationId"`
	NodeName     string `json:"nodeName"`
}

// teardown frees the composed region for a claim that is being deleted, then
// removes our finalizer so the claim can be garbage-collected. It runs on every
// dra-plugin instance (the informer delivers the deletion to all), but frees
// only from the owning node when that is known, and is safe to call repeatedly:
// a failed free keeps the finalizer and is retried on the next resync, up to
// maxTeardownAttempts, after which the finalizer is removed to avoid wedging.
func (c *ClaimController) teardown(ctx context.Context, claim *resourcev1.ResourceClaim) {
	if !hasFinalizer(claim, FinalizerName) {
		c.forgetRecord(string(claim.UID))
		return
	}

	applianceID, bladeID, memoryID, allocationID, nodeName, found := c.freeParamsForTeardown(claim)
	if found && nodeName != "" && nodeName != c.nodeName {
		klog.V(4).InfoS("ClaimController: terminating claim owned by another node, leaving free to it",
			"namespace", claim.Namespace, "name", claim.Name, "owner", nodeName, "thisNode", c.nodeName)
		return
	}

	if found {
		if err := c.freeMemory(ctx, applianceID, bladeID, memoryID, allocationID); err != nil {
			attempts := c.bumpTeardownAttempts(string(claim.UID))
			if attempts < maxTeardownAttempts {
				klog.V(1).InfoS("ClaimController: free failed for terminating claim, will retry",
					"namespace", claim.Namespace, "name", claim.Name, "memoryId", memoryID, "attempt", attempts)
				return // keep the finalizer; retry on next resync
			}
			klog.ErrorS(err, "ClaimController: giving up freeing terminating claim after retries; removing finalizer to unblock deletion",
				"namespace", claim.Namespace, "name", claim.Name, "memoryId", memoryID, "attempts", attempts)
		}
	} else {
		klog.V(2).InfoS("ClaimController: terminating claim has no allocation info; removing finalizer without free",
			"namespace", claim.Namespace, "name", claim.Name)
	}

	if err := c.removeFinalizer(ctx, claim.Namespace, claim.Name); err != nil {
		klog.ErrorS(err, "ClaimController: failed to remove finalizer",
			"namespace", claim.Namespace, "name", claim.Name)
		return
	}
	c.forgetRecord(string(claim.UID))
	c.clearTeardownAttempts(string(claim.UID))
}

// freeParamsForTeardown gathers the FreeMemory parameters for a terminating
// claim from the most reliable source available: the in-memory record (present
// only on the owning node when it has not restarted), then the durable
// allocation annotation, then the device status.
func (c *ClaimController) freeParamsForTeardown(claim *resourcev1.ResourceClaim) (applianceID, bladeID, memoryID, allocationID, nodeName string, found bool) {
	c.mu.Lock()
	rec, ok := c.allocations[string(claim.UID)]
	c.mu.Unlock()
	if ok {
		return rec.ApplianceID, rec.BladeID, rec.MemoryID, rec.AllocationID, rec.NodeName, true
	}

	if raw, ok := claim.Annotations[AnnotationAllocation]; ok && raw != "" {
		var info allocationInfo
		if err := json.Unmarshal([]byte(raw), &info); err == nil && info.MemoryID != "" {
			return info.ApplianceID, info.BladeID, info.MemoryID, info.AllocationID, info.NodeName, true
		}
	}

	return freeParamsFromStatus(claim)
}

// ensureFinalizer adds FinalizerName to the claim if it is not already present
// and the claim is not being deleted.
func (c *ClaimController) ensureFinalizer(ctx context.Context, claim *resourcev1.ResourceClaim) error {
	if hasFinalizer(claim, FinalizerName) {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, err := c.clientset.ResourceV1().ResourceClaims(claim.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if fresh.DeletionTimestamp != nil || hasFinalizer(fresh, FinalizerName) {
			return nil
		}
		fresh.Finalizers = append(fresh.Finalizers, FinalizerName)
		_, err = c.clientset.ResourceV1().ResourceClaims(claim.Namespace).Update(ctx, fresh, metav1.UpdateOptions{})
		return err
	})
}

// removeFinalizer removes FinalizerName from the named claim, tolerating the
// claim already being gone or the finalizer already removed.
func (c *ClaimController) removeFinalizer(ctx context.Context, namespace, name string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, err := c.clientset.ResourceV1().ResourceClaims(namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		filtered := make([]string, 0, len(fresh.Finalizers))
		removed := false
		for _, f := range fresh.Finalizers {
			if f == FinalizerName {
				removed = true
				continue
			}
			filtered = append(filtered, f)
		}
		if !removed {
			return nil
		}
		fresh.Finalizers = filtered
		_, err = c.clientset.ResourceV1().ResourceClaims(namespace).Update(ctx, fresh, metav1.UpdateOptions{})
		return err
	})
}

// setAllocationAnnotation persists info as JSON in AnnotationAllocation via a
// strategic-free merge patch.
func (c *ClaimController) setAllocationAnnotation(ctx context.Context, claim *resourcev1.ResourceClaim, info allocationInfo) error {
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	patch := map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]string{AnnotationAllocation: string(data)},
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = c.clientset.ResourceV1().ResourceClaims(claim.Namespace).Patch(
		ctx, claim.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	return err
}

// hasFinalizer reports whether the claim carries the named finalizer.
func hasFinalizer(claim *resourcev1.ResourceClaim, name string) bool {
	for _, f := range claim.Finalizers {
		if f == name {
			return true
		}
	}
	return false
}

// forgetRecord drops any in-memory allocation record for the claim UID.
func (c *ClaimController) forgetRecord(uid string) {
	c.mu.Lock()
	delete(c.allocations, uid)
	c.mu.Unlock()
}

// bumpTeardownAttempts increments and returns the failed-free count for a claim.
func (c *ClaimController) bumpTeardownAttempts(uid string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.teardownAttempts[uid]++
	return c.teardownAttempts[uid]
}

// clearTeardownAttempts forgets the failed-free count for a claim.
func (c *ClaimController) clearTeardownAttempts(uid string) {
	c.mu.Lock()
	delete(c.teardownAttempts, uid)
	c.mu.Unlock()
}

func (c *ClaimController) reconcile(ctx context.Context, claim *resourcev1.ResourceClaim) error {
	logger := klog.FromContext(ctx)
	allocation := claim.Status.Allocation
	if allocation.Devices.Results == nil || len(allocation.Devices.Results) == 0 {
		return fmt.Errorf("claim has no device allocation results")
	}

	// Node gate, part 1 — candidacy. Every DaemonSet pod sees every claim, but
	// only an instance on a node actually running one of the claim's consumer pods
	// may compose it, so the DAX lands where the containers are.
	//
	// This tests *membership* in the consumer-node set rather than equality with a
	// single "the" pod node. A claim shared by pods on several nodes has several
	// valid candidates; comparing against one arbitrarily chosen consumer would let
	// each instance conclude the claim belongs to somebody else, and nothing would
	// ever get composed.
	consumerNodes := c.consumerNodesForClaim(ctx, claim)
	if len(consumerNodes) == 0 {
		logger.V(2).Info("ClaimController: no consumer pod bound to a node yet, will retry on next event",
			"namespace", claim.Namespace, "name", claim.Name)
		return nil
	}
	if !slices.Contains(consumerNodes, c.nodeName) {
		logger.V(3).Info("ClaimController: claim has no consumer pod on this node, skipping",
			"namespace", claim.Namespace, "name", claim.Name,
			"consumerNodes", consumerNodes, "thisNode", c.nodeName)
		return nil
	}

	// Node gate, part 2 — mutual exclusion. Several instances can be candidates
	// for a shared claim, so they compare-and-set an owner annotation; the winner
	// composes and the rest stand down. Without this, two candidates would each
	// call ComposeMemory and the loser would get a duplicate-claimUid conflict.
	owned, err := c.acquireOwnership(ctx, claim)
	if err != nil {
		return fmt.Errorf("acquire claim ownership: %w", err)
	}
	if !owned {
		logger.V(3).Info("ClaimController: claim owned by another instance, skipping",
			"namespace", claim.Namespace, "name", claim.Name, "thisNode", c.nodeName)
		return nil
	}

	// Guard the region with a finalizer before composing, so a claim deletion
	// can never slip past us (even while this pod is down) and leak the region.
	// teardown removes the finalizer once the region is freed.
	if err := c.ensureFinalizer(ctx, claim); err != nil {
		return fmt.Errorf("add finalizer: %w", err)
	}

	result := allocation.Devices.Results[0]

	// Parse applianceID and bladeID from the pool name
	applianceID, bladeID, err := parseDeviceName(result.Pool)
	if err != nil {
		c.releaseOwnership(ctx, claim)
		return fmt.Errorf("invalid pool name %q: %w", result.Pool, err)
	}

	// Extract capacity from annotations
	capacityMiB := int32(65536) // default 64 GiB
	if ann, ok := claim.Annotations[AnnotationCapacityMiB]; ok {
		if parsed, parseErr := strconv.ParseInt(ann, 10, 32); parseErr == nil && parsed > 0 {
			capacityMiB = int32(parsed)
		}
	}

	// Extract share count from annotations
	shareCount := int32(1)
	if ann, ok := claim.Annotations[AnnotationShareCount]; ok {
		if parsed, parseErr := strconv.ParseInt(ann, 10, 32); parseErr == nil && parsed > 0 {
			shareCount = int32(parsed)
		}
	}

	// Extract QoS from annotations
	qos := int32(1)
	if ann, ok := claim.Annotations[AnnotationQoS]; ok {
		if parsed, parseErr := strconv.ParseInt(ann, 10, 32); parseErr == nil && parsed > 0 {
			qos = int32(parsed)
		}
	}

	// Which hosts the region must be mapped to. The cxl-host is registered with a
	// customId equal to the node name (see deploy.sh), which is what the solver
	// matches against.
	//
	// shareCount == 1: map only this node, so the DAX is materialized on the
	// cxl-host of the node running the (single) consumer pod.
	//
	// shareCount > 1: the claim is a shared region and its ResourceSlice is scoped
	// to every node connected to the blade, so the scheduler may place consumers on
	// any of them. Offer the solver all of those hosts — this node first — so each
	// one's cxl-host materializes the same allocation ID and writes the CDI spec
	// its containerd will inject. Restricting to this node alone would fail: the
	// solver filters ports down to the candidate hosts and then requires at least
	// shareCount of them to remain.
	candidateHosts := []string{c.nodeName}
	if shareCount > 1 {
		candidateHosts = c.candidateHostsForBlade(ctx, applianceID, bladeID, consumerNodes)
		if int32(len(candidateHosts)) < shareCount {
			logger.V(1).Info("ClaimController: fewer candidate hosts than requested share-count; compose will likely be rejected",
				"namespace", claim.Namespace, "name", claim.Name,
				"shareCount", shareCount, "candidateHosts", candidateHosts)
		}
	}

	// Build the compose request
	cfmReq := ComposeMemoryRequest{
		MemorySizeMiB:  capacityMiB,
		QoS:            qos,
		ShareCount:     &shareCount,
		CandidateHosts: candidateHosts,
		ClaimUid:       string(claim.UID),
	}

	klog.V(2).InfoS("ClaimController: calling cfm-service ComposeMemory",
		"namespace", claim.Namespace, "name", claim.Name,
		"applianceID", applianceID, "bladeID", bladeID,
		"capacityMiB", capacityMiB, "shareCount", shareCount)

	// Call cfm-service to compose memory
	region, err := c.cfmClient.ComposeMemory(ctx, applianceID, bladeID, cfmReq)
	if err != nil {
		// A conflict means a region already exists for this claimUid — this pod
		// restarted after composing and lost its in-memory record. Keep ownership:
		// the region is real, the finalizer is in place, and releasing would only
		// invite another instance into the same conflict on every resync.
		if IsConflict(err) {
			logger.V(1).Info("ClaimController: region already composed for this claim, keeping ownership",
				"namespace", claim.Namespace, "name", claim.Name)
			return fmt.Errorf("cfm-service ComposeMemory: %w", err)
		}
		// Any other failure: hand the claim back so another candidate instance (or
		// this one on the next resync) can retry, instead of the claim staying
		// wedged behind an owner annotation that never composed anything.
		c.releaseOwnership(ctx, claim)
		return fmt.Errorf("cfm-service ComposeMemory: %w", err)
	}

	// Build the CDI device name for the container runtime. cxl-host writes one
	// CDI spec per node keyed by the memory/allocation ID, so the fully-
	// qualified name is the same on every node: "<CDIKind>=<memoryId>". Only
	// advertise it if at least one host actually materialized a DAX device
	// (DaxDevice set) — otherwise there is nothing for the runtime to inject.
	var cdiDeviceNames []string
	for _, mh := range region.MappedHostList {
		if mh.DaxDevice != "" {
			cdiDeviceNames = []string{CDIDeviceName(region.Id)}
			break
		}
	}

	// Record the allocation
	record := &controllerAllocationRecord{
		UID:          string(claim.UID),
		Namespace:    claim.Namespace,
		ClaimName:    claim.Name,
		ApplianceID:  applianceID,
		BladeID:      bladeID,
		MemoryID:     region.Id,
		AllocationID: region.AllocationId,
		SizeMiB:      region.SizeMiB,
		NodeName:     c.nodeName,
	}

	c.mu.Lock()
	c.allocations[string(claim.UID)] = record
	c.mu.Unlock()

	// Persist the free parameters in an annotation so teardown can free the
	// region from the claim object alone — surviving a restart (in-memory record
	// lost) and status.devices being cleared by the built-in controller on
	// deletion. Non-fatal: teardown falls back to the record/status.
	info := allocationInfo{
		ApplianceID:  applianceID,
		BladeID:      bladeID,
		MemoryID:     region.Id,
		AllocationID: region.AllocationId,
		NodeName:     c.nodeName,
	}
	if err := c.setAllocationAnnotation(ctx, claim, info); err != nil {
		logger.V(1).Info("ClaimController: failed to persist allocation annotation; teardown will fall back to status",
			"namespace", claim.Namespace, "name", claim.Name, "err", err.Error())
	}

	// Build device status data
	statusData := DeviceStatusData{
		APIVersion:   DeviceStatusAPIVersion,
		Kind:         DeviceStatusKind,
		AllocationID: region.AllocationId,
		MemoryID:     region.Id,
		SizeMiB:      region.SizeMiB,
		CDIDevices:   cdiDeviceNames,
		MappedHosts:  region.MappedHostList,
		NodeName:     c.nodeName,
	}

	dataBytes, err := json.Marshal(statusData)
	if err != nil {
		return fmt.Errorf("marshal device status data: %w", err)
	}

	// Build the device status patch
	dataExt := runtime.RawExtension{Raw: dataBytes}
	deviceStatus := resourcev1.AllocatedDeviceStatus{
		Driver: DriverName,
		Pool:   result.Pool,
		Device: result.Device,
		Data:   &dataExt,
	}

	patch := map[string]interface{}{
		"status": map[string]interface{}{
			"devices": []resourcev1.AllocatedDeviceStatus{deviceStatus},
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal status patch: %w", err)
	}

	// Apply the patch to the claim status
	rcClient := c.clientset.ResourceV1().ResourceClaims(claim.Namespace)
	_, err = rcClient.Patch(ctx, claim.Name, types.StrategicMergePatchType, patchBytes, metav1.PatchOptions{}, "status")
	if err != nil {
		return fmt.Errorf("patch claim status: %w", err)
	}

	klog.V(2).InfoS("ClaimController: allocation complete",
		"namespace", claim.Namespace, "name", claim.Name,
		"memoryId", region.Id, "allocationId", region.AllocationId,
		"cdiDevices", cdiDeviceNames)

	return nil
}

// consumerNodesForClaim returns the sorted, deduplicated set of nodes running
// the claim's consumer pods. A claim shared by several pods (the shared-KV case)
// legitimately has more than one, which is why callers must test membership
// rather than equality.
//
// The scheduler binds pods shortly after allocating the claim, so this polls
// briefly for at least one bound pod, refreshing the claim's reservedFor list as
// it goes. Returns an empty slice if none can be determined within the timeout.
func (c *ClaimController) consumerNodesForClaim(ctx context.Context, claim *resourcev1.ResourceClaim) []string {
	deadline := time.Now().Add(podNodeWaitTimeout)
	for {
		seen := make(map[string]struct{})
		var nodes []string
		for _, ref := range claim.Status.ReservedFor {
			if ref.Resource != "pods" {
				continue
			}
			pod, err := c.clientset.CoreV1().Pods(claim.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
			if err != nil {
				continue
			}
			if pod.Spec.NodeName == "" {
				continue
			}
			if _, dup := seen[pod.Spec.NodeName]; dup {
				continue
			}
			seen[pod.Spec.NodeName] = struct{}{}
			nodes = append(nodes, pod.Spec.NodeName)
		}
		if len(nodes) > 0 {
			sort.Strings(nodes)
			return nodes
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(podNodeWaitInterval):
		}
		if fresh, err := c.clientset.ResourceV1().ResourceClaims(claim.Namespace).Get(ctx, claim.Name, metav1.GetOptions{}); err == nil {
			claim = fresh
		}
	}
}

// candidateHostsForBlade returns the hosts a shared region may be mapped to:
// every cxl-host connected to the blade, with this node first so the solver's
// candidate-ordered port selection always includes the node composing the region.
//
// Falls back to the claim's consumer nodes if cfm-service cannot be queried, so a
// transient API failure degrades to "map the nodes we know need it" rather than
// aborting the allocation.
func (c *ClaimController) candidateHostsForBlade(ctx context.Context, applianceID, bladeID string, consumerNodes []string) []string {
	logger := klog.FromContext(ctx)

	ordered := []string{c.nodeName}
	seen := map[string]struct{}{c.nodeName: {}}

	appendUnique := func(hosts []string) {
		for _, h := range hosts {
			if h == "" {
				continue
			}
			if _, dup := seen[h]; dup {
				continue
			}
			seen[h] = struct{}{}
			ordered = append(ordered, h)
		}
	}

	ports, err := c.cfmClient.GetPorts(ctx, applianceID, bladeID)
	if err != nil {
		logger.V(1).Info("ClaimController: failed to list blade ports; falling back to consumer nodes as candidate hosts",
			"applianceID", applianceID, "bladeID", bladeID, "err", err.Error())
		appendUnique(consumerNodes)
		return ordered
	}

	appendUnique(sortedUniqueHostIDs(ports))
	// Consumer nodes should already be connected hosts, but include any the port
	// topology did not report so a pod is never left without a mapping.
	appendUnique(consumerNodes)
	return ordered
}

// acquireOwnership compare-and-sets the owner annotation to this node, returning
// true if this instance may compose the claim. It is the mutual exclusion between
// the several DaemonSet instances that are all valid candidates for a shared
// claim. An already-set annotation naming this node also returns true, so a
// retried reconcile is idempotent.
func (c *ClaimController) acquireOwnership(ctx context.Context, claim *resourcev1.ResourceClaim) (bool, error) {
	owned := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, err := c.clientset.ResourceV1().ResourceClaims(claim.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current, ok := fresh.Annotations[AnnotationOwner]; ok && current != "" {
			owned = current == c.nodeName
			return nil
		}

		update := fresh.DeepCopy()
		if update.Annotations == nil {
			update.Annotations = map[string]string{}
		}
		update.Annotations[AnnotationOwner] = c.nodeName
		// A plain Update (not Patch) so the resourceVersion precondition makes this
		// a genuine compare-and-set; a merge patch would let both instances "win".
		if _, err := c.clientset.ResourceV1().ResourceClaims(claim.Namespace).Update(ctx, update, metav1.UpdateOptions{}); err != nil {
			return err
		}
		owned = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return owned, nil
}

// releaseOwnership clears the owner annotation so a failed compose can be retried
// by this or another instance. Best-effort: on failure the periodic claim resync
// still re-delivers the claim, and the owner will retry it.
func (c *ClaimController) releaseOwnership(ctx context.Context, claim *resourcev1.ResourceClaim) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh, err := c.clientset.ResourceV1().ResourceClaims(claim.Namespace).Get(ctx, claim.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if fresh.Annotations[AnnotationOwner] != c.nodeName {
			return nil
		}
		update := fresh.DeepCopy()
		delete(update.Annotations, AnnotationOwner)
		_, err = c.clientset.ResourceV1().ResourceClaims(claim.Namespace).Update(ctx, update, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		klog.FromContext(ctx).V(1).Info("ClaimController: failed to release claim ownership; will retry on resync",
			"namespace", claim.Namespace, "name", claim.Name, "err", err.Error())
	}
}

// DeviceStatusData is the structure stored in AllocatedDeviceStatus.Data.
type DeviceStatusData struct {
	APIVersion   string            `json:"apiVersion"`
	Kind         string            `json:"kind"`
	AllocationID string            `json:"allocationId"`
	MemoryID     string            `json:"memoryId"`
	SizeMiB      int32             `json:"sizeMiB"`
	CDIDevices   []string          `json:"cdiDevices"`
	MappedHosts  []MappedHostEntry `json:"mappedHosts,omitempty"`
	// NodeName is the node whose controller instance composed the region. It is
	// persisted so that free-on-delete can be reconstructed from the claim
	// status (surviving a dra-plugin restart) and gated to a single instance.
	NodeName string `json:"nodeName,omitempty"`
}
