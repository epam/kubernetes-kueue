# KEP-12100: Partial Replica ScaleUp for ElasticJob

<!-- toc -->
- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
    - [Story 1 (graceful scale up handling)](#story-1-graceful-scale-up-handling)
    - [Story 2 (opportunistic scale up)](#story-2-opportunistic-scale-up)
    - [Story 3 (multi-podset RayJob)](#story-3-multi-podset-rayjob)
    - [Story 4: an evicted job keeps its last target as the floor](#story-4-an-evicted-job-keeps-its-last-target-as-the-floor)
  - [Risks and Mitigations](#risks-and-mitigations)
    - [Admins may roll back past the release that reads the stored floor](#admins-may-roll-back-past-the-release-that-reads-the-stored-floor)
    - [A MultiKueue worker may not keep the stored floor](#a-multikueue-worker-may-not-keep-the-stored-floor)
    - [Users who can update a Workload can change its stored floor](#users-who-can-update-a-workload-can-change-its-stored-floor)
- [Design Details](#design-details)
  - [Baseline and target semantics](#baseline-and-target-semantics)
  - [Stored floor](#stored-floor)
    - [Terminology](#terminology)
    - [API](#api)
    - [Validation](#validation)
    - [Handling](#handling)
    - [Rollout](#rollout)
    - [MultiKueue workers and rollback targets](#multikueue-workers-and-rollback-targets)
  - [Enablement](#enablement)
    - [Features](#features)
    - [ElasticJob ScaleUp Annotation](#elasticjob-scaleup-annotation)
  - [Scheduler / Flavorassignment](#scheduler--flavorassignment)
  - [Opportunistic scale up when capacity is freed](#opportunistic-scale-up-when-capacity-is-freed)
    - [WorkloadSlice Name](#workloadslice-name)
    - [StrictFIFO Constraint](#strictfifo-constraint)
    - [Example:  Two-Step Scale Up under Quota Constraints](#example--two-step-scale-up-under-quota-constraints)
      - [Step 1: Scale Up from 5 to 10 (Quota Constraint: 7), partial admission of scale up](#step-1-scale-up-from-5-to-10-quota-constraint-7-partial-admission-of-scale-up)
      - [Step 2: Scale Up to 12 (Quota Constraint: 7), scale up isn't admitted](#step-2-scale-up-to-12-quota-constraint-7-scale-up-isnt-admitted)
      - [Step 3: Quota increases to 12, opportunistic scale up when capacity is freed](#step-3-quota-increases-to-12-opportunistic-scale-up-when-capacity-is-freed)
      - [Step 4: Scale Down (e.g. from 12 to 8)](#step-4-scale-down-eg-from-12-to-8)
  - [Probe lifecycle](#probe-lifecycle)
  - [Eviction and readmission behavior](#eviction-and-readmission-behavior)
  - [RayJob/RayService/RayCluster controller](#rayjobrayserviceraycluster-controller)
  - [Job integration](#job-integration)
  - [Partial ScaleUp for multiple PodSets](#partial-scaleup-for-multiple-podsets)
    - [Order-Based policy (<code>order-based</code>)](#order-based-policy-order-based)
      - [Example of RayJob with multiple PodSets](#example-of-rayjob-with-multiple-podsets)
  - [Test Plan](#test-plan)
    - [Unit Tests](#unit-tests)
    - [Integration tests](#integration-tests)
    - [E2E tests](#e2e-tests)
  - [Graduation Criteria](#graduation-criteria)
- [Implementation History](#implementation-history)
- [Limitations](#limitations)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
<!-- /toc -->

## Summary

Add an optional way of allowing partial scale up for elastic workloads if the full scale up could not be admitted due to quota constraints. This feature is supported by the `RayJob`, `RayService`, and `RayCluster` integrations (since v0.20) and by the `batch/v1 Job` integration (since v0.21). The `SparkApplication` integration supports it on main, in no release yet.
Kueue stores the lowest count at which it may admit an elastic PodSet in `spec.podSets[i].partialScaleUp.minCount`, separate from the classic partial admission `minCount`.

## Motivation

In elastic workloads (such as RayJob with autoscaling), jobs dynamically scale up their pod counts during execution. When a scale-up request cannot be fully satisfied due to cluster quota constraints, rejecting the scale-up request entirely leaves available quota unused. Conversely, admitting a scale-up request partially allows the workload to make progress with the currently available resources while waiting for additional capacity.

Currently, Kueue keeps the lowest count it may admit for an elastic PodSet in `spec.podSets[i].minCount`.
That field is also the classic partial admission minimum ([KEP-420](../420-partial-admission/README.md)), so one value carries two meanings, and users hit the gaps between them:

- a scale-down below the stored minimum failed API validation until [#16742](https://github.com/kubernetes-sigs/kueue/pull/16742) and [#19249](https://github.com/kubernetes-sigs/kueue/pull/19249) added caps for it;
- a job rescaled before its first admission either stays suspended or is admitted partially on its first admission ([#19351](https://github.com/kubernetes-sigs/kueue/issues/19351));
- a SparkApplication that was partially preempted and then evicted can wait for its full count and stay suspended, depending on the order in which its Pods change;
- an elastic job cannot use classic partial admission, because the two features would write the same field.

This KEP moves the elastic floor into its own PodSet field, and rolls it out without breaking upgrades, rollbacks, or MultiKueue workers.

### Goals

- Provide an opt-in mechanism for elastic jobs to partially scale up when requested scale-up capacity exceeds available quota.
- Opportunistically scale up the remaining requested pods as quota becomes available.
- Support multi-podset elastic jobs (e.g., RayJob with multiple worker groups).
- Support partial scale up for `batch/v1 Job`, `RayJob`, `RayService`, and `RayCluster` integrations.
- Store the elastic floor separately from the classic partial admission `minCount`.
- Keep stored floors across upgrades, rollbacks to a supported release, and MultiKueue workers on a supported release.

### Non-Goals

- Partial admission of the initial Workload, as partial scale up applies only once the job's target count exceeds the count admitted so far.
- Keeping the Pods of a multi-host RayCluster worker replica (`NumOfHosts > 1`) together when ungating. Only single-host worker replicas are supported.
- Changing how a scale-down lowers the stored floor. The floor keeps following scale-downs, as it does today. A floor that stays at the first admitted count is a separate proposal (see [Alternatives](#alternatives)).
- Using classic partial admission and elastic partial scale-up on the same Job.

## Proposal

Using partial admission mechanism to support partial scale up for elastic workloads (`batch/v1 Job`, `RayJob`, `RayService`, `RayCluster`).

### User Stories

#### Story 1 (graceful scale up handling)

As a user running an autoscaled job (like a RayJob), when my job requests to scale up (e.g. from 1000 to 5000 pods) but the cluster only has capacity for a fraction of the scale-up request (e.g., 2000 more pods), I want Kueue to gracefully admit the scale-up up to the available capacity (admitting 2000 additional pods) rather than rejecting the scale-up request entirely.

#### Story 2 (opportunistic scale up)

As a user running an elastic job (like a RayJob), when my job is admitted with partial capacity due to resource constraints, I want the job to dynamically scale up to its full requested capacity as soon as other workloads complete and resources become available in the cluster, maximizing resource utilization and reducing the job's overall completion time.

#### Story 3 (multi-podset RayJob)

As a user of a multi-podset RayJob (which defines a head pod and multiple worker groups, potentially targeting different resource flavors or node groups like reservation, on-demand, or spot), I want to enable partial admission such that Kueue reduces the worker groups sequentially starting from the least critical (e.g., spot or low-priority worker groups defined last in the spec) while preserving the capacity of the more critical worker groups.

#### Story 4: an evicted job keeps its last target as the floor

As a user of an elastic Job with the `partial` strategy, my Job ran with 2 replicas, then asked for 4 and was evicted before the scale-up was admitted.
I want Kueue to readmit it with at least the 2 replicas it ran with, and not wait until 4 fit.
A Job that was never admitted keeps waiting for its full count, because Kueue writes no floor before the first admission.

The Workload of the scale-up slice after eviction:

```yaml
spec:
  podSets:
  - name: main
    count: 4
    partialScaleUp:
      minCount: 2
```

### Risks and Mitigations

#### Admins may roll back past the release that reads the stored floor

A Kueue release from before step 1 of [Rollout](#rollout) prunes `partialScaleUp`.
After a rollback to such a release, a slice that has only a typed floor has no floor that the older release reads.
The Workload itself is kept.
Kueue writes typed floors only when every supported rollback target reads and keeps them (see [Rollout](#rollout)).
The release note of step 2 names the oldest supported rollback target.

#### A MultiKueue worker may not keep the stored floor

A worker on a release from before step 1 prunes `partialScaleUp`, and a worker with the feature gate disabled rejects a create or update that carries it.
In both cases the worker does not hold the manager's floor.
A manager that compares the remote Workload with its own copy would then delete it and dispatch it again in a loop.
Kueue reports the mismatch on the manager Workload and stops the loop instead. See [MultiKueue workers and rollback targets](#multikueue-workers-and-rollback-targets).
A remote that holds the same floor value in the other encoding is not a mismatch.

#### Users who can update a Workload can change its stored floor

Kueue owns the field, but a user with update access to a Workload can set or change it while the Workload holds no quota.
A lower floor lets Kueue admit that user's job earlier and with fewer Pods.
The job then competes for quota, borrows, and can preempt other Workloads under the usual ClusterQueue, cohort and preemption rules, and it never takes more than its `count`.
A higher floor makes the job wait for more quota.
The field adds no work for kueue-controller-manager beyond the update itself.
The same is true of `minCount` today.

## Design Details

For ElasticJobs, updating `job.spec.parallelism` or `rayClusterSpec.workerGroupSpecs[*].replicas` could cause race conditions between partial scale up and scaling up/down activity. 
To avoid this, the `job.spec.parallelism` or `rayClusterSpec.workerGroupSpecs[*].replicas` won't be updated in `RunWithPodSetsInfo` for elastic jobs. Instead, the `ElasticJobUngater` controller will use the `workload.Status.Admission.PodSetAssignments[*].Count` value to calculate the number of pods from which Kueue should remove scheduling gates.

Also, a new Workload will be created and added to the queue to advance the scale up step by step, increasing the PodSet counts as quota becomes available (opportunistic scale up); see [Probe lifecycle](#probe-lifecycle).

### Baseline and target semantics

Every Workload is defined by two per-PodSet count vectors, read for every PodSet `i`:

- **Baseline** (`baseline[i]`): the lowest count the PodSet can be reduced to, given by `spec.podSets[i].minCount`. When `minCount` is unset, `baseline[i] = target[i]` — the PodSet cannot be reduced below its target (see `ps0` in [Example of RayJob with multiple PodSets](#example-of-rayjob-with-multiple-podsets)). For a scale-up replacement Workload, the scheduler also takes the replaced Workload into account: while it is admitted, its granted count (`status.admission.podSetAssignments[i].count`) is used as the baseline, so the scale-up must grow past what is already running.
- **Target** (`target[i]`): the requested count in the Workload's spec, `spec.podSets[i].count`.

For an elastic Workload with partial scale-up, the lowest count is the PodSet's [stored floor](#stored-floor), capped at `count`, instead of `minCount`.
The stored floor is the baseline whenever there is no admitted predecessor (after eviction, or while the predecessor waits for admission checks).
A PodSet with no stored floor is admitted at its full `count` or not at all.

The reducer returns an assignment (`granted[i]`) satisfying, for every PodSet `i`:

```
baseline[i] <= granted[i] <= target[i]
```

For a scale-up replacement Workload, the assignment must additionally make progress in **at least one** PodSet:

```
exists i: granted[i] > baseline[i]
```

The unchanged baseline (`granted[i] == baseline[i]` for every `i`) is not a successful scale-up assignment for a replacement Workload — it keeps the previously admitted Workload slice running unchanged. This requirement doesn't apply to an ordinary (non-replacement) Workload, which has no prior admission to progress from.

Progress is evaluated globally across the Workload, not independently per PodSet: at least one PodSet must grow past its baseline, but not every PodSet needs to.

```
required:     exists i: granted[i] > baseline[i]
not required: forall i: granted[i] > baseline[i]
```

### Stored floor

#### Terminology

| Term | Meaning |
|---|---|
| Stored floor | The per-PodSet count that Kueue keeps on an elastic Workload slice and reads as the baseline when the slice has no admitted predecessor. |
| Typed floor | A stored floor in `spec.podSets[i].partialScaleUp.minCount`. |
| Legacy floor | A stored floor in `spec.podSets[i].minCount` of an elastic Workload, written by Kueue v0.21 and by step 1 of [Rollout](#rollout). |
| Initial seed | A legacy floor equal to `count` on an initial slice that has never been admitted. Kueue v0.21 and step 1 write it to make the first admission all-or-nothing. It is not a stored floor. |
| Initial slice | The first Workload slice of a job, with no `kueue.x-k8s.io/workload-slice-replacement-for` annotation. |

`baseline[i]` stays the reducer input from [Baseline and target semantics](#baseline-and-target-semantics).
`minCount` without a qualifier means the classic partial admission field.

#### API

```go
type PodSet struct {
	// ...

	// partialScaleUp holds the elastic partial scale-up state of this PodSet.
	// Kueue manages this field. When it is absent, Kueue reads the
	// elastic admission floor from the PodSet minCount, if present.
	//
	// This field is alpha-level, and is ignored by Kueue when the
	// ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp feature gate is disabled.
	//
	// +optional
	PartialScaleUp *PodSetPartialScaleUp `json:"partialScaleUp,omitempty"`
}

// PodSetPartialScaleUp holds the elastic partial scale-up state of a PodSet.
type PodSetPartialScaleUp struct {
	// minCount is the minimum number of Pods with which Kueue admits this
	// elastic Workload slice. Kueue caps it at count when it admits.
	//
	// +required
	// +kubebuilder:validation:Minimum=0
	MinCount *int32 `json:"minCount,omitempty"`
}
```

The field is a struct, so later per-PodSet scale-up state does not need another top-level PodSet field.
A missing `partialScaleUp` means "no typed floor".
The legacy fallback in the comment stays until Kueue stops reading legacy floors (see [Graduation Criteria](#graduation-criteria)).

#### Validation

The Workload webhook rejects:

- `partialScaleUp` on a Workload that is not elastic, or while the `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` feature gate is disabled. An existing value that an update keeps, or caps at a lower `count`, is accepted, so the gate can be turned off with floors stored;
- `partialScaleUp` without `minCount`, or with a negative `minCount` (schema);
- while the Workload holds quota, a change of the stored floor value other than the one [Handling](#handling) gives for the new `count`. A reserved Workload can migrate an effective legacy floor to the typed field when the value stays the same. Once the floor is typed, Kueue preserves that encoding. Before the Workload reserves quota, the field is mutable.

A typed floor above `count` is accepted and read as `count`.

Until Kueue stops reading legacy floors, the webhook also keeps accepting a legacy floor on an elastic Workload, so older controllers and in-flight slices keep working:

- with the gate enabled, as in v0.21. This covers a MultiKueue worker that receives a slice whose manager wrote a legacy floor, and an older controller that updates a slice that holds no quota;
- with the gate disabled, only when an update keeps an existing legacy floor or caps it at a lower `count`. A new legacy floor is rejected, as in v0.21. On create with `PartialAdmission` also disabled, the defaulter drops it instead, as in v0.21.

#### Handling

Kueue derives `baseline[i]` from the stored floor as follows:

1. **Initial slice that was never admitted.** Kueue writes no stored floor on it, and an initial seed is not read as one. Without a typed floor, the slice is admitted at its full current `count`, also after the job scales up or down while it waits. A typed floor set directly on the Workload, for example by a user, is read. Until step 3 of [Rollout](#rollout), a MultiKueue worker has no admission history from the manager, so it reads a legacy floor on every dispatched slice. A dispatched initial slice whose seed drifted below its `count` can therefore be admitted below its `count` on the worker. Step 2 stops writing seeds, which removes this for new slices.
2. **Resize of a slice that holds no quota but was admitted before.** The stored floor becomes `min(storedFloor, newCount)`. A slice without a stored floor gets its previous `count` as the floor, capped at the new one. This is the `count` in its spec before the resize, not its last grant, which can be lower. A slice that was admitted at its full `count`, evicted and then resized therefore keeps that `count` as the floor.
3. **Resize of a slice that holds quota.** An existing floor is capped at the new `count`. No floor is added, also while the slice waits for admission checks.
4. **Scale-up replacement slice.** It copies the predecessor's stored floor, capped at both the predecessor's `count` and its own. Step 1 preserves the predecessor's encoding. In step 2, the replacement writes the resulting floor in `partialScaleUp.minCount`. When the predecessor has no stored floor, or only an initial seed, the replacement takes the predecessor's current grant (`status.admission.podSetAssignments[i].count`) instead. A stored floor therefore survives partial preemption, and a floorless predecessor hands over what it runs.
5. **Readmission after eviction.** The baseline is the stored floor, and the scale-up progress check does not apply (see [Eviction and readmission behavior](#eviction-and-readmission-behavior)).
6. **Partial scale-up gate disabled.** Kueue ignores the stored floor and admits at the full `count`. It keeps the value on update and caps it on scale-down, so it is valid again when the gate is enabled. A replacement slice created while the gate is disabled gets no stored floor. This behavior requires the parent `ElasticJobsViaWorkloadSlices` gate to remain enabled. Disabling the parent gate can erase a stored floor when Kueue resizes a suspended Job.
7. **Strategy changed to `atomic`.** Kueue stops deriving new floors and only caps an existing floor on scale-down. An existing floor is still read.

Kueue reads a typed floor before a legacy floor.
Users see the result in `status.admission.podSetAssignments[i].count`.
Normal admission continues to report the admitted count in that status field.

#### Rollout

The change ships in three steps. Kueue never writes an encoding that a supported rollback target or MultiKueue worker cannot read and keep.
A supported rollback target is a release that the upgrade notes allow rolling back to.
Kueue documents downgrade steps but no supported rollback window, so the release that starts step 2 has to state one.
No new feature gate is added.
The stored floor is read only behind `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp`, which is alpha and disabled by default.
A second gate for the writer would not help slices that are already in flight, because they need the readers in both directions anyway.

| Step | When | Reads | Writes |
|---|---|---|---|
| 1. Readers | one release, together with the field | typed and legacy floors | legacy floors for new slices. A replacement of a slice with a typed floor gets a typed floor, and a resize caps a typed floor in place. Keeps a typed floor it finds, also as a MultiKueue worker or rollback target |
| 2. Typed writer | a later release, once the oldest supported rollback target and the oldest supported MultiKueue worker release contain step 1 | typed and legacy floors | typed floors for new slices. A slice that already has a legacy floor keeps it while the slice holds quota and the manager does not yet know whether it was admitted |
| 3. Remove the legacy reader | once no supported rollback target or worker writes legacy floors, and no stored Workload still carries one | typed floors | typed floors |

Before step 3, stored legacy floors must be drained or migrated. Either the Workloads that carry one finish, or Kueue moves the same value to a typed floor while they hold no quota.
The KEP update that schedules step 3 says how admins find the Workloads that still carry one.

Step 1 also applies rules 1-3 of [Handling](#handling) to legacy floors, so a release with step 1 already fixes [#19351](https://github.com/kubernetes-sigs/kueue/issues/19351) in a single cluster.
Step 2 must not drop the step 1 readers.
A legacy slice can still be in flight after every cluster runs step 2, whatever the upgrade order.

Upgrading from v0.21 straight to step 2 in a single cluster can work, because step 2 reads legacy floors, but it is not verified.
Until a test shows it, the upgrade notes ask admins to upgrade to a release with step 1 first.
Rolling back from step 2 is supported only to a release with step 1 or later.

#### MultiKueue workers and rollback targets

A rule that bounds the floor of the worker copy applies to the stored floor in either encoding.

- Upgrade the worker clusters first, then the manager cluster, as for [KEP-7990](../7990-priority-boost/README.md).
- From step 2, the manager needs workers on step 1 or later, with `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` enabled. A v0.21 worker with that gate disabled already rejects legacy floors on update. On create it rejects them too, unless `PartialAdmission` is also disabled, in which case its defaulter drops them.
- The manager tells three remote states apart:
  - the remote holds the same floor value in the other encoding. This is in sync. The manager may move a legacy worker floor to the typed field. If the worker rejects that encoding-only update, its existing equivalent floor still permits admission sync;
  - the worker pruned `partialScaleUp`, so the remote comes back without the floor. This happens on a worker from before step 1;
  - the worker rejected the create or update because of the floor. This happens on a worker with the gate disabled.
- When a worker prunes the floor, rejects creation, or rejects an update and has no equivalent floor, it cannot honor the manager’s requested floor. The manager does not hide that and does not delete and dispatch the slice again in a loop. The manager records a `Warning` event with reason `MultiKueue` on the manager Workload and names the worker. On a floor-specific create rejection it retries with backoff and keeps the requested floor. That worker has no copy until it accepts the request. If a worker prunes the field after creation, the manager retains the remote copy. The affected PodSet loses the typed floor on that worker.
- A step 2 worker with partial scale-up enabled accepts a slice that a step 1 or v0.21 manager dispatches with a legacy floor, including an initial slice dispatched again after eviction.
- A step 2 manager keeps the legacy floor of a reserved legacy initial slice until it knows whether the worker admitted the slice, so a step 1 worker does not reject the scale-down.

### Enablement

Partial ScaleUp for elastic jobs in Kueue is enabled through a combination of a Kubernetes feature gate and an opt-in annotation on individual Workload objects. At the cluster level, the ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp feature (disabled by default) must be enabled via the corresponding Kueue feature gate.

Once the feature gate is enabled, individual Job objects can opt into partial admission by including the `kueue.x-k8s.io/elastic-job-scale-up-strategy="partial"` annotation. If the annotation is not set, the default value is `"atomic"`.
When both conditions are met, Kueue treats the Workload as eligible for partial scale up. 

#### Features
```go
	// Enables partial scale up for elastic jobs.
	ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp featuregate.Feature = "ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp"
```

#### ElasticJob ScaleUp Annotation
```go
type ElasticJobScaleUpStrategyAnnotationValue string

const (
	// ElasticJobScaleUpAnnotationKey refers to the annotation key present on Jobs that support
	// partial scale up.
	// This annotation is alpha-level.
	ElasticJobScaleUpStrategyAnnotationKey = "kueue.x-k8s.io/elastic-job-scale-up-strategy"

	ElasticJobScaleUpStrategyAtomic  ElasticJobScaleUpStrategyAnnotationValue = "atomic"
	ElasticJobScaleUpStrategyPartial ElasticJobScaleUpStrategyAnnotationValue = "partial"
)
```

### Scheduler / Flavorassignment

The partial admission mechanism will be applied for the workload that represents scale up, using the reducer described in [Order-Based policy](#order-based-policy-order-based).

### Opportunistic scale up when capacity is freed

In order to schedule remaining pods after partial scale up, the job controller will create a new workload representing the full job and add it to the queue. The scheduler will admit the new workload and replace the old workload via the workload slice mechanism as capacity becomes available.

#### WorkloadSlice Name

The newly created workload for opportunistic scale up should have a different name from the admitted workload. This will be done by adding an extra parameter "scale-up-probe" when calculating the hash suffix. The extra parameter will influence the hash value, thus resulting in a different WorkloadSlice name. At the moment, the hash suffix is limited to 5 characters and there is no plan to increase it. Since the extra parameter will change only the hash value, the length of WorkloadSlice name remains the same.

#### StrictFIFO Constraint

When a Job scale-up is partially admitted, Kueue creates a new Workload representing the remaining scale-up capacity. In a `StrictFIFO` queue, if another Job is submitted before this new Workload is created and enqueued, the newly submitted Job will take precedence in the queue. Consequently, the remaining scale-up request will not be admitted until all preceding jobs in the queue are processed.

This is a constraint of partial scale-up that users should be aware of when using `StrictFIFO` queues.

#### Example:  Two-Step Scale Up under Quota Constraints

The example shows the stored floor in the encoding of step 2 of [Rollout](#rollout).

Consider a scenario where:
1. The ClusterQueue has a total quota of **7** for the requested resource flavor.
2. The `RayCluster` is configured for both `ElasticJobsViaWorkloadSlices` and `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp`.
3. The user performs a two-step scale up of the `RayCluster`: starting at **5** replicas, scaling up to **10**, and then to **12**.

Step 0: Job Creation (Initial Size: 5)
* **RayCluster worker group replicas**: 5
* **Workloads**:
  * `wl-A` (Admitted):
    * `spec.podSets.count` = 5
    * no stored floor, so the first admission is all-or-nothing
    * `status.admission.count` = 5
* **Controller Actions**:
  1. **KubeRay Controller**: Creates `RayCluster`.
  2. **Kueue RayCluster Controller**: Detects the `RayCluster` and creates `wl-A` with `spec.podSets.count = 5` and no stored floor.
  3. **Kueue Scheduler**: Evaluates `wl-A`. Since the requested 5 pods fit within the available quota of 7, it admits `wl-A` (`status.admission.count = 5`), reserving 5 units of quota.
  4. **ElasticJobUngater Controller**: Detects that `wl-A` is admitted and removes the scheduling gate from the 5 pods.
  5. **Kube-scheduler**: Schedules the 5 ungated pods, which transition to the Running state.
* **Quota usage**: 5/7 (2 available).

##### Step 1: Scale Up from 5 to 10 (Quota Constraint: 7), partial admission of scale up
* **RayCluster worker group replicas**: 10
* **Workloads**:
  * `wl-A` (Finished - aggregated/replaced by `wl-B`)
  * `wl-B` (Admitted - Partially):
    * `spec.podSets.count` (target) = 10
    * `spec.podSets.partialScaleUp.minCount` (stored floor, the baseline) = 5, `wl-A`'s granted count
    * `status.admission.count` (granted) = 7
  * `wl-C` (Pending, since there is no capacity above baseline for 10 pods)
    * `spec.podSets.count` (target) = 10
    * `spec.podSets.partialScaleUp.minCount` = 5, but the baseline is 7 (`wl-B`'s granted count) while `wl-B` is admitted
* **Controller Actions**:
  1. **KubeRay Controller**: Increase worker group replica count and creates 5 new Pods (total 10 pods: 5 running, 5 gated). The new pods are created with the `kueue.x-k8s.io/elastic-job` scheduling gate.
  2. **Kueue RayCluster Controller**: Observes the scale-up and creates a new Workload slice `wl-B` with `spec.podSets.count = 10` (target) and `spec.podSets.partialScaleUp.minCount = 5` (baseline), copied from `wl-A`'s grant because `wl-A` has no stored floor. It is annotated as a replacement for `wl-A` via `kueue.x-k8s.io/workload-slice-replacement-for`.
  3. **Kueue Scheduler**: Evaluates `wl-B`. Its baseline (5) and target (10) bound the search. The available quota is only 2, so the reducer searches for the largest count in `[5, 10]` that fits, and admits `wl-B` with `granted = 5 + 2 = 7` (`status.admission.count = 7`), reserving 2 more units of quota (total 7). This satisfies `baseline (5) <= granted (7) <= target (10)` and makes progress since `granted > baseline`.
  4. **Kueue RayCluster Controller**: Creates another WorkloadSlice `wl-C` that represents the current state of the job with `.spec.podSets[0].count` = 10 (target) and `.spec.podSets[0].partialScaleUp.minCount` = 5 (the baseline is 7, `wl-B`'s granted count, while `wl-B` is admitted). This workload is added to the queue to be evaluated when capacity becomes available, and it currently stays `Pending`. `wl-A` is marked as finished.
  5. **ElasticJobUngater Controller**: Detects that `wl-B` is admitted with count 7. It removes the scheduling gate from 2 of the new pods (bringing running pods to 7). The other 3 new pods remain gated.
* **Quota usage**: 7/7 (0 available).

##### Step 2: Scale Up to 12 (Quota Constraint: 7), scale up isn't admitted
* **RayCluster worker group replicas**: 12
* **Workloads**:
  * `wl-B` (Admitted)
  * `wl-C` (Updated, keep pending):
    * `spec.podSets.count` (target) = 12
    * `spec.podSets.partialScaleUp.minCount` = 5, baseline = 7 while `wl-B` is admitted
* **Controller Actions**:
  1. **KubeRay Controller**: Increase worker group replica count and creates 2 more Pods (total 12 pods: 7 running, 5 gated). The new pods are created with the `kueue.x-k8s.io/elastic-job` scheduling gate.
  2. **Kueue RayCluster Controller**: Detects the update. Since the `RayCluster`'s worker group replica count is updated to 12, Kueue updates the pending workload `wl-C` with `spec.podSets.count = 12` (target).
  3. **Kueue Scheduler**: Evaluates `wl-C`. The baseline is 7 (`wl-B`'s granted count) and the target is 12, so the reducible delta is `12 - 7 = 5`. The available quota is 0, so no assignment above the baseline fits. `wl-C` remains pending and `wl-B` keeps running unchanged.

##### Step 3: Quota increases to 12, opportunistic scale up when capacity is freed
If the available quota in the ClusterQueue increases to 12 (or more) in the future:
* **Workloads**:
  * `wl-B` (Finished)
  * `wl-C` (Admitted):
    * `spec.podSets.count` (target) = 12
    * `spec.podSets.partialScaleUp.minCount` = 5
    * `status.admission.count` (granted) = 12
* **Controller Actions**:
  1. In the next scheduler loop, the Kueue scheduler re-evaluates `wl-C`. The baseline (7) and target (12) are unchanged, and the full delta of 5 now fits, so the scheduler admits `wl-C` with `granted = 12`.
  2. **ElasticJobUngater Controller**: Detects that `wl-C` is admitted with count 12 and removes the scheduling gate from the remaining 5 pods.
  3. Since `granted == target` for `wl-C`, no further scale-up probe is created — probing stops once granted counts equal target counts.

##### Step 4: Scale Down (e.g. from 12 to 8)
* **RayCluster worker group replicas**: 8
* **Workloads**:
  * `wl-C` (Updated/Replaced):
    * `spec.podSets.count` = 8
    * `status.admission.count` = 12 (the admission value remains the same after ScaleDown)
* **Controller Actions**:
  1. **KubeRay Controller**: Decreases worker group replica count to 8 and deletes 4 running pods.
  2. **Kueue RayCluster Controller**: Detects the scale down and updates the admitted Workload `wl-C` to set `spec.podSets.count = 8`.

### Probe lifecycle

This section is normative for how a scale-up replacement Workload ("probe") moves from creation to full admission.

1. When the Job's desired replica counts increase, the controller creates a probe Workload targeting the new desired counts (`target`), annotated as a replacement for the currently admitted Workload slice (see [Baseline and target semantics](#baseline-and-target-semantics)).
2. If no assignment above the baseline fits the available quota, the probe remains `Pending` and the previous slice keeps running unchanged; it is re-evaluated on every scheduling cycle like any other pending Workload.
3. If the probe is partially admitted, its granted counts become the baseline for the next probe for as long as it stays admitted (see [Opportunistic scale up when capacity is freed](#opportunistic-scale-up-when-capacity-is-freed)).
4. Probing stops once granted counts equal target counts for every PodSet.
5. The target must track the job's actual desired counts while a probe is pending: the job controller must update it upward when the desired count increases further (as in Step 2, from 10 to 12), but must never narrow it down to match the currently running count, or a later quota increase would have nothing left to scale into.

### Eviction and readmission behavior

If the Workload slice replaced by a pending probe is evicted (for example by a ClusterQueue drain or a preemption), the evicted slice is finished and the probe remains in the queue. The probe's stored floor is copied forward from its predecessors (see [Handling](#handling)), so it remains valid after the predecessor is gone. With no admitted predecessor, the baseline is the stored floor and the probe is not required to grow any PodSet beyond it, as described in the [Order-Based policy](#order-based-policy-order-based).

Consequently, the reducer selects the counts for the probe between the stored floor and `target` as described in the [Order-Based policy](#order-based-policy-order-based), and the selected counts can be lower than those the evicted slice was running with. After readmission, scale-up continues toward `target` as described in [Probe lifecycle](#probe-lifecycle). While the available quota is lower than the stored floor, the probe remains pending.

### RayJob/RayService/RayCluster controller

`RayJob`, `RayService`, and `RayCluster` integrations support the partial scale up feature as described in this section.

`RayCluster.workerGroupSpecs[i].replicas * numOfHosts` is translated to `PodSet.Count`. With partial scale up enabled, the initial Workload has no stored floor, so its first admission is all-or-nothing; `minReplicas` is not consulted.

Scale up replacement Workloads get their stored floor and baseline as described in [Stored floor](#stored-floor).

Note, that PodsReady() for Ray jobs rely on RayCluster.Status.State value, so the partial scale up won't affect the PodsReady() value.

### Job integration

For `batch/v1 Job`, partial scale-up builds on the WorkloadSlice support described in
[KEP-77](../77-dynamically-sized-jobs/README.md), which explains how Kueue derives Job
PodSet counts. This KEP describes how Kueue partially admits a replacement slice when
quota is insufficient, and ungates the admitted Pods.

With partial scale up enabled, the initial Workload has no stored floor, so its first admission is all-or-nothing; `kueue.x-k8s.io/job-min-parallelism` is not consulted.
For `Indexed` Jobs, the `ElasticJobUngater` ungates Pods in ascending `batch.kubernetes.io/job-completion-index` order when indexes are valid and unique, and in name order otherwise.

### Partial ScaleUp for multiple PodSets

There are multiple ways how to approach multiple podsets shrinking in case of insufficient quota. For simplicity reasons we'll start with the order-based one and will expand options if needed in future.

- **`order-based`**: Shrinks the counts of the PodSets sequentially starting from the last one (suits for the cases when the podsets are ordered by priority). The Workload PodSet order is usually the same as the order of the PodSets in the Job spec.

#### Order-Based policy (`order-based`)

Under the `order-based` policy, the reducer works as follows, given each PodSet `i`'s `target[i]` (`spec.podSets[i].count`) and `baseline[i]` (`spec.podSets[i].minCount`, or the stored floor of an elastic Workload):

1. **Reduction phase.** The reduction is expressed as a single budget: the total number of replicas to give up, spread across the PodSets from the *last* one defined in the Workload spec towards the first, each giving up as much as it can (down to its `baseline[i]`) before the next one is touched. Kueue binary-searches that budget for the smallest one whose resulting counts fit the available quota, which requires every PodSet's count to be monotonically non-increasing as the budget grows. This suits Jobs whose PodSets are ordered by priority (the Workload PodSet order usually matches the PodSet order in the Job spec): later, lower-priority PodSets absorb the reduction first, so earlier, higher-priority PodSets stay closer to their target for as long as possible.
2. **Failure case.** If every PodSet is reduced all the way to its `baseline[i]` and the total still doesn't fit, the search fails and the Workload is not admitted.
3. **Giveback phase.** Once a fitting combination is found, Kueue tries to restore capacity, similar to the preemption algorithm. This phase only runs when at least two PodSets ended below their target, which keeps classic partial admission, where at most one PodSet has a `minCount`, unaffected. When it runs, Kueue iterates over all PodSets from first to last and, for each one that was reduced, first tries to restore it fully to its `target[i]`; if that doesn't fit, it binary-searches between the reduced count and `target[i]` for the largest count that still fits. This lets PodSets pinned to independently constrained ResourceFlavors each get back as much capacity as they individually have room for, even if another PodSet's ResourceFlavor is the limiting constraint.
4. **Scale-up progress check.** For a scale-up replacement Workload (annotated via `kueue.x-k8s.io/workload-slice-replacement-for`, with `baseline[i]` the replaced Workload's granted count while it is admitted — see [Baseline and target semantics](#baseline-and-target-semantics)), the assignment produced by step 3 must satisfy `exists i: granted[i] > baseline[i]`. One that lands on `baseline[i]` for every PodSet makes no scale-up progress and is discarded, leaving the replacement Workload pending rather than admitted as a no-op (see [Probe lifecycle](#probe-lifecycle)).

   The check applies to the assignment step 3 finally produces, not to the candidates step 1 considers. Barring the all-baseline vector from the reduction search would lose valid scale-ups: where PodSets are pinned to independently constrained ResourceFlavors, the ordered shrink may only find a fit once every PodSet sits at its baseline, and the giveback phase then grows back the PodSets whose own flavor was never the constraint. Scenario D below is that case — with the all-baseline vector barred from step 1 the search would find nothing for step 3 to give back from.

   The check applies only while the replaced Workload is admitted, meaning it has reserved quota and all its admission checks are `Ready`. Only then does the job have running pods to grow beyond, and only then is the replaced Workload's granted count used as the baseline. When the replaced Workload is not admitted, the baseline is the stored floor and the replacement may be admitted at exactly that count.

One example when order-based policy is used, is when a multi-podset Job has identical PodSets that have different node selectors tied to different node group capacity — for example, reservation/on-demand/spot. In this case, it is preferable to keep pods running on reservation nodes rather than on-demand/spot nodes.

##### Example of RayJob with multiple PodSets

```yaml
apiVersion: ray.io/v1
kind: RayJob
metadata:
  name: rayjob-multi-podset
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: user-queue
  annotations:
    kueue.x-k8s.io/elastic-job: "true"
    kueue.x-k8s.io/elastic-job-scale-up-strategy: partial
spec:
  rayClusterSpec:
    rayVersion: "2.58.0"
    enableInTreeAutoscaling: true
    headGroupSpec:
      rayStartParams: {}
      template:
        spec:
          containers:
          - name: ray-head
            image: rayproject/ray:2.58.0
            resources:
              requests:
                cpu: "1"
    workerGroupSpecs:
    - groupName: workers-reservation  # High-priority / critical group, defined first
      replicas: 4    # previously 2 (baseline); requesting to scale up to 4 (target)
      minReplicas: 0
      maxReplicas: 20
      template:
        spec:
          nodeSelector:
            instance-type: reservation
          containers:
          - name: ray-worker
            image: rayproject/ray:2.58.0
            resources:
              requests:
                cpu: "1"
    - groupName: workers-spot    # Low-priority / spot group, defined last (shrunk first)
      replicas: 10   # scaled up to 20
      minReplicas: 0
      maxReplicas: 40
      template:
        spec:
          nodeSelector:
            instance-type: spot
          containers:
          - name: ray-worker
            image: rayproject/ray:2.58.0
            resources:
              requests:
                cpu: "1"
```

The RayJob translates to a Workload with three PodSets. `ps1` and `ps2` are growing as part of a scale-up replacement Workload, so their baseline is the previously granted count of the replaced (admitted) Workload slice. In this example the replaced slice ran at those counts, so the baselines are the stored floors below:
- `ps0` (head pod): `count: 1` (target), no stored floor (cannot be shrunk).
- `ps1` (workers-reservation): `count: 4` (target), `partialScaleUp.minCount: 2` (baseline; can be reduced by up to 2 pods).
- `ps2` (workers-spot): `count: 20` (target), `partialScaleUp.minCount: 10` (baseline; can be reduced by up to 10 pods).

Total requested (target) pods: `1 + 4 + 20 = 25` pods. Total baseline pods: `1 + 2 + 10 = 13` pods.

- **Scenario A: Available quota is 19 pods** (requires a reduction of 6 pods).
  1. Kueue targets the lowest priority PodSet, `ps2`, and decreases its count by 6 (from 20 to 14).
  2. The resulting counts are: `ps0: 1`, `ps1: 4`, `ps2: 14` (total 19 pods, fits the quota).
  3. Admitted counts: `ps0: 1`, `ps1: 4`, `ps2: 14`.

- **Scenario B: Available quota is 13 pods** (requires a reduction of 12 pods).
  1. Kueue targets the lowest priority PodSet, `ps2`, and decreases its count to its minimum: `10` (reduction of 10 pods). The current total count is now `1 + 4 + 10 = 15`.
  2. Since it still does not fit the quota of 13, Kueue keeps `ps2` at `10` and moves to the next lowest priority PodSet, `ps1`.
  3. Kueue decreases `ps1` by the remaining 2 pods (from 4 to 2). The resulting total count is `1 + 2 + 10 = 13` pods.
  4. `ps1` and `ps2` have landed exactly on their stored floors (`baseline`), the previously granted counts. The giveback phase cannot grow either of them against the shared quota of 13, so the assignment makes no scale-up progress and is discarded. The probe remains `Pending`; the previously admitted Workload slice — already running at `ps0: 1, ps1: 2, ps2: 10` — is left unchanged rather than being replaced by a new, redundant admission.

- **Scenario C: Available quota is 10 pods** (requires a reduction of 15 pods).
  1. Kueue targets the lowest priority PodSet, `ps2`, and decreases its count to its minimum: `10` (reduction of 10 pods). The current total count is now `1 + 4 + 10 = 15`.
  2. Since it does not fit the quota of 10, Kueue keeps `ps2` at `10` and moves to the next lowest priority PodSet, `ps1`.
  3. Kueue decreases `ps1` to its minimum: `2` (reduction of 2 pods). The current total count is now `1 + 2 + 10 = 13`.
  4. Since it still does not fit the quota of 10, and the remaining PodSet `ps0` does not allow partial admission (has no stored floor), the search fails.
  5. The job remains unadmitted.

- **Scenario D: Multiple resource flavors (illustrates the second phase)**
  Assume `ps1` and `ps2` are tied to different resource flavors, `rf1` and `rf2`, respectively.
  The available quota for `rf1` is 2 pods (requires a reduction of at least 2 pods for `ps1`), and the available quota for `rf2` is 20 pods (full capacity for `ps2`).
  1. In the first phase, Kueue targets the lowest priority PodSet, `ps2` (tied to `rf2`), and decreases its count to its minimum `10` (reduction of 10 pods) in search of a fit. The intermediate total count is `1 + 4 + 10 = 15` pods.
  2. Since the workload still does not fit because of the constraint on `rf1` (which only allows 2 pods for `ps1` but it requests 4), Kueue keeps `ps2` at `10` and moves to the next lowest priority PodSet, `ps1`.
  3. Kueue decreases `ps1` by 2 pods (from 4 to 2) to fit the available quota of `rf1`. The resulting total count is `1 + 2 + 10 = 13` pods.
  4. The first phase successfully finds a combination (`ps0: 1`, `ps1: 2`, `ps2: 10`) that fits the available quotas.
  5. In the second phase (optimization), Kueue iterates over all PodSets from the first to the last (`ps0`, `ps1`, `ps2`) and tries to restore the reduced counts.
     - `ps1` was reduced to 2. Kueue tries to increase its count back to 4, but this fails since `rf1` only has a quota of 2. `ps1` remains at 2.
     - `ps2` was reduced to 10. Kueue tries to increase its count back to 20. This succeeds since `rf2` has 20 available quota.
  6. Admitted counts: `ps0: 1`, `ps1: 2`, `ps2: 20`.
  7. `ps1` ends on its baseline and only `ps2` grew, which satisfies the scale-up progress check — progress is required across the Workload, not from every PodSet. Note that the only combination the first phase found was the all-baseline `ps0: 1`, `ps1: 2`, `ps2: 10`; it is the giveback phase that turns it into a real scale-up, which is why the check is applied after that phase rather than to the candidates of the first one.

The accepted number of pods in each PodSet is recorded in `workload.Status.Admission.PodSetAssignments[*].Count`.

### Test Plan

#### Unit Tests

- Verifying the [Handling](#handling) rules for typed and legacy floors: an initial seed is not a floor, a typed floor on a never-admitted initial slice is read, a previously admitted slice keeps its previous `count`, a slice that holds quota never gains a floor, a replacement slice preserves a stored floor in the encoding for the rollout step or takes a floorless predecessor's grant, and a replacement created with the gate disabled gets no floor.
- Verifying the webhook rules in [Validation](#validation), including a stored floor kept or capped after the feature gate is disabled, an encoding-only move accepted while the Workload holds quota, and the legacy floor writes of v0.21 and step 1 controllers that a step 2 webhook must accept.
- Verifying that a MultiKueue manager treats an equivalent floor as in sync, reports a pruned or rejected floor on the manager Workload, and does not dispatch the slice again, using a worker that serves the v0.21 Workload CRD and a worker with the gate disabled.
- Verifying the job controller copies a scale-up probe's stored floor forward from the replaced Workload (matched by PodSet name, capped at the new count), and the scheduler uses the replaced Workload's granted `status.admission.podSetAssignments[*].count` as the baseline while it is admitted.
- Verifying the reducer only returns assignments satisfying `baseline[i] <= granted[i] <= target[i]` for every PodSet `i`.
- Verifying the reducer excludes the fully-reduced baseline as a successful admission for a scale-up replacement Workload.
- Verifying one PodSet growing while another PodSet stays at its baseline is a valid, independently admissible assignment.
- Verifying a higher-priority (earlier-ordered) PodSet is preferred to grow first when capacity only allows one PodSet to grow.
- Verifying that when no assignment above the baseline fits available quota, the probe remains pending and the existing Workload slice is left running unchanged.
- Verifying that an all-baseline fit which the giveback phase grows into real progress is admitted, since the progress check is applied after that phase.
- Verifying that the progress check does not apply to a Workload with no admitted predecessor, so classic partial admission and post-eviction readmission can both land on `minCount` or the stored floor.
- Verifying that a predecessor that holds quota but is not admitted (admission checks not `Ready`) neither imposes the progress check nor overrides the baseline, so the scale-up is not stalled.
- Verifying ungater controller behavior when workloads are partially admitted.
- Verifying the `ElasticJobUngater` selects `Indexed` `batch/v1 Job` Pods for ungating in numeric `batch.kubernetes.io/job-completion-index` order when indexes are valid and unique, falling back to name order otherwise.

#### Integration tests

- `test/integration/singlecluster/controller/jobs/job/job_controller_partial_scaleup_test.go`: a pending initial slice resized up or down waits for its full count, and a slice admitted before, evicted and resized uses the previous spec count, capped at the new count, as its floor when resized without a stored floor.
- `test/integration/multikueue/`: a step 1 manager and a worker with the feature gate disabled, and a manager that dispatches a typed floor to a worker that serves the v0.21 Workload CRD. The manager reports the mismatch and does not dispatch the slice again.
- `test/integration/singlecluster/controller/jobs/raycluster/raycluster_controller_partial_scaleup_test.go`: the flow through Steps 0-3 of the worked example above — successive partial admissions, where each admitted probe's granted counts become the baseline for the next; a probe left pending while quota is exhausted; and the opportunistic admission once quota is raised. Also that spare capacity for two pods goes wholly to the earlier of two competing worker groups rather than one pod to each, and that partial scale-up and preemption interact correctly.
- `test/integration/singlecluster/controller/jobs/raycluster/raycluster_controller_partial_scaleup_test.go`: a pending probe surviving a ClusterQueue drain or a preemption of its predecessor, readmission at the stored floor without requiring scale-up progress, probing resuming toward the target afterwards, and the probe staying pending while quota is below the stored floor.
- `test/integration/singlecluster/controller/jobs/rayservice/rayservice_controller_partial_scaleup_test.go`: worker groups pinned to independently constrained ResourceFlavors — the giveback phase restoring a group that was drained on another group's behalf (Scenario D above), a group whose own flavor is exhausted not blocking a sibling that can still grow, and no admission at all when no group has room above its baseline.
- `test/integration/singlecluster/controller/jobs/rayjob/rayjob_controller_partial_scaleup_test.go`: the same flow for the RayJob integration, whose workload slice naming differs.
- `test/integration/singlecluster/controller/jobs/job/job_controller_partial_scaleup_test.go`: the same flow for `NonIndexed` `batch/v1 Job`s (scaling `.spec.parallelism` alone).
- `test/integration/singlecluster/controller/jobs/job/job_controller_partial_scaleup_test.go`: the same flow for `Indexed` `batch/v1 Job`s, additionally verifying ascending completion-index ungating order.

#### E2E tests

Kueue has no e2e test that runs two Kueue versions.
Mixed-version MultiKueue behavior is covered by the integration tests above, which use the CRD of an older release on the worker.
Before step 2 merges, a manual run with kind upgrades the workers and then the manager, with `IMAGE_TAG` pinned per cluster, and the result is linked from the PR.

- Verifying end-to-end partial scale-up and opportunistic scale-up for elastic jobs under resource constraints.
- Verifying end-to-end eviction and readmission of a partially scaled-up elastic job, followed by resumed scale-up once capacity returns.

### Graduation Criteria

**Alpha (v0.20):**
- Feature gate `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp` disabled by default.
- Add integration for RayJob, RayCluster, RayService
- Unit and integration tests.

**Alpha (v0.21):**
- Add integration for batch.Job

**Alpha, step 1 (proposed):**
- Step 1 of [Rollout](#rollout) in one release: the `partialScaleUp` field, readers for typed and legacy floors, writers that keep typed floors, and the MultiKueue mismatch report for pruned or rejected floors.

**Alpha, step 2 (proposed, a later release than step 1):**
- Step 2 of [Rollout](#rollout): typed writers, once the oldest supported rollback target and the oldest supported MultiKueue worker release contain step 1.
- MultiKueue mixed-version integration tests from the [Test Plan](#test-plan).
- A test of the upgrade from v0.21 straight to step 2, or upgrade notes that require step 1 first.

**Beta:**
- Feature gate enabled by default.
- Address feedback from Alpha usage.
- No supported worker or rollback target writes legacy floors, and stored legacy floors are drained or migrated, so step 3 can remove the legacy reader.

**GA:**
- Feature gate locked to true.
- Integration for other job types that implements ElasticJob is added.

## Implementation History

- v0.20: Alpha, with the `RayJob`, `RayCluster`, and `RayService` integrations.
- v0.21: `batch/v1 Job` integration.

## Limitations
The feature was not evaluated on Multikueue.

## Drawbacks
- The feature defines the kueue behavior and the user should make sure partial scale up is compatible with the job controller.
- For Ray, gated pods waiting for capacity are recycled by the Ray autoscaler rather than waiting indefinitely. On Ray 2.47+ this is RAY_AUTOSCALER_RECONCILE_ALLOCATE_STATUS_TIMEOUT_S, one hour by default.
- see [StrictFIFO Constraint](#strictfifo-constraint)

## Alternatives

- **Keep the elastic floor in `minCount`.** Each case where the elastic meaning breaks the classic one needs its own cap or exemption, as in [#16742](https://github.com/kubernetes-sigs/kueue/pull/16742), [#19249](https://github.com/kubernetes-sigs/kueue/pull/19249) and [#19351](https://github.com/kubernetes-sigs/kueue/issues/19351), and elastic jobs can never use classic partial admission.
- **An annotation instead of a field.** It needs its own parsing and validation, and MultiKueue copies annotations only when it creates the remote Workload. The priority boost moved from an annotation to a Workload field ([#19177](https://github.com/kubernetes-sigs/kueue/pull/19177)), and partial preemption already stores its per-PodSet value as a field ([KEP-975](../975-partial-preemption/README.md)).
- **No stored floor, only the predecessor's current grant.** After eviction there is no predecessor, so every readmission would be all-or-nothing, which breaks [Eviction and readmission behavior](#eviction-and-readmission-behavior).
- **A floor that never goes below the first admitted count.** An eviction would not lose the count the user first asked for, and the floor would not depend on scale-down history. A job that scaled from 4 down to 1 and back to 4 would wait for 4 after eviction instead of being readmitted at 1. This amendment retains the existing scale-down behavior. A future proposal could use the same field for that policy.
- **Write both encodings in step 2.** Older releases would keep reading the legacy floor, but the classic partial admission exemptions for elastic `minCount` could never be removed.
- **Write typed floors in the same release as the readers.** A rollback to the previous release, or a worker on it, would prune the field. A manager that compares remote Workloads would then delete and dispatch the slice again in a loop.
- **A separate feature gate for the writer.** It does not help slices already in flight, which need the readers anyway, and the existing alpha gate already disables the whole feature.
