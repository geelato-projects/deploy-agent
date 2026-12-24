package metrics

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

func TestCollectReportsMachineMetrics(t *testing.T) {
	m := Collect()
	if m.MemPercent < 0 || m.UptimeSec <= 0 || len(m.Disks) == 0 {
		t.Fatalf("metrics: %+v", m)
	}
	for _, d := range m.Disks {
		if d.Mount == "" || d.TotalBytes < 0 || d.FreeBytes < 0 {
			t.Fatalf("disk: %+v", d)
		}
	}

	// 心跳请求体里的字段名就是面板读取的契约
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back api.Metrics
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	again, _ := json.Marshal(back)
	if string(data) != string(again) {
		t.Fatalf("round trip changed the payload\n%s\n%s", data, again)
	}
	for _, field := range []string{`"cpu_percent"`, `"mem_percent"`, `"disks"`, `"mount"`, `"used_percent"`, `"load1"`, `"uptime_sec"`} {
		if !strings.Contains(string(data), field) {
			t.Errorf("payload lacks %s: %s", field, data)
		}
	}
}
