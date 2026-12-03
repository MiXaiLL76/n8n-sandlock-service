package sandlock

import (
	"os"
	"path/filepath"
	"testing"
)

func writeFixture(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func withFixtures(t *testing.T, cgroup map[string]string, meminfo string) {
	t.Helper()
	prevRoot, prevMem := cgroupRoot, procMeminfo
	t.Cleanup(func() { cgroupRoot, procMeminfo = prevRoot, prevMem })
	cgroupRoot = t.TempDir()
	writeFixture(t, cgroupRoot, cgroup)
	procMeminfo = filepath.Join(t.TempDir(), "meminfo")
	writeFixture(t, filepath.Dir(procMeminfo), map[string]string{"meminfo": meminfo})
}

const meminfo64G = "MemTotal:       67108864 kB\nMemFree:        1 kB\n"

func TestDetectResourcesCgroupV2(t *testing.T) {
	withFixtures(t, map[string]string{
		"memory.max": "12884901888\n",
		"cpu.max":    "800000 100000\n",
		"pids.max":   "200\n",
	}, meminfo64G)
	r := detectResources()
	if r.MemoryBytes != 12<<30 || r.MemorySource != "cgroup" {
		t.Errorf("memory = %d (%s)", r.MemoryBytes, r.MemorySource)
	}
	// The quota of 8 CPUs counts only on a machine with more than 8.
	if len(r.AllowedCPUs) > 8 && (r.CPUs != 8 || r.CPUSource != "cgroup") {
		t.Errorf("cpus = %v (%s)", r.CPUs, r.CPUSource)
	}
	if r.PidsMax != 200 {
		t.Errorf("pids = %d", r.PidsMax)
	}
}

func TestDetectResourcesUnlimitedFallsBackToHost(t *testing.T) {
	withFixtures(t, map[string]string{
		"memory.max": "max\n",
		"cpu.max":    "max 100000\n",
		"pids.max":   "max\n",
	}, meminfo64G)
	r := detectResources()
	if r.MemoryBytes != 64<<30 || r.MemorySource != "host" {
		t.Errorf("memory = %d (%s), want host MemTotal", r.MemoryBytes, r.MemorySource)
	}
	if r.CPUSource != "affinity" || int(r.CPUs) != len(r.AllowedCPUs) {
		t.Errorf("cpus = %v (%s), want affinity count %d", r.CPUs, r.CPUSource, len(r.AllowedCPUs))
	}
	if r.PidsMax != 0 {
		t.Errorf("pids = %d, want 0", r.PidsMax)
	}
}

func TestDetectResourcesCgroupV1(t *testing.T) {
	withFixtures(t, map[string]string{
		"memory/memory.limit_in_bytes": "2147483648\n",
		"cpu/cpu.cfs_quota_us":         "50000\n",
		"cpu/cpu.cfs_period_us":        "100000\n",
		"pids/pids.max":                "300\n",
	}, meminfo64G)
	r := detectResources()
	if r.MemoryBytes != 2<<30 || r.CPUs != 0.5 || r.PidsMax != 300 {
		t.Errorf("v1 detection: %+v", r)
	}

	withFixtures(t, map[string]string{
		"memory/memory.limit_in_bytes": "9223372036854771712\n", // v1 "unlimited"
		"cpu/cpu.cfs_quota_us":         "-1\n",
		"cpu/cpu.cfs_period_us":        "100000\n",
	}, meminfo64G)
	r = detectResources()
	if r.MemorySource != "host" || r.CPUSource != "affinity" {
		t.Errorf("v1 unlimited must fall back: %+v", r)
	}
}

func TestFirstCores(t *testing.T) {
	resources := Resources{AllowedCPUs: []int{2, 3, 5}}
	if got := FirstCores(resources, 2); len(got) != 2 || got[0] != 2 || got[1] != 3 {
		t.Errorf("FirstCores(2) = %v", got)
	}
	if got := FirstCores(resources, 9); len(got) != 3 {
		t.Errorf("FirstCores(9) = %v, want all three", got)
	}
	if got := FirstCores(resources, 0); got != nil {
		t.Errorf("FirstCores(0) = %v, want nil", got)
	}
}
