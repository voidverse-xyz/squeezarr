package engine

import (
	"context"
	"encoding/xml"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"squeezarr/v2/internal/media"
)

// Only read metrics for locally discovered devices. A missing measurement
// stays nil. In particular, video engine load is not GPU load or session count.
func SampleDevices(devices []media.Device) []media.Telemetry {
	if len(devices) == 0 {
		return nil
	}
	var samples []media.Telemetry
	for _, g := range discover() {
		if !slices.ContainsFunc(devices, func(d media.Device) bool { return d.ID == g.device.ID }) {
			continue
		}
		v := media.Telemetry{ID: g.device.ID}
		if g.uuid != "" {
			v = sampleNVIDIA(g)
		} else {
			v.GPUPercent = percent(readAttribute(g.sys + "/gpu_busy_percent"))
			v.VideoPercent = percent(readAttribute(g.sys + "/vcn_busy_percent"))
			v.MemoryBytes = memory(readAttribute(g.sys+"/mem_info_vram_used"), 1)
			v.MemoryLimitBytes = memory(readAttribute(g.sys+"/mem_info_vram_total"), 1)
		}
		if v.MemoryLimitBytes != nil && (*v.MemoryLimitBytes == 0 || v.MemoryBytes != nil && *v.MemoryBytes > *v.MemoryLimitBytes) {
			v.MemoryBytes, v.MemoryLimitBytes = nil, nil
		}
		samples = append(samples, v)
	}
	return samples
}

func percent(s string) *float64 {
	value, err := strconv.ParseFloat(strings.TrimSuffix(s, " %"), 64)
	if err != nil || math.IsNaN(value) || value < 0 || value > 100 {
		return nil
	}
	return &value
}

func memory(s string, unit int64) *int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64/unit {
		return nil
	}
	n *= unit
	return &n
}

const nvidiaSMI = "/usr/bin/nvidia-smi"

type measurement struct {
	last   time.Time
	busy   bool
	sample media.Telemetry
}

var nvidiaSamples = map[string]measurement{}
var sampleLock sync.Mutex

// Worker heartbeats must not depend on a driver utility finishing. Coalesce
// concurrent polls and stop displaying a stale reading if the driver stalls.
func sampleNVIDIA(g gpu) media.Telemetry {
	sampleLock.Lock()
	defer sampleLock.Unlock()
	key := g.uuid
	m := nvidiaSamples[key]
	if !m.busy && time.Since(m.last) > 3*time.Second {
		m.busy = true
		nvidiaSamples[key] = m
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			data := &boundedBuffer{remaining: 512 << 10}
			sample := media.Telemetry{ID: g.device.ID}
			if err := (command{binary: nvidiaSMI}).run(ctx, nil, 0, []string{g.device.ID}, data); err == nil {
				readNVIDIA(data.buf.Bytes(), g.uuid, &sample)
			}
			sampleLock.Lock()
			nvidiaSamples[key] = measurement{last: time.Now(), sample: sample}
			sampleLock.Unlock()
		}()
	}
	if m.sample.ID != g.device.ID || time.Since(m.last) > 10*time.Second {
		return media.Telemetry{ID: g.device.ID}
	}
	return m.sample
}

func readNVIDIA(data []byte, uuid string, result *media.Telemetry) {
	var report struct {
		Devices []struct {
			UUID  string `xml:"uuid"`
			Load  string `xml:"utilization>gpu_util"`
			Video string `xml:"utilization>encoder_util"`
			Used  string `xml:"fb_memory_usage>used"`
			Total string `xml:"fb_memory_usage>total"`
		} `xml:"gpu"`
	}
	if xml.Unmarshal(data, &report) != nil || len(report.Devices) != 1 || report.Devices[0].UUID != uuid {
		return
	}
	device := report.Devices[0]
	result.GPUPercent = percent(device.Load)
	result.VideoPercent = percent(device.Video)
	if s, ok := strings.CutSuffix(device.Used, " MiB"); ok {
		result.MemoryBytes = memory(s, 1<<20)
	}
	if s, ok := strings.CutSuffix(device.Total, " MiB"); ok {
		result.MemoryLimitBytes = memory(s, 1<<20)
	}
}
