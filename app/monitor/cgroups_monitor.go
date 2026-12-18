package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	helper "slurm-monitor/helper"
	"strconv"
	"strings"
	"sync"
	"time"
)

// global scontrol path
var ScontrolPath string

// tu znajdują się pliki
const (
	PATH    string = "/sys/fs/cgroup/system.slice/slurmstepd.scope/"
	PATTERN string = "job_"
)

type jobData struct {
	user      string
	account   string
	partition string
	name      string
	cpus      int
	nodes     int
}

type allJobs struct {
	root, scontrol string
	mu             sync.Mutex
	cache          map[string]jobData
}

func NewAllJobs() *allJobs {
	return &allJobs{root: PATH, scontrol: ScontrolPath}
}

func keyExists(m map[string]jobData, key string) bool {
	_, ok := m[key]
	return ok
}

// this function assumes that folderName starts with job_ prefix
func getJobId(folderName string) string {
	return folderName[4:]
}

// Each scan gets its own snapshot. No filesystem or Slurm calls hold the cache lock.
func (jobs *allJobs) scan() (map[string]jobData, error) {
	entries, err := os.ReadDir(jobs.root)
	if err != nil {
		return nil, err
	}
	active := make(map[string]jobData)
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), PATTERN) {
			id := getJobId(entry.Name())
			if n, err := strconv.ParseUint(id, 10, 64); err == nil && n > 0 {
				active[id] = jobs.cache[id]
			}
		}
	}
	return active, nil
}

// Run is the sole cache writer. A slow scontrol never delays a scrape.
func (jobs *allJobs) Run(ctx context.Context) {
	if jobs.scontrol == "" {
		return
	}
	for ctx.Err() == nil {
		jobs.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (jobs *allJobs) refresh(ctx context.Context) {
	active, err := jobs.scan()
	if err != nil {
		return // Preserve metadata across a temporary cgroup outage.
	}
	jobs.mu.Lock()
	previous := jobs.cache
	jobs.cache = active
	jobs.mu.Unlock()
	for id := range previous {
		if !keyExists(active, id) {
			helper.GeneralLogger.Printf("Job %s ended", id)
		}
	}
	for jobId, cached := range active {
		if ctx.Err() != nil {
			break
		}
		if cached.user == "" || (cached.nodes <= 1 && cached.cpus <= 0) {
			lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
			cmd := exec.CommandContext(lookup, jobs.scontrol, "show", "job", jobId)
			cmd.WaitDelay = 100 * time.Millisecond
			var out, stderr bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &stderr

			err := cmd.Run()
			cancel()
			if err != nil {
				helper.ErrorLogger.Printf("Couldn't get scontrol data for job %s: %v; stderr: %s", jobId, err, strings.TrimSpace(stderr.String()))
				continue
			}

			meta := parseJobData(jobId, out.String())
			jobs.mu.Lock()
			jobs.cache[jobId] = meta
			jobs.mu.Unlock()

			if cached.user == "" && meta.user != "" {
				helper.GeneralLogger.Printf("Found new job: %s USER: %s ACCOUNT: %s PARTITION: %s NAME: %s\n",
					jobId, meta.user, meta.account, meta.partition, meta.name)
			}
		}
	}
}

func parseJobData(jobID, output string) (meta jobData) {
	field := func(key string) string {
		value, err := tryParseScontrolValue(output, key)
		if err != nil || (value == "" && key != "Account") {
			helper.ErrorLogger.Printf("Missing scontrol %s for job %s", key, jobID)
		}
		return value
	}
	count := func(key string) int {
		raw := field(key)
		if raw == "" {
			return 0
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			helper.ErrorLogger.Printf("Invalid scontrol %s=%q for job %s", key, raw, jobID)
			return 0
		}
		return n
	}
	meta.user, _, _ = strings.Cut(field("UserId"), "(")
	meta.account = field("Account")
	meta.partition = field("Partition")
	meta.name = field("JobName")
	meta.nodes = count("NumNodes")
	if meta.nodes == 1 {
		meta.cpus = count("NumCPUs")
	}
	return meta
}

// parseScontrolValue wyciąga wartość klucza w formacie Key=Value z wyjścia scontrol
func tryParseScontrolValue(input, key string) (string, error) {
	re := regexp.MustCompile(fmt.Sprintf(`(?:^|\s)%s=([^\r\n]*?)(?:\s+[\w:/]+=|[\r\n]|$)`, regexp.QuoteMeta(key)))
	matches := re.FindStringSubmatch(input)
	if len(matches) > 1 {
		return strings.TrimSpace(matches[1]), nil
	}
	return "", fmt.Errorf("Couldn't find key `%s`", key)
}

// tryReadCGroupsAsUint reads a cgroup file that holds a single number, e.g. memory.current.
// A missing file (e.g. memory.peak on kernels < 5.19) returns an error.
func tryReadCGroupsAsUint(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("Couldn't read the file at the path `%s`: %w", path, err)
	}
	raw := strings.TrimSpace(string(data))
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("Couldn't parse the input %q at `%s` as a uint: %w", raw, path, err)
	}
	return value, nil
}

