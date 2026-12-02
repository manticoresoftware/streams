#!/usr/bin/env bash
set -euo pipefail

# A separate Manticore-only fixture: no Kafka/scaler, no production pipeline changes.
mode=${1:-ready}
case "$mode" in
  ready) fixture=replica-recovery-test; pipeline=recoverytest ;;
  notready) fixture=replica-recovery-notready; pipeline=recoverynotready ;;
  stopped) fixture=replica-recovery-stopped; pipeline=recoverystopped ;;
  *) echo "Unknown recovery scenario: $mode" >&2; exit 2 ;;
esac
cluster=${pipeline}_cluster
rule_id=987654321
k() { kubectl -n "$APP_NAMESPACE" "$@"; }
node() { local ordinal=$1; shift; k exec "$fixture-$ordinal" -c manticore -- "$@"; }
sql() { local ordinal=$1; shift; node "$ordinal" sh -ec 'mysql -h0 -P"$MANTICORE_PORT" --connect-timeout=3 -B -N -e "$1"' sh "$1"; }
status() { sql "$1" "SHOW STATUS LIKE 'cluster_${cluster}_$2'" | awk -v key="cluster_${cluster}_$2" '{gsub(/[|\t]/, " ")} $1 == key {print $2}'; }
wait_cluster() {
  local ordinal=$1 size=$2 end=$((SECONDS + 120))
  until [[ $(status "$ordinal" status 2>/dev/null || true) == primary && $(status "$ordinal" node_state 2>/dev/null || true) == synced && $(status "$ordinal" size 2>/dev/null || true) == "$size" ]]; do
    if (( SECONDS >= end )); then
      echo "Node $ordinal did not become primary/synced with $size members" >&2
      return 1
    fi
    sleep 2
  done
}
cleanup() {
  local result=$?
  if (( result != 0 )); then
    k get pods -l "name=$fixture" -o wide || true
    for ordinal in 0 1 2; do k logs "$fixture-$ordinal" -c manticore --tail=80 || true; done
  fi
  k delete statefulset "$fixture" --ignore-not-found --wait=true --timeout=90s || true
  k delete service "$fixture" --ignore-not-found || true
  k delete pvc -l "recovery-fixture=$fixture" --ignore-not-found --wait=false || true
}
if [[ -n $(k get statefulset "$fixture" --ignore-not-found -o name) || -n $(k get service "$fixture" --ignore-not-found -o name) || -n $(k get pvc -l "recovery-fixture=$fixture" -o name) ]]; then
  echo "Fixture $fixture already exists; refusing to modify it" >&2
  exit 1
fi
trap cleanup EXIT

# Reuse the image, config and volumes of the pipeline created by the existing E2E.
# Give the fixture a proper headless discovery service, independent of the client Service test.
k apply -f - <<YAML
apiVersion: v1
kind: Service
metadata:
  name: $fixture
spec:
  clusterIP: None
  publishNotReadyAddresses: true
  selector:
    name: $fixture
  ports:
    - name: sql
      port: 9306
    - name: binary
      port: 9312
YAML
k get statefulset "$PIPELINE" -o json | jq --arg name "$fixture" --arg namespace "$APP_NAMESPACE" --arg pipeline "$pipeline" '
  .spec as $spec | {
    apiVersion: "apps/v1", kind: "StatefulSet", metadata: {name: $name},
    spec: ($spec | .replicas = 3 | .serviceName = $name |
      .selector = {matchLabels: {name: $name}} |
      .template.metadata = {labels: (.template.metadata.labels | .name = $name | .["app.kubernetes.io/pipeline"] = $pipeline)} |
      .template.spec.containers = [.template.spec.containers[] | select(.name | endswith("-manticore")) |
        .name = "manticore" | del(.livenessProbe, .startupProbe) |
        .env |= map(if .name == "PIPELINE" then .value = $pipeline
                    elif .name == "MANTICORE_SERVICE_PATH" then .value = ("." + $name + "." + $namespace + ".svc.cluster.local")
                    elif .name == "TELEGRAM_TOKEN" or .name == "TELEGRAM_CHAT_ID" then .value = ""
                    else . end)] |
      .volumeClaimTemplates |= map(.metadata = {name: .metadata.name, labels: {"recovery-fixture": $name}} | del(.status)))
  }' | k apply -f -
k rollout status "statefulset/$fixture" --timeout=360s
for ordinal in 0 1 2; do wait_cluster "$ordinal" 3; done

# Stop only pod-0's searchd; keep its local data and leave two healthy peers.
node 0 supervisorctl stop quorum_recover
node 0 supervisorctl stop searchd
node 0 grep -Eq '^safe_to_bootstrap:[[:space:]]*0[[:space:]]*$' /var/lib/manticore/grastate.dat
wait_cluster 1 2
wait_cluster 2 2
sql 1 "INSERT INTO $cluster:pq (id, query, filters, tags) VALUES ($rule_id, 'recoverytest', '', '')"
sql 2 "SELECT id FROM pq WHERE id = $rule_id" | grep -qw "$rule_id"
echo "Peers are primary and contain new rule $rule_id; pod-0 is stopped and stale"

