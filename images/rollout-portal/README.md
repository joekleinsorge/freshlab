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
`sourcePath` with a link to the diff. A label without its `## <version>`
heading, as on the demo shop's 1.0.0, 1.1.0 and 1.2.0 images, is read as the
tagged version's release, with no date. Images without the label keep the commit
list; both read every page of GitHub's compare, so long ranges are complete.
When GitHub does not answer, the page says so and links to the
comparison. The deploy pipeline (Kargo) stays behind the page: it supplies the
build behind a version and carries out Promote, Roll back and Retry the deploy,
but none of its words appear. Each stage also shows how long its stable version
has been active when a verified handoff is known; after a portal restart it may
say the active time is unavailable if the required history has expired.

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
| Inject errors | when idle, in the one environment an app's `errorDemo` names | Deploys the app's build that is broken on purpose; see [Error demo](#error-demo). |

Health checks are plain rows. Each metric's label and format (`percent` for a
0-1 fraction, `milliseconds` for seconds, `number`) come from `metrics` in
`platform/rollout-portal/config.json`; the threshold comes from the analysis's
success condition. The first empty readings show as "no data yet". Idle
environments show the next canary's steps.

## Live traffic

The header's picker lists every app in `config.json` and keeps the choice in
the URL as `?app=`. While a canary runs, and for 10 minutes after it is
promoted or stopped, a full-width **Live traffic** band sits under the line:

- a route map from the gateway to the stable and canary Services, with line
  width showing each Service's measured share and nominally one dot for every
  two requests. At high rates both routes are sampled down proportionally; a
  red dot and cross mark a sampled failure. Each side shows the Service, share,
  set weight, req/s, success and p95. The rollout's versions remain in the stage
  status; the gateway cannot identify which version answered a request. A
  dashed track means no measured traffic; a missing gateway reading is named
  separately;
- the canary Service's measured share of requests over time against the
  weight the rollout set, with each health check marked. After promotion, a
  separately marked 100% segment follows the Rollout's `Completed` condition;
  it is inferred from rollout completion, not measured Service traffic;
- the gateway's most recent requests (time, method, path, status, duration,
  and the stable or canary Service that received them). The access log does
  not identify the version that answered each request.

An idle environment keeps one line: `All traffic on <version>` and its rate.
With reduced motion the dots are not drawn and the numbers remain; motion
pauses while the tab is hidden.

Where the numbers come from (`traffic` in `config.json`; without it the page
shows versions and set weights only):

| Shows | Source | Why |
| --- | --- | --- |
| Share, req/s, success, dots | Each Istio gateway pod's `:15020/stats/prometheus?filter=istio_requests_total`, read every 2 s while a page is open | Prometheus scrapes every 15 s and its rates trail a canary step by about 40 s |
| p95, share over time | Prometheus, from the `istio-gateway-requests` PodMonitor, which keeps only `istio_requests_total` and the request-duration buckets | History and latency percentiles need stored series |
| Recent requests | Loki, the gateway's access log | Per-request detail |
| Set weight over time, Activity's steps | The portal's own record: it reads every Rollout in `config.json` every 2 s, page open or not, and notes each step passed, the abort and the completion | The Argo Rollouts controller drops a Rollout's events once it has sent 25 (client-go's spam filter then lets one through every five minutes), and the API server deletes events after an hour |
| Checks | The canary's AnalysisRun | |

A step is dated by the read that saw it, at most 2 s late; an abort or
completion by the Rollout's own time for it. A canary sent all traffic skips
the steps it had left, as the controller does. The record lives in the
portal's memory, so after the portal restarts, the steps before the restart
come from the Rollout's Events, where the API server still has them.

The gateway filter is an unanchored regular expression on Envoy's own stat
names, which carry an `istiocustom.` prefix: `^istio_requests_total` matches
nothing. A request is a failure when it was answered 5xx, including the
gateway's own 503 when no pod is ready; requests that no pod answered at all
(code 0) are left out. Versions come from the Rollout's stable and canary
Services, so a Service that is not named in the Rollout is never read.

Rollout controls change the Rollout's live state, as the Argo Rollouts CLI and
the Argo CD actions do. Argo CD does not report them as drift because Git
never sets those fields. Every action is logged with the user and leaves an
Event on the Rollout (reason `PortalAction`, `PortalDeploy` or
`PortalErrorDemo`).

## Error demo

Inject errors lets anyone watch a canary fail its health checks and roll back
on its own. An app's `errorDemo` in `config.json` names an environment before
the last one, and one build of the app that is broken on purpose: shop-api
1.2.1 answers half of its requests with errors from 70 s after it starts. A
press, after a confirm, goes like this:

1. The portal creates that build's Freight, since the pipeline's Warehouse
   admits only good releases, and asks the pipeline to deploy it. The deploy
   is an ordinary one: a commit to `main` and an Argo CD sync.
2. The canary starts and the Live traffic band shows it. Once the errors
   begin, the background analysis fails and Argo Rollouts aborts the canary:
   all traffic goes back to the stable version within one 30 s measurement.
3. The stopped canary's pods stay for the Rollout's
   `abortScaleDownDelaySeconds` (120 s for shop-api, 30 s by default) and then
   go. The page counts down to that moment.
4. The portal then deploys the environment's previous build again (a second
   commit to `main`) and, once the environment runs it, deletes the broken
   build's Freight, so nothing can deploy it later.

