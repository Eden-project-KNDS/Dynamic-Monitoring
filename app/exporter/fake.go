package exporter

import (
	"time"

	monitor "slurm-monitor/monitor"
)

// FakeSource returns made-up data, so the exporter can be developed without Slurm or a GPU.
type FakeSource struct{}

// fakeStart lets the fake CPU counters grow over time, like real ones.
var fakeStart = time.Now()

func (FakeSource) GPUs() []monitor.GPUStat {
	return []monitor.GPUStat{
		{Index: 0, UUID: "GPU-fake-0", Attribution: "single", UtilPercent: 95, JobID: "1001", MemoryUsed: 30 << 30, UtilPercentValid: true, MemoryUsedValid: true},
		{Index: 1, UUID: "GPU-fake-1", Attribution: "single", UtilPercent: 0, JobID: "1001", MemoryUsed: 0, UtilPercentValid: true, MemoryUsedValid: true}, // allocated but idle
		{Index: 2, UUID: "GPU-fake-2", Attribution: "single", UtilPercent: 40, JobID: "1002", MemoryUsed: 10 << 30, UtilPercentValid: true, MemoryUsedValid: true},
		{Index: 3, UUID: "GPU-fake-3", Attribution: "no_process", UtilPercent: 0, JobID: "", MemoryUsed: 0, UtilPercentValid: true, MemoryUsedValid: true}, // no compute processes
	}
}

func (FakeSource) Jobs() ([]monitor.JobStat, bool) {
	elapsed := time.Since(fakeStart).Seconds()

	return []monitor.JobStat{
		{
			JobID: "1001", User: "alice", Account: "lab-a", Partition: "gpu", Name: "train",
			CPUUsageUsec:  uint64(elapsed * 3.5 * 1e6), // ~3.5 of 4 cores busy
			CPUsAllocated: 4,
			MemoryCurrent: 20 << 30,
			MemoryPeak:    24 << 30,
			MemoryLimit:   64 << 30,

			CPUUsageValid:      true,
			MemoryCurrentValid: true,
			MemoryPeakValid:    true,
			MemoryLimitValid:   true,
		},
		{
			JobID: "1002", User: "bob", Account: "lab-b", Partition: "gpu", Name: "notebook",
			CPUUsageUsec:  uint64(elapsed * 0.5 * 1e6), // ~0.5 of 8 cores busy: wasted CPU
			CPUsAllocated: 8,
			MemoryCurrent: 2 << 30,
			MemoryPeak:    3 << 30,
			MemoryLimit:   0, // no limit

			CPUUsageValid:      true,
			MemoryCurrentValid: true,
			MemoryPeakValid:    true,
			MemoryLimitValid:   true,
		},
	}, true
}
