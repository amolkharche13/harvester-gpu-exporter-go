package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

type Remote func(context.Context, []string, ...int) (string, error)

const smi = "/usr/bin/nvidia-smi"
const gpuFields = "index,uuid,pci.bus_id,name,driver_version,mig.mode.current,temperature.gpu,power.draw,memory.total,memory.used"

func collectNode(ctx context.Context, node string, run Remote) (*Metrics, bool) {
	m := newMetrics()
	start := time.Now()
	nt := map[string]string{"node": node}
	gpmOK := false
	defer func() { m.add("harvester_gpu_collection_duration_seconds", nt, time.Since(start).Seconds()) }()
	fail := func(section string, e error) { log.Printf("node=%s %s: %v", node, section, e) }
	gpuOut, e := run(ctx, []string{smi, "--query-gpu=" + gpuFields, "--format=csv,noheader,nounits"}, 0)
	var gpus []GPU
	if e == nil {
		gpus, e = parseGPU(gpuOut)
	}
	m.add("harvester_gpu_physical_inventory_up", nt, flag(e == nil))
	if e != nil {
		fail("physical inventory", e)
		m.add("harvester_gpm_node_collection_up", nt, 0)
		m.add("harvester_gpu_vgpu_inventory_up", nt, 0)
		return m, false
	}
	m.add("harvester_gpu_total", nt, float64(len(gpus)))
	// Collect GPM independently; unsupported devices must not suppress inventory.
	raw, ge := run(ctx, []string{"/usr/bin/timeout", "8s", "/usr/bin/stdbuf", "-oL", smi, "vgpu", "--gpm-metrics", "1,2,3,4,5,10"}, 0, 124)
	samples := map[SampleKey]map[string]float64{}
	if ge == nil {
		samples = parseGPM(raw)
		if len(samples) == 0 {
			ge = fmt.Errorf("no valid GPM samples")
		}
	}
	if ge != nil {
		fail("GPM unavailable", ge)
	}
	inventoryRaw, ie := run(ctx, []string{smi, "vgpu", "-q"}, 0)
	var inv map[string]*VGPUBlock
	if ie == nil {
		inv, ie = parseVGPU(inventoryRaw)
	}
	if ie != nil {
		fail("vGPU inventory", ie)
	}
	// Retry inventory once for missing VM identity or an incomplete block. Never invent a mapping.
	retry := false
	for _, g := range gpus {
		b := inv[g.PCI]
		if !validBlock(b) {
			retry = true
			continue
		}
		for _, v := range b.Devices {
			if !knownVM(v.VM) {
				retry = true
			}
		}
	}
	for k := range samples {
		if k.VGPU == "0" {
			continue
		}
		for _, g := range gpus {
			if g.Index != k.GPU {
				continue
			}
			b := inv[g.PCI]
			if !validBlock(b) || b.Devices[k.VGPU] == nil || b.Devices[k.VGPU].GI != k.GI {
				retry = true
			}
		}
	}
	if retry && ctx.Err() == nil {
		if s, err := run(ctx, []string{smi, "vgpu", "-q"}, 0); err == nil {
			if p, err := parseVGPU(s); err == nil {
				inv = p
			}
		}
	}
	allVGPU := true
	active := 0
	unmapped := 0
	byIndex := map[string]GPU{}
	for _, g := range gpus {
		byIndex[g.Index] = g
		tags := map[string]string{"node": node, "gpu": g.Index, "gpu_uuid": g.UUID, "pci_bus_id": g.PCI}
		info := map[string]string{}
		for k, v := range tags {
			info[k] = v
		}
		info["model"] = g.Name
		info["driver_version"] = g.Driver
		m.add("harvester_gpu_info", info, 1)
		for n, v := range g.Values {
			m.add("harvester_gpu_"+n, tags, v)
		}
		b := inv[g.PCI]
		valid := validBlock(b)
		m.add("harvester_gpu_vgpu_gpu_inventory_up", tags, flag(valid))
		if valid {
			active += len(b.Devices)
			for _, v := range b.Devices {
				if !knownVM(v.VM) {
					unmapped++
				}
				vt := vgpuLabels(node, g.Index, v)
				for k, x := range v.Memory {
					m.add("harvester_vgpu_memory_"+k+"_bytes", vt, x)
				}
			}
		} else {
			allVGPU = false
		}
		mode := strings.ToLower(g.MIG)
		switch mode {
		case "enabled":
			m.add("harvester_gpu_mig_enabled", tags, 1)
		case "disabled":
			m.add("harvester_gpu_mig_enabled", tags, 0)
			m.add("harvester_gpu_mig_partitions_total", tags, 0)
			m.add("harvester_gpu_mig_partitions_used", tags, 0)
			m.add("harvester_gpu_mig_partitions_free", tags, 0)
			m.add("harvester_gpu_mig_inventory_up", tags, 1)
			continue
		default:
			m.add("harvester_gpu_mig_inventory_up", tags, 0)
			continue
		}
		out, err := run(ctx, []string{smi, "mig", "-lgi", "-i", g.Index}, 0)
		var gis map[string]GI
		if err == nil {
			gis, err = parseGI(out, g.Index)
		}
		if err != nil {
			fail("MIG inventory", err)
			m.add("harvester_gpu_mig_inventory_up", tags, 0)
			continue
		}
		m.add("harvester_gpu_mig_partitions_total", tags, float64(len(gis)))
		used, ok := allocation(gis, b)
		m.add("harvester_gpu_mig_inventory_up", tags, flag(ok))
		if ok {
			m.add("harvester_gpu_mig_partitions_used", tags, float64(used))
			m.add("harvester_gpu_mig_partitions_free", tags, float64(len(gis)-used))
		} else {
			fail("MIG allocation", fmt.Errorf("incomplete vGPU inventory or GI changed during collection"))
		}
	}
	m.add("harvester_gpu_vgpu_inventory_up", nt, flag(allVGPU))
	if allVGPU {
		m.add("harvester_gpu_active_vgpus", nt, float64(active))
		m.add("harvester_vgpu_unmapped", nt, float64(unmapped))
	}
	gpmByGPU := map[string]bool{}
	for k, values := range samples {
		g, ok := byIndex[k.GPU]
		if !ok {
			continue
		}
		gpmOK = true
		gpmByGPU[k.GPU] = true
		tags := map[string]string{"node": node, "gpu": k.GPU, "vgpu_id": k.VGPU, "mig_id": k.MIG, "gi_id": k.GI, "ci_id": k.CI, "vm": "unknown", "vm_uuid": "", "vgpu_uuid": "", "profile": ""}
		if k.VGPU == "0" {
			tags["vm"] = "unassigned"
		} else if b := inv[g.PCI]; validBlock(b) {
			if v := b.Devices[k.VGPU]; v != nil && v.GI == k.GI {
				for l, x := range vgpuLabels(node, k.GPU, v) {
					tags[l] = x
				}
			}
		}
		for n, x := range values {
			m.add("harvester_gpm_"+n+"_ratio", tags, x)
		}
	}
	for _, g := range gpus {
		m.add("harvester_gpm_gpu_collection_up", map[string]string{"node": node, "gpu": g.Index}, flag(gpmByGPU[g.Index]))
	}
	// Preserve the legacy node health contract: both GPM and vGPU inventory must work.
	legacyOK := gpmOK && allVGPU
	m.add("harvester_gpm_node_collection_up", nt, flag(legacyOK))
	if legacyOK {
		m.add("harvester_gpm_last_collection_timestamp_seconds", nt, float64(time.Now().UnixNano())/1e9)
	}
	log.Printf("node=%s GPU=%d GPM samples=%d active vGPUs=%d inventory_complete=%t", node, len(gpus), len(samples), active, allVGPU)
	return m, legacyOK
}
