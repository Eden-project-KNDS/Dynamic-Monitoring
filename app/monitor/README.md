# Monitor Data Sources

This package supplies GPU and Slurm job data to the Prometheus exporter.

## GPU data

`gpu_monitor.go` initializes NVIDIA's NVML library and reads utilization,
memory (`GetMemoryInfo_v2`, rounded down to MiB), temperature, power, and device
UUID from each visible GPU. A GPU's job
is found from the processes running on it: `/proc/<pid>/cgroup` contains the
job's `job_<id>` directory, and the `job_` prefix is stripped. The exporter
reports utilization, used memory and job attribution. If NVML cannot initialize
or no devices are visible, GPU collection returns no GPU samples and the HTTP
server can continue serving job metrics.

## Slurm jobs and cgroups

`cgroups_monitor.go` discovers directories named `job_<id>` under the hard-coded
path `/sys/fs/cgroup/system.slice/slurmstepd.scope/`. Each scrape reads CPU
and memory usage from cgroup v2, even if Slurm is unavailable. The exporter
omits invalid readings and reports failed scans through `eden_cgroups_up`.

A background loop runs `scontrol -d show job` for jobs with missing details.
Single-node jobs use `NumCPUs`. For multi-node jobs Eden counts the local
`CPU_IDs` reported by Slurm and rechecks them after a minute to catch resizes.
If it cannot identify the local allocation,
it omits the metric. An unrestricted cgroup can see every CPU on the node.

## Current limitations

- A reserved GPU without a running process has an empty `job_id`, so an idle
  reserved GPU cannot yet be told apart from a free one.
- Only a subset of the fields and metrics in the architecture specification is
  currently collected or exported.
- The cgroup path is hard-coded.

For the metric contract and implementation status, see
[`Documentation/DOCUMENTATION.md`](../../Documentation/DOCUMENTATION.md).
