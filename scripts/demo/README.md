# vLLM with disaggregated CXL memory, delivered by Kubernetes DRA

Two demos that run vLLM model servers whose KV cache lives in a **CXL memory
region obtained through Dynamic Resource Allocation (DRA)**, instead of a DAX
device hard-passed as a `hostPath` volume:

| Demo | Bring-up | What it proves |
|---|---|---|
| KV-cache offload & reuse | `start_kv_cache_offload_demo.sh` | Two vLLM replicas share one DRA-composed CXL region; the second replica reuses the first's KV from the CXL tier (no router; requests go straight at the pods). |
| Prefill/decode (P/D) disaggregation | `start_pd_disaggregation_demo.sh` | A prefill pod (kv_producer) runs the prompt pass and writes KV to the shared CXL region; a decode pod (kv_consumer) on another node reads it back, fronted by the llm-d router. |

Both demos use the same hardware, the same vLLM image with the CXL
KV-offload backend, and the same shared `ResourceClaim`; they differ in how
the model servers are placed and routed.

## What DRA changes

The llm-d configs these are derived from hard-pass the device:

```yaml
# llm-d .../patch-vllm.yaml
volumes:
  - name: cxl-dax
    hostPath:
      path: /dev/dax0.0          # fixed path, must pre-exist on every node
      type: CharDevice
# ...and baked into --kv-transfer-config:
"cxl_path": "/dev/dax0.0",
"cxl_dev_size": 549755813888
```

Kubernetes has no idea that device exists. Nothing prevents two workloads from
mapping the same region, the size and path are compile-time constants, and the
region's lifetime is unmanaged.

Here the pod *requests capacity* and the cluster hands it a device:

```
ResourceClaim (512 GiB, share-count 2)
      │
      │ scheduler allocates from the dra-plugin's ResourceSlice
      ▼
dra-plugin ClaimController ──HTTP──▶ cfm-service ComposeMemory
      │                                    │ carves a region off the CMA blade
      │                                    │ maps it to share-count blade ports
      │                                    ▼
      │                              cxl-host (per node)
      │                                    │ materializes a device_dax node
      │                                    │ writes a CDI spec:
      │                                    │   cxl.seagate.com/dax=<memoryId>
      ▼                                    ▼
claim.status.devices[].data ────▶ kubelet ──▶ containerd injects the device
   cdiDevices, mappedHosts,                    + CXL_DAX_DEVICE
   memoryId, allocationId                      + CXL_DAX_SIZE
                                               + CXL_DAX_OFFSET
                                               + CFM_ALLOCATION_ID
```

All pods that name the **same** claim share one allocation ID and one region:
KV blocks written by one pod are readable by the others. Deleting the claim is
what frees the capacity back to the blade.

Because the device path is assigned per node at materialization time
(`/dev/dax0.1`, `/dev/dax0.2`, …) it cannot be written into the vLLM args at
all. `cxl_path` and `cxl_dev_size` are therefore omitted from
`--kv-transfer-config`; the CXL backend reads `CXL_DAX_DEVICE` and
`CXL_DAX_SIZE` from the environment the CDI spec injects.

## Requirements

| Requirement | Detail |
|---|---|
| Kubernetes | v1.34+ (`resource.k8s.io/v1` GA). v1.32/33 works only if the DRA feature gate is on for apiserver, scheduler **and** kubelet. |
| Nodes | 2 workers, each with 1 NVIDIA GPU **and** a CXL link to the CMA blade. Defaults: `cxl-node-1`, `cxl-node-2` (override `DEMO_WORKER_NODES`). |
| Blade | CMA blade reachable from the cluster network, 512 GiB shared capacity, 2 ports (one per worker). |
| Container runtime | containerd with CDI enabled and `/var/run/cdi` in `cdi_spec_dirs`. |
| Model | `/models/Qwen2.5-7B-Instruct` present on both workers (host directory `DEMO_MODEL_HOST_DIR`, default `/opt/models`). |
| Images | `cfm-service`, `dra-plugin`, `cxl-host` (this repo) and the vLLM image with the CXL KV-offload backend, all pushed to a registry you can pull from. For the P/D demo, also the llm-d disagg sidecar image. |
| Tools | `kubectl`, `helm`, `python3`, `curl`. |

