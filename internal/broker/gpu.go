package broker

import (
	"context"
	"encoding/csv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/josemirmoura/mcp-vps-agent-gateway/internal/hostexec"
)

func gpuInfo(ctx context.Context) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	gpus := amdGPUInfo(hostexec.SystemPath("/sys"))
	out, err := hostexec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=name,pci.bus_id,memory.total,memory.used,temperature.gpu,utilization.gpu",
		"--format=csv,noheader,nounits").Output()
	status := "unavailable"
	if err == nil && len(out) <= 65536 {
		gpus = append(gpus, parseNVIDIAGPUs(string(out))...)
		status = "ok"
	}
	return map[string]any{"gpus": gpus, "nvidia_status": status}
}

func parseNVIDIAGPUs(data string) []map[string]any {
	rows := make([]map[string]any, 0)
	reader := csv.NewReader(strings.NewReader(data))
	reader.TrimLeadingSpace = true
	reader.FieldsPerRecord = 6
	for len(rows) < 32 {
		row, err := reader.Read()
		if err != nil {
			break
		}
		gpu := map[string]any{"vendor": "NVIDIA", "name": strings.TrimSpace(row[0]), "pci_bus_id": strings.TrimSpace(row[1])}
		for i, key := range []string{"vram_total_mib", "vram_used_mib", "temperature_c", "utilization_percent"} {
			if n, err := strconv.ParseInt(strings.TrimSpace(row[i+2]), 10, 64); err == nil && n >= 0 {
				gpu[key] = n
			}
		}
		rows = append(rows, gpu)
	}
	return rows
}

func readGPUAttribute(root *os.Root, path string) string {
	f, err := root.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 128))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func amdGPUInfo(sysPath string) []map[string]any {
	rows := make([]map[string]any, 0)
	root, err := os.OpenRoot(sysPath)
	if err != nil {
		return rows
	}
	defer root.Close()
	cards, _ := fs.Glob(root.FS(), "class/drm/card[0-9]*")
	for _, card := range cards {
		if len(rows) >= 32 {
			break
		}
		if _, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(card), "card")); err != nil {
			continue
		}
		device := filepath.Join(card, "device")
		if readGPUAttribute(root, filepath.Join(device, "vendor")) != "0x1002" {
			continue
		}
		gpu := map[string]any{"vendor": "AMD", "drm_card": filepath.Base(card), "pci_device_id": readGPUAttribute(root, filepath.Join(device, "device"))}
		for attr, key := range map[string]string{"mem_info_vram_total": "vram_total_mib", "mem_info_vram_used": "vram_used_mib", "gpu_busy_percent": "utilization_percent"} {
			if n, err := strconv.ParseInt(readGPUAttribute(root, filepath.Join(device, attr)), 10, 64); err == nil && n >= 0 {
				if attr != "gpu_busy_percent" {
					n /= 1048576
				}
				gpu[key] = n
			}
		}
		sensors, _ := fs.Glob(root.FS(), filepath.Join(device, "hwmon", "hwmon*", "temp1_input"))
		for _, sensor := range sensors {
			if n, err := strconv.ParseInt(readGPUAttribute(root, sensor), 10, 64); err == nil {
				gpu["temperature_c"] = float64(n) / 1000
				break
			}
		}
		rows = append(rows, gpu)
	}
	return rows
}
