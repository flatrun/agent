# On-demand Compose workers

Set the worker minimum and maximum per project in its `service.yml`. A deployment admin can also update `worker_pools` with `PUT /api/deployments/:name/metadata`. The Linux agent checks the settings every 15 seconds. Changes take effect without restarting it.

```yaml
worker_pools:
  - type: sourceant
    service: worker
    probe_service: api
    min: 0
    max: 5
    worker_memory_bytes: 536870912
    idle_seconds: 60
    lane: all
```

Define `worker` once in Compose. Use the Sourceant image with the same database, configuration, plugins and job dependencies as the API. Give it a profile such as `profiles: [workers]` so ordinary Compose startup starts only the API. Keep the image available on the host. Set `mem_limit` in Compose for a hard memory limit. FlatRun uses `worker_memory_bytes` to reserve room for each new worker and respects the host's `capacity.host_memory_reserve`.

The Sourceant integration runs `sourceant work --lane all --print-demand` in the running API service. Both images must support the queue-worker commands. The count includes active jobs and jobs eligible to start. The lane defaults to `all`. FlatRun launches workers from the declared service, including the first worker after a period at zero. It recovers running workers from Docker after an agent restart. If the probe service stops, the report is invalid, or the queue cannot be read, the agent suspends demand-based changes until the probe recovers.

The minimum keeps workers ready while the queue is healthy and host capacity allows. Extra Sourceant workers exit after the configured idle period, which defaults to 60 seconds. When demand stays low the agent can also ask a worker to drain. Removing a managed pool drains its workers. Draining lets the worker finish the job it owns and exit. A busy worker can remain above a new maximum until its job finishes. The controller never escalates a drain to a forced kill. A worker or host crash still follows the queue's ordinary retry policy.

## Custom applications

For an application using a Redis ready list and a processing list, use `type: redis-lists`, point `probe_service` at its Redis 7 or newer service, and set `ready_list` and `processing_list` to the two queue keys. FlatRun uses the container’s local `redis-cli` connection to count both lists in a single read-only operation. Configure its authentication in the probe service. Set `jobs_per_worker` for a worker that handles several jobs concurrently (default 1). Use this integration only for queues that actually use the two-list layout. Set `drain_on_term: true` when the worker’s normal shutdown waits for current jobs. No demand publisher is needed.

Use `type: file` with the same service, probe, minimum, maximum and memory options. The project supplies its worker command, image, environment and limits through Compose. Set `drain_on_term: true` only if the worker receives SIGTERM, stops taking new jobs and completes its current work. The observer runs independently of the workers and atomically replaces `/tmp/worker-demand.json` inside the probe service. Publish `{"workers": 3, "observed_at": 1800000000}` with the total workers needed and the current Unix time in seconds. Reports expire after one minute. A queue shared with other consumers should report only the work assigned to this pool.

## Existing named pools

List the always-running worker first, followed by the services it may wake. Five names allow five workers in total. Declare one replica for each service.

```yaml
worker_pools:
  - services: [worker, worker-2, worker-3, worker-4, worker-5]
    worker_memory_bytes: 1073741824
```

The first worker publishes a JSON object at `/tmp/worker-demand.json` inside its container. Set `workers` to the total number of jobs running or ready to run and `observed_at` to Unix time in seconds. Replace the file atomically. The agent reads it every 15 seconds and ignores reports more than a minute old. Set `worker_memory_bytes` to the expected peak memory for one extra worker. FlatRun starts it only if that memory is available after setting aside the agent’s `capacity.host_memory_reserve`.

Deploy the first worker with its normal restart policy. Give extra services a Compose profile such as `profiles: [burst]` so an ordinary deployment starts only the first worker. Use the same locally available image as the first worker. Configure extras to finish their current job, exit after an idle period and stay stopped after a clean exit. The agent starts at most one extra container per tick. Stopping the first worker suspends wakeups for that pool.

Both pool modes reserve the remaining peak memory of active named and managed workers before starting another worker. Under demand, FlatRun can resume a paused managed worker or a paused extra named worker in its existing slot. Pausing the first named worker suspends its pool.