The dra-plugin image must include the cluster-scoped-slice change:
ResourceSlices are published **once per blade, scoped by `spec.nodeSelector`
to every connected node**, rather than once per node with `spec.nodeName` set.
Without it a shared claim's allocation pins every consuming pod to a single
node — and with one GPU per node, the second pod would sit `Pending` forever.
`check_cluster.sh` and the start scripts both hard-fail if a published slice
still has `spec.nodeName` set, so a stale image is reported clearly rather
than showing up as an unschedulable pod.

## Usage

KV-cache offload & reuse demo:

```bash
# 1. Is the cluster capable? (read-only)
bash scripts/demo/check_cluster.sh

# 2. Bring everything up: CFM DRA stack, GPU plugin, claim, vLLM
bash scripts/demo/start_kv_cache_offload_demo.sh

# 3. Re-run just the proof steps
bash scripts/demo/verify_kv_cache_offload_demo.sh

# 4. Tear down (frees the blade region first)
bash scripts/demo/stop_kv_cache_offload_demo.sh
```

P/D disaggregation demo:

```bash
bash scripts/demo/check_cluster.sh
bash scripts/demo/start_pd_disaggregation_demo.sh

# The router is exposed as a NodePort; the URL is printed at the end.
DEMO_ROUTER_URL=http://<worker-ip>:<nodeport> bash scripts/demo/verify_pd_disaggregation_demo.sh

bash scripts/demo/stop_pd_disaggregation_demo.sh
```

Fast iteration once the CFM stack is up and registered:

```bash
DEMO_KEEP_CFM_STACK=true  bash scripts/demo/stop_pd_disaggregation_demo.sh
DEMO_DEPLOY_CFM_STACK=false bash scripts/demo/start_pd_disaggregation_demo.sh
```

## What each script does

### `check_cluster.sh`
Read-only preflight. Verifies local tooling, cluster reachability, that
`resource.k8s.io/v1` is served with all three resources, worker readiness and
`kubernetes.io/hostname` labels (the ResourceSlice `nodeSelector` matches on
these), GPU allocatable, DAX devices and the model directory on each node (via
short-lived `kubectl debug` pods — skip with `DEMO_SKIP_NODE_PROBES=true`), CFM
stack health, **slice shape**, the DeviceClass, and leftover state from a prior
run. Exits non-zero only on hard failures; warnings cover things the start
scripts install themselves.

### `start_kv_cache_offload_demo.sh`
Self-contained bring-up for the offload & reuse demo, in order:

1. Preflight (`DEMO_SKIP_PREFLIGHT=true` to skip)
2. Namespace
3. Registry pull secret + `llm-d-hf-token`
4. CFM DRA stack — delegates to the bundled `deploy.sh`, which owns
   the cfm-service/cxl-host manifests and the BMC/appliance/blade/host
   registration. Skip with `DEMO_DEPLOY_CFM_STACK=false`.
5. DeviceClass
6. **Wait for a ResourceSlice, and reject a node-pinned one**
7. NVIDIA device plugin + `nvidia.com/gpu.present` labels + wait for GPUs
8. The shared ResourceClaim
9. vLLM decode Deployments (`vllm-kv/`) + per-replica NodePort services
10. **Wait for the claim to be allocated** — this is where the whole DRA path
    is proven; failure here dumps the claim description and warning events
11. Wait for the vLLM rollout
12. Run `verify_kv_cache_offload_demo.sh`

### `start_pd_disaggregation_demo.sh`
Self-contained bring-up for the P/D demo. Steps 1–7 are shared with the
offload demo, then:

8. Gateway API Inference Extension (GAIE) CRDs
9. llm-d router (helm, standalone mode, vendored values in `router/`)
10. The shared ResourceClaim
11. Prefill (kv_producer, first worker) + decode (kv_consumer, second worker)
    Deployments (`vllm-pd/`, with the llm-d disagg sidecar in the decode pod),
    plus a PodMonitor if the Prometheus CRDs exist
12. **Wait for the claim to be allocated**
13. Wait for the prefill rollout, then the decode rollout
14. Patch the router service to NodePort and print the URL
15. Run `verify_pd_disaggregation_demo.sh`

### `verify_kv_cache_offload_demo.sh` / `verify_pd_disaggregation_demo.sh`
The payoff, in three parts:

