package monitor

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	helper "slurm-monitor/helper"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestKeyExists(t *testing.T) {
	jobs := map[string]jobData{"123": {user: "alice"}}

	if !keyExists(jobs, "123") {
		t.Fatal("keyExists returned false for a present key")
	}
	if keyExists(jobs, "456") {
		t.Fatal("keyExists returned true for a missing key")
	}
}

func TestGetJobId(t *testing.T) {
	if got := getJobId("job_12345"); got != "12345" {
		t.Fatalf("getJobId() = %q, want %q", got, "12345")
	}
}

func TestParseScontrolValue(t *testing.T) {
	input := "JobId=123 UserId=alice(1000) Account= JobName=simulation run Partition=compute"
	tests := []struct {
		name    string
		key     string
		want    string
		wantErr bool
	}{
		{name: "user id with parenthesized uid", key: "UserId", want: "alice(1000)"},
		{name: "job name", key: "JobName", want: "simulation run"},
		{name: "empty account", key: "Account", want: ""},
		{name: "missing key", key: "NumCPUs", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := tryParseScontrolValue(input, test.key)
			if (err != nil) != test.wantErr {
				t.Fatalf("tryParseScontrolValue(%q) error = %v, wantErr %v", test.key, err, test.wantErr)
			}
			if got != test.want {
				t.Errorf("tryParseScontrolValue(%q) = %q, want %q", test.key, got, test.want)
			}
		})
	}
}

func TestCgroupHealthWithoutScontrol(t *testing.T) {
	jobs := &allJobs{root: filepath.Join(t.TempDir(), "cgroups")}
	if _, ok := jobs.Jobs(); ok {
		t.Fatal("missing cgroup root reported as healthy")
	}
	if err := os.Mkdir(jobs.root, 0o700); err != nil {
		t.Fatal(err)
	}
	if stats, ok := jobs.Jobs(); !ok || len(stats) != 0 {
		t.Fatal("empty cgroup root should be healthy")
	}
	dir := filepath.Join(jobs.root, "job_123")
	writeCgroupFile(t, filepath.Join(dir, "cpu.stat"), "usage_usec 42\n")
	if stats, ok := jobs.Jobs(); ok || len(stats) != 1 || stats[0].CPUUsageUsec != 42 {
		t.Fatal("incomplete scan must preserve valid usage and report failure")
	}
	writeCgroupFile(t, filepath.Join(dir, "memory.current"), "4096\n")
	writeCgroupFile(t, filepath.Join(dir, "memory.max"), "max\n")
	stats, ok := jobs.Jobs()
	if !ok || len(stats) != 1 || stats[0].JobID != "123" || stats[0].CPUsAllocated != 0 {
		t.Fatalf("scan should recover without scontrol or memory.peak: %+v", stats)
	}
}

func TestMultiNodeAllocation(t *testing.T) {
	for set, want := range map[string]int{"0-3,6,9-10": 7, "0-3,3-4": 0, "4-2": 0, "": 0} {
		got := countCPUs(set)
		if got != want {
			t.Errorf("CPU_IDs %q: got %d local CPUs, want %d", set, got, want)
		}
	}
	const output = "NodeList=n[1-2]\n   Nodes=n1 CPU_IDs=0-1 Mem=128\n   Nodes=n2 CPU_IDs=0-3 Mem=128\n"
	for host, want := range map[string]int{"n1": 2, "n2.example": 4, "n10": 0} {
		if got := localCPUs(output, host, 2, 6); got != want {
			t.Errorf("host %s: got %d local CPUs, want %d", host, got, want)
		}
	}
	const grouped = "NodeList=n[1-2]\n   Nodes=n[1-2] CPU_IDs=0-1 Mem=128"
	if localCPUs(grouped, "n1", 2, 4) != 2 || localCPUs(grouped, "n1", 2, 6) != 0 {
		t.Fatal("only accept a common allocation consistent with the job total")
	}
	if localCPUs("Nodes=n1 CPU_IDs=0-23", "n1", 2, 4) != 0 {
		t.Fatal("local allocation exceeds the entire job")
	}
}

func TestPartialJobMetadata(t *testing.T) {
	now := time.Now()
	first := parseJobData("42", "JobName=train lr=0.01 batch=32\nUserId=alice(1) NumNodes=1 NumCPUs=4", jobData{})
	if !first.needsRefresh(now) || first.name != "train lr=0.01 batch=32" {
		t.Fatalf("missing account and partition must be retried: %+v", first)
	}
	next := parseJobData("42", "Partition=gpu Account= NumNodes=1", first)
	if next.needsRefresh(now) || next.cpus != 4 || next.name != first.name || next.user != "alice" {
		t.Fatalf("partial refresh dropped known data or rejected an empty account: %+v", next)
	}
	multi := parseJobData("42", "NumNodes=2 NumCPUs=8", next)
	if multi.cpus != 0 {
		t.Fatal("a multi-node job needs local CPU IDs, not the previous single-node allocation")
	}
	multi = parseJobData("42", "NodeList=n[1-2]\n Nodes=n[1-2] CPU_IDs=0-3 Mem=128", multi)
	multi.checkedAt = now
	if multi.needsRefresh(now) || multi.cpus != 4 {
		t.Fatalf("missing allocation did not recover: %+v", multi)
	}
	if !multi.needsRefresh(now.Add(time.Minute)) {
		t.Fatal("a cached multi-node allocation must be checked again after a minute")
	}
	if got := parseJobData("42", "NumNodes=2 NumCPUs=6", multi); got.cpus != 0 {
		t.Fatal("changed job total must invalidate cached CPU IDs")
	}
}