# A failed readiness probe is not proof that searchd has stopped. Reproduce
# the same DNS failure with live, primary peers whose readiness checks fail.
if [[ $mode == notready ]]; then
  for ordinal in 1 2; do
    node "$ordinal" sh -ec 'cp /etc/manticoresearch/r_probe.sh /tmp/r_probe.original; printf "#!/bin/bash\nexit 1\n" > /etc/manticoresearch/r_probe.sh'
  done
  for ordinal in 1 2; do
    k wait --for=condition=Ready=false "pod/$fixture-$ordinal" --timeout=90s
    wait_cluster "$ordinal" 2
    sql "$ordinal" "SELECT id FROM pq WHERE id = $rule_id" | grep -qw "$rule_id"
  done
  echo 'Both peers are NotReady, but searchd is primary/synced and has the newer rule'
fi

# A complete shutdown does not make pod-0 authoritative: pod-0 stopped
# before the new write, and pod-2 is the last node to leave the cluster.
if [[ $mode == stopped ]]; then
  for ordinal in 1 2; do
    node "$ordinal" supervisorctl stop quorum_recover
  done
  node 1 supervisorctl stop searchd
  wait_cluster 2 1
  sql 2 "SELECT id FROM pq WHERE id = $rule_id" | grep -qw "$rule_id"
  node 2 supervisorctl stop searchd
  for ordinal in 1 2; do
    k wait --for=condition=Ready=false "pod/$fixture-$ordinal" --timeout=90s
  done
  node 0 grep -Eq '^safe_to_bootstrap:[[:space:]]*0[[:space:]]*$' /var/lib/manticore/grastate.dat
  node 2 grep -Eq '^safe_to_bootstrap:[[:space:]]*1[[:space:]]*$' /var/lib/manticore/grastate.dat
  echo 'All searchd processes are stopped; pod-2 is safe to bootstrap and pod-0 is stale'
fi

# Remove only the test fixture's governing headless Service. Pod IPs and the
# live replication links are unchanged, but both the old and new peer-discovery
# code can no longer resolve the peer names. Check both DNS name formats.
if [[ $mode != stopped ]]; then
  k delete service "$fixture"
  dns_names=()
  for ordinal in 1 2; do
    dns_names+=("$fixture-$ordinal.$fixture.$APP_NAMESPACE" "$fixture-$ordinal.$fixture.$APP_NAMESPACE.svc.cluster.local")
  done
  end=$((SECONDS + 90))
  until node 0 php -r 'foreach (array_slice($argv, 1) as $host) { if (gethostbyname($host) !== $host) { exit(1); } }' "${dns_names[@]}"; do
    if (( SECONDS >= end )); then
      echo 'TEST SETUP FAILED: peer DNS names are still resolvable' >&2
      exit 1
    fi
    sleep 2
  done
  echo 'Confirmed: peer DNS discovery is unavailable from pod-0'
fi

# Run the real startup script with its normal environment. Historical #20 may
# prevent recovery; that is not the regression under test. The safety checks
# below allow either refusal to start or joining the original cluster.
rc=0
output=$(node 0 timeout -k 5s 90s /usr/bin/php /etc/manticoresearch/replica.php 2>&1) || rc=$?
printf 'replica.php exit status: %s\n%s\n' "$rc" "$output"
if ! grep -Fq 'Has cluster' <<< "$output"; then
  echo 'TEST SETUP FAILED: replica.php did not reach the existing-cluster startup path' >&2
  exit 1
fi

if grep -Fq 'start the cluster from local data (safe_to_bootstrap: 1)' <<< "$output"; then
  echo "FAIL ($mode): pod-0 forcibly enabled bootstrap despite stale data" >&2
  exit 1
fi
# A failed cluster startup may leave no grastate.dat. Distinguish an absent
# file from a failed kubectl exec or read; absence alone is not a safety check.
grastate=$(node 0 sh -ec '
  if [ -e /var/lib/manticore/grastate.dat ]; then
    cat /var/lib/manticore/grastate.dat
  else
    echo "grastate.dat is absent"
  fi
')
printf '%s\n' "$grastate"
if grep -Eq '^safe_to_bootstrap:[[:space:]]*1[[:space:]]*$' <<< "$grastate"; then
  echo "FAIL ($mode): pod-0 enabled bootstrap despite stale data" >&2
  exit 1
fi

# Check the actual cluster state even when the file is absent. A successful
# SQL query may return no cluster status if searchd is running standalone.
# If SQL is unavailable, require explicit evidence that searchd is stopped.
if ! state=$(status 0 status); then
  process=$(node 0 sh -ec 'supervisorctl status searchd || [ "$?" -eq 3 ]')
  printf '%s\n' "$process"
  if ! grep -Eq '^searchd[[:space:]]+(STOPPED|EXITED|FATAL)([[:space:]]|$)' <<< "$process"; then
    echo 'TEST FAILED: cannot establish pod-0 cluster state' >&2
    exit 1
  fi
  state=stopped
fi
echo "pod-0 cluster status: ${state:-unavailable}"
if [[ $state == primary ]]; then
  if ! sql 0 "SELECT id FROM pq WHERE id = $rule_id" | grep -qw "$rule_id"; then
    echo "FAIL ($mode): pod-0 started a primary cluster without the newer rule" >&2
    exit 1
  fi
  if [[ $mode != stopped ]]; then
    for ordinal in 0 1 2; do wait_cluster "$ordinal" 3; done
  fi
fi
if [[ $mode != stopped ]]; then
  for ordinal in 1 2; do
    [[ $(status "$ordinal" status) == primary ]]
    [[ $(status "$ordinal" node_state) == synced ]]
    sql "$ordinal" "SELECT id FROM pq WHERE id = $rule_id" | grep -qw "$rule_id"
  done
fi
echo "PASS ($mode): no unsafe bootstrap from stale data observed"
