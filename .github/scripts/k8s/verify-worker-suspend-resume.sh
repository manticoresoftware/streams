#!/usr/bin/env bash
set -euo pipefail

# Run only against the isolated E2E pipeline AFTER the Java golden check.
: "${APP_NAMESPACE:?}" "${PIPELINE:?}" "${KAFKA_NAMESPACE:?}" "${KAFKA_POD:?}"
: "${INPUT_START_OFFSET:?}" "${FIXTURE_RECORDS:?}" "${START_OFFSET:?}" "${EXPECTED_RECORDS:?}"
pod="${PIPELINE}-0"
expected_input=$((INPUT_START_OFFSET + FIXTURE_RECORDS))
expected_output=$((START_OFFSET + EXPECTED_RECORDS))
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
kube() { kubectl -n "$APP_NAMESPACE" "$@"; }
kafka() {
  local tool=$1
  shift
  kubectl -n "$KAFKA_NAMESPACE" exec "$KAFKA_POD" -c kafka -- \
    "/opt/bitnami/kafka/bin/$tool" --bootstrap-server localhost:9092 "$@"
}
offset() {
  kafka kafka-get-offsets.sh --topic "$1" | awk -F: '$2 == 0 { print $3 }'
}
committed() {
  kafka kafka-consumer-groups.sh --describe --group ms_test_stream |
    awk '$2 == "my-docs" && $3 == 0 { print $4 }'
}
uid() { kube get pod "$pod" -o jsonpath='{.metadata.uid}'; }
worker=$(kube get pod "$pod" -o json | jq -er '.spec.containers[] | select(.name | endswith("-worker")) | .name')
[[ "$(offset my-docs)" == "$expected_input" && "$(committed)" == "$expected_input" ]]
[[ "$(offset my-results)" == "$expected_output" ]]

# Reuse one known matching original JSON record, rather than inventing a
# document whose matching could depend on the fixture's language/tokenizer.
kafka kafka-console-consumer.sh --topic my-results --partition 0 \
  --offset "$START_OFFSET" --max-messages 1 --timeout-ms 30000 > "$dir/expected.jsonl"
test "$(wc -l < "$dir/expected.jsonl")" -eq 1

rollout_suspend() {
  local value=$1 before
  before=$(uid)
  # Same operation as UI suspendHandler/resumeHandler: change pod-template env.
  kube set env "statefulset/$PIPELINE" --containers="$worker" "SUSPEND=$value"
  kube rollout status "statefulset/$PIPELINE" --timeout=180s
  kube wait --for=condition=Ready "pod/$pod" --timeout=120s
  [[ "$(uid)" != "$before" ]]
  kube get pod "$pod" -o json | jq -e --arg container "$worker" --arg value "$value" '
    .spec.containers[] | select(.name == $container) | .env[] |
    select(.name == "SUSPEND") | .value == $value' >/dev/null
}
rollout_suspend 1

# A suspended worker is ready for rollout but must leave the Kafka group.
until_empty=$((SECONDS + 90))
while true; do
  group=$(kafka kafka-consumer-groups.sh --describe --group ms_test_stream --state)
  if awk '$1 == "ms_test_stream" && $(NF-1) == "Empty" && $NF == 0 { found=1 } END { exit !found }' <<< "$group"; then
    break
  fi
  (( SECONDS < until_empty )) || { echo "Suspended group did not become empty: $group" >&2; exit 1; }
  sleep 2
done

# Send one additional matching record while suspended; it must stay pending.
kubectl -n "$KAFKA_NAMESPACE" exec -i "$KAFKA_POD" -c kafka -- \
  /opt/bitnami/kafka/bin/kafka-console-producer.sh --bootstrap-server localhost:9092 \
  --topic my-docs < "$dir/expected.jsonl"
[[ "$(offset my-docs)" == "$((expected_input + 1))" ]]
[[ "$(committed)" == "$expected_input" && "$(offset my-results)" == "$expected_output" ]]

rollout_suspend 0
deadline=$((SECONDS + 120))
while true; do
  current=$(offset my-results)
  if (( current > expected_output + 1 )); then
    echo "Unexpected duplicate output after resume" >&2; exit 1
  fi
  if [[ "$current" == "$((expected_output + 1))" && "$(committed)" == "$((expected_input + 1))" ]]; then
    break
  fi
  (( SECONDS < deadline )) || { echo 'Resume did not process pending input' >&2; exit 1; }
  sleep 2
done
kafka kafka-console-consumer.sh --topic my-results --partition 0 \
  --offset "$expected_output" --max-messages 1 --timeout-ms 30000 > "$dir/actual.jsonl"
expected=$(python3 .github/scripts/k8s/kafka-output-sha256.py "$dir/expected.jsonl" 1)
actual=$(python3 .github/scripts/k8s/kafka-output-sha256.py "$dir/actual.jsonl" 1)
[[ "$expected" == "$actual" && "$(offset my-results)" == "$((expected_output + 1))" ]]
echo 'Suspend/resume rollout succeeded; pending input was delivered exactly once without manual pod deletion.'
