#!/usr/bin/env bash
# Copyright (c) 2026 Seagate Technology LLC and/or its Affiliates
# Licensed under the Apache License, Version 2.0. See LICENSE file.
#
# demo-params.sh - Shared variables for the vLLM-on-DRA demos.
# Sourced by check_cluster.sh, start_kv_cache_offload_demo.sh, verify_kv_cache_offload_demo.sh,
# stop_kv_cache_offload_demo.sh, start_pd_disaggregation_demo.sh, verify_pd_disaggregation_demo.sh
# and stop_pd_disaggregation_demo.sh.
#
# Every value is overridable from the environment. See README.md for the full table.
#

# ---------------------------------------------------------------
# Cluster layout
# ---------------------------------------------------------------

# Namespace for everything: cfm-service, dra-plugin, cxl-host, the router
# (P/D demo), the ResourceClaim, and the vLLM pods. The claim and the pods
# that consume it MUST share a namespace — DRA does not allow cross-namespace
# claim references.
DEMO_NAMESPACE="${DEMO_NAMESPACE:-cfm-system}"

# Worker nodes that have both an NVIDIA GPU and a CXL link to the CMA blade.
# Space-separated. These get labelled for the NVIDIA device plugin, and their
# cxl-hosts are what cfm-service maps the shared region to.
DEMO_WORKER_NODES="${DEMO_WORKER_NODES:-cxl-node-1 cxl-node-2}"

# ---------------------------------------------------------------
# Shared memory claim
# ---------------------------------------------------------------

# Name of the single shared ResourceClaim both vLLM replicas consume.
DEMO_CLAIM_NAME="${DEMO_CLAIM_NAME:-vllm-cxl-kv-shared}"

# Claim capacity in MiB. 524288 MiB = 512 GiB = the blade's full shared capacity,
# matching the cxl_dev_size the hard-passed llm-d config declared.
DEMO_CLAIM_CAPACITY_MIB="${DEMO_CLAIM_CAPACITY_MIB:-524288}"

# Number of blade ports (hence hosts) the region is mapped to simultaneously.
# Must be >= the number of distinct nodes running vLLM replicas, or a replica
# will land on a node with no DAX device materialized for this allocation.
DEMO_CLAIM_SHARE_COUNT="${DEMO_CLAIM_SHARE_COUNT:-2}"

# QoS level: 1, 2, 4, or 8.
DEMO_CLAIM_QOS="${DEMO_CLAIM_QOS:-4}"

# DeviceClass the claim references. Must match metadata.name in
# manifests/deviceclass.yaml.
DEMO_DEVICE_CLASS="${DEMO_DEVICE_CLASS:-cfm-shared-memory}"

# ---------------------------------------------------------------
# vLLM / llm-d
# ---------------------------------------------------------------

# Model path as seen inside the container, served from the SMB share via a
# hostPath mount. This is also the model name callers pass to /v1/completions.
DEMO_MODEL_PATH="${DEMO_MODEL_PATH:-/models/Qwen2.5-7B-Instruct}"

# The default baked into vllm-kv/decode-deployment.yaml. start_kv_cache_offload_demo.sh
# rewrites it to DEMO_MODEL_PATH, so overriding the latter needs no file edits.
DEMO_MODEL_PATH_DEFAULT="/models/Qwen2.5-7B-Instruct"

# Host directory holding the models. Mounted read-only into each vLLM pod via
# hostPath. Must match the actual model location on every worker node.
DEMO_MODEL_HOST_DIR="${DEMO_MODEL_HOST_DIR:-/opt/models}"

# vLLM image with the Seagate CXL KV-offload backend. Same image the hard-passed
# llm-d config uses.
DEMO_VLLM_IMAGE="${DEMO_VLLM_IMAGE:-your-registry.example.com/project/llm-d-kv-cache}"
DEMO_VLLM_IMAGE_TAG="${DEMO_VLLM_IMAGE_TAG:-latest}"

# Number of vLLM decode replicas. Each needs its own GPU, and each must land on a
# node the shared region is mapped to — so keep this <= DEMO_CLAIM_SHARE_COUNT and
# <= the number of GPU nodes.
DEMO_VLLM_REPLICAS="${DEMO_VLLM_REPLICAS:-2}"

# Rendered name of the decode Deployment (kustomize namePrefix + resource name).
DEMO_VLLM_DEPLOYMENT="${DEMO_VLLM_DEPLOYMENT:-optimized-baseline-nvidia-gpu-vllm-decode}"

# ---------------------------------------------------------------
# P/D disaggregation demo (start_pd_disaggregation_demo.sh)
# ---------------------------------------------------------------

# Role-pinned placement: prefill (kv_producer) on the first worker, decode
# (kv_consumer) on the second. Both must have a GPU and a CXL link, and each
# must be a node the shared region is mapped to (DEMO_CLAIM_SHARE_COUNT >= 2).
DEMO_PREFILL_NODE="${DEMO_PREFILL_NODE:-${DEMO_WORKER_NODES%% *}}"
DEMO_DECODE_NODE="${DEMO_DECODE_NODE:-$(echo "$DEMO_WORKER_NODES" | awk '{print $2}')}"

# Rendered P/D Deployment names (kustomize namePrefix + resource name in
# vllm-pd/kustomization.yaml).
DEMO_PD_PREFILL_DEPLOYMENT="${DEMO_PD_PREFILL_DEPLOYMENT:-pd-disaggregation-nvidia-gpu-vllm-prefill}"
DEMO_PD_DECODE_DEPLOYMENT="${DEMO_PD_DECODE_DEPLOYMENT:-pd-disaggregation-nvidia-gpu-vllm-decode}"