// tryReadMemoryLimit reads memory.max. cgroup v2 writes "max" when the job has no
// memory limit; that is returned as 0, which the exporter treats as "no limit".
func tryReadMemoryLimit(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("couldn't read the file at the path `%s`: %w", path, err)
	}
	raw := strings.TrimSpace(string(data))
	if raw == "max" {
		return 0, nil
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("couldn't parse the input %q at `%s` as a uint: %w", raw, path, err)
	}
	return value, nil
}

// peakMissingOnce logs a missing memory.peak file (Linux kernels < 5.19) only once.
var peakMissingOnce sync.Once

// tryReadStatValue reads one "key value" line from a cgroup file such as cpu.stat.
func tryReadStatValue(path, key string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("Couldn't read file at `%s`: %w", path, err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == key {
			value, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("Couldn't parse value %q for key `%s` at `%s`: %w", fields[1], key, path, err)
			}
			return value, nil
		}
	}
	return 0, fmt.Errorf("Didn't find key `%s` at path `%s`", key, path)
}

func localCPUs(meta jobData, dir string) int {
	if meta.nodes <= 1 {
		return meta.cpus
	}
	// NumCPUs covers the entire job. Count local ranges such as 0-3,8,12-15.
	data, err := os.ReadFile(dir + "cpuset.cpus.effective")
	if err != nil {
		return 0
	}
	count, previous := 0, -1
	for _, section := range strings.Split(strings.TrimSpace(string(data)), ",") {
		first, last, span := strings.Cut(section, "-")
		lo, err := strconv.Atoi(first)
		if err != nil || lo <= previous {
			return 0
		}
		hi := lo
		if span {
			hi, err = strconv.Atoi(last)
			if err != nil || hi < lo {
				return 0
			}
		}
		count += hi - lo + 1
		previous = hi
	}
	return count
}

func readJobStat(jobId string, meta jobData, dir string) JobStat {
	dirMemoryCurrent := dir + "memory.current"
	memoryCurrent, memoryCurrentErr := tryReadCGroupsAsUint(dirMemoryCurrent)
	if memoryCurrentErr != nil {
		helper.ErrorLogger.Printf("Couldn't read memory.current for job %s: %v", jobId, memoryCurrentErr)
	}

	dirMemoryPeak := dir + "memory.peak"
	memoryPeak, memoryPeakErr := tryReadCGroupsAsUint(dirMemoryPeak)
	if errors.Is(memoryPeakErr, os.ErrNotExist) {
		peakMissingOnce.Do(func() {
			helper.GeneralLogger.Printf("memory.peak is missing (Linux kernel < 5.19?), peak memory won't be exported: %v", memoryPeakErr)
		})
	} else if memoryPeakErr != nil {
		helper.ErrorLogger.Printf("Couldn't read memory.peak for job %s: %v", jobId, memoryPeakErr)
	}

	dirMemoryMax := dir + "memory.max"
	memoryMax, memoryMaxErr := tryReadMemoryLimit(dirMemoryMax)
	if memoryMaxErr != nil {
		helper.ErrorLogger.Printf("Couldn't read memory.max for job %s: %v", jobId, memoryMaxErr)
	}

	dirCPUStat := dir + "cpu.stat"
	cpuUsage, cpuUsageErr := tryReadStatValue(dirCPUStat, "usage_usec")
	if cpuUsageErr != nil {
		helper.ErrorLogger.Printf("Couldn't read cpu.stat usage_usec for job %s: %v", jobId, cpuUsageErr)
	}

	return JobStat{
		JobID:         jobId,
		User:          meta.user,
		Account:       meta.account,
		Partition:     meta.partition,
		Name:          meta.name,
		CPUsAllocated: localCPUs(meta, dir),
		CPUUsageUsec:  cpuUsage,
		MemoryCurrent: memoryCurrent,
		MemoryPeak:    memoryPeak,
		MemoryLimit:   memoryMax,

		CPUUsageValid:      cpuUsageErr == nil,
		MemoryCurrentValid: memoryCurrentErr == nil,
		MemoryPeakValid:    memoryPeakErr == nil,
		MemoryLimitValid:   memoryMaxErr == nil,
	}
}

// Jobs reports live readings and distinguishes a healthy empty node from a failed scan.
func (jobs *allJobs) Jobs() ([]JobStat, bool) {
	active, err := jobs.scan()
	if err != nil {
		helper.ErrorLogger.Printf("Couldn't read cgroups at %s: %v", jobs.root, err)
		return nil, false
	}
	healthy := true
	stats := make([]JobStat, 0, len(active))
	for id, meta := range active {
		dir := filepath.Join(jobs.root, PATTERN+id) + string(os.PathSeparator)
		stat := readJobStat(id, meta, dir)
		if !stat.CPUUsageValid || !stat.MemoryCurrentValid || !stat.MemoryLimitValid {
			if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
				continue // The job ended during collection.
			}
			healthy = false
		}
		stats = append(stats, stat)
	}
	return stats, healthy
}
