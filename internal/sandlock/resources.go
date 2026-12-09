// This file reads what the container of the service was given: memory, CPUs
// and the process limit. The runtime derives sandbox limits from it.

package sandlock

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Resources is what the service container was given, read from cgroups
// (falling back to the host when no limit is set).
type Resources struct {
	MemoryBytes  uint64  `json:"memory_bytes"`  // 0 = unknown
	MemorySource string  `json:"memory_source"` // "cgroup", "host" or ""
	CPUs         float64 `json:"cpus"`          // cgroup quota or number of allowed CPUs
	CPUSource    string  `json:"cpu_source"`    // "cgroup" or "affinity"
	AllowedCPUs  []int   `json:"allowed_cpus"`  // this process's affinity mask
	PidsMax      int     `json:"pids_max"`      // 0 = no pids limit found
}

// cgroupRoot and procMeminfo are vars so tests can point them at fixtures.
var (
	cgroupRoot  = "/sys/fs/cgroup"
	procMeminfo = "/proc/meminfo"
)

var (
	resourcesOnce   sync.Once
	cachedResources Resources
)

// ContainerResources returns the container's resources, detected once per
// process (cgroup limits do not change while the container runs).
func ContainerResources() Resources {
	resourcesOnce.Do(func() { cachedResources = detectResources() })
	return cachedResources
}

func detectResources() Resources {
	var r Resources

	hostMem := readMemTotal()
	if lim := readCgroupMemory(); lim > 0 && (hostMem == 0 || lim < hostMem) {
		r.MemoryBytes, r.MemorySource = lim, "cgroup"
	} else if hostMem > 0 {
		r.MemoryBytes, r.MemorySource = hostMem, "host"
	}

	r.AllowedCPUs = allowedCPUs()
	r.CPUs, r.CPUSource = float64(len(r.AllowedCPUs)), "affinity"
	if q := readCgroupCPUQuota(); q > 0 && (r.CPUs == 0 || q < r.CPUs) {
		r.CPUs, r.CPUSource = q, "cgroup"
	}

	r.PidsMax = readCgroupPidsMax()
	return r
}

func readFileTrim(path string) (string, bool) {
	b, err := os.ReadFile(path) //nolint:gosec // The paths are cgroup files, not input.
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

// readCgroupMemory returns the memory limit in bytes, 0 when unlimited or
// unknown. cgroup v2 first, then v1 (whose "unlimited" is a huge number).
func readCgroupMemory() uint64 {
	if s, ok := readFileTrim(filepath.Join(cgroupRoot, "memory.max")); ok {
		if s == "max" {
			return 0
		}
		v, _ := strconv.ParseUint(s, 10, 64)
		return v
	}
	if s, ok := readFileTrim(filepath.Join(cgroupRoot, "memory", "memory.limit_in_bytes")); ok {
		v, _ := strconv.ParseUint(s, 10, 64)
		if v >= 1<<60 { // 1 EiB
			return 0
		}
		return v
	}
	return 0
}

// readCgroupCPUQuota returns the CPU quota in cores (e.g. 2.0), 0 when unlimited.
func readCgroupCPUQuota() float64 {
	if s, ok := readFileTrim(filepath.Join(cgroupRoot, "cpu.max")); ok {
		f := strings.Fields(s)
		if len(f) != 2 || f[0] == "max" {
			return 0
		}
		quota, err1 := strconv.ParseFloat(f[0], 64)
		period, err2 := strconv.ParseFloat(f[1], 64)
		if err1 != nil || err2 != nil || period <= 0 {
			return 0
		}
		return quota / period
	}
	qs, ok1 := readFileTrim(filepath.Join(cgroupRoot, "cpu", "cpu.cfs_quota_us"))
	ps, ok2 := readFileTrim(filepath.Join(cgroupRoot, "cpu", "cpu.cfs_period_us"))
	if !ok1 || !ok2 {
		return 0
	}
	quota, _ := strconv.ParseFloat(qs, 64)
	period, _ := strconv.ParseFloat(ps, 64)
	if quota <= 0 || period <= 0 {
		return 0
	}
	return quota / period
}

// readCgroupPidsMax returns pids.max (v2, then v1), 0 when unlimited.
func readCgroupPidsMax() int {
	for _, p := range []string{filepath.Join(cgroupRoot, "pids.max"), filepath.Join(cgroupRoot, "pids", "pids.max")} {
		if s, ok := readFileTrim(p); ok {
			if s == "max" {
				return 0
			}
			v, _ := strconv.Atoi(s)
			return v
		}
	}
	return 0
}

func readMemTotal() uint64 {
	f, err := os.Open(procMeminfo)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "MemTotal:" {
			kb, _ := strconv.ParseUint(fields[1], 10, 64)
			return kb * 1024
		}
	}
	return 0
}

// FirstCores returns the first count CPUs the process can run on, at most all
// of them. It returns nil when the CPU layout is unknown or count is not
// positive.
func FirstCores(resources Resources, count int) []uint32 {
	if len(resources.AllowedCPUs) == 0 || count <= 0 {
		return nil
	}
	count = min(count, len(resources.AllowedCPUs))
	cores := make([]uint32, count)
	for i := range cores {
		cores[i] = uint32(resources.AllowedCPUs[i]) //nolint:gosec // A CPU index is small and not negative.
	}
	return cores
}
