# WCI on CHASM: rollout and reversal

A WCI runs on one of two backends: the WCI workflow (this repo) or the `workercontroller.controller` CHASM archetype
in the server (`chasm/lib/workercontroller`). The client routes between them; WCIs move between backends without
losing scale-ups or spec.

A CHASM WCI calls its provider either inside history (`workercontroller.inProcessComputeProviders`) or on the WCI
process over the compute task queue (`workercontroller.remoteComputeProviders`). Both are namespace-scoped and empty by
default; in-process takes precedence. Real providers go in the remote list: they need the WCI process's cloud identity.
The in-process list is for the test providers in tests and local runs only. A WCI whose spec names a provider in neither list is created as, or stays, a workflow. A `nexus`
provider needs neither list: the customer's Nexus endpoint runs the operations, and such a WCI runs on CHASM only.

**Operating rule:** open creation or migration in a namespace only once the two lists together cover
`workercontroller.compute_providers.enabled`. Remove a type from the lists only after its CHASM WCIs have moved back
to the workflow; otherwise they can't scale. While a gate is open, the client logs a warning for each enabled type in
neither list, once per namespace until the list changes. An update that switches an existing CHASM WCI to an
uncovered type fails with `FailedPrecondition` and keeps its spec; migrate it back first.

## Gates

All namespace-scoped unless noted; the gates default off.

| Key | Effect |
|---|---|
| `workercontroller.enableChasmRouting` | Calls try both backends. The workflow is asked first while neither gate below covers the version (gate off, or the version outside its percent), CHASM first otherwise; deletes always ask CHASM first. Required by every gate below |
| `workercontroller.enableChasmCreation` + `workercontroller.chasmCreationRolloutPercent` | New WCIs are created on CHASM. Percent is keyed on deployment name + build ID |
| `workercontroller.enableChasmMigration` + `workercontroller.chasmMigrationRolloutPercent` | Workflow WCIs move to CHASM at their next continue-as-new. Also needs `workercontroller.instanceWorkflowVersion` ≥ 5 |
| `workercontroller.chasmMigrationManualOnly` | Turns automatic migration off whatever `enableChasmMigration` / `chasmMigrationRolloutPercent` say; `migrate-to-chasm` still works. Guards a namespace against cell-wide migration settings |
| `workercontroller.migrationActivationTimeout` (global, 2m) | How long a pending migration target waits for activation before aborting itself. Bounds how long a handover freezes updates and deletes, which callers retry for about 5 minutes; a shorter value only aborts more slow handovers |
| `workercontroller.workflowTaskQueue` (global) | Queue a WCI migrated back to the workflow starts on. Must match the WCI client's queue: cloud `temporal-sys-worker-controller-per-ns-tq`, OSS `temporal-sys-per-ns-tq` |

## Rollout

