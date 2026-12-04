# Go worker staging retest

The Ivinco staging runs of December 1 and 3, 2026 used commit e1a77aa,
real boards input (over two million documents) and about 1,000 rules.
Keep that harness and input unchanged for comparison. The prior synthetic
benchmark is not evidence that the worker is faster on this workload.

## Required before publication

- Finish the upstream review of PR #22 (group-aware scaler) and PR #23
  (cluster recovery). Both are separate open PRs as of this report.
  Do not import the fork's registry changes or replace the production
  release workflow with the fork's workflow.
- Integrate the reviewed fixes, run full CI, including real Kafka and
  the exact Java output golden check, and manually publish the new PR
  head via the existing staging publication procedure.
- Record the actual Java and Go SHAs, all image tags, Manticore version,
  rule set and worker configuration. The Java baseline should have the
  same reviewed PHP/UI/Manticore changes as the Go candidate.

## Performance

Run the same backlog with the same CPU and memory requests/limits,
Kafka partitions, rule set and output/JSLT mode. First set equal min/max
replicas to isolate worker throughput; then repeat with normal scaling.
Use at least three independent runs per variant, report median input
documents/s, output records and duplicates, time to drain backlog, CPU
seconds per million input documents, cgroup throttling, RSS and GC.
Compare actual processed input rather than produced output counts alone.

Capture /metrics before and after the same steady-state window:

- worker_mapping_time: mapping; worker_pq_prepare_time: serialize,
  lowercase and escape PQ input; worker_query_time: Manticore calls;
- worker_jslt_time: accumulated JSLT time per processed chunk;
  worker_kafka_produce_time: output acknowledgements;
  worker_kafka_commit_time: input offset commits;
- worker_batch_handling_time: overlapping total, not an additional stage;
  worker_kafka_consume_time includes idle polling.

For a separate diagnostic run (not the uninstrumented benchmark),
temporarily enable the loopback-only Go profiler on the **staging**
StatefulSet worker container:

    kubectl -n STAGING_NAMESPACE set env statefulset/STREAM --containers=WORKER STREAMS_PPROF=1 LOG_LEVEL=DEBUG
    kubectl -n STAGING_NAMESPACE rollout status statefulset/STREAM
    kubectl -n STAGING_NAMESPACE port-forward pod/STREAM-0 6060:6060
    curl -fsS 'http://127.0.0.1:6060/debug/pprof/profile?seconds=60' -o cpu.pb.gz
    curl -fsS 'http://127.0.0.1:6060/debug/pprof/heap' -o heap.pb.gz
    go tool pprof -top cpu.pb.gz
    go tool pprof -top -alloc_space heap.pb.gz

Capture CPU while processing an existing backlog. Collect profiles from
the busy worker; also report actual batch sizes. The profiler is disabled
by default and is not served on :8081. Do not expose it through a Service
or ingress. Revert the temporary environment changes afterwards using
the team's normal staging procedure. Debug logs contain batch counts and
timings, not document payloads.

## Stability and output parity

Repeat the original nine integration tests and the specific failures:

- scale up and down under load; compare per-partition input offsets and
  output identities and multiplicities;
- restart pod 0 and a nonzero pod after scaling, rolling restart, and
  full restart; verify cluster primary/synced and rule writes replicate
  across every node (not just successful matching);
- suspend/resume through the UI without manually deleting pods;
  verify queued messages are delivered and offsets advance only when
  processing resumes;
- inspect the 151 Turkish dotted-I mismatches. Provide an anonymized
  minimal input, mapping config, exact rule and filters, expected vs actual
  matching result, and PHP/mbstring version and locale of the Java image.
  Preserve literal and escaped Unicode and combining marks. Do not change
  Unicode folding globally without a reproducible case.

## Release gate

Require identical normal output except explicitly accepted behavior
changes, no data loss, successful recovery and rule writes, no stuck
suspend/resume and comparable throughput on the production-derived
workload. An unresolved regression or unsafe recovery is a no-go.
