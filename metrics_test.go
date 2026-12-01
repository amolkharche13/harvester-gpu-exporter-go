package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

const gpuFixture = "0, GPU-abc, 00000000:26:00.0, NVIDIA RTX PRO 6000 Blackwell Server Edition, 595.71.03, Enabled, 38, 62.5, 98304, 4096\n"
const giFixture = `| GPU instances: |
| GPU Name Profile Instance Placement |
| 0 MIG 1g.24gb+gfx 47 3 0:3 |
| 0 MIG 1g.24gb+gfx 47 4 3:3 |
| 0 MIG 1g.24gb+gfx 47 5 6:3 |
| 0 MIG 1g.24gb+gfx 47 6 9:3 |
`
const vgpuFixture = `GPU 00000000:26:00.0
    Active vGPUs : 3
    vGPU ID : 3251668442
        VM UUID : vm-uuid-1
        VM Name : default_vm01
        vGPU Name : NVIDIA RTX Pro 6000 Blackwell DC-1-24C
        vGPU UUID : vgpu-uuid-1
        GPU Instance ID : 3
        FB Memory Usage
            Total : 24576 MiB
            Used : 1024 MiB
            Free : 23552 MiB
        BAR1 Memory Usage
            Total : 256 MiB
            Used : 5 MiB
    vGPU ID : 3251668449
        VM Name : default_vm02
        GPU Instance ID : 4
    vGPU ID : 3251668450
        VM Name : default_vm03
        GPU Instance ID : 5
`
const gpmFixture = `0 3251668442 0 3 0 - - - - - -
0 3251668442 0 3 0 99 93 11 6 44 14
0 3251668449 1 4 0 99 99 12 7 55 0
0 3251668450 2 5 0 0 0 0 0 0 0
0 0 3 6 0 0 0 0 0 0 0
`

