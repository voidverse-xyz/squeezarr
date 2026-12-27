package remote

import (
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
)

var startedAt = time.Now()

// Uptime measures this service, while load is the host's one-minute average.
// The monitor derives GPU availability from verified encoders. Do not
// accept self-reported availability or invent utilisation measurements.
type Metrics struct {
	Telemetry           []media.Telemetry `json:"telemetry,omitempty"`
	Platform            string            `json:"platform"`
	Architecture        string            `json:"architecture"`
	Hostname            string            `json:"hostname"`
	Cores               int               `json:"cores"`
	Load                *float64          `json:"load"`
	UptimeSeconds       int64             `json:"uptimeSeconds"`
	ConnectedAt         int64             `json:"connectedAt"`
	CPUPercent          float64           `json:"cpuPercent"`
	MemoryBytes         int64             `json:"memoryBytes,string"`
	MemoryLimitBytes    int64             `json:"memoryLimitBytes,string"`
	AvailableBytes      int64             `json:"availableBytes,string"`
	GPUAvailable        bool              `json:"gpuAvailable"`
	GPUPercent          *float64          `json:"gpuPercent"`
	GPUMemoryBytes      *int64            `json:"gpuMemoryBytes,string"`
	GPUMemoryLimitBytes *int64            `json:"gpuMemoryLimitBytes,string"`
	ScratchRecovery     bool              `json:"scratchRecovery"`
	RecoveredScratch    int               `json:"recoveredScratch"`
	UnresolvedScratch   int               `json:"unresolvedScratch"`
}

func (m Metrics) valid() bool {
	return m.Platform == "linux" && identifier.MatchString(m.Architecture) && label(m.Hostname) &&
		m.Cores > 0 && m.Cores <= 1<<20 && (m.Load == nil || (*m.Load >= 0 && *m.Load <= 1e9)) &&
		m.UptimeSeconds >= 0 && m.ConnectedAt > 0 && m.CPUPercent >= 0 && m.CPUPercent <= 1e6 &&
		m.MemoryBytes >= 0 && m.MemoryLimitBytes >= 0 && m.AvailableBytes >= 0 &&
		!m.GPUAvailable && m.GPUPercent == nil && m.GPUMemoryBytes == nil && m.GPUMemoryLimitBytes == nil &&
		m.RecoveredScratch >= 0 && m.UnresolvedScratch >= 0
}

func (m Metrics) clone() Metrics {
	m.Telemetry = slices.Clone(m.Telemetry)
	if m.Load != nil {
		load := *m.Load
		m.Load = &load
	}
	return m
}

// The runner runs in its own cgroup. CPU is measured in percent of one core,
// as in container statistics. A missing or unlimited memory limit is zero.
type meter struct {
	last       time.Time
	cpuUS      int64
	recovery   bool
	recovered  int
	unresolved int
}

var local struct {
	sync.Mutex
	meter  meter
	latest Metrics
}

// Resources reports the local monitor's cgroup consumption. Multiple browser
// polls in one second share a measurement. Disk space is root-specific and
// should be read separately on the monitor.
func Resources() Metrics {
	local.Lock()
	defer local.Unlock()
	if time.Since(local.meter.last) >= time.Second {
		local.latest = local.meter.resources()
	}
	return local.latest.clone()
}

func (m *meter) sample(dir *os.File, devices []media.Device) (Metrics, error) {
	free, err := available(dir)
	if err != nil {
		return Metrics{}, err
	}
	sample := m.resources()
	sample.Telemetry = engine.SampleDevices(devices)
	sample.AvailableBytes = free
	sample.ScratchRecovery = m.recovery
	sample.RecoveredScratch = m.recovered
	sample.UnresolvedScratch = m.unresolved
	return sample, nil
}

func (m *meter) resources() Metrics {
	now := time.Now()
	hostname, _ := os.Hostname()
	if !label(hostname) {
		hostname = "unknown"
	}
	sample := Metrics{
		Hostname: hostname, Platform: runtime.GOOS, Architecture: runtime.GOARCH, Cores: runtime.NumCPU(),
		Load: loadAverage(), UptimeSeconds: int64(now.Sub(startedAt) / time.Second), ConnectedAt: startedAt.UnixMilli(),
		MemoryBytes: cgroupValue("memory.current", ""), MemoryLimitBytes: cgroupValue("memory.max", ""),
	}
	usage := cgroupValue("cpu.stat", "usage_usec")
	elapsed := now.Sub(m.last).Microseconds()
	if usage > 0 && m.cpuUS > 0 && usage >= m.cpuUS && elapsed > 0 {
		sample.CPUPercent = 100 * float64(usage-m.cpuUS) / float64(elapsed)
	}
	m.last, m.cpuUS = now, usage
	return sample
}

func loadAverage() *float64 {
	raw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return nil
	}
	first, _, _ := strings.Cut(string(raw), " ")
	value, err := strconv.ParseFloat(first, 64)
	if err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}

func cgroupValue(filename, key string) int64 {
	data, err := os.ReadFile("/sys/fs/cgroup/" + filename)
	if err != nil {
		return 0
	}
	value := strings.TrimSpace(string(data))
	if key != "" {
		for line := range strings.Lines(value) {
			name, raw, _ := strings.Cut(strings.TrimSpace(line), " ")
			if name == key {
				value = raw
				break
			}
		}
	}
	v, err := strconv.ParseInt(value, 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func (m Metrics) validTelemetry(devices []media.Device) bool {
	if len(m.Telemetry) > len(devices) {
		return false
	}
	seen := make(map[string]bool)
	for _, s := range m.Telemetry {
		if seen[s.ID] || !slices.ContainsFunc(devices, func(d media.Device) bool { return d.ID == s.ID }) {
			return false
		}
		seen[s.ID] = true
		for _, v := range []*float64{s.GPUPercent, s.VideoPercent} {
			if v != nil && !(*v >= 0 && *v <= 100) {
				return false
			}
		}
		if s.MemoryBytes != nil && *s.MemoryBytes < 0 || s.MemoryLimitBytes != nil && (*s.MemoryLimitBytes <= 0 || s.MemoryBytes != nil && *s.MemoryBytes > *s.MemoryLimitBytes) {
			return false
		}
	}
	return true
}
