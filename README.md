# deploy-vllm-k8s

A Kubernetes operator for running multiple vLLM model instances on NVIDIA MIG-partitioned GPUs. The operator manages four CRDs — `ModelPreset`/`VLLMInstance` for general serving and `LongContextPreset`/`LongContextInstance` for max-context-per-model serving — and automatically creates a `Deployment` and a `NodePort Service` for each instance.

## Hardware

| Component | Details |
|-----------|---------|
| CPU | AMD Ryzen Threadripper PRO 9975WX (32 cores) |
| RAM | 125 GB |
| GPU 0 | NVIDIA RTX PRO 6000 Blackwell — 97 GB VRAM, MIG-enabled |
| GPU 1 | NVIDIA RTX PRO 6000 Blackwell — 97 GB VRAM, MIG-enabled |
| Storage | NFS PVC for shared model weights |
| Kubernetes | microk8s (single-node) |

Each GPU has 4 compute slices that MIG carves into isolated partitions. Slices on a single GPU must sum to ≤4. Memory scales linearly: `4g` = 96 GB, `2g` = 48 GB, `1g` = 24 GB.

## Prerequisites

- microk8s with the `gpu` addon enabled
- NVIDIA GPU Operator with `mig-manager` (included in the microk8s `gpu` addon)
- A PersistentVolumeClaim (`vllm-models-pvc`) backed by NFS or similar shared storage

> ⚠️ **Security — shared PVC = full cross-tenant trust.** The `vllm-models-pvc`
> PVC must be **per-tenant or per-trust-zone**. **Never share `vllm-models-pvc`
> across mutually distrusting namespaces.** Tenant A can replace HuggingFace
> cache files under `/models/huggingface/hub/` that tenant B loads on next
> pull, enabling **arbitrary code execution** via poisoned `*.safetensors`
> weights, poisoned `tokenizer_config.json`, or poisoned custom `modeling_*.py`
> (HF `trust_remote_code` lineage). For multi-tenant clusters, see
> [`docs/multi-tenant-deployment.md`](docs/multi-tenant-deployment.md) for the
> recommended shared-RO + per-tenant-RWO pattern, and set `pvcReadOnly: true`
> on `VLLMInstance`/`LongContextInstance` for any tenant that consumes a shared
> cache it should not write.
- A Secret named `hf-token` in the `vllm` namespace containing your HuggingFace token

## Quick Start

```bash
# 1. Namespace, HF token secret, and PVC
microk8s kubectl apply -f 00-base.yaml

# 2. MIG setup (run once after every reboot)
cd operator && make mig-setup
microk8s kubectl wait --for=condition=complete job/mig-setup -n kube-system --timeout=300s

# 3. Build the vLLM container image and load it into microk8s
./build.sh

# 4. Install CRDs and deploy the operator
cd operator && make install && make deploy
# `make deploy` applies, in order:
#   - Namespace        vllm-system
#   - ServiceAccount   vllm-operator (in vllm-system)
#   - ClusterRole      vllm-operator-role
#   - ClusterRoleBinding vllm-operator-rolebinding
#   - Deployment       vllm-operator
#   - Service          vllm-operator-metrics (ClusterIP :8080)
# The ClusterRoleBinding is required on hardened RBAC clusters; microk8s
# grants implicit cluster-admin to ServiceAccounts so the operator runs
# even without it.

# 5. Apply presets
microk8s kubectl apply -f operator/config/samples/presets/

# 6. Deploy an instance (NodePort is auto-assigned if omitted)
microk8s kubectl apply -f operator/config/samples/instances/e2b.yaml
microk8s kubectl wait -n vllm vllminstance/e2b --for=condition=Ready --timeout=600s
```

Minimal `VLLMInstance` — no `nodePort` field needed; Kubernetes auto-assigns one:

```yaml
apiVersion: vllm.aatchison.io/v1alpha1
kind: VLLMInstance
metadata:
  name: e2b
  namespace: vllm
spec:
  presetRef: {name: gemma-4-e2b}
  pvcName: vllm-models-pvc
  hfToken: {name: hf-token, key: token}
```

Ready-made multi-model manifests live in `operator/config/samples/instances/` (`dual-moe.yaml`, `triple.yaml`, etc.).

## GitOps deployment (recommended for production)

The Quick Start above is the bare-cluster bootstrap path. For production
the operator + CRDs + RBAC should be brought under ArgoCD via either of
the paths below.

### Option A: GitHub source (no Forgejo mirror)

Point an ArgoCD `Application` at this repo's `operator/config/` directory.
ArgoCD must be configured with a GitHub credentials Secret so its repo
server can clone.

### Option B: Pull-mirror to Forgejo (recommended)