A note at the top of the environment's column says where the demo is, and for
10 minutes afterwards how it ended. If the canary neither fails nor finishes
within 15 minutes (for example because someone paused it), or if it passes,
the portal returns the environment all the same. The demo's state lives in
the cluster, so a portal restart picks it up again from the broken build's
Freight.

The broken build never takes all traffic and never reaches prod by the
portal: Send all traffic, Retry and Retry the deploy are not offered for it and
refused by the server, Deploy by version refuses it, Promote is never offered
for it, and prod has no automatic promotion. The Freight is created with a
discovery time of 1970, older than every real build, so the pipeline never
auto-promotes it either. While the demo runs, the pipeline's own stage check
may mark the build verified in dev, so a person in the pipeline's own UI could
still promote it to prod until it is deleted at the end of the demo.

Inject errors is offered only when it would start: the environment takes new
builds directly, has an earlier build to return to, is healthy with no rollout
or deploy under way, and is not already running the broken build.

## Access

There is no login, by choice: like the Argo Rollouts dashboard, anyone who can
reach https://deploy.kleinsorge.dev can use every control. The shared Gateway
therefore admits only the home network to that host
(`system/istio-system/templates/rollout-portal-home-only.yaml`, the same CIDR as
The Long Table); every other source gets 403. The portal runs with
`-auth=none` and attributes each action to the client address the Gateway
reports (for example `anonymous (192.168.1.50)`), in its log and in the Event
it leaves on the Rollout. A NetworkPolicy admits only the shared Istio Gateway
and kubelet probes, and a CiliumNetworkPolicy lets the pod reach only DNS, the
Kubernetes API, the gateway pods' metrics port, Prometheus, Loki and port 443
elsewhere (the registry and GitHub). Write requests need a same-origin `X-Rollout-Portal`
header, so another web page cannot press the buttons from your browser.

`-auth=proxy` (trust an oauth2-proxy's `X-Forwarded-Email` and
`X-Forwarded-Groups`, optionally with `-required-group`) is still there if a
login is ever wanted. Use it only when nothing but the proxy can reach the pod.

What limits the damage is RBAC, not a login: the ServiceAccount has no
cluster-wide rights. Each pipeline grants it:

- in every Stage namespace, `apps/<app>/base/portal-access.yaml`: get and
  patch one named Rollout (and its status), read AnalysisRuns and
  ReplicaSets, list and create Events. The demo shop gives each service its own
  namespace, so each of its four namespaces names one Rollout, as the rollout
  demo's do;
- in `istio-system`, `system/istio-system/templates/rollout-portal-access.yaml`:
  list the gateway's pods, which is how the portal finds the metrics to read;
- in the pipeline's project, a Role in `kargo.yaml`: get and `promote` the named
  Stages, read Freight, create Promotions. With an `errorDemo` it may also
  create Freight, list Promotions and delete the one Freight of the broken
  build. Kargo names a Freight after its contents (the SHA-1 of
  `Warehouse/<warehouse>:<image>:<tag>@<digest>`), so that rule names it;
  `test/health/config_test.rb` checks the name against the config.

## Adding a pipeline

1. Add the app, its environments, its `repo`, `sourcePath` and `image`, and its `metrics` to `platform/rollout-portal/config.json`.
2. Add the two Roles above to the app, binding
   `system:serviceaccount:rollout-portal:rollout-portal`.

The portal shows nothing outside its config, whatever RBAC allows.

A pipeline's prod Stage may require a soak (`requiredSoakTime` on its source
Stage). The page offers Promote, and the server accepts it, only after the
build has run in the upstream environment that long, matching the pipeline's
own check.

Recent requests show routes, not identifiers: a query string is dropped and the
segment after `cart`, `carts`, `order` or `orders` is shown as `{id}`, because
the page is public inside the home network.

An app whose repository is private cannot be compared by the portal. Its
release images carry a `dev.kleinsorge.diffstat` label, `files,additions,deletions`
under the app's folder, and What changed shows those totals. A release with
neither the label nor GitHub's answer is still listed, and the next release
that has counts covers it: What changed says `Included in 1.1.1's line counts`
on it, and `since 1.0.1` on the release whose counts and diff link run from the
last counted release. So the label counts a release against the previous
release that carries one, which for the demo shop is the previous `.1` release
(1.1.1 against 1.0.1), not its own `.0`. When no later release has counts
either, each says the counts are unavailable and keeps the diff link.

## Releasing

Run the **Rollout portal image** workflow with a new SemVer version, or, when
Actions is unavailable, build locally: `docker buildx build --platform
linux/amd64 --build-arg VERSION=X --label org.opencontainers.image.revision=<commit>
--label org.opencontainers.image.version=X --push -t
ghcr.io/joekleinsorge/rollout-portal:X images/rollout-portal`, then sign the
digest with `cosign sign`. Put the printed `image:` reference in
`platform/rollout-portal/portal.yaml`. A locally signed image needs its key
trusted in `system/kyverno/templates/image-policies.yaml`: add it as a new
attestor, put it first in the portal's key list in the validation
expression, and remove the oldest key, so only this release's key and the
previous release's remain. Kyverno spends about 2 s on each key an image
fails, and its image webhook refuses the pod at 10 s.

## Running locally

```shell
cd images/rollout-portal
go test ./...
kubectl proxy --port=8001 &
go run . -config ../../platform/rollout-portal/config.json \
  -kube-api http://127.0.0.1:8001 -auth=none -listen 127.0.0.1:8080
```

Against a real cluster the buttons really act, with your kubeconfig's rights.
