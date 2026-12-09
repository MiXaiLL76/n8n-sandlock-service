// This file reads the CPU affinity of the process on Linux.

package sandlock

import "golang.org/x/sys/unix"

// allowedCPUs lists the CPUs this process may run on (its affinity mask).
func allowedCPUs() []int {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil
	}
	var cpus []int
	for i := 0; i < len(set)*64; i++ {
		if set.IsSet(i) {
			cpus = append(cpus, i)
		}
	}
	return cpus
}