Per namespace, in order; watch the [metrics](#metrics) between steps. First turn on the `backend` metric tag
(`workercontroller.metrics.tags`, global), which these checks filter on.

1. `enableChasmRouting: true`. No behaviour change: every WCI is still a workflow, so the router falls
   through. Expect `worker_controller_client_requests{backend="workflow"}` only.
2. `enableChasmCreation: true`, `chasmCreationRolloutPercent` 1 → 10 → 100. New WCIs appear with
   `backend="chasm"`.
3. `instanceWorkflowVersion: 5`, wait until running WCIs have continued-as-new onto it.
4. `enableChasmMigration: true`, `chasmMigrationRolloutPercent` 1 → 10 → 100. Each WCI moves at its next
   continue-as-new: any spec update forces one, and task-adds and polls grow history until the server
   suggests one (`limit.historyCount.suggestContinueAsNew`, 4096 events), so busy WCIs move soon and
   idle ones slowly. Use `tdbg wc migrate-to-chasm` to move one now. Watch
   `worker_controller_instance_chasm_migration_count{migration_outcome}`.

### High-traffic namespaces

Move WCIs one at a time instead of by percent:

1. `enableChasmRouting: true` and `chasmMigrationManualOnly: true` for the namespace (set manual-only
   before any cell-wide `enableChasmMigration` / percent reaches it). `instanceWorkflowVersion: 5` as above.
2. Per WCI: `tdbg -n <namespace> worker-controller migrate-to-chasm --deployment-name <name> --build-id <id>`.
   It returns once the workflow accepts the request; the handover runs at the continue-as-new it
   forces. It is rejected if routing is off or the run predates version 5, and fails `NotFound` if no
   workflow runs the WCI (already on CHASM). A failed handover isn't retried; run it again.
3. Check `worker_controller_instance_chasm_migration_count{migration_outcome}` and that the WCI
   answers with `backend="chasm"` before moving the next one.

## Reversal

Per WCI, CHASM → workflow:

1. Close the migration gate for the WCI (`enableChasmMigration: false`, lower the percent, or
   `chasmMigrationManualOnly: true`), otherwise the new workflow migrates back at its first continue-as-new.
2. Run `tdbg -n <namespace> worker-controller migrate-to-workflow --deployment-name <name> --build-id <id>`
   (AdminService `MigrateWorkerControllerInstance`). The CHASM execution stops accepting work,
   starts the workflow from its state, and closes as MIGRATED; the router falls through to the
   workflow. Repeating it while the migration is in progress is a no-op; on an already-migrated
   WCI it fails as closed.
3. Check `worker_controller_instance_chasm_migrate_to_workflow_count{migration_outcome}` and that the
   WCI workflow is running.

Whole namespace: close creation and migration gates, migrate every CHASM WCI back, then turn
`enableChasmRouting` off. Turning routing off first strands CHASM WCIs: they keep scaling on their own
poll timer but no call reaches them, and the next spec update creates a workflow WCI alongside, so
two controllers scale the same worker set.

## Metrics

CHASM emits the workflow's metric names and tags. With `workercontroller.metrics.tags: {IncludeBackendTag: true}`
(global, off by default) CHASM emissions also carry `backend="chasm"` and `worker_controller_client_requests` is tagged
by the router with `backend="chasm"` or `backend="workflow"`; workflow instance emissions never carry it
(`backend=""` in PromQL). The queries below and the rollout checks need it on, so turn it on before step 1 and off
once the migration is done. Names below are as defined; the exported form depends on the
metrics reporter.

| What | Query |
|---|---|
| Who serves client calls | `sum by (backend, operation) (rate(worker_controller_client_requests[5m]))` |
| Scale-ups per backend | `sum by (backend, compute_provider) (rate(worker_controller_instance_scale_up_count[5m]))` |
| Task-adds reaching a WCI | `sum by (backend, skip_reason) (rate(worker_controller_instance_signals{signal_type="task_add"}[5m]))` |
| Provider failures | `sum by (backend, operation, error_type) (rate(worker_controller_instance_operations{error_type!="none"}[5m]))` |
| Backlog | `max by (backend, worker_deployment_name) (worker_controller_instance_backlog_count)` |
| Workflow → CHASM | `sum by (migration_outcome) (rate(worker_controller_instance_chasm_migration_count[5m]))` |
| CHASM → workflow | `sum by (migration_outcome) (rate(worker_controller_instance_chasm_migrate_to_workflow_count[5m]))` |
| Hook failures | `sum (rate(worker_controller_instance_task_match_error_count[5m]))` |
| Lost poll timers (CHASM) | `sum by (trigger) (increase(worker_controller_instance_chasm_poll_timer_healed_count[1h]))`; any is a WCI that stopped scaling until a task-add, update or validation re-armed it |
| Handovers never activated (CHASM) | `sum by (trigger) (increase(worker_controller_instance_chasm_activation_deadline_abort_count[1h]))`; a pending target aborted past its deadline, so the workflow went quiet between prepare and activate |
| Poll lag (CHASM) | p99 of the `worker_controller_instance_chasm_poll_lag` timer: how late polls run after their scheduled time |

Not emitted on CHASM: `scaling_action_processing_latency`, `activities`, and the registration
invoke/resize done synchronously on update.

## Known gaps

- **Instance limit:** `workercontroller.maxInstances` counts WCIs on both backends and applies to creation on
  either. It is a soft limit: it races the create, and a WCI mid-migration counts twice.
- **Task-adds during workflow → CHASM:** none are lost. The frozen workflow queues signals and sends
  the queue with each activate attempt, keeps it if the handover fails, and after activation forwards
  new ones until none arrive; CHASM applies each once. CHASM also polls metrics as soon as it activates.
- **Task-adds during CHASM → workflow:** none are lost once the server includes this change. CHASM
  queues them while migrating, sends the queue with the activation, and replays it itself if the
  handover fails; after it closes, task-adds go to the workflow. The workflow polls metrics as soon
  as it activates.
- **Region-scoped WCIs** move to CHASM only where history knows its region; elsewhere they stay workflows.
