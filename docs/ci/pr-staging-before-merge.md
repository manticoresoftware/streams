# Test PR #12 on staging before merging

Ordinary PR CI builds and tests six images without publishing them. A maintainer
can opt in to staging publication by manually dispatching the existing CI
workflow on the PR branch:

```sh
gh workflow run ci.yml -R manticoresoftware/streams --ref wip/go-worker
```

Do not dispatch on master for this purpose. The manual run repeats all normal
tests and builds; only after they succeed does `publish-pr-staging` verify
that the source is still the open PR #12 head and publish the six exact image
artifacts from the same run to GHCR. The tag is the normal Streams version,
derived by `materialize-chart-version.sh` from the checked-out commit, e.g.
`32.0.5-abcdef1`. The ordinary chart uses that same appVersion for all six
components (including generated pipeline configuration).

Publication is serialized and refuses to push if any destination tag already
exists or the registry check is inconclusive. A partially published run must
not be retried by overwriting tags; prepare a fresh source commit instead.
After pushing, the job verifies each remote image config digest against the
tested local image. No latest tag, GitHub Release, or chart handoff artifact
is needed. The master-only publish and release jobs remain unchanged.

## Staging handoff

Only after the manual run succeeds, share the **full source commit SHA**.
Use the usual deployment workflow with that commit. If deploying from a
checkout rather than a source archive, materialize the chart version first
(if the deployment tooling does not already do so):

```sh
git clone https://github.com/manticoresoftware/streams.git
cd streams
git checkout --detach FULL_COMMIT_SHA
bash .github/scripts/materialize-chart-version.sh
```

The chart's appVersion must match the image tag printed in the successful
CI summary. No special PR values file is needed. If the environment explicitly
pins image tags/repositories in its Helm values, update those overrides using
the team's normal procedure; otherwise they can override appVersion. Deploy
only to staging, using its existing Helm release and configuration.

Verify the UI, scaler, Manticore, rules checker and existing pipeline StatefulSets
use the candidate images. Existing pipelines may need their normal
reconciliation/rollout procedure. Test real PQ/JSLT rules, output parity,
rolling upgrade, restart/replay, duplicates, Kafka lag and poison records.
Do not reset shared consumer group offsets or touch production topics.
