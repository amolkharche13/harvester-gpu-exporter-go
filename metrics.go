package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var gpmNames = []string{"graphics_activity", "sm_activity", "sm_occupancy", "integer_activity", "tensor_activity", "dram_activity"}
var pciPattern = regexp.MustCompile(`(?i)^([0-9a-f]{4,8}):([0-9a-f]{2}:[0-9a-f]{2}\.[0-7])$`)
var placementPattern = regexp.MustCompile(`^[0-9]+:[0-9]+$`)

func pci(s string) string {
	m := pciPattern.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return ""
	}
	d, _ := strconv.ParseUint(m[1], 16, 32)
	return fmt.Sprintf("%08x:%s", d, strings.ToLower(m[2]))
}
func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
func number(s string) (float64, bool) {
	v, e := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v, e == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}
func mib(s string) (float64, bool) {
	f := strings.Fields(s)
	if len(f) != 2 || f[1] != "MiB" {
		return 0, false
	}
	v, ok := number(f[0])
	return v * 1048576, ok
}

type GPU struct {
	Index, UUID, PCI, Name, Driver, MIG string
	Values                              map[string]float64
}

func parseGPU(s string) ([]GPU, error) {
	r := csv.NewReader(strings.NewReader(s))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = 10
	var out []GPU
	seen := map[string]bool{}
	buses := map[string]bool{}
	for {
		f, e := r.Read()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		p := pci(f[2])
		if !digits(f[0]) || p == "" || seen[f[0]] || buses[p] || !strings.HasPrefix(f[1], "GPU-") {
			return nil, fmt.Errorf("invalid or duplicate GPU row: %v", f)
		}
		seen[f[0]] = true
		buses[p] = true
		g := GPU{f[0], f[1], p, f[3], f[4], f[5], map[string]float64{}}
		for i, n := range []string{"temperature_celsius", "power_usage_watts", "memory_total_bytes", "memory_used_bytes"} {
			if v, ok := number(f[i+6]); ok {
				if i >= 2 {
					v *= 1048576
				}
				g.Values[n] = v
			}
		}
		out = append(out, g)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no physical GPU rows")
	}
	return out, nil
}

type GI struct{ ID, Profile, ProfileID, Placement string }

func parseGI(s, index string) (map[string]GI, error) {
	out := map[string]GI{}
	recognized := false
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		l := strings.ToLower(t)
		if strings.Contains(l, "gpu instances:") || strings.Contains(l, "no gpu instances found") {
			recognized = true
		}
		if !strings.HasPrefix(t, "|") {
			continue
		}
		f := strings.Fields(strings.Trim(t, "| "))
		if len(f) == 0 || !digits(f[0]) {
			continue
		}
		if len(f) < 6 || f[0] != index || f[1] != "MIG" || !digits(f[len(f)-3]) || !digits(f[len(f)-2]) || !placementPattern.MatchString(f[len(f)-1]) {
			return nil, fmt.Errorf("unexpected GI row: %s", line)
		}
		id := f[len(f)-2]
		if _, ok := out[id]; ok {
			return nil, fmt.Errorf("duplicate GI %s", id)
		}
		out[id] = GI{id, strings.Join(f[1:len(f)-3], " "), f[len(f)-3], f[len(f)-1]}
		recognized = true
	}
	if !recognized {
		return nil, fmt.Errorf("unrecognized GI output")
	}
	return out, nil
}

type VGPU struct {
	ID, PCI, GI, VM, VMUUID, UUID, Profile string
	Memory                                 map[string]float64
}
type VGPUBlock struct {
	Expected int
	Devices  map[string]*VGPU
}