Create a Forgejo mirror repo (`POST /repos/migrate` with `mirror: true`)
and point ArgoCD at the mirror. Same pattern as `aatchison/squidge`.
Avoids GitHub trust-path configuration on the ArgoCD side.

### Prerequisite: kustomization.yaml

Currently `make deploy` uses individual `kubectl apply -f` flags.
Before ArgoCD can sync, add `operator/config/kustomization.yaml`:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - manager/manager.yaml
  - rbac/role.yaml
  - rbac/role_binding.yaml
  - crd/bases/vllm.aatchison.io_vllminstances.yaml
  - crd/bases/vllm.aatchison.io_longcontextinstances.yaml
  - crd/bases/vllm.aatchison.io_longcontextpresets.yaml
  - crd/bases/vllm.aatchison.io_modelpresets.yaml
```

The ArgoCD App then points at `operator/config/` with a `kustomize` source
type.

### Operational notes

- **`prune: false` is mandatory** — the model PV (2 TiB) and the four CRDs
  must never be reconciled away.
- **MIG-setup Job is one-shot** — annotate with
  `argocd.argoproj.io/hook: PostSync` or exclude from the App; otherwise
  it re-applies on every sync and drains GPUs briefly.
- **CR instances** (`VLLMInstance`, `LongContextInstance`, etc.) are
  user-data and should NOT be managed by this App; they live in a separate
  `vllm-instances` App or remain imperatively managed.

See the migration plan in
[forgejo-experiments#101 comment 2012](https://forgejo.atchison.io/aatchison/forgejo-experiments/issues/101#issuecomment-2012)
for the full procedure.

## CRDs

### ModelPreset

A reusable vLLM configuration bundle. Captures the model ID, MIG resource type, quantization, context length, tensor parallelism, tool-calling settings, and probe timeouts. Presets are defined once and referenced by any number of instances.

```yaml
apiVersion: vllm.aatchison.io/v1alpha1
kind: ModelPreset
metadata:
  name: gemma-4-e2b
  namespace: vllm
spec:
  modelID: bg-digitalservices/Gemma-4-E2B-it-NVFP4
  migResource: nvidia.com/mig-2g.48gb
  migResourceCount: 1
  quantization: nvfp4
  maxModelLen: 32768
  gpuMemoryUtilization: "0.90"
  tensorParallelSize: 1
  enableAutoToolChoice: true
  toolCallParser: gemma4
  shmSizeLimit: 8Gi
  progressDeadlineSeconds: 600
  livenessProbe: {initialDelaySeconds: 300, periodSeconds: 30, failureThreshold: 10}
  readinessProbe: {initialDelaySeconds: 60, periodSeconds: 10, failureThreshold: 30}
```

Twelve presets ship in `operator/config/samples/presets/` — eight `ModelPreset`s covering the Gemma 4 range from E2B (1g.24gb) through 31B BF16 TP=2 (two 4g.96gb slices across both GPUs), plus four `LongContextPreset`s tuned for maximum context per slice (see "LongContextPreset / LongContextInstance" below).

For host-RAM requests and limits, PLE offload sizing, and the distinction from `/dev/shm`, see [Host memory for vLLM](docs/host-memory.md).

### VLLMInstance

One running model endpoint. References a `ModelPreset` by name and adds deployment-specific details. The operator creates a `Deployment` and a `NodePort Service`, then tracks readiness in `.status`.

```yaml
apiVersion: vllm.aatchison.io/v1alpha1
kind: VLLMInstance
metadata:
  name: e2b
  namespace: vllm
spec:
  presetRef: {name: gemma-4-e2b}
  pvcName: vllm-models-pvc
  hfToken: {name: hf-token, key: token}
  # nodePort: 30801   # optional — omit to let Kubernetes auto-assign
```

### Endpoint resolution

`status.endpoint` defaults to the **in-cluster Service DNS form**:

```
http://svc-<name>.<namespace>.svc.cluster.local:8000/v1
```

This is reachable only from workloads running inside the cluster. The
operator does *not* publish Node InternalIPs by default — doing so would
launder a cluster-scoped permission (`nodes:get`) into a namespace-readable
status field, letting any tenant with `vllminstances:get` enumerate node
IPs (issue #78).

For dev clusters or smoke tests that need to curl the endpoint from
outside the cluster, three options:

1. **Set `spec.serviceType: NodePort`** (issue #75). The operator will then
   render the Service as a NodePort and publish
   `http://<NodeInternalIP>:<NodePort>/v1` in `status.endpoint`. Use only on
   trust-bounded clusters; this supersedes the
   `vllm.aatchison.io/expose-node-ip` annotation that briefly shipped in
   #78 (now removed — `serviceType` is the declarative replacement).

   ```yaml
   apiVersion: vllm.aatchison.io/v1alpha1
   kind: VLLMInstance
   metadata:
     name: e2b
     namespace: vllm
   spec:
     serviceType: NodePort
     # …
   ```

