# Scalability test

Is a test meant to detect regressions in the Kueue's overall scheduling capabilities.

# Components
In order to achieve this the following components are used:

## Runner

An application able to:
- generate a set of Kueue specific objects based on a config following the schema of [generator.yaml](./configs/baseline/generator.yaml)
- mimic the execution of the workloads
- monitor the created object and generate execution statistics based on the received events

Optionally it's able to run an instance of [minimalkueue](#minimalkueue) in a dedicated [envtest](https://book.kubebuilder.io/reference/envtest.html) environment.

## MinimalKueue

A light version of the Kueue's controller manager consisting only of the core controllers and the scheduler.

It is designed to offer the Kueue scheduling capabilities without any additional components which may flood the optional cpu profiles taken during it's execution.


## Checker

Checks the results of a performance-scheduler against a set of expected value defined as [rangespec.yaml](configs/baseline/rangespec.yaml).
The check also fails when a class of the range spec has no results, or when the recorder dropped workload events.

# Usage

## Run in an existing cluster

```bash
make run-performance-scheduler-in-cluster
```

Will run a performance-scheduler scenario against an existing cluster (connectable by the host's default kubeconfig), and store the resulting artifacts in `$(PROJECT_DIR)/artifacts/run-performance-scheduler-in-cluster`.

The generation config to be used can be set in `SCALABILITY_GENERATOR_CONFIG` by default using `$(PROJECT_DIR)/test/performance/scheduler/configs/baseline/generator.yaml`

Setting `SCALABILITY_SCRAPE_INTERVAL` to an interval value and `SCALABILITY_SCRAPE_URL` to an URL exposing kueue's metrics will cause the scalability runner to scrape that URL every interval and store the results in `$(PROJECT_DIR)/artifacts/run-performance-scheduler-in-cluster/metricsDump.tgz`.

Check [installation guide](https://kueue.sigs.k8s.io/docs/installation) for cluster and [observability](https://kueue.sigs.k8s.io/docs/installation/#add-metrics-scraping-for-prometheus-operator).

## Run with minimalkueue

```bash
make run-performance-scheduler
```

Will run a performance-scheduler scenario against an [envtest](https://book.kubebuilder.io/reference/envtest.html) environment
and an instance of minimalkueue.
The resulting artifacts are stored in `$(PROJECT_DIR)/artifacts/run-performance-scheduler`.

The generation config to be used can be set in `SCALABILITY_GENERATOR_CONFIG` by default using `$(PROJECT_DIR)/test/performance/scheduler/configs/baseline/generator.yaml`

The generator supports nested Cohorts through `children`. Workload submission can be staged with `initialDelayMs` and `creationIntervalMs`, and ClusterQueue
resource sharing can be limited with `borrowingLimit` and `lendingLimit`.

Setting `SCALABILITY_CPU_PROFILE=1` will generate a cpuprofile of minimalkueue in `$(PROJECT_DIR)/artifacts/run-performance-scheduler/minimalkueue.cpu.prof`

With `cpuProfileCount <= 0`, `--withCPUProfile` records one profile for the full process lifetime. With `cpuProfileCount > 0`, it records the configured number of scheduled profiles.

To collect profiles only during selected scheduling windows, pass the profiling options through `SCALABILITY_EXTRA_ARGS`:

```bash
SCALABILITY_CPU_PROFILE=1 \
SCALABILITY_EXTRA_ARGS="\
  --cpuProfileStartDelay=180s \
  --cpuProfileCount=2 \
  --cpuProfileDuration=10s \
  --cpuProfileInterval=5s" \
make run-performance-scheduler
```

This example waits 180 seconds, records two 10-second profiles, and sleeps 5 seconds
between profiles. The files are written as `minimalkueue.cpu.001.prof`, `minimalkueue.cpu.002.prof`.

Setting `SCALABILITY_KUEUE_LOGS=1` will save the logs of minimalkueue in `$(PROJECT_DIR)/artifacts/run-performance-scheduler/minimalkueue.out.log` and `$(PROJECT_DIR)/artifacts/run-performance-scheduler/minimalkueue.err.log`

The `qps` and `burst` values are applied to both the runner and MinimalKueue.
Without them, the runner uses the envtest client defaults (QPS 1000, burst 2000) and MinimalKueue uses its own (QPS 50, burst 100).

Setting `SCALABILITY_SCRAPE_INTERVAL` to an interval value (e.g. `1s`) will expose the metrics of `minimalkueue` and have them collected by the scalability runner in `$(PROJECT_DIR)/artifacts/run-performance-scheduler/metricsDump.tgz` every interval.

## Run performance-scheduler test

```bash
make test-performance-scheduler
```

Runs the performance-scheduler with minimalkueue and checks the results against `$(PROJECT_DIR)/test/performance/scheduler/configs/baseline/rangespec.yaml`

## Scrape result

The scrape result `metricsDump.tgz` contains a set of `<ts>.prometheus` files, where `ts` is the millisecond representation of the epoch time at the moment each scrape was stared and can be used during the import in a visualization tool.
The runner also tries one more scrape when the run ends.

If an instance of [VictoriaMetrics](https://docs.victoriametrics.com/) listening at `http://localhost:8428` is used, a metrics dump can be imported like:

```bash
 TMPDIR=$(mktemp -d)
 tar -xf ./artifacts/run-performance-scheduler/metricsDump.tgz -C $TMPDIR
 for file in ${TMPDIR}/*.prometheus; do timestamp=$(basename "$file" .prometheus);  curl -vX POST -T "$file" http://localhost:8428/api/v1/import/prometheus?timestamp="$timestamp"; done
 rm -r $TMPDIR

```

## TAS (Topology Aware Scheduling) Tests

The performance test framework supports TAS features using the same infrastructure with the `--enableTAS` flag. TAS tests measure performance with:
- Hierarchical topology (blocks → racks → nodes)
- Nodes with topology labels
- Workloads with topology constraints (required, preferred, balanced)

### Run TAS tests

```bash
# Run with minimalkueue in envtest
make run-tas-performance-scheduler

# Run in existing cluster
make run-tas-performance-scheduler-in-cluster

# Run and validate against thresholds
make test-tas-performance-scheduler
```

Same environment variables as standard tests apply (`SCALABILITY_CPU_PROFILE`, `SCALABILITY_KUEUE_LOGS`, etc.).
Results are stored in `$(PROJECT_DIR)/artifacts/run-tas-performance-scheduler/`.

### TAS configuration

TAS config (`configs/tas/generator.yaml`) extends the standard format with:

```yaml
topology:
  name: "default-topology"
  levels:
    - name: rack
      count: 10
      nodeLabel: "cloud.provider.com/topology-rack"
    - name: node
      count: 64
      nodeLabel: "kubernetes.io/hostname"
      capacity:
        cpu: "96"
        memory: "256Gi"

resourceFlavor:
  name: "tas-flavor"
  nodeLabel: "tas-node-group"

cohorts:
  # TAS workloads add:
  # - podCount: number of pods (default 1)
  # - tasConstraint: "required", "preferred", or "balanced"
  # - tasLevel: topology level label
  # - sliceSize: pods per slice for balanced placement
```

Performance thresholds are defined in `configs/tas/rangespec.yaml`.

## TAS with DRA Tests

The TAS with DRA config (`configs/tas-dra/generator.yaml`) runs the TAS workloads with every
pod claiming DRA devices, so each scheduling cycle runs the per-node device feasibility check.
The `--enableDRA` flag enables `KueueDRADeviceFeasibility` in minimalkueue and maps the generated
DeviceClass to the `perf.example.com/gpu` quota resource.

The config extends the TAS format with:

```yaml
dra:
  devicesPerNode: 8          # devices in the ResourceSlice of each generated node

cohorts:
  # queue sets add deviceNominalQuota and deviceBorrowingLimit
  # TAS workloads add devices: the number of devices each pod claims
```

No kube-scheduler runs, so ResourceClaims are never allocated.
Kueue still holds the devices of admitted Workloads, which can limit later admissions.

```bash
make run-tas-dra-performance-scheduler
make test-tas-dra-performance-scheduler
```

Performance thresholds are defined in `configs/tas-dra/rangespec.yaml`.

The config `configs/tas-dra-attributes/generator.yaml` runs the same scenario with devices that
carry string and version attributes, as a GPU driver publishes, and a DeviceClass selector that
reads the device type as well as the driver. It sets two more fields:

```yaml
dra:
  deviceAttributes:          # attributes set on every device, in the driver's domain
    type: {string: gpu}
    driverVersion: {version: 550.0.0}
  deviceClassSelector: >-    # CEL selector of the DeviceClass, matching the driver by default
    device.driver == 'gpu.perf.example.com' &&
    device.attributes['gpu.perf.example.com'].type == 'gpu'
```

```bash
make run-tas-dra-attributes-performance-scheduler
make test-tas-dra-attributes-performance-scheduler
```

Performance thresholds are defined in `configs/tas-dra-attributes/rangespec.yaml`. They are loose because no CI job runs this config yet.

## Admission Fair Sharing Tests

The AFS config (`configs/afs/generator.yaml`) runs 2 cohorts of 10 ClusterQueues, each with
10 LocalQueues competing under `UsageBasedAdmissionFairSharing`. The `--enableAdmissionFairSharing`
flag sets the `admissionFairSharing` config in minimalkueue with `usageSamplingInterval: 10s` and
`usageHalfLifeTime: 1m`. Every LocalQueue gets the same workload mix, so the test measures the
scheduling overhead of AFS rather than fairness between tenants.

Queue sets accept two extra fields:

```yaml
localQueuesCount: 10                           # LocalQueues per ClusterQueue, workloads are spread round-robin
admissionMode: UsageBasedAdmissionFairSharing  # spec.admissionScope.admissionMode of the ClusterQueue
```

```bash
make run-afs-performance-scheduler
make test-afs-performance-scheduler
```

Performance thresholds are defined in `configs/afs/rangespec.yaml`. They are provisional until CI history exists.

## Fair Sharing

Setting `SCALABILITY_ENABLE_FAIR_SHARING=1` passes `--enableFairSharing`, which sets the `fairSharing`
config in minimalkueue so the scheduler orders entries and preempts by fair share. Adding
`SCALABILITY_ENABLE_FAIR_SHARING_REFILL=1` also enables the `FairSharingRefill` feature gate.
Without it, Fair Sharing runs with the gate disabled whatever its default, so the two settings stay comparable.
Refill only applies under Fair Sharing, so minimalkueue refuses to start with the gate but without Fair Sharing.
Both variables apply to `run-performance-scheduler` and the other `run-<config>-performance-scheduler` targets,
which start minimalkueue. The `*-in-cluster` and MultiKueue targets ignore them, and the thresholds in
`rangespec.yaml` were measured without Fair Sharing. Unset the enable variables to disable them; any non-empty value,
including `0`, enables them.

With refill enabled, `SCALABILITY_REFILL_BUDGET=<n>` overrides the per-cycle refill budget for testing; it is not a
configuration field. A value of `0` exercises the refill path without pulling in any Workload. If unset, the scheduler
default is used. For example:

```bash
SCALABILITY_ENABLE_FAIR_SHARING=1 SCALABILITY_ENABLE_FAIR_SHARING_REFILL=1 SCALABILITY_REFILL_BUDGET=2 make run-tas-performance-scheduler
```

### TAS scenarios for refill

Two TAS configs exercise refill with and without topology contention. They have no `rangespec.yaml`
and no make target of their own; run them through `SCALABILITY_TAS_GENERATOR_CONFIG`:

- `configs/tas-contended/generator.yaml`: 16 ClusterQueues whose nominal quota adds up to twice the topology's
  capacity, with host-sized and half-rack workloads that must stay within one node or one rack. The topology,
  not quota, decides whether a workload is admitted.
- `configs/tas-backlog/generator.yaml`: one ClusterQueue with a deep backlog that borrows the quota of 15
  others, in a topology with room for all of it. This is the control without topology contention.

In both, workloads run longer than the 1 s default batch period of the inadmissible requeue. With shorter
runtimes, a full ClusterQueue waits idle for its next requeue, so the run would measure that wait rather than
the scheduler.

```bash
SCALABILITY_ENABLE_FAIR_SHARING=1 SCALABILITY_ENABLE_FAIR_SHARING_REFILL=1 \
  SCALABILITY_TAS_GENERATOR_CONFIG=$PWD/test/performance/scheduler/configs/tas-contended/generator.yaml \
  SCALABILITY_EXTRA_ARGS="--qps=1000 --burst=2000" make run-tas-performance-scheduler
```

### Preemption-heavy scenarios for refill

Three configs make preemption the dominant activity under Fair Sharing. Each has 5 cohorts of 20 ClusterQueues
with a nominal quota of 20. They have no `rangespec.yaml` and no make target of their own; run them through
`SCALABILITY_GENERATOR_CONFIG`:

- `configs/preemption-reclaim-burst/generator.yaml`: half of the ClusterQueues borrow the whole cohort, then
  the other half, which cannot borrow, reclaims its nominal quota. Only borrowed workloads are preempted.
- `configs/preemption-fair-sharing/generator.yaml`: all workloads have the same priority. Two ClusterQueues
  borrow the whole cohort, then three waves of ClusterQueues arrive with demand above their nominal quota.
- `configs/preemption-high-priority-burst/generator.yaml`: no ClusterQueue can borrow. Low-priority workloads
  fill the nominal quota, then high-priority workloads arrive in every ClusterQueue and preempt them.

As in the TAS scenarios, workloads run longer than the batch period of the inadmissible requeue. The
`num evictions` column of `wlStates.csv` gives the evictions of each workload.

```bash
SCALABILITY_ENABLE_FAIR_SHARING=1 SCALABILITY_ENABLE_FAIR_SHARING_REFILL=1 \
  SCALABILITY_GENERATOR_CONFIG=$PWD/test/performance/scheduler/configs/preemption-reclaim-burst/generator.yaml \
  SCALABILITY_EXTRA_ARGS="--qps=1000 --burst=2000" make run-performance-scheduler
```
