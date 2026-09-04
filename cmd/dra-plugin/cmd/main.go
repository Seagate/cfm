// Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates

// Main entry point for the CFM Kubernetes DRA plugin.
// The plugin implements the Kubernetes Dynamic Resource Allocation (DRA) interface
// and communicates with cfm-service to allocate and deallocate CXL shared memory.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	draplugin "cfm/cmd/dra-plugin"

	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"
)

func main() {
	cfmServiceURL := flag.String("cfm-service-url", "http://127.0.0.1:8080", "URL of the cfm-service OpenAPI endpoint")
	nodeName := flag.String("node-name", "", "Kubernetes node name this plugin is running on (empty for cluster-wide)")
	deviceClassName := flag.String("device-class-name", draplugin.DefaultDeviceClassName, "DRA device class name")
	reconcileInterval := flag.Duration("reconcile-interval", draplugin.DefaultReconcileInterval, "Interval for reconciliation checks")
	logLevel := flag.Int("log-level", 2, "Klog verbosity level")
	insecureSkipVerify := flag.Bool("insecure-skip-verify", false, "Skip TLS certificate verification for cfm-service")
	socketDir := flag.String("socket-dir", "/var/lib/kubelet/plugins/cfm-dra-plugin.cxl.seagate.com", "Directory for kubelet plugin socket")
	podName := flag.String("pod-name", "", "Pod name for DaemonSet ownership (empty for standalone mode)")
	cleanupSlices := flag.Bool("cleanup-slices-on-exit", false,
		"Delete this driver's ResourceSlices on shutdown. Off by default: slices are shared "+
			"by all DaemonSet pods, so one pod restarting must not remove them for the others.")

	flag.Parse()

	klog.InitFlags(nil)
	_ = flag.Set("v", fmt.Sprintf("%d", *logLevel))

	klog.InfoS("CFM DRA Plugin starting",
		"cfmServiceURL", *cfmServiceURL,
		"nodeName", *nodeName,
		"deviceClassName", *deviceClassName,
		"reconcileInterval", *reconcileInterval,
		"socketDir", *socketDir,
		"podName", *podName)

	// Create the plugin
	plugin, err := draplugin.NewPlugin(draplugin.PluginConfig{
		CFMServiceURL:      *cfmServiceURL,
		NodeName:           *nodeName,
		DeviceClassName:    *deviceClassName,
		InsecureSkipVerify: *insecureSkipVerify,
		ReconcileInterval:  *reconcileInterval,
	})
	if err != nil {
		klog.ErrorS(err, "failed to create plugin")
		os.Exit(1)
	}

	// Verify connectivity to cfm-service
	ctx := context.Background()
	devices, err := plugin.GetResources(ctx)
	if err != nil {
		klog.ErrorS(err, "warning: initial resource discovery from cfm-service failed (will retry on allocation)")
	} else {
		klog.V(2).InfoS("cfm-service resource discovery OK", "deviceCount", len(devices))
	}

	// Try to create in-cluster K8s client
	var k8sClientset *kubernetes.Clientset
	config, err := rest.InClusterConfig()
	if err != nil {
		klog.InfoS("Running in standalone mode (no in-cluster config)", "error", err)
		runStandalone(plugin)
		return
	}

	k8sClientset, err = kubernetes.NewForConfig(config)
	if err != nil {
		klog.ErrorS(err, "failed to create K8s clientset")
		os.Exit(1)
	}

	// Create ResourceSliceManager
	sliceManager := draplugin.NewResourceSliceManager(k8sClientset, plugin)
	sliceManager.CleanupSlicesOnExit = *cleanupSlices

	// Initial publish
	if err := sliceManager.Publish(ctx); err != nil {
		klog.ErrorS(err, "warning: initial ResourceSlice publish failed")
	}

	// Create ClaimController
	claimController := draplugin.NewClaimController(k8sClientset, plugin.CFMClient(), *podName, "cfm-system", *nodeName)

	// Start the kubelet DRA plugin via the upstream helper. This creates the
	// registration socket in the kubelet plugins-registry directory (default
	// /var/lib/kubelet/plugins_registry), performs the registration handshake
	// so the kubelet discovers the driver, and serves the DRA node gRPC API
	// from the plugin data directory (socketDir).
	draPlugin := draplugin.NewCFMDRAPlugin(k8sClientset)
	kubeletHelper, err := kubeletplugin.Start(
		ctx,
		draPlugin,
		kubeletplugin.KubeClient(k8sClientset),
		kubeletplugin.NodeName(*nodeName),
		kubeletplugin.DriverName(draplugin.DriverName),
		kubeletplugin.PluginDataDirectoryPath(*socketDir),
	)
	if err != nil {
		klog.ErrorS(err, "failed to start kubelet plugin helper")
		os.Exit(1)
	}

	// Start claim controller in a goroutine
	controllerCtx, controllerCancel := context.WithCancel(ctx)
	go claimController.Start(controllerCtx)

	// Start ResourceSlice publish loop
	publishCtx, publishCancel := context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(*reconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-publishCtx.Done():
				return
			case <-ticker.C:
				if err := sliceManager.Publish(publishCtx); err != nil {
					klog.ErrorS(err, "ResourceSlice publish failed")
				}
			}
		}
	}()

	// Handle graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigCh
	klog.InfoS("Received shutdown signal", "signal", sig)

	// Shutdown sequence
	klog.InfoS("Shutting down components...")

	// Stop kubelet plugin helper (unregisters from kubelet, stops gRPC servers)
	kubeletHelper.Stop()

	// Stop claim controller
	controllerCancel()
	claimController.Stop()

	// Stop ResourceSlice publish loop
	publishCancel()

	// Cleanup ResourceSlices
	if err := sliceManager.Cleanup(ctx); err != nil {
		klog.ErrorS(err, "failed to cleanup ResourceSlices")
	}

	// Stop reconciliation
	plugin.StopReconcile()

	klog.InfoS("CFM DRA Plugin stopped")
}

// runStandalone runs the plugin in standalone mode without K8s integration.
func runStandalone(plugin *draplugin.Plugin) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start the reconciliation loop
	go plugin.Reconcile(ctx)

	// Handle graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	sig := <-sigCh
	klog.InfoS("Received shutdown signal", "signal", sig)

	cancel()
	plugin.StopReconcile()

	klog.InfoS("CFM DRA Plugin stopped")
}