func parseVGPU(s string) (map[string]*VGPUBlock, error) {
	out := map[string]*VGPUBlock{}
	var block *VGPUBlock
	var current *VGPU
	bus := ""
	sectionIndent := -1
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if strings.HasPrefix(t, "GPU ") {
			if p := pci(strings.TrimPrefix(t, "GPU ")); p != "" {
				if _, ok := out[p]; ok {
					return nil, fmt.Errorf("duplicate GPU block %s", p)
				}
				bus = p
				block = &VGPUBlock{-1, map[string]*VGPU{}}
				out[p] = block
				current = nil
				sectionIndent = -1
				continue
			}
		}
		if block == nil {
			continue
		}
		if sectionIndent >= 0 && indent <= sectionIndent {
			sectionIndent = -1
		}
		if t == "FB Memory Usage" && current != nil {
			sectionIndent = indent
			continue
		}
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "Active vGPUs":
			n, e := strconv.Atoi(v)
			if e != nil || n < 0 {
				return nil, fmt.Errorf("invalid active vGPU count")
			}
			block.Expected = n
		case "vGPU ID":
			if !digits(v) || v == "0" {
				return nil, fmt.Errorf("invalid vGPU ID %q", v)
			}
			if _, ok := block.Devices[v]; ok {
				return nil, fmt.Errorf("duplicate vGPU ID")
			}
			current = &VGPU{ID: v, PCI: bus, Memory: map[string]float64{}}
			block.Devices[v] = current
			sectionIndent = -1
		default:
			if current == nil {
				continue
			}
			if sectionIndent >= 0 {
				if k == "Total" || k == "Used" || k == "Free" {
					if x, ok := mib(v); ok {
						current.Memory[strings.ToLower(k)] = x
					}
				}
				continue
			}
			switch k {
			case "GPU Instance ID":
				current.GI = v
			case "VM Name":
				current.VM = v
			case "VM UUID":
				current.VMUUID = v
			case "vGPU UUID":
				current.UUID = v
			case "vGPU Name":
				current.Profile = v
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no vGPU inventory blocks")
	}
	return out, nil
}
func validBlock(b *VGPUBlock) bool {
	return b != nil && b.Expected >= 0 && b.Expected == len(b.Devices)
}
func knownVM(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "unknown", "n/a", "[n/a]", "unassigned", "-":
		return false
	}
	return true
}
func clean(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "n/a", "[n/a]", "-":
		return ""
	}
	return strings.TrimSpace(v)
}
func vgpuLabels(node, gpu string, v *VGPU) map[string]string {
	t := map[string]string{"node": node, "gpu": gpu, "vgpu_id": v.ID, "gi_id": clean(v.GI), "vm": "unknown", "vm_uuid": clean(v.VMUUID), "vgpu_uuid": clean(v.UUID), "profile": clean(v.Profile)}
	if knownVM(v.VM) {
		t["vm"] = v.VM
	}
	return t
}

type SampleKey struct{ GPU, VGPU, MIG, GI, CI string }

func parseGPM(s string) map[SampleKey]map[string]float64 {
	out := map[SampleKey]map[string]float64{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) != 11 {
			continue
		}
		ok := true
		for _, x := range f[:5] {
			ok = ok && digits(x)
		}
		if !ok {
			continue
		}
		k := SampleKey{f[0], f[1], f[2], f[3], f[4]}
		values := map[string]float64{}
		for i, n := range gpmNames {
			if v, ok := number(f[i+5]); ok && v <= 100 {
				values[n] = v / 100
			}
		}
		if len(values) > 0 {
			out[k] = values
		}
	}
	return out
}

// MIG 'used' means occupied by at least one active vGPU; not a scheduler reservation.
func allocation(gis map[string]GI, b *VGPUBlock) (int, bool) {
	if !validBlock(b) {
		return 0, false
	}
	used := map[string]bool{}
	for _, v := range b.Devices {
		if _, ok := gis[v.GI]; !ok {
			return 0, false
		}
		used[v.GI] = true
	}
	return len(used), true
}

type Metrics struct{ samples map[string][]string }

func newMetrics() *Metrics { return &Metrics{map[string][]string{}} }
func labelString(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := []string{}
	for _, k := range keys {
		v := strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\"", "\\\"").Replace(labels[k])
		parts = append(parts, k+`="`+v+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}
func (m *Metrics) add(name string, labels map[string]string, v float64) {
	m.samples[name] = append(m.samples[name], name+labelString(labels)+" "+strconv.FormatFloat(v, 'g', -1, 64))
}
func (m *Metrics) merge(n *Metrics) {
	for k, v := range n.samples {
		m.samples[k] = append(m.samples[k], v...)
	}
}
func (m *Metrics) text() string {
	keys := []string{}
	for k := range m.samples {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "# TYPE %s gauge\n", k)
		sort.Strings(m.samples[k])
		for _, v := range m.samples[k] {
			b.WriteString(v)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
func flag(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
