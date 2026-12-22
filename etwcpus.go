package main

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// CPU overview: for each CPU the measured interrupt load, which devices are pinned to it by policy
// and what actually runs there. This shows which CPUs are busy and which are free.

const etwBarCells = 10
const etwBarFull = 0.25 // share of the CPU time at which the bar is full

// etwCPUPinned returns per CPU the devices whose "Specified Processors" policy includes that CPU.
func etwCPUPinned(devs []Device) map[int][]string {
	pinned := map[int][]string{}
	for i := range devs {
		d := &devs[i]
		if d.DevicePolicy != IrqPolicySpecifiedProcessors {
			continue
		}
		name := etwDeviceName(d)
		for cpu := range 64 {
			if Has(d.AssignmentSetOverride, Bits(1)<<uint(cpu)) && !slices.Contains(pinned[cpu], name) {
				pinned[cpu] = append(pinned[cpu], name)
			}
		}
	}
	return pinned
}

// etwCPURanges formats CPU numbers as "0-13,15,20-23".
func etwCPURanges(cpus []int) string {
	var parts []string
	for i := 0; i < len(cpus); {
		j := i
		for j+1 < len(cpus) && cpus[j+1] == cpus[j]+1 {
			j++
		}
		if j == i {
			parts = append(parts, strconv.Itoa(cpus[i]))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", cpus[i], cpus[j]))
		}
		i = j + 1
	}
	return strings.Join(parts, ",")
}

func etwLoadBar(load float64) string {
	filled := int(min(load/etwBarFull, 1)*etwBarCells + 0.5)
	if load > 0 {
		filled = max(filled, 1)
	}
	var b strings.Builder
	for i := range etwBarCells {
		switch {
		case i >= filled:
			b.WriteByte('.')
		case etwPlainCells:
			b.WriteByte('#')
		default:
			b.WriteString(etwBlock())
		}
	}
	return b.String()
}

// etwCPUOverview returns the lines of the CPU overview. CPUs without load and policy only appear
// as a list in the last line. owners comes from etwModuleOwners.
func etwCPUOverview(snap *etwSnapshot, devs []Device, owners map[string]etwOwner, n, maxRows int) []string {
	type cpuRow struct {
		cpu    int
		stat   *etwCPURow
		load   float64
		pinned []string
	}
	pinned := etwCPUPinned(devs)
	statOf := map[int]*etwCPURow{}
	for i := range snap.CPUs {
		statOf[snap.CPUs[i].CPU] = &snap.CPUs[i]
	}

	var rows []cpuRow
	var quiet []int
	for cpu := range n {
		r := cpuRow{cpu: cpu, stat: statOf[cpu], pinned: pinned[cpu]}
		if r.stat != nil {
			r.load = r.stat.ISRShare + r.stat.DPCShare
		}
		if r.load >= 0.0005 || len(r.pinned) > 0 {
			rows = append(rows, r)
		} else {
			quiet = append(quiet, cpu)
		}
	}

	var out []string
	if len(rows) == 0 {
		return []string{"(no interrupt load measured yet)"}
	}
	// If space is short, the CPUs with the highest load remain; the display stays sorted by CPU.
	hidden := 0
	if len(rows) > maxRows {
		byLoad := slices.Clone(rows)
		slices.SortFunc(byLoad, func(x, y cpuRow) int { return cmp.Compare(y.load, x.load) })
		keep := map[int]bool{}
		for _, r := range byLoad[:maxRows] {
			keep[r.cpu] = true
		}
		hidden = len(rows) - maxRows
		rows = slices.DeleteFunc(rows, func(r cpuRow) bool { return !keep[r.cpu] })
	}

	out = append(out, fmt.Sprintf("\x1b[1m%3s  %2s  %4s  %6s  %6s  %-*s  %-28s  %s\x1b[0m", "CPU", "L3", "core", "ISR %", "DPC %", etwBarCells, "load", "Pinned by policy", "Measured on this CPU"))
	for _, r := range rows {
		l3, core := "", ""
		for _, c := range cs.CPU {
			if int(c.LogicalProcessorIndex) == r.cpu {
				l3, core = strconv.Itoa(int(c.LastLevelCacheIndex)), strconv.Itoa(int(c.CoreIndex))
				break
			}
		}
		isr, dpc := 0.0, 0.0
		var measured []string
		if r.stat != nil {
			isr, dpc = r.stat.ISRShare*100, r.stat.DPCShare*100
			// Same source (e.g. ISR and DPC of the same device) in one entry; noise below 0.05 % is dropped.
			type share struct{ isr, dpc float64 }
			byName := map[string]*share{}
			var order []string
			for _, w := range r.stat.Why {
				if w.BusyShare < 0.0005 {
					continue
				}
				name := etwSourceName(owners, w.Module, w.Kind)
				if byName[name] == nil {
					byName[name] = &share{}
					order = append(order, name)
				}
				if w.Kind == etwISR {
					byName[name].isr += w.BusyShare * 100
				} else {
					byName[name].dpc += w.BusyShare * 100
				}
			}
			for i, name := range order {
				if i == 3 {
					break
				}
				var parts []string
				if s := byName[name]; s.isr >= 0.05 {
					parts = append(parts, fmt.Sprintf("ISR %.1f %%", s.isr))
				}
				if s := byName[name]; s.dpc >= 0.05 {
					parts = append(parts, fmt.Sprintf("DPC %.1f %%", s.dpc))
				}
				measured = append(measured, fmt.Sprintf("%s (%s)", name, strings.Join(parts, ", ")))
			}
		}
		pin := strings.Join(r.pinned, ", ")
		if len(r.pinned) > 1 {
			pin = fmt.Sprintf("%s +%d", r.pinned[0], len(r.pinned)-1)
		}
		out = append(out, fmt.Sprintf("%3d  %2s  %4s  %6.2f  %6.2f  %s  %-28s  %s", r.cpu, l3, core, isr, dpc, etwLoadBar(r.load), etwClip(pin, 28), strings.Join(measured, "; ")))
	}
	if hidden > 0 {
		out = append(out, fmt.Sprintf("... %d more CPUs with load or policy", hidden))
	}
	if len(quiet) > 0 {
		out = append(out, fmt.Sprintf("\x1b[2mNo interrupt load, no policy: CPUs %s\x1b[0m", etwCPURanges(quiet)))
	}
	return out
}
