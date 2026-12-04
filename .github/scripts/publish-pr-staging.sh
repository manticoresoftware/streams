#!/usr/bin/env bash
set -euo pipefail

: "${IMAGE_TAG:?}"
: "${GITHUB_SHA:?}"
: "${GITHUB_ACTOR:?}"
: "${GHCR_TOKEN:?}"
: "${GH_TOKEN:?}"
: "${GITHUB_REPOSITORY:?}"
[[ "$GITHUB_EVENT_NAME" == workflow_dispatch && "$GITHUB_REF" == refs/heads/wip/go-worker ]]
[[ "$(git rev-parse HEAD)" == "$GITHUB_SHA" ]]
[[ "$IMAGE_TAG" =~ ^[0-9]+\.[0-9]+\.[0-9]+-g?[0-9a-f]+$ ]]
[[ "$IMAGE_TAG" == "$(awk '/^appVersion:/ { print $2; exit }' helm-chart/Chart.yaml)" ]]
components=(worker manticore scaler rules_checker ui ui-nginx)
registry=ghcr.io
prefix=manticoresoftware/streams
accept='application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json'

# Re-check the PR just before publication. Do not publish a stale branch head.
pr=$(gh api "repos/${GITHUB_REPOSITORY}/pulls/12")
jq -e --arg sha "$GITHUB_SHA" --arg repo "$GITHUB_REPOSITORY" '
  .state == "open" and .base.ref == "master" and .head.ref == "wip/go-worker" and
  .head.repo.full_name == $repo and .head.sha == $sha
' <<< "$pr" >/dev/null

echo "$GHCR_TOKEN" | docker login "$registry" --username "$GITHUB_ACTOR" --password-stdin
trap 'docker logout "$registry" >/dev/null || true' EXIT
declare -A tokens
for component in "${components[@]}"; do
  archive="ci-staging-images/${component}.tar.gz"
  test -s "$archive"
  gzip -t "$archive"
  gzip -dc "$archive" | docker load
  docker image inspect "streams/${component}:ci" >/dev/null
  tokens[$component]=$(curl --silent --show-error --fail --retry 2 \
    --user "$GITHUB_ACTOR:$GHCR_TOKEN" --get "https://$registry/token" \
    --data-urlencode "service=$registry" \
    --data-urlencode "scope=repository:$prefix/$component:pull" |
    jq -er '(.token // .access_token) | select(type == "string" and length > 0)')
done

# GHCR does not offer atomic create-if-absent tags. Serialize staging jobs,
# check ALL tags before the first push, and re-check immediately before each
# individual push. Any unexpected status (including auth errors) is fatal.
assert_absent() {
  local component=$1 status
  status=$(curl --silent --show-error --retry 2 --head --output /dev/null \
    --write-out '%{http_code}' --header "Authorization: Bearer ${tokens[$component]}" \
    --header "Accept: $accept" \
    "https://$registry/v2/$prefix/$component/manifests/$IMAGE_TAG")
  if [[ "$status" != 404 ]]; then
    echo "Refusing to publish $prefix/$component:$IMAGE_TAG (registry HTTP $status; expected 404)" >&2
    return 1
  fi
}
for component in "${components[@]}"; do
  assert_absent "$component"
done
for component in "${components[@]}"; do
  assert_absent "$component"
  image="$registry/$prefix/$component:$IMAGE_TAG"
  docker tag "streams/$component:ci" "$image"
  docker push "$image"
done

# Fetch published manifests and check that they point at the exact local
# image config IDs from the tested build artifacts. No rebuild, no latest tag.
{
  echo "### PR #12 staging images"
  echo
  echo "Source commit: $GITHUB_SHA"
  echo
  echo "Image tag: $IMAGE_TAG"
  echo
  echo '| Image | Config digest |'
  echo '|---|---|'
} >> "$GITHUB_STEP_SUMMARY"
for component in "${components[@]}"; do
  image="$registry/$prefix/$component:$IMAGE_TAG"
  manifest=$(curl --silent --show-error --fail --retry 2 \
    --header "Authorization: Bearer ${tokens[$component]}" --header "Accept: $accept" \
    "https://$registry/v2/$prefix/$component/manifests/$IMAGE_TAG")
  remote_id=$(jq -er '.config.digest' <<< "$manifest")
  local_id=$(docker image inspect --format '{{.Id}}' "streams/$component:ci")
  [[ "$remote_id" == "$local_id" ]] || {
    echo "Published image config mismatch for $image: $remote_id vs $local_id" >&2
    exit 1
  }
  printf 'Verified %s (%s)\n' "$image" "$remote_id"
  printf '| %s | %s |\n' "$image" "$remote_id" >> "$GITHUB_STEP_SUMMARY"
done
{
  echo
  echo 'All six images verified. Staging can deploy by checking out the source commit.'
  echo 'No GitHub Release or production deployment was created.'
} >> "$GITHUB_STEP_SUMMARY"
