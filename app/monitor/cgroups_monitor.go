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
	accountOK bool // Slurm may return a valid empty Account=.
	partition string
	name      string
	cpus      int
	nodes     int
	totalCPUs int
	checkedAt time.Time
}

func (m jobData) needsRefresh(now time.Time) bool {
	// A running multi-node job can be resized without changing its ID.
	return m.user == "" || !m.accountOK || m.partition == "" || m.name == "" || m.cpus == 0 ||
		(m.nodes > 1 && now.Sub(m.checkedAt) >= time.Minute)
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
		if cached.needsRefresh(time.Now()) {
			lookup, cancel := context.WithTimeout(ctx, 2*time.Second)
			cmd := exec.CommandContext(lookup, jobs.scontrol, "-d", "show", "job", jobId)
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

			meta := parseJobData(jobId, out.String(), cached)
			meta.checkedAt = time.Now()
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

// Merge partial responses into the previous snapshot of the same active job.
func parseJobData(jobID, output string, meta jobData) jobData {
	field := func(key, previous string) string {
		value, err := tryParseScontrolValue(output, key)
		if err != nil || (value == "" && key != "Account") {
			helper.ErrorLogger.Printf("Missing scontrol %s for job %s", key, jobID)
			return previous
		}
		if key == "Account" {
			meta.accountOK = true
		}
		return value
	}
	count := func(key string) int {
		raw := field(key, "")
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
	meta.user, _, _ = strings.Cut(field("UserId", meta.user), "(")
	meta.account = field("Account", meta.account)
	meta.partition = field("Partition", meta.partition)
	meta.name = field("JobName", meta.name)
	nodes, total := count("NumNodes"), count("NumCPUs")
	if nodes > 0 && nodes != meta.nodes {
		meta.nodes, meta.totalCPUs, meta.cpus = nodes, 0, 0
	}
	if total > 0 && total != meta.totalCPUs {
		meta.totalCPUs, meta.cpus = total, 0
	}
	if meta.nodes == 1 {
		meta.cpus = meta.totalCPUs
	} else if meta.nodes > 1 && meta.totalCPUs > 0 {
		host, _ := os.Hostname()
		if local := localCPUs(output, host, meta.nodes, meta.totalCPUs); local > 0 {
			meta.cpus = local
		} else if meta.cpus == 0 {
			helper.ErrorLogger.Printf("Cannot determine CPU_IDs for job %s on %s", jobID, host)
		}
	}
	return meta
}

// Slurm field names start with a capital letter. Keep job parameters like lr=0.01.
func tryParseScontrolValue(input, key string) (string, error) {
	re := regexp.MustCompile(fmt.Sprintf(`(?:^|\s)%s=([^\r\n]*?)(?:\s+[A-Z][\w:/]*=|[\r\n]|$)`, regexp.QuoteMeta(key)))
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

var nodeCPUs = regexp.MustCompile(`(?m)^\s*Nodes=(\S+)\s+CPU_IDs=(\S+)`)

// An unconstrained cgroup can see every CPU on the node. Use Slurm's allocation.
func localCPUs(output, host string, nodes, total int) int {
	short, _, _ := strings.Cut(host, ".")
	all, _ := tryParseScontrolValue(output, "NodeList")
	local := 0
	for _, row := range nodeCPUs.FindAllStringSubmatch(output, -1) {
		n := countCPUs(row[2])
		// Slurm can combine nodes with identical CPU IDs into one hostlist.
		uniform := row[1] == all && total%nodes == 0 && n == total/nodes
		if row[1] == host || row[1] == short || uniform {
			if local != 0 || n <= 0 || n > total-(nodes-1) {
				return 0
			}
			local = n
		}
	}
	return local
}

func countCPUs(ids string) int {
	count, previous := 0, -1
	for _, section := range strings.Split(ids, ",") {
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
		CPUsAllocated: meta.cpus,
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