func has(t *testing.T, s, name, value string) {
	t.Helper()
	for _, l := range strings.Split(s, "\n") {
		if (strings.HasPrefix(l, name+"{") || strings.HasPrefix(l, name+" ")) && strings.HasSuffix(l, " "+value) {
			return
		}
	}
	t.Errorf("missing %s = %s\n%s", name, value, s)
}
func TestGPU(t *testing.T) {
	g, e := parseGPU(gpuFixture)
	if e != nil || len(g) != 1 || g[0].Values["memory_total_bytes"] != 98304*1048576 {
		t.Fatalf("%+v %v", g, e)
	}
	if pci("0000:26:00.0") != g[0].PCI {
		t.Fatal("PCI mismatch")
	}
}
func TestGPM(t *testing.T) {
	s := parseGPM(gpmFixture)
	if len(s) != 4 || s[SampleKey{"0", "3251668442", "0", "3", "0"}]["sm_activity"] != .93 {
		t.Fatal(s)
	}
	if len(parseGPM("0 0 0 3 0 - - - - - -")) != 0 {
		t.Fatal("unavailable sample")
	}
}
func TestInventory(t *testing.T) {
	g, e := parseGI(giFixture, "0")
	if e != nil || len(g) != 4 {
		t.Fatalf("%v %v", g, e)
	}
	v, e := parseVGPU(vgpuFixture)
	if e != nil {
		t.Fatal(e)
	}
	b := v[pci("0000:26:00.0")]
	used, ok := allocation(g, b)
	if !ok || used != 3 {
		t.Fatal(used, ok)
	}
	if b.Devices["3251668442"].Memory["used"] != 1024*1048576 {
		t.Fatal("wrong FB memory")
	}
	b.Devices["3251668450"].GI = "3"
	used, ok = allocation(g, b)
	if !ok || used != 2 {
		t.Fatal("double-counted time-sliced vGPU")
	}
	b.Devices["3251668450"].GI = "99"
	if _, ok = allocation(g, b); ok {
		t.Fatal("inconsistent GI inventory accepted")
	}
}
func TestPCISeparation(t *testing.T) {
	v, e := parseVGPU(vgpuFixture + "\nGPU 00000000:3A:00.0\n    Active vGPUs : 1\n    vGPU ID : 3251668442\n        VM Name : different_vm\n        GPU Instance ID : 3\n")
	if e != nil || len(v) != 2 || v[pci("0000:3a:00.0")].Devices["3251668442"].VM != "different_vm" {
		t.Fatal(v, e)
	}
}
func TestNoGI(t *testing.T) {
	g, e := parseGI("No GPU instances found on GPU 0", "0")
	if e != nil || len(g) != 0 {
		t.Fatal(g, e)
	}
	if _, e = parseGI("error", "0"); e == nil {
		t.Fatal("unrecognized output accepted")
	}
}
func fixtureRemote(gpm, inventory string) Remote {
	return func(_ context.Context, a []string, _ ...int) (string, error) {
		joined := strings.Join(a, " ")
		switch {
		case strings.Contains(joined, "--query-gpu="):
			return gpuFixture, nil
		case strings.Contains(joined, "--gpm-metrics"):
			if gpm == "" {
				return "", fmt.Errorf("unsupported GPM")
			}
			return gpm, nil
		case strings.Contains(joined, "vgpu -q"):
			return inventory, nil
		case strings.Contains(joined, "mig -lgi"):
			return giFixture, nil
		}
		return "", fmt.Errorf("unexpected command")
	}
}
func TestCollect(t *testing.T) {
	m, ok := collectNode(context.Background(), "node1", fixtureRemote(gpmFixture, vgpuFixture))
	if !ok {
		t.Fatal("GPM failed")
	}
	s := m.text()
	has(t, s, "harvester_gpu_mig_partitions_total", "4")
	has(t, s, "harvester_gpu_mig_partitions_used", "3")
	has(t, s, "harvester_gpu_mig_partitions_free", "1")
	has(t, s, "harvester_gpu_active_vgpus", "3")
	has(t, s, "harvester_gpm_sm_activity_ratio", "0.93")
	has(t, s, "harvester_vgpu_memory_used_bytes", "1.073741824e+09")
	if !strings.Contains(s, `vm="default_vm01"`) {
		t.Fatal("missing VM label")
	}
}
func TestUnsupportedGPM(t *testing.T) {
	m, ok := collectNode(context.Background(), "node1", fixtureRemote("", vgpuFixture))
	if ok {
		t.Fatal("unsupported GPM treated as valid")
	}
	s := m.text()
	has(t, s, "harvester_gpm_node_collection_up", "0")
	has(t, s, "harvester_gpu_mig_partitions_total", "4")
	has(t, s, "harvester_gpu_mig_partitions_used", "3")
	has(t, s, "harvester_gpu_mig_inventory_up", "1")
}
func TestIncompleteInventory(t *testing.T) {
	m, _ := collectNode(context.Background(), "node1", fixtureRemote(gpmFixture, strings.Replace(vgpuFixture, "Active vGPUs : 3", "Active vGPUs : 4", 1)))
	s := m.text()
	has(t, s, "harvester_gpu_mig_inventory_up", "0")
	has(t, s, "harvester_gpm_node_collection_up", "0")
	has(t, s, "harvester_gpu_mig_partitions_total", "4")
	if strings.Contains(s, "harvester_gpu_mig_partitions_free") || strings.Contains(s, "harvester_gpu_mig_partitions_used") {
		t.Fatal("false capacity from partial inventory")
	}
}
func TestUnknownRetry(t *testing.T) {
	attempts := 0
	fallback := fixtureRemote(gpmFixture, vgpuFixture)
	run := func(ctx context.Context, a []string, allowed ...int) (string, error) {
		if strings.Contains(strings.Join(a, " "), "vgpu -q") {
			attempts++
			if attempts == 1 {
				return strings.Replace(vgpuFixture, "default_vm01", "Unknown", 1), nil
			}
		}
		return fallback(ctx, a, allowed...)
	}
	m, _ := collectNode(context.Background(), "node1", run)
	if attempts != 2 {
		t.Fatal(attempts)
	}
	has(t, m.text(), "harvester_vgpu_unmapped", "0")
}
func TestLabelEscaping(t *testing.T) {
	if labelString(map[string]string{"vm": "a\"b\\c\nd"}) != `{vm="a\"b\\c\nd"}` {
		t.Fatal("invalid Prometheus escaping")
	}
}