# llm-d router (standalone mode): Helm release name, chart, and pinned versions.
# The EPP service the chart renders is "<release>-epp".
DEMO_ROUTER_RELEASE="${DEMO_ROUTER_RELEASE:-pd-disaggregation}"
DEMO_ROUTER_CHART="${DEMO_ROUTER_CHART:-oci://ghcr.io/llm-d/charts/llm-d-router-standalone}"
DEMO_ROUTER_CHART_VERSION="${DEMO_ROUTER_CHART_VERSION:-v0.9.0}"
DEMO_EPP_SERVICE="${DEMO_EPP_SERVICE:-${DEMO_ROUTER_RELEASE}-epp}"

# Gateway API Inference Extension CRDs the router needs.
DEMO_GAIE_VERSION="${DEMO_GAIE_VERSION:-v1.5.0}"

# llm-d disagg sidecar (routing proxy) image, packed into the decode pod.
# Built from the llm-d repo; override with your own registry.
DEMO_SIDECAR_IMAGE="${DEMO_SIDECAR_IMAGE:-your-registry.example.com/project/llm-d-router-disagg-sidecar}"
DEMO_SIDECAR_IMAGE_TAG="${DEMO_SIDECAR_IMAGE_TAG:-latest}"

# Set to false to skip installing the NVIDIA device plugin and assume it is
# already deployed and advertising nvidia.com/gpu on the worker nodes.
DEMO_INSTALL_GPU_PLUGIN="${DEMO_INSTALL_GPU_PLUGIN:-true}"

# Set to true to also remove the GAIE CRDs on teardown. They are cluster-scoped
# and shared with any other llm-d guide on this cluster, so removal is opt-in.
DEMO_DELETE_GAIE_CRDS="${DEMO_DELETE_GAIE_CRDS:-false}"

# HuggingFace token. A dummy is fine: the model is served from the local share
# and TRANSFORMERS_OFFLINE/HF_HUB_OFFLINE are set in the pod.
DEMO_HF_TOKEN="${DEMO_HF_TOKEN:-${HF_TOKEN:-dummy}}"

# ---------------------------------------------------------------
# Registry
# ---------------------------------------------------------------

# Container registry for the CFM component images. Override with your own registry.
DEMO_REGISTRY="${DEMO_REGISTRY:-your-registry.example.com:5000}"
DEMO_REGISTRY_USER="${DEMO_REGISTRY_USER:-your-registry-user}"
DEMO_REGISTRY_PASSWORD="${DEMO_REGISTRY_PASSWORD:-your-registry-password}"
DEMO_REGISTRY_EMAIL="${DEMO_REGISTRY_EMAIL:-user@example.com}"

# Pull secret name. Shared by the vLLM pods and the CFM components — the CFM
# stack's own deploy.sh creates cfm-registry-secret, so we create the same name
# to avoid two secrets for one registry.
DEMO_PULL_SECRET="${DEMO_PULL_SECRET:-cfm-registry-secret}"

# ---------------------------------------------------------------
# CFM DRA stack
# ---------------------------------------------------------------

# Set to false to skip deploying cfm-service / dra-plugin / cxl-host and assume
# they are already running and registered (deploy.sh was run).
DEMO_DEPLOY_CFM_STACK="${DEMO_DEPLOY_CFM_STACK:-true}"

# Set to true to leave the CFM DRA stack running when stop_kv_cache_offload_demo.sh tears the demo
# down, so the demo can be restarted quickly.
DEMO_KEEP_CFM_STACK="${DEMO_KEEP_CFM_STACK:-false}"

# CFM component images, passed through to deploy.sh.
DEMO_CFM_SERVICE_IMAGE="${DEMO_CFM_SERVICE_IMAGE:-${DEMO_REGISTRY}/cfm/cfm-service:latest}"
DEMO_DRA_PLUGIN_IMAGE="${DEMO_DRA_PLUGIN_IMAGE:-${DEMO_REGISTRY}/cfm/dra-plugin:latest}"
DEMO_CXL_HOST_IMAGE="${DEMO_CXL_HOST_IMAGE:-${DEMO_REGISTRY}/cfm/cxl-host:latest}"

# BMC of the CMA blade (httpfish backend). Override with your appliance's BMC address.
DEMO_BMC_IP="${DEMO_BMC_IP:-192.168.1.100}"
DEMO_BMC_USER="${DEMO_BMC_USER:-Administrator}"
DEMO_BMC_PASSWORD="${DEMO_BMC_PASSWORD:-your-bmc-password}"
# Skip BMC TLS certificate verification. Set to false in production.
DEMO_BMC_INSECURE="${DEMO_BMC_INSECURE:-true}"

# Stable identifiers for appliance and blade registration.
# Must match the values used by deploy.sh (APPLIANCE_ID / BLADE_ID).
DEMO_APPLIANCE_ID="${DEMO_APPLIANCE_ID:-appliance-001}"
DEMO_BLADE_ID="${DEMO_BLADE_ID:-blade-001}"

# Node label the cxl-host DaemonSet selects on.
DEMO_CXL_NODE_LABEL="${DEMO_CXL_NODE_LABEL:-cxl.seagate.com/device}"

# ---------------------------------------------------------------
# Timeouts (seconds)
# ---------------------------------------------------------------

# vLLM start-up is dominated by model load plus torch.compile; be generous.
DEMO_VLLM_TIMEOUT="${DEMO_VLLM_TIMEOUT:-900}"
DEMO_CLAIM_TIMEOUT="${DEMO_CLAIM_TIMEOUT:-180}"

# ---------------------------------------------------------------
# Derived (do not override)
# ---------------------------------------------------------------

DEMO_DRIVER_NAME="cfm-dra-plugin.cxl.seagate.com"
DEMO_SLICE_LABEL="dra.cfm.seagate.com/type=cxl-shared-memory"