- **A. DAX provenance.** Reads the CFM region/allocation ID, mapped hosts and
  requested CDI device names out of `claim.status`, checks the
  `dra.cfm.seagate.com/free-memory` finalizer; then, inside each model server
  container, checks `CXL_DAX_DEVICE`/`CXL_DAX_SIZE`/`CFM_ALLOCATION_ID` are
  set, that the path is a real character device, and that the pod has **no**
  `hostPath` dax volume. Asserts every pod reports the *same* allocation ID,
  and cross-checks the region against cfm-service's own API.
- **B. Inference.** A completion — directly to a vLLM pod (offload demo) or
  through the llm-d router (P/D demo).
- **C. KV reuse.** Sends the same long prompt twice with prefix caching
  disabled, and compares time-to-first-byte with the vLLM offload counters.
  For the P/D demo it asserts the CXL-specific transfer types: prefill
  `GPU_to_CXL_SHARED_MEMORY` advanced (the prompt pass ran on the prefill
  node) **and** decode `CXL_SHARED_MEMORY_to_GPU` advanced (decode reused
  prefill's KV across nodes), so a native CPU offload counter cannot produce
  a false positive. The counters are the primary signal; on a small model the
  prefill is cheap enough that the warm request is not always faster.

### `stop_kv_cache_offload_demo.sh` / `stop_pd_disaggregation_demo.sh`
Teardown, in an order that matters:

1. Delete the vLLM deployments and **wait for the pods to go**, because a pod
   in `claim.status.reservedFor` blocks claim deletion.
2. Delete the ResourceClaim and **wait for the
   `dra.cfm.seagate.com/free-memory` finalizer to clear**. That finalizer is
   removed only once cfm-service confirms `FreeMemory`, so the object
   disappearing is the signal the 512 GiB actually came back. If it does not
   clear, the script says so, prints the relevant dra-plugin logs, and
   **forces `DEMO_KEEP_CFM_STACK=true`** — tearing down cfm-service and the
   dra-plugin at that point would leak the region.
3. (P/D only) Uninstall the llm-d router, delete demo secrets.
4. Remove the NVIDIA device plugin (`DEMO_KEEP_GPU_PLUGIN=true` to keep).
5. Remove the CFM stack (deployments, RBAC, DeviceClass, slices, PV). Keep it
   with `DEMO_KEEP_CFM_STACK=true`.
6. (P/D only) GAIE CRDs are left alone by default — they are cluster-scoped
   and shared with other llm-d guides. `DEMO_DELETE_GAIE_CRDS=true` to remove.

## Layout

```
scripts/demo/
├── README.md
├── check_cluster.sh
├── deploy.sh                        # CFM DRA stack deployment (cfm-service, dra-plugin, cxl-host)
├── start_kv_cache_offload_demo.sh           # offload & reuse demo
├── verify_kv_cache_offload_demo.sh
├── stop_kv_cache_offload_demo.sh
├── start_pd_disaggregation_demo.sh  # P/D disaggregation demo
├── verify_pd_disaggregation_demo.sh
├── stop_pd_disaggregation_demo.sh
├── config/
│   └── demo-params.sh               # every tunable, all env-overridable
├── manifests/
│   ├── cfm-service.yaml             # cfm-service Deployment + Service
│   ├── cxl-host.yaml                # cxl-host DaemonSet
│   ├── deviceclass.yaml             # DeviceClass for the demo claim
│   ├── dra-plugin-rbac.yaml         # dra-plugin RBAC
│   ├── dra-plugin.yaml              # dra-plugin DaemonSet
│   └── resourceclaim.yaml           # the shared region (templated)
├── router/                          # vendored from the llm-d repo
│   ├── base.values.yaml
│   ├── pd-disaggregation.values.yaml            # default P/D EPP pipeline
│   └── pd-disaggregation-prefix-affinity.values.yaml  # alternative (multi-pod)
├── vllm-kv/                         # offload & reuse demo, vendored + DRA-modified
│   ├── kustomization.yaml
│   ├── namereference.yaml
│   ├── sa.yaml
│   └── decode-deployment.yaml       # the one file that differs functionally
└── vllm-pd/                         # P/D disaggregation demo, vendored + DRA-modified
    ├── kustomization.yaml
    ├── namereference.yaml
    ├── sa.yaml
    ├── prefill-deployment.yaml      # kv_producer, first worker
    ├── decode-deployment.yaml       # kv_consumer + disagg sidecar, second worker
    └── podmonitor.yaml              # applied separately (needs Prometheus CRDs)
```

llm-d assets are **vendored**, not referenced: kustomize cannot cleanly use a
base outside its own root, and llm-d is a separate checkout. Every vendored
file names the exact llm-d path it mirrors in a header comment. `vllm-kv/` and
`vllm-pd/` work with a plain `kubectl apply -k` on their own; the start scripts
only rewrite values that must track `demo-params.sh` (registry placeholders,
model directory, node pins, claim name).

## Configuration

All variables live in [config/demo-params.sh](config/demo-params.sh) and are
overridable from the environment.

| Variable | Default | Notes |
|---|---|---|
| `DEMO_NAMESPACE` | `cfm-system` | Claim and pods must share a namespace — DRA has no cross-namespace claim references. |
| `DEMO_WORKER_NODES` | `cxl-node-1 cxl-node-2` | Space-separated; need both GPU and CXL. |
| `DEMO_CLAIM_NAME` | `vllm-cxl-kv-shared` | |
| `DEMO_CLAIM_CAPACITY_MIB` | `524288` | 512 GiB — the blade's full shared capacity. |
| `DEMO_CLAIM_SHARE_COUNT` | `2` | Blade ports the region maps to. Must be ≥ the number of consuming nodes. |
| `DEMO_CLAIM_QOS` | `4` | 1, 2, 4, or 8. |
| `DEMO_DEVICE_CLASS` | `cfm-shared-memory` | K8s object name — no `/`. |
| `DEMO_MODEL_PATH` | `/models/Qwen2.5-7B-Instruct` | Also the model name in API calls. |
| `DEMO_MODEL_HOST_DIR` | `/opt/models` | Host directory holding the models (hostPath, read-only). |
| `DEMO_VLLM_IMAGE` / `_TAG` | `your-registry.example.com/project/llm-d-kv-cache` / `latest` | vLLM build with the CXL KV-offload backend. |
| `DEMO_VLLM_REPLICAS` | `2` | Offload demo only. Must be ≤ GPU nodes and ≤ share-count. |
| `DEMO_PREFILL_NODE` / `DEMO_DECODE_NODE` | 1st / 2nd of `DEMO_WORKER_NODES` | P/D demo only: where prefill/decode are pinned. |
| `DEMO_ROUTER_RELEASE` | `pd-disaggregation` | P/D demo only. Helm release; EPP service is `<release>-epp`. |
| `DEMO_ROUTER_CHART` / `_VERSION` | `oci://ghcr.io/llm-d/charts/llm-d-router-standalone` / `v0.9.0` | |
| `DEMO_GAIE_VERSION` | `v1.5.0` | Gateway API Inference Extension CRDs. |
| `DEMO_ROUTER_VALUES` | `router/pd-disaggregation.values.yaml` | Layered on top of `router/base.values.yaml`; point it at `pd-disaggregation-prefix-affinity.values.yaml` for multi-pod P/D. |
| `DEMO_SIDECAR_IMAGE` / `_TAG` | `your-registry.example.com/project/llm-d-router-disagg-sidecar` / `latest` | llm-d disagg sidecar, packed into the decode pod. |
| `DEMO_REGISTRY` / `_USER` / `_PASSWORD` / `_EMAIL` | `your-registry.example.com:5000` / … | Registry for the CFM + vLLM + sidecar images. |
| `DEMO_DEPLOY_CFM_STACK` | `true` | `false` if cfm-service/dra-plugin/cxl-host are already up. |
| `DEMO_KEEP_CFM_STACK` | `false` | `true` to leave the CFM stack running on teardown. |
| `DEMO_INSTALL_GPU_PLUGIN` | `true` | `false` if the NVIDIA device plugin is already deployed. |
| `DEMO_CFM_SERVICE_IMAGE` / `DEMO_DRA_PLUGIN_IMAGE` / `DEMO_CXL_HOST_IMAGE` | `${DEMO_REGISTRY}/cfm/<component>:latest` | Passed to `deploy.sh`. |
| `DEMO_BMC_IP` / `_USER` / `_PASSWORD` | `192.168.1.100` / `Administrator` / `your-bmc-password` | CMA blade BMC, passed to `deploy.sh`. |
| `DEMO_VLLM_TIMEOUT` | `900` | Model load + `torch.compile`, per deployment. |
| `DEMO_CLAIM_TIMEOUT` | `180` | Claim allocation and claim deletion. |
| `DEMO_SKIP_PREFLIGHT` | `false` | |
| `DEMO_SKIP_NODE_PROBES` | `false` | Skips the `kubectl debug` on-node checks. |
| `DEMO_DELETE_GAIE_CRDS` | `false` | Remove the GAIE CRDs on P/D teardown. |
| `DEMO_KEEP_GPU_PLUGIN` | `false` | Keep the NVIDIA device plugin on teardown. |

## Troubleshooting

**vLLM pods stay `Pending`.** Check the claim first:

```bash
kubectl -n cfm-system describe resourceclaim vllm-cxl-kv-shared
```

No `status.allocation` means the scheduler could not match it. Check that a
slice exists and covers both nodes:

```bash
kubectl get resourceslice -l dra.cfm.seagate.com/type=cxl-shared-memory \
  -o jsonpath='{range .items[*]}{.metadata.name}{"  nodeName="}{.spec.nodeName}{"  sel="}{.spec.nodeSelector}{"\n"}{end}'
kubectl get deviceclass cfm-shared-memory
```

`nodeName=` non-empty means a stale dra-plugin image. A missing node in the
selector means that node's cxl-host is not registered with cfm-service.

**Second pod `Pending` while the first runs.** Either the claim's allocation
is node-pinned (see above), or `share-count` is 1 so only one node got a
mapping, or the second node has no free GPU.

**Claim allocated but the container has no `CXL_DAX_DEVICE`.** The CDI spec
never reached the node's runtime.

```bash
kubectl -n cfm-system logs -l app=cxl-host --tail=50 | grep -i "cdi\|dax\|materialize"
kubectl -n cfm-system get resourceclaim vllm-cxl-kv-shared \
  -o jsonpath='{.status.devices[*].data.cdiDevices}{"\n"}'
```

Then confirm the spec file exists on the node (`/var/run/cdi/<memoryId>.json`)
and that containerd has CDI enabled with `/var/run/cdi` in `cdi_spec_dirs`.

**`only N port(s) available but shareCount=M`** from cfm-service: the blade
has fewer connected hosts than the requested share count. Check every
intended node's cxl-host is registered and its blade port reports a
`linkedPortUri`.

**Shared claim allocated but nothing composed.** The dra-plugin instances on
each consuming node race a compare-and-set on `dra.cfm.seagate.com/owner`; the
winner composes. See who won:

```bash
kubectl -n cfm-system get resourceclaim vllm-cxl-kv-shared -o jsonpath='{.metadata.annotations}'
kubectl -n cfm-system logs -l app=dra-plugin --tail=100 | grep -i "ownership\|ComposeMemory\|candidateHosts"
```

**Region still allocated after teardown.** If the claim's finalizer never
cleared, free it directly, then re-run the stop script:

```bash
kubectl -n cfm-system exec deploy/cfm-service -- \
  curl -sk https://localhost:8080/cfm/v1/appliances/appliance-001/blades/blade-001/memory
kubectl -n cfm-system exec deploy/cfm-service -- \
  curl -sk -X DELETE https://localhost:8080/cfm/v1/appliances/appliance-001/blades/blade-001/memory/<memoryId>
```

**KV offload counters do not move.** Metric names vary between vLLM builds —
check what the pod actually exposes (port 8000 in the offload demo and the
prefill pod; port 8001 in the P/D decode pod, where the sidecar owns 8000):

```bash
POD=$(kubectl -n cfm-system get pod -l llm-d.ai/role=decode -o jsonpath='{.items[0].metadata.name}')
kubectl -n cfm-system exec "$POD" -c modelserver -- \
  curl -s localhost:8001/metrics | grep -iE 'offload|kv_transfer|external_prefix'
kubectl -n cfm-system logs "$POD" -c modelserver | grep -iE 'offload|cxl|dax'
```

**P/D: the router returns 503 / no endpoint.** The InferencePool is empty:
the pods don't carry `llm-d.ai/guide=pd-disaggregation` (see
`vllm-pd/kustomization.yaml` and `router/pd-disaggregation.values.yaml`, which
must agree), or the decode sidecar isn't up (check the `routing-proxy`
init container in the decode pod).