func TestTryReadCGroupsAsUint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.current")
	if err := os.WriteFile(path, []byte(" 4096\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := tryReadCGroupsAsUint(path); err != nil || got != 4096 {
		if err == nil {
			t.Errorf("tryReadCGroupsAsUint() = %d, want 4096", got)
		} else {
			t.Errorf("tryReadCGroupsAsUint() parse error")
		}
	}
	if err := os.WriteFile(path, []byte("not-a-number\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tryReadCGroupsAsUint(path); !errors.Is(err, strconv.ErrSyntax) {
		t.Errorf("tryReadCGroupsAsUint() error = %v, want wrapped syntax error", err)
	}
	if _, err := tryReadCGroupsAsUint(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tryReadCGroupsAsUint() error = %v, want wrapped missing-file error", err)
	}
}

func TestTryReadStatValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cpu.stat")
	content := "usage_usec 1200\nuser_usec 700\nsystem_usec 500\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, err := tryReadStatValue(path, "usage_usec"); err != nil || got != 1200 {
		if err == nil {
			t.Errorf("tryReadStatValue() = %d, want 1200", got)
		} else {
			t.Errorf("tryReadStatValue() parse error")
		}
	}
	if _, err := tryReadStatValue(path, "missing_key"); err == nil {
		t.Errorf("tryReadStatValue() didn't bail for an absent key")
	}
	if _, err := tryReadStatValue(filepath.Join(t.TempDir(), "missing"), "usage_usec"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tryReadStatValue() error = %v, want wrapped missing-file error", err)
	}
	if err := os.WriteFile(path, []byte("usage_usec not-a-number\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tryReadStatValue(path, "usage_usec"); !errors.Is(err, strconv.ErrSyntax) {
		t.Errorf("tryReadStatValue() error = %v, want wrapped syntax error", err)
	}
}

func TestReadJobStatIndependentFields(t *testing.T) {
	dir := t.TempDir()
	for file, content := range map[string]string{
		"memory.current": "0\n",
		"memory.max":     "17\n",
		"cpu.stat":       "usage_usec not-a-number\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := readJobStat("123", jobData{user: "alice", cpus: 4}, dir+string(os.PathSeparator))
	if got.JobID != "123" || got.User != "alice" || got.CPUsAllocated != 4 {
		t.Fatalf("readJobStat() lost job metadata: %+v", got)
	}
	if !got.MemoryCurrentValid || got.MemoryCurrent != 0 || !got.MemoryLimitValid || got.MemoryLimit != 17 {
		t.Errorf("readJobStat() lost valid readings: %+v", got)
	}
	if got.CPUUsageValid || got.MemoryPeakValid {
		t.Errorf("readJobStat() marked unavailable readings as valid: %+v", got)
	}
}

func writeCgroupFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTryReadMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "memory.max")

	for _, test := range []struct {
		content string
		want    uint64
	}{
		{content: "max\n", want: 0}, // cgroup v2: no limit
		{content: "1073741824\n", want: 1073741824},
	} {
		if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := tryReadMemoryLimit(path)
		if err != nil || got != test.want {
			t.Errorf("tryReadMemoryLimit(%q) = (%d, %v), want (%d, nil)", test.content, got, err, test.want)
		}
	}

	if err := os.WriteFile(path, []byte("unlimited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tryReadMemoryLimit(path); !errors.Is(err, strconv.ErrSyntax) {
		t.Errorf("tryReadMemoryLimit(invalid) error = %v, want wrapped syntax error", err)
	}
	if _, err := tryReadMemoryLimit(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tryReadMemoryLimit(missing) error = %v, want wrapped missing-file error", err)
	}
}

func TestReadJobStatQuietOnNoLimitAndNoPeak(t *testing.T) {
	var logs bytes.Buffer
	helper.GeneralLogger.SetOutput(&logs)
	helper.ErrorLogger.SetOutput(&logs)
	t.Cleanup(func() {
		helper.GeneralLogger.SetOutput(os.Stderr)
		helper.ErrorLogger.SetOutput(os.Stderr)
	})
	peakMissingOnce = sync.Once{} // another test may have used it already

	// A job on gpunode3: no memory limit and no memory.peak (kernel 5.15).
	dir := t.TempDir()
	for file, content := range map[string]string{
		"memory.current": "4096\n",
		"memory.max":     "max\n",
		"cpu.stat":       "usage_usec 1000\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for range 3 { // three scrapes
		got := readJobStat("144", jobData{}, dir+string(os.PathSeparator))
		if !got.MemoryLimitValid || got.MemoryLimit != 0 {
			t.Errorf("memory.max=max should be a valid 0 (no limit), got %+v", got)
		}
		if got.MemoryPeakValid {
			t.Errorf("missing memory.peak should be invalid, got %+v", got)
		}
	}

	out := logs.String()
	if n := strings.Count(out, "memory.peak is missing"); n != 1 {
		t.Errorf("want the missing memory.peak logged once over 3 scrapes, got %d:\n%s", n, out)
	}
	if strings.Contains(out, "memory.max") || strings.Contains(out, "Error Logger") {
		t.Errorf("no errors expected for a job without a memory limit, got:\n%s", out)
	}
}
