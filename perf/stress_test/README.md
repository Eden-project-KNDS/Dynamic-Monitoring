# Slurm Stress Workloads

Workloads for exercising the monitor on a Slurm compute node. They are not unit
tests: each one submits a real job and uses cluster resources, so submit them
only where you are allowed to run test workloads.

## CPU and memory (`cpu/`)

`stress_test.c` allocates and touches about 2 GiB of memory, then keeps one CPU
busy for about three minutes.

Requirements: GCC, `make`, and permission to submit jobs with `sbatch`.

```bash
cd cpu
make              # builds ./stress_test
make run_stress   # builds if needed, then submits it with sbatch
```

`make run_stress` requests one CPU, 4 GiB of memory, and a five-minute time
limit. To run the binary directly on an allocated node, use `./stress_test`.

`pid_stres_test.sh` is an `sbatch` script that starts 2000 `sleep` processes in
one job (2 CPUs, 10 minutes), to test the monitor with a job that has many
processes:

```bash
sbatch pid_stres_test.sh
```

## GPU (`gpu/`)

These scripts compile the CUDA programs with `nvcc` on the node if the binary
does not exist yet, so the node needs the CUDA toolkit. Each job requests one
GPU (`--gres=gpu:1`).

| Script | What it does |
|---|---|
| `run_stress_cuda.sh` | Builds `stress_gpu.cu` and keeps one GPU busy for 120 s (2 CPUs, 5-minute limit) |
| `heavy_explosion.sh` | Builds `heavy_explosion.cu` and runs it for 120 s in 4 separate processes on one GPU (8 CPUs) |

```bash
cd gpu
sbatch run_stress_cuda.sh
sbatch heavy_explosion.sh
```

## Cleaning up

Run `make clean` in `cpu/` or `gpu/` to remove the built binaries and the job
`.out`/`.err` files. It reports an error for files that do not exist.
