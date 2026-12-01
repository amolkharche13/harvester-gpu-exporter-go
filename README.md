# Harvester GPU Exporter — Go v0.3.0-rc.1

Release candidate replacing the working Python v0.2.2 exporter. This package is a starting point for live validation, not a production-certified release. Keep v0.2.2 available for rollback.

## Architecture

A single non-root Deployment discovers ready NVIDIA Driver Toolkit pods with the Kubernetes Go client, executes read-only NVIDIA CLI commands over WebSocket (SPDY fallback for upgrade/proxy failures), and caches a Prometheus exposition snapshot. Node collections use up to four concurrent workers. No GPU Operator, DCGM, Python, or kubectl binary is required inside the exporter image. The existing Service and ServiceMonitor remain unchanged.

The collector uses a Go standard-library Prometheus text renderer to preserve existing names and label semantics without adding a second metrics dependency. The final container uses `scratch`, a statically compiled Go binary and CA certificates. Container size is **not yet measured**.

## New metrics

All metric types are gauges. GPU labels are `node`, `gpu`, `gpu_uuid`, `pci_bus_id` unless otherwise stated.

| Metric | Meaning |
| --- | --- |
| `harvester_gpu_total` | Physical GPUs reported by the driver on each node (label `node`) |
| `harvester_gpu_info` | Physical GPU identity; also includes `model`, `driver_version` |
| `harvester_gpu_mig_enabled` | 1 enabled, 0 disabled; omitted for unknown mode |
| `harvester_gpu_mig_partitions_total` | Number of configured GPU instances (GIs), not theoretical maximum |
| `harvester_gpu_mig_partitions_used` | Unique GIs with one or more active vGPUs |
| `harvester_gpu_mig_partitions_free` | Configured GIs with no active vGPU |
| `harvester_gpu_temperature_celsius` | GPU temperature |
| `harvester_gpu_power_usage_watts` | NVIDIA-reported physical GPU power draw |
| `harvester_gpu_memory_total_bytes` | NVIDIA-reported physical framebuffer capacity |
| `harvester_gpu_memory_used_bytes` | NVIDIA-reported physical framebuffer usage |
| `harvester_vgpu_memory_total_bytes` | vGPU framebuffer capacity |
| `harvester_vgpu_memory_used_bytes` | vGPU framebuffer usage |
| `harvester_vgpu_memory_free_bytes` | vGPU framebuffer free space |
| `harvester_vgpu_unmapped` | Active vGPUs with unknown VM name (per node; not a counter) |
| `harvester_gpu_collection_duration_seconds` | Wall time for node collection |
| `harvester_gpu_discovery_up` | 1 if ready driver pods were discovered without ambiguous/unready nodes |
| `harvester_gpu_physical_inventory_up` | Per-node physical GPU query validity |
| `harvester_gpu_vgpu_inventory_up` | Per-node complete vGPU inventory validity |
| `harvester_gpu_vgpu_gpu_inventory_up` | Per-GPU vGPU inventory validity |
| `harvester_gpu_mig_inventory_up` | Per-GPU MIG inventory/allocation validity |
| `harvester_gpm_gpu_collection_up` | Per-GPU GPM sample availability |

All six existing `harvester_gpm_*_ratio` metrics, `harvester_gpu_active_vgpus`, `harvester_gpm_collection_up`, `harvester_gpm_node_collection_up`, and `harvester_gpm_last_collection_timestamp_seconds` are retained. A legacy node collection reports success when both GPM samples and vGPU inventory are available. Per-GPU GPM health is separately exposed. GPM labels remain `node,gpu,vgpu_id,mig_id,gi_id,ci_id,vm,vm_uuid,vgpu_uuid,profile`; unavailable values are omitted, not converted to zero. VM names are correlated using physical GPU PCI identity, vGPU ID and GI ID; a missing or unknown VM name triggers one retry. Unresolved names use `unknown` and are not fabricated. GPM values remain normalized to 0–1 as before. Driver telemetry is not a substitute for guest measurements.

A 'free' GI here means **no active vGPU**, not guaranteed Harvester schedulable capacity. Reserved vGPU devices, stopped VMs, passthrough, other allocations and fractional vGPU slots require additional accounting. Multiple active vGPUs on the same GI count as one used GI. A non-MIG GPU with a confirmed disabled mode reports zero configured GIs; unknown/unsupported MIG modes are not assumed to be zero. Unsupported GPM does not suppress otherwise valid inventory. If an inventory query fails or a GI/vGPU snapshot is inconsistent, affected counts are omitted and the appropriate health gauge reports zero. Optional hardware fields reported as N/A are omitted. Multiple nodes are not collected atomically, and an interrupted rollout may produce scrape gaps.

