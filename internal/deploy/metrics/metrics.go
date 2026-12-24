// Package metrics 采集心跳携带的机器指标。
package metrics

import (
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/host"
	"github.com/shirou/gopsutil/v3/load"
	"github.com/shirou/gopsutil/v3/mem"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

// Collect 采集一次系统指标，单项失败时该项保持零值
func Collect() api.Metrics {
	var m api.Metrics

	if pct, err := cpu.Percent(0, false); err == nil && len(pct) > 0 {
		m.CPUPercent = pct[0]
	}
	if stat, err := mem.VirtualMemory(); err == nil {
		m.MemPercent = stat.UsedPercent
	}
	if parts, err := disk.Partitions(false); err == nil {
		for _, p := range parts {
			u, err := disk.Usage(p.Mountpoint)
			if err != nil {
				continue
			}
			m.Disks = append(m.Disks, api.Disk{
				Mount:       p.Mountpoint,
				UsedPercent: u.UsedPercent,
				TotalBytes:  int64(u.Total),
				FreeBytes:   int64(u.Free),
			})
		}
	}
	if avg, err := load.Avg(); err == nil {
		m.Load1 = avg.Load1
	}
	if up, err := host.Uptime(); err == nil {
		m.UptimeSec = int64(up)
	}
	return m
}
