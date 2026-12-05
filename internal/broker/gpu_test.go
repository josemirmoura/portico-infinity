package broker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseNVIDIAGPUs(t *testing.T) {
	rows := parseNVIDIAGPUs("NVIDIA GPU, 0000:01:00.0, 16384, 1024, 47, 10\nGPU 2, 0000:02:00.0, 8192, N/A, N/A, 0\n")
	if len(rows) != 2 || rows[0]["vram_total_mib"] != int64(16384) || rows[0]["temperature_c"] != int64(47) {
		t.Fatalf("unexpected metrics: %v", rows)
	}
	if _, exists := rows[1]["temperature_c"]; exists {
		t.Fatal("unavailable temperature must not become zero")
	}
}

func TestAMDGPUMetrics(t *testing.T) {
	root := t.TempDir()
	device := filepath.Join(root, "card0", "device")
	for name, value := range map[string]string{"vendor": "0x1002", "device": "0x73ff", "mem_info_vram_total": "8589934592", "mem_info_vram_used": "1048576", "gpu_busy_percent": "7", "hwmon/hwmon0/temp1_input": "47500"} {
		p := filepath.Join(device, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rows := amdGPUInfo(root)
	if len(rows) != 1 || rows[0]["vram_total_mib"] != int64(8192) || rows[0]["temperature_c"] != 47.5 {
		t.Fatalf("unexpected metrics: %v", rows)
	}
}
