package opsremote

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MemoryInfo is `free -m` in megabytes.
type MemoryInfo struct {
	TotalMB     int `json:"total_mb"`
	UsedMB      int `json:"used_mb"`
	FreeMB      int `json:"free_mb"`
	AvailableMB int `json:"available_mb"`
	SwapTotalMB int `json:"swap_total_mb"`
	SwapUsedMB  int `json:"swap_used_mb"`
}

// PercentUsed is used memory over total, ignoring cache.
func (m MemoryInfo) PercentUsed() float64 {
	if m.TotalMB <= 0 {
		return 0
	}
	return float64(m.TotalMB-m.AvailableMB) / float64(m.TotalMB) * 100
}

// Filesystem is one line of `df -P`.
type Filesystem struct {
	Device     string  `json:"device"`
	MountPoint string  `json:"mount"`
	SizeKB     int64   `json:"size_kb"`
	UsedKB     int64   `json:"used_kb"`
	AvailKB    int64   `json:"avail_kb"`
	UsePercent float64 `json:"use_percent"`
}

// Process is one row of `ps`.
type Process struct {
	PID     int     `json:"pid"`
	Command string  `json:"command"`
	CPU     float64 `json:"cpu_percent"`
	Memory  float64 `json:"mem_percent"`
	RSSKB   int64   `json:"rss_kb"`
}