## Build and test

Go 1.25 or later is required for the pinned Kubernetes v0.35.0 client modules. The source package contains direct module version pins; `go.sum` and indirect dependencies must be generated with network access. The GitHub Actions workflow runs `go mod tidy`, `go test -race ./...` and `go vet ./...` before publishing. For repeatable releases, generate and commit the resulting `go.mod` and `go.sum` before tagging. No vendored Go dependencies are included.

```bash
go mod tidy
go test -race ./...
go vet ./...
PORT=19835 go run .
```

The local process uses your current kubeconfig; in the cluster it uses ServiceAccount authentication. TLS verification follows your kubeconfig locally and uses the cluster CA in-cluster. Keep certificate verification enabled when possible. Local `/metrics` defaults to loopback. Test it from a second terminal:

```bash
curl -fsS http://127.0.0.1:19835/metrics | grep -E '^harvester_gpu_mig_partitions_|^harvester_gpm_collection_up'
```

Docker build (or use the GitHub Actions workflow with image tag `v0.3.0-rc.1`):

```bash
docker buildx build --platform linux/amd64 --progress=plain -t harvester-gpu-exporter:v0.3.0-rc.1 --load .
docker image ls | grep harvester-gpu-exporter
```

The scratch image deliberately has no shell, package manager or debugging tools. Use logs, port forwarding, or a separately authorized diagnostic container instead of `docker run --entrypoint sh`.

## Optional preflight against the existing driver pod

```bash
POD=$(kubectl -n harvester-system get pods -l app.kubernetes.io/name=nvidia-driver-runtime -o jsonpath='{.items[0].metadata.name}')
kubectl -n harvester-system exec "$POD" -c nvidia-driver-ctr -- /usr/bin/nvidia-smi --query-gpu=index,uuid,pci.bus_id,name,driver_version,mig.mode.current,temperature.gpu,power.draw,memory.total,memory.used --format=csv,noheader,nounits
kubectl -n harvester-system exec "$POD" -c nvidia-driver-ctr -- /usr/bin/nvidia-smi mig -lgi -i 0
kubectl -n harvester-system exec "$POD" -c nvidia-driver-ctr -- /usr/bin/nvidia-smi vgpu -q
```

Use the preflight on each relevant GPU/node if there are multiple. Do not paste private VM identifiers or internal topology publicly.

## Upgrade an existing v0.2.2 deployment

After the RC image is published and accessible, patch the image and readiness probe together. The existing Deployment uses a Recreate strategy, so a brief scrape gap is expected. No ServiceMonitor or agent changes are needed. For a new installation only, `kubectl apply -f deploy/base.yaml` and `kubectl apply -f deploy/servicemonitor.yaml` create the same resources; the latter requires the existing monitoring CRD.

```bash
kubectl -n harvester-gpu-monitoring patch deployment harvester-gpu-exporter --type=strategic -p '{"spec":{"template":{"spec":{"containers":[{"name":"exporter","image":"ghcr.io/amolkharche13/harvester-gpu-exporter:v0.3.0-rc.1","readinessProbe":{"httpGet":{"path":"/readyz","port":"metrics"}}}]}}}}'
kubectl -n harvester-gpu-monitoring rollout status deployment/harvester-gpu-exporter
kubectl -n harvester-gpu-monitoring logs -f deployment/harvester-gpu-exporter
kubectl -n harvester-gpu-monitoring port-forward svc/harvester-gpu-exporter 29835:9835
```

In another terminal:

```bash
curl -fsS http://localhost:29835/metrics | grep -E '^harvester_gpu_mig_partitions_|^harvester_gpu_mig_inventory_up|^harvester_gpm_collection_up|^harvester_gpu_vgpu_inventory_up'
```

Expected on the current single-GPU lab, if all three VMs are still running and four GIs are configured: total 4, used 3, free 1. Verify each new hardware metric against nvidia-smi and retest a nonzero workload. HTTP readiness means an initial collection cycle completed, not that every metric is supported. Collection-health gauges distinguish failures. The Go HTTP handler does not log each scrape request by design; verify ingestion in SUSE Observability using PromQL.

