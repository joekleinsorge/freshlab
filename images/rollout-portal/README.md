# Rollout portal

A desktop page for steering an app's progressive deliveries, at
https://deploy.kleinsorge.dev. It shows only the app: one column per
environment (dev, prod) on one drawn line, each with its version, health, pods
and rollout, and a **What changed** column between neighbours that holds
Promote when it can act. It is one fixed look (a transit line on white, with
the OFL-licensed Space Grotesk and JetBrains Mono bundled in `static/fonts`),
at least 1,100 px wide; narrower windows scroll sideways.

Where a version runs comes from the live Rollouts. What changed is the list of
commits touching the app's `sourcePath` between the two environments' builds:
each image's `org.opencontainers.image.revision` label (read once per digest
from the public registry) and GitHub's public compare and commits API, both
cached. When the newer build and every release between carry a
`dev.kleinsorge.changelog` label (written by `scripts/release-image`), What
changed lists each release instead, from the registry's tags: version, date, the
`dev.kleinsorge.<app>.note` headline, grouped entries, and the files changed in
`sourcePath` with a link to the diff. Images without the label keep the commit
list; both read every page of GitHub's compare, so long ranges are complete.
When GitHub does not answer, the page says so and links to the
comparison. The deploy pipeline (Kargo) stays behind the page: it supplies the
build behind a version and carries out Promote, Roll back and Retry the deploy,
but none of its words appear.

Buttons appear only when they act:

| Button | When | What it does |
| --- | --- | --- |
| Pause / Resume | during a canary | Sets `spec.paused`. Resume keeps waiting out a timed pause step. |
| Next step now | during a canary, before the last step | Advances `status.currentStepIndex`. |
| Send all traffic to X | during a canary | Sets `status.promoteFull`. |
| Abort | during a canary | Sets `status.abort`. |
| Retry X | after a failed canary | Clears `status.abort`. |
| Retry the deploy | after a deploy that did not finish | Asks the pipeline to deploy that version again. |
| Roll back to X | when idle and an earlier version exists | Asks the pipeline to deploy the previous version. |
| Promote X to prod | when dev has settled on a version cleared for prod | Asks the pipeline to deploy it. |

Health checks are plain rows. Each metric's label and format (`percent` for a
0-1 fraction, `milliseconds` for seconds, `number`) come from `metrics` in
`platform/rollout-portal/config.json`; the threshold comes from the analysis's
success condition. The first empty readings show as "no data yet". Traffic split
appears only during a canary; idle environments show the next canary's steps.

Rollout controls change the Rollout's live state, as the Argo Rollouts CLI and
the Argo CD actions do. Argo CD does not report them as drift because Git
never sets those fields. Every action is logged with the user and leaves an
Event on the Rollout (reason `PortalAction` or `PortalDeploy`).

## Access

There is no login, by choice: like the Argo Rollouts dashboard, anyone who can
reach https://deploy.kleinsorge.dev can use every control. The portal runs with
`-auth=none` and attributes each action to the client address the Gateway
reports (for example `anonymous (192.168.1.50)`), in its log and in the Event
it leaves on the Rollout. A NetworkPolicy admits only the shared Istio Gateway
and kubelet probes. Write requests need a same-origin `X-Rollout-Portal`
header, so another web page cannot press the buttons from your browser.

`-auth=proxy` (trust an oauth2-proxy's `X-Forwarded-Email` and
`X-Forwarded-Groups`, optionally with `-required-group`) is still there if a
login is ever wanted. Use it only when nothing but the proxy can reach the pod.

What limits the damage is RBAC, not a login: the ServiceAccount has no
cluster-wide rights. Each pipeline grants it:

- in every Stage namespace, `apps/<app>/base/portal-access.yaml`: get and
  patch one named Rollout (and its status), read AnalysisRuns and
  ReplicaSets, list and create Events;
- in the pipeline's project, a Role in `kargo.yaml`: get and `promote` the named
  Stages, read Freight, create Promotions.

## Adding a pipeline

1. Add the app, its environments, its `repo`, `sourcePath` and `image`, and its `metrics` to `platform/rollout-portal/config.json`.
2. Add the two Roles above to the app, binding
   `system:serviceaccount:rollout-portal:rollout-portal`.

The portal shows nothing outside its config, whatever RBAC allows.

## Releasing

Run the **Rollout portal image** workflow with a new SemVer version, or, when
Actions is unavailable, build locally: `docker buildx build --platform
linux/amd64 --build-arg VERSION=X --label org.opencontainers.image.revision=<commit>
--label org.opencontainers.image.version=X --push -t
ghcr.io/joekleinsorge/rollout-portal:X images/rollout-portal`, then sign the
digest with `cosign sign`. Put the printed `image:` reference in
`platform/rollout-portal/portal.yaml`. A locally signed image needs its key
trusted in `system/kyverno/templates/image-policies.yaml`.

## Running locally

```shell
cd images/rollout-portal
go test ./...
kubectl proxy --port=8001 &
go run . -config ../../platform/rollout-portal/config.json \
  -kube-api http://127.0.0.1:8001 -auth=none -listen 127.0.0.1:8080
```

Against a real cluster the buttons really act, with your kubeconfig's rights.