// Container is one Docker container as seen from the host.
type Container struct {
	Name         string            `json:"name"`
	Image        string            `json:"image"`
	Status       string            `json:"status"`
	State        string            `json:"state"`
	RestartCount int               `json:"restart_count"`
	ExitCode     int               `json:"exit_code"`
	LogDriver    string            `json:"log_driver,omitempty"`
	LogPath      string            `json:"log_path,omitempty"`
	StateError   string            `json:"state_error,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
}

// SystemSnapshot is everything the system probe returns in one round trip.
type SystemSnapshot struct {
	Hostname     string       `json:"hostname"`
	UptimeSec    float64      `json:"uptime_sec"`
	Load1        float64      `json:"load1"`
	Load5        float64      `json:"load5"`
	Load15       float64      `json:"load15"`
	CPUCores     int          `json:"cpu_cores"`
	CPUUsage     float64      `json:"cpu_usage_percent"`
	CPUPerCore   []float64    `json:"cpu_per_core_percent,omitempty"`
	Memory       MemoryInfo   `json:"memory"`
	MemoryError  string       `json:"memory_error,omitempty"`
	Filesystems  []Filesystem `json:"filesystems"`
	TopProcesses []Process    `json:"top_processes"`
	CollectedAt  time.Time    `json:"collected_at"`
}

// Section separator used by the composite system command. A marker that cannot
// appear in normal command output keeps the parser honest.
const sectionPrefix = "###opsagi:"

// SplitSections turns marker-delimited output into a map. Unknown markers are
// kept; a missing section is simply absent, which callers treat as "the host
// does not answer that question".
func SplitSections(output string) map[string]string {
	sections := map[string]string{}
	current := ""
	var buf strings.Builder

	flush := func() {
		if current != "" {
			sections[current] = strings.TrimRight(buf.String(), "\n")
		}
		buf.Reset()
	}

	for _, line := range strings.Split(output, "\n") {
		if name, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), sectionPrefix); ok {
			flush()
			current = name
			continue
		}
		if current != "" {
			buf.WriteString(line)
			buf.WriteString("\n")
		}
	}
	flush()
	return sections
}

// ParseLoadAvg reads "0.84 0.29 0.10 1/121 112489" from /proc/loadavg.
func ParseLoadAvg(s string) (load1, load5, load15 float64, err error) {
	fields := strings.Fields(strings.TrimSpace(s))
	if len(fields) < 3 {
		return 0, 0, 0, fmt.Errorf("loadavg: expected 3 fields, got %d", len(fields))
	}
	vals := make([]float64, 3)
	for i := 0; i < 3; i++ {
		v, convErr := strconv.ParseFloat(fields[i], 64)
		if convErr != nil {
			return 0, 0, 0, fmt.Errorf("loadavg field %d: %w", i, convErr)
		}
		vals[i] = v
	}
	return vals[0], vals[1], vals[2], nil
}

// ParseUptime reads "123456.78 987654.32" from /proc/uptime.
func ParseUptime(s string) (float64, error) {
	fields := strings.Fields(strings.TrimSpace(s))
	if len(fields) == 0 {
		return 0, fmt.Errorf("uptime: empty")
	}
	return strconv.ParseFloat(fields[0], 64)
}

// ParseMemInfo reads `free -m` output, locating the Mem: and Swap: rows by
// label rather than by position. Localised output can label the rows as
// 内存：/交换：, so the label is matched after trimming either colon form. When
// neither label is recognisable, the first two numeric rows are used in order.
func ParseMemInfo(s string) (MemoryInfo, error) {
	var info MemoryInfo
	foundMem, foundSwap := false, false
	numericRows := make([][]string, 0, 2)

	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}

		switch memLabel(fields[0]) {
		case "mem":
			if len(fields) >= 4 {
				info = memoryRow(fields)
				foundMem = true
			}
			continue
		case "swap":
			if len(fields) >= 3 {
				info.SwapTotalMB = atoi(fields[1])
				info.SwapUsedMB = atoi(fields[2])
				foundSwap = true
			}
			continue
		}

		if len(fields) >= 3 {
			if _, err := strconv.Atoi(fields[1]); err == nil {
				numericRows = append(numericRows, fields)
			}
		}
	}

	consumed := 0
	if !foundMem && len(numericRows) > 0 {
		info = memoryValues(numericRows[0], numericOffset(numericRows[0]))
		foundMem = true
		consumed = 1
	}
	if !foundSwap && len(numericRows) > consumed {
		swap := numericRows[consumed]
		totalAt := numericOffset(swap)
		info.SwapTotalMB = atoi(swap[totalAt])
		info.SwapUsedMB = atoi(swap[totalAt+1])
	}

	if !foundMem {
		return info, fmt.Errorf("meminfo: no memory row")
	}
	if info.TotalMB <= 0 {
		return info, fmt.Errorf("meminfo: total memory is %d MB, want a positive value", info.TotalMB)
	}
	return info, nil
}

// numericOffset returns the first field that is a number. A localised `free`
// row can arrive as `Speicher: 1024 10 1014 ...`; the label is not the total,
// and using offset zero turns a healthy host into "0 MB total".
func numericOffset(fields []string) int {
	if len(fields) == 0 {
		return 0
	}
	if _, err := strconv.Atoi(fields[0]); err == nil {
		return 0
	}

	return 1
}

func memLabel(field string) string {
	label := strings.TrimSuffix(strings.TrimSuffix(field, "："), ":")
	switch strings.ToLower(label) {
	case "mem", "内存":
		return "mem"
	case "swap", "交换":
		return "swap"
	default:
		return ""
	}
}

func memoryRow(fields []string) MemoryInfo {
	return memoryValues(fields, 1)
}

func memoryValues(fields []string, totalAt int) MemoryInfo {
	info := MemoryInfo{
		TotalMB: atoi(fields[totalAt]),
		UsedMB:  atoi(fields[totalAt+1]),
		FreeMB:  atoi(fields[totalAt+2]),
	}
	if len(fields) >= totalAt+6 {
		info.AvailableMB = atoi(fields[totalAt+5])
	} else {
		info.AvailableMB = info.FreeMB
	}
	return info
}

// ParseDF reads `df -P` output. The header row and wrapped continuation lines
// are skipped.
func ParseDF(s string) []Filesystem {
	filesystems := make([]Filesystem, 0, 8)
	for i, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if i == 0 || len(fields) < 6 || fields[0] == "Filesystem" {
			continue
		}
		mount := fields[len(fields)-1]
		fs := Filesystem{
			Device:     fields[0],
			SizeKB:     atoi64(fields[1]),
			UsedKB:     atoi64(fields[2]),
			AvailKB:    atoi64(fields[3]),
			UsePercent: parsePercent(fields[4]),
			MountPoint: mount,
		}
		filesystems = append(filesystems, fs)
	}
	return filesystems
}

// ParsePS reads `ps -eo pid,comm,pcpu,pmem,rss --no-headers` output.
func ParsePS(s string) []Process {
	processes := make([]Process, 0, 16)
	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		cpu, err := strconv.ParseFloat(fields[2], 64)
		if err != nil {
			continue
		}
		mem, err := strconv.ParseFloat(fields[3], 64)
		if err != nil {
			continue
		}
		processes = append(processes, Process{
			PID:     atoi(fields[0]),
			Command: strings.Join(fields[1:len(fields)-3], " "),
			CPU:     cpu,
			Memory:  mem,
			RSSKB:   atoi64(fields[len(fields)-1]),
		})
	}
	return processes
}

// ParseCPUStat computes busy percentage from two /proc/stat first lines.
// The lines are expected newest-last, separated by a newline.
func ParseCPUStat(s string) (float64, error) {
	lines := make([]string, 0, 2)
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "cpu ") {
			lines = append(lines, line)
		}
	}
	if len(lines) < 2 {
		return 0, fmt.Errorf("cpustat: need two samples, got %d", len(lines))
	}
	prev := parseCPULine(lines[0])
	curr := parseCPULine(lines[1])
	totalDelta := curr.total - prev.total
	if totalDelta <= 0 {
		return 0, nil
	}
	idleDelta := curr.idle - prev.idle
	busy := float64(totalDelta-idleDelta) / float64(totalDelta) * 100
	return busy, nil
}

// ParseCPUPerCore computes the busy percentage of every cpuN line. The probe
// samples /proc/stat twice in one round trip, so each core index appears twice
// and the pairs keep their order.
func ParseCPUPerCore(s string) []float64 {
	samples := make(map[int][]cpuSample)
	maxIndex := -1

	for _, line := range strings.Split(s, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[0], "cpu") || fields[0] == "cpu" {
			continue
		}
		index, err := strconv.Atoi(strings.TrimPrefix(fields[0], "cpu"))
		if err != nil || index < 0 {
			continue
		}
		samples[index] = append(samples[index], parseCPULine(line))
		if index > maxIndex {
			maxIndex = index
		}
	}

	if maxIndex < 0 {
		return nil
	}

	perCore := make([]float64, 0, maxIndex+1)
	for index := 0; index <= maxIndex; index++ {
		pair := samples[index]
		if len(pair) < 2 {
			perCore = append(perCore, 0)
			continue
		}
		totalDelta := pair[1].total - pair[0].total
		if totalDelta == 0 {
			perCore = append(perCore, 0)
			continue
		}
		idleDelta := pair[1].idle - pair[0].idle
		perCore = append(perCore, float64(totalDelta-idleDelta)/float64(totalDelta)*100)
	}

	return perCore
}

type cpuSample struct {
	total uint64
	idle  uint64
}

func parseCPULine(line string) cpuSample {
	fields := strings.Fields(line)[1:]
	var s cpuSample
	for i, f := range fields {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			continue
		}
		s.total += v
		// idle and iowait are both "not busy" for our purposes.
		if i == 3 || i == 4 {
			s.idle += v
		}
	}
	return s
}

// ParseContainers reads the inspect format used by Containers:
// "name|restarts|state|exit|image|labels|state_error|log_driver|log_path".
// The last four fields are optional so older formats and tests without them
// keep parsing; a six-field row is still read as the legacy state_error shape.
func ParseContainers(s string) []Container {
	containers := make([]Container, 0, 16)
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 9)
		if len(parts) < 5 {
			continue
		}
		container := Container{
			Name:         strings.TrimPrefix(parts[0], "/"),
			RestartCount: atoi(parts[1]),
			State:        parts[2],
			ExitCode:     atoi(parts[3]),
			Status:       parts[2],
			Image:        parts[4],
		}
		if len(parts) == 6 {
			container.StateError = parseStateError(parts[5])
		}
		if len(parts) == 7 {
			container.Labels = parseContainerLabels(parts[5])
			container.StateError = parseStateError(parts[6])
		}
		if len(parts) >= 8 {
			container.Labels = parseContainerLabels(parts[5])
			container.StateError = parseStateError(parts[6])
			container.LogDriver = strings.TrimSpace(parts[7])
		}
		if len(parts) >= 9 {
			container.LogPath = strings.TrimSpace(parts[8])
		}
		containers = append(containers, container)
	}
	return containers
}

func parseContainerLabels(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "{}" {
		return nil
	}
	labels := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &labels); err != nil || len(labels) == 0 {
		return nil
	}

	return labels
}

const stateErrorWidth = 200

func parseStateError(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return ""
	}
	if unquoted, err := strconv.Unquote(raw); err == nil {
		raw = unquoted
	}
	raw = strings.Join(strings.Fields(raw), " ")
	runes := []rune(raw)
	if len(runes) > stateErrorWidth {
		return string(runes[:stateErrorWidth])
	}
	return raw
}

func atoi(s string) int {
	v, _ := strconv.Atoi(strings.TrimSpace(s))
	return v
}

func atoi64(s string) int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return v
}

func parsePercent(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(s), "%"), 64)
	return v
}