Rollback the image and probe together if the RC fails:

```bash
kubectl -n harvester-gpu-monitoring rollout undo deployment/harvester-gpu-exporter
kubectl -n harvester-gpu-monitoring rollout status deployment/harvester-gpu-exporter
```

## SUSE Observability dashboard queries

Replace the existing capacity-derived queries only after validating the new metrics. Set StatChart to last value, zero decimals. For a single cluster:

```promql
sum(harvester_gpu_mig_partitions_total)
sum(harvester_gpu_mig_partitions_used)
sum(harvester_gpu_mig_partitions_free)
100 * sum(harvester_gpu_mig_partitions_used) / (sum(harvester_gpu_mig_partitions_total) > 0)
```

These sums can represent a partial cluster if collection fails on some nodes. For example, require healthy discovery and inventory for an allocation number rather than silently presenting partial data:

```promql
sum(harvester_gpu_mig_partitions_used)
  and on() (min(harvester_gpu_mig_inventory_up) == 1)
  and on() (min(harvester_gpu_physical_inventory_up) == 1)
  and on() (min(harvester_gpu_discovery_up) == 1)
```

Scope to your selected cluster in multi-cluster dashboards. Do not use `or vector(0)` for unavailable capacity, since missing data is not zero. The health checks cannot detect GPU nodes that are not discoverable by the configured driver selector at all; independent node inventory is a future improvement.

```promql
max by (vm) (harvester_gpm_sm_activity_ratio{vm!="",vm!~"[Uu]nknown|unassigned"}) * 100
harvester_gpu_temperature_celsius
harvester_gpu_power_usage_watts
harvester_vgpu_memory_used_bytes{vm!="",vm!~"[Uu]nknown|unassigned"} / 1073741824
```

The last query returns GiB per vGPU; alias by VM and vGPU UUID when a VM has multiple vGPUs. DRAM activity is bandwidth activity, not framebuffer occupancy.

## Environment configuration

| Variable | Default |
| --- | --- |
| `DRIVER_NAMESPACE` | `harvester-system` |
| `DRIVER_CONTAINER` | `nvidia-driver-ctr` |
| `DRIVER_SELECTOR` | `app.kubernetes.io/name=nvidia-driver-runtime` |
| `GPU_NODE` | empty (all discovered nodes) |
| `BIND_ADDRESS` | `127.0.0.1` locally; container sets `0.0.0.0` |
| `PORT` | `9835` |
| `COLLECTION_WORKERS` | `4` |
| `COLLECTION_INTERVAL_SECONDS` | `2` seconds after each collection cycle |
| `NODE_TIMEOUT_SECONDS` | `120` |

The Role and RoleBinding are namespace-scoped to `harvester-system`; adjust them if changing the driver namespace. Commands have a 25-second client deadline and GPM retains the validated 8-second remote timeout. The exporter does not configure MIG, assign devices, or change the NVIDIA driver.

## Validation and limitations

- Ten standard-library parser/collector fixture tests passed in the offline authoring environment. They include PCI identity separation, framebuffer parsing, unique GI counting for multiple vGPUs, unsupported GPM, invalid inventory and unknown-name retry. Fixtures are synthetic and modeled on known CLI output, not captured from the live cluster.
- Full Kubernetes-client dependency resolution, compilation, race tests, Docker build, image-size measurement, live pod exec and Harvester compatibility testing require your environment or CI. The authoring environment cannot access the Go module proxy. The workflow intentionally gates publishing on full tests and compilation.
- Native NVML, true scheduler-aware capacity, Helm packaging, and Harvester v1.7/v1.8 validation are deferred. Per-vGPU GPM on fractional time-sliced MIG is not claimed to work. Unsupported configurations report unavailable data, not invented readings.
- The `pods/exec` Role can execute arbitrary commands in pods in the driver namespace, including privileged pods. A non-root exporter does not remove this authorization risk. Use only in a trusted lab; review security before production deployment.
- References: NVIDIA MIG User Guide (https://docs.nvidia.com/datacenter/tesla/mig-user-guide/latest/getting-started-with-mig.html), NVIDIA vGPU monitoring (https://docs.nvidia.com/vgpu/latest/grid-vgpu-user-guide/performance-monitoring-gpu.html), Kubernetes client-go (https://github.com/kubernetes/client-go).
