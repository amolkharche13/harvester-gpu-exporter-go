# Harvester GPU Exporter

A lightweight Go-based Prometheus exporter for NVIDIA GPU, MIG and vGPU monitoring on **SUSE Virtualization (Harvester)**. It complements the existing SUSE Virtualization StackPack in SUSE Observability.

**Release:** `v0.3.0-rc.1` · **Image:** 8.88 MB (measured compressed size, linux/amd64)

## Features

- Total, used and free MIG partitions
- Per-VM SM activity, SM occupancy, Tensor Core and DRAM activity
- Physical GPU temperature and power consumption
- Per-vGPU framebuffer memory usage
- Automatic GPU node and VM discovery

No Helm, NVIDIA GPU Operator, DCGM or standalone Prometheus server is required for this integration.

## Prerequisites

- Harvester management cluster access with permission to create Kubernetes resources and RBAC.
- NVIDIA Driver Toolkit installed, with MIG/vGPU already configured for the desired monitoring.
- Access to the published GHCR container image.
- Existing ServiceMonitor and PodMonitor CRDs.
- For SUSE Observability: connected agent, OpenTelemetry Prometheus scraping enabled, and the existing SUSE Virtualization StackPack for VM topology.

Merge the following into your existing agent values if scraping is not already enabled:

```yaml
otel:
  enabled: true

  prometheusScraping:
    enabled: true
    monitorCrds:
      enabled: false

  k8sResourceCollector:
    enabled: true
    integrations:
      suseVirtualization: true
      rancher: true
```

See the [SUSE Virtualization integration guide](https://documentation.suse.com/en-us/cloudnative/suse-observability/latest/en/use/suse/suse-virtualization.html).

## Installation

From the repository root, run:

```bash
kubectl apply -f deploy/harvester-gpu-exporter.yaml
```

Or install directly from GitHub (requires public access to the manifest on `main`):

```bash
kubectl apply -f https://raw.githubusercontent.com/amolkharche13/harvester-gpu-exporter-go/main/deploy/harvester-gpu-exporter.yaml
```

The manifest creates all exporter resources, including RBAC, Service and ServiceMonitor. Metrics are scraped every 15 seconds.

## Verify

```bash
kubectl -n harvester-gpu-monitoring rollout status deployment/harvester-gpu-exporter
kubectl -n harvester-gpu-monitoring logs deployment/harvester-gpu-exporter --tail=10
```

## SUSE Observability dashboard

Open **Metrics → Explore**, select a current time range, and use these PromQL queries:

| Panel | PromQL |
|---|---|
| Total MIG | `sum(harvester_gpu_mig_partitions_total)` |
| Used MIG | `sum(harvester_gpu_mig_partitions_used)` |
| Free MIG | `sum(harvester_gpu_mig_partitions_free)` |
| MIG allocation (%) | `100 * sum(harvester_gpu_mig_partitions_used) / (sum(harvester_gpu_mig_partitions_total) > 0)` |
| SM activity (%) | `harvester_gpm_sm_activity_ratio * 100` |
| GPU temperature | `harvester_gpu_temperature_celsius` |
| GPU power | `harvester_gpu_power_usage_watts` |
| vGPU memory (GiB) | `harvester_vgpu_memory_used_bytes / 1024^3` |
| Inventory health | `harvester_gpu_mig_inventory_up` |

Use StatChart for capacity and TimeSeriesChart for performance. Scope queries to the intended cluster and check collection health before interpreting capacity totals. The exporter complements the StackPack; automatic VM metric bindings are not included.

## Upgrade / Uninstall

To upgrade, change the image tag in `deploy/harvester-gpu-exporter.yaml` and apply it again.

```bash
kubectl delete -f deploy/harvester-gpu-exporter.yaml
```

The delete command uninstalls the exporter and its dedicated namespace.

## Validation and limitations

Validated on NVIDIA RTX PRO 6000 Blackwell Server Edition with host driver 595.71.03. Other GPU models, older Harvester versions, multi-node operation and fractional MIG time-slicing telemetry require further validation. Free MIG means no active vGPU, not guaranteed schedulable capacity. The exporter requires security-sensitive `pods/exec` access to the driver namespace; review RBAC before production use.