2. **`kubectl port-forward`** — point at the Service, no spec change needed:

   ```bash
   kubectl -n vllm port-forward svc/svc-e2b 8000:8000
   curl http://localhost:8000/v1/models
   ```

   This is what `operator/hack/smoke-test.sh` and `operator/hack/benchmark.sh`
   require — the scripts read `status.endpoint`, which defaults to the
   in-cluster DNS form, so they cannot dial it directly from a laptop.
   Either set `serviceType: NodePort` above or wrap the curl behind a
   port-forward.

3. **Ingress** (production pattern) — front the Service with an Ingress
   (and TLS / authn / authz appropriate to your cluster). Out of scope for
   this operator.

### LongContextPreset / LongContextInstance

Sibling CRDs tuned for **maximum context length per model**. Same wire shape
as `ModelPreset`/`VLLMInstance` but with two additional opinionated fields
that the operator emits as vLLM CLI flags:

- `kvCacheDtype` (enum `auto`/`fp8`/`fp8_e5m2`/`fp8_e4m3`/`nvfp4`, defaults to
  `fp8_e4m3`) → `--kv-cache-dtype`. FP8 KV cache roughly halves KV memory at long
  context, approximately doubling achievable `maxModelLen` on the same MIG slice.
  `fp8_e4m3` is the default because vLLM rejects `fp8_e5m2` on FP8/NVFP4 weight
  checkpoints (see CRD comment at
  `operator/config/crd/bases/vllm.aatchison.io_longcontextpresets.yaml`:
  *"fp8_e4m3 is chosen as the default because vLLM rejects fp8_e5m2 on FP8/NVFP4
  weight checkpoints; e4m3 works with both BF16 and quantized weights."*).
- `enablePrefixCaching` (default `true`) → `--enable-prefix-caching`. RadixAttention-
  style automatic KV prefix reuse; pays off for agent workloads with shared system prompts.

Four long-context presets ship in `operator/config/samples/presets/`:

| Preset | MIG | Weights | KV | Target context |
|---|---|---|---|---|
| `gemma-4-31b-nvfp4-longctx` | 4g.96gb | NVFP4 | FP8 e4m3 | 256K (Gemma 4 native max) |
| `gemma-4-31b-bf16-longctx` | 4g.96gb | BF16 | FP8 e4m3 | 128K |
| `gemma-4-26b-moe-longctx` | 4g.96gb | BF16 | FP8 e4m3 | 128K (MoE native max) |
| `gemma-4-31b-nvfp4-longctx-lmcache` | 4g.96gb | NVFP4 | FP8 e4m3 | 256K + LMCache host-RAM offload (experimental) |

#### Engram/PLE security profile

| Field | Default | Rendered flag or policy |
|---|---|---|
| `securityProfile` | `default` | No CLI flag. `engram-ipc` requires a nonempty config and an operator-approved namespace. Both profiles keep UID 1000, drop all capabilities, and use RuntimeDefault seccomp. |
| `engramConfig` | absent | `--engram-config <JSON object>`. Typed prerequisite shared with #178. |

The namespace allowlist is `--engram-ipc-namespaces` or
`ENGRAM_IPC_NAMESPACES` on the operator. It defaults to empty, which refuses
`engram-ipc`. See [the security evidence and policy](docs/engram-security.md)
and [the untested Qwen3.8-Flash-Next preset](docs/examples/qwen3.8-flash-next-security-179.yaml).
The preset also needs the revision field from #178.

#### Optional KV-offload mode (LMCache, experimental)

`LongContextPreset` supports an optional host-RAM KV-offload backend via the
`kvOffloadBackend: lmcache` and `kvOffloadSize` fields: evicted KV tensors are
spilled to a host-RAM buffer and recovered on subsequent prefix-cache hits,
reducing GPU KV-cache pressure on prefix-heavy workloads. Constraint: this mode
is **single-slice only** (`migResourceCount: 1` and `tensorParallelSize: 1`) and requires a vLLM nightly
image that includes LMCache support. See
[`operator/config/samples/presets/gemma-4-31b-nvfp4-longctx-lmcache.yaml`](operator/config/samples/presets/gemma-4-31b-nvfp4-longctx-lmcache.yaml)
for a ready-made sample and [issue #13](https://github.com/aatchison/deploy-vllm-k8s/issues/13)
for ongoing LMCache integration work.

Use `LongContextPreset`/`LongContextInstance` when you want the longest serving window
the slice can hold. Use `ModelPreset`/`VLLMInstance` when you want the existing
default behavior unchanged. The two pairs are independent — you can run instances
of both types on the same cluster.

```yaml
apiVersion: vllm.aatchison.io/v1alpha1
kind: LongContextInstance
metadata:
  name: 31b-nvfp4-longctx
  namespace: vllm
spec:
  presetRef: {name: gemma-4-31b-nvfp4-longctx}
  pvcName: vllm-models-pvc
  hfToken: {name: hf-token, key: token}
```

## MIG Profile Combinations

The named profiles below are defined in `operator/config/mig-setup/configmap.yaml`. Apply a profile by labeling the node:

```bash
microk8s kubectl label node <node> nvidia.com/mig.config=<config-name> --overwrite
# After mig.config.state=success, restart the device plugin:
microk8s kubectl delete pod -n gpu-operator-resources -l app=nvidia-device-plugin-daemonset
```

| Config name | GPU 0 | GPU 1 | Total instances | Notes |
|---|---|---|---|---|
| `all-disabled` | MIG disabled | MIG disabled | 2 (whole GPUs) | Baseline; whole-GPU access |
| `custom-mig` | 1×4g.96gb | 1×4g.96gb | 2 | Default; large models or TP=2 |
| `all-2g.48gb` | 2×2g.48gb | 2×2g.48gb | 4 | Mid-size concurrent |
| `all-1g.24gb` | 4×1g.24gb | 4×1g.24gb | 8 | Max concurrency, small models |
| `mixed-2g-1g` | 1×2g.48gb + 2×1g.24gb | 1×2g.48gb + 2×1g.24gb | 6 | Mix of 31B NVFP4 + E2B/E4B |
| `asym-4g-2g` | 1×4g.96gb | 2×2g.48gb | 3 | BF16 big model + two mid-size |
| `asym-4g-1g` | 1×4g.96gb | 4×1g.24gb | 5 | BF16 big model + four small |
| `asym-4g-2g-1g` | 1×4g.96gb | 1×2g.48gb + 2×1g.24gb | 4 | Full spectrum |

### Preset-to-slice mapping

| Slice | VRAM | Presets |
|---|---|---|
| `1g.24gb` | 24 GB | `gemma-4-e2b-1g` |
| `2g.48gb` | 48 GB | `gemma-4-e2b`, `gemma-4-e4b`, `gemma-4-26b-a4b`, `gemma-4-31b-nvfp4` |
| `4g.96gb` | 96 GB | `gemma-4-31b-nvfp4-96`, `gemma-4-31b-bf16`, `gemma-4-31b-nvfp4-longctx` (256K), `gemma-4-31b-bf16-longctx` (128K), `gemma-4-26b-moe-longctx` (128K), `gemma-4-31b-nvfp4-longctx-lmcache` (256K + host-RAM KV offload) |
| `4g.96gb` ×2 (TP=2) | 192 GB | `gemma-4-31b-bf16-tp2` (spans both GPUs) |

## Smoke Test

```bash
cd operator && make smoke-test INSTANCE=<name>
# e.g. make smoke-test INSTANCE=e2b
# Works for both VLLMInstance and LongContextInstance — the script tries
# `vllminstance/<name>` first and falls back to `longcontextinstance/<name>`.
```

## Metrics

The operator exposes the controller-runtime default metrics endpoint on
`:8080/metrics` (reconcile counters, error totals, latency histograms,
workqueue depth, etc.). `make deploy` creates a ClusterIP Service named
`vllm-operator-metrics` in the `vllm-system` namespace that targets it.

Quick scrape via port-forward:

```bash
microk8s kubectl port-forward -n vllm-system svc/vllm-operator-metrics 8080:8080
curl -s localhost:8080/metrics | head
```

For Prometheus Operator clusters, apply the bundled `ServiceMonitor`:

```bash
cd operator && make deploy-monitoring
```

This is kept out of the default `make deploy` because not every cluster has
the `monitoring.coreos.com` CRDs installed. If they aren't present, applying
`config/prometheus/monitor.yaml` fails with `no matches for kind
"ServiceMonitor"` — install the Prometheus Operator first, or skip this
target.

## Repository Layout

```
operator/              Kubernetes operator (CRDs, controller, MIG setup, samples)
build.sh               builds the custom vLLM container image
Dockerfile             extends vllm/vllm-openai:nightly with Gemma 4 support
00-base.yaml           namespace, HF token Secret, NFS PV/PVC
loadtest-all.sh        concurrent load test across vLLM endpoints
tooluse-demo.sh        function-calling demo across endpoints
BENCHMARKS.md          full benchmark report
```

## License

This project is licensed under the [Apache License, Version 2.0](LICENSE).
Per-file copyright headers already declared Apache 2.0; the root `LICENSE` and
`NOTICE` files make the declaration explicit at the project level. See
[NOTICE](NOTICE) for AI-assisted-development attribution context.
