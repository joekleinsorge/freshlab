# GitOps Operations

## Secrets

All Kubernetes Secret manifests live in `freshlab-secrets` as SOPS-encrypted
files. Argo CD renders that directory through KSOPS and reconciles it before
the rest of the platform and application layers.

`freshlab-secrets` also declares the Namespaces its Secrets go into. It is the
only app that compares a Namespace's Argo CD tracking id, so it takes over each
Namespace it declares. Argo CD prunes by that id. The Istio chart does not
declare these Namespaces: they are listed under `externallyManagedNamespaces`
in `system/istio-system/values.yaml`, and Istio still renders their
HTTPRoutes. `test/health/config_test.rb` fails when both declare a Namespace.

A Namespace that does not exist yet needs one change: declare it in
`freshlab-secrets/namespaces.yaml` and list it under
`externallyManagedNamespaces`. Moving a live Namespace from the Istio chart to
`freshlab-secrets` takes two changes:

1. Declare it in `freshlab-secrets/namespaces.yaml` with the labels the Istio
   chart gives it, and add it to `namespaces_in_handoff` in
   `test/health/config_test.rb`.
2. After that syncs, check that the live Namespace's
   `argocd.argoproj.io/tracking-id` annotation names `freshlab-secrets` and its
   UID is unchanged. Then list it under `externallyManagedNamespaces` and
   remove it from `namespaces_in_handoff`.

While the tracking id names `istio-system`, dropping Istio's declaration prunes
the Namespace and everything in it.

The local, gitignored `key.txt` is the bootstrap identity. `system/bootstrap.yml`
copies it to the `argocd/sops-age` Secret before Argo CD starts; do not commit
that file. If Argo CD is unavailable, use `freshlab-secrets/apply-all-k8s-secrets.sh`
only as a recovery measure.

## Deployment order

The root ApplicationSet uses the `AllAtOnce` strategy, so it syncs all
applications it generates without waiting for health-gated layers. Argo CD
application dependencies and readiness still matter operationally: inspect
application health and events when a service does not become ready. System
workloads remain trusted to manage cluster-scoped resources; platform and apps
are restricted by dedicated AppProjects.

## Access

Grafana, Argo CD and Argo Workflows are reachable only from the home network,
so they open without a sign-in. Grafana gives anonymous visitors its Admin
role. Argo CD enables its anonymous user and makes `role:admin` the default
role for every account. Argo Workflows' `server` auth mode runs requests that
carry no token as its server service account.

Dex is the shared OIDC provider and stays as an optional sign-in for all
three. The built-in Dex administrator belongs to `freshlab-admins`; Argo CD maps
that group to the admin role, and Argo Workflows uses the same group for its
administrative service account.

Kargo's UI runs OIDC discovery and its PKCE token exchange from the browser,
so its origin is listed in Dex's `web.allowedOrigins`. Add any other client
that talks to Dex from the browser there too; without it the browser blocks
the request and sign-in fails before the Dex login page appears.

Keep the Argo CD local administrator enabled as break-glass access until an
interactive OIDC login to both Argo CD and Argo Workflows has been verified.
After that verification, set `argo-cd.configs.cm.admin.enabled: false`.

### Grafana provisioning

The platform Grafana watches ConfigMaps labelled `grafana_dashboard: "1"`
across namespaces and ConfigMaps labelled `grafana_datasource` in its own
namespace. Put dashboard definitions and non-sensitive datasource settings in
those ConfigMaps. The sidecar service account does not read Kubernetes Secrets;
Grafana’s Dex client secret and the provisioning reload credentials enter the
pod through Secret references. The sidecar reloads provisioning through
Grafana’s loopback endpoint.

Each new platform Grafana pod migrates a fresh SQLite database on `emptyDir`.
The HTTP startup probe lets Grafana take up to about 20 minutes to listen before
Kubernetes restarts it. Liveness waits for startup to succeed; readiness still
requires `/api/health` to confirm the database is healthy. After a rollout,
check that the new Grafana container is Ready with zero restarts, especially
if the pod lands on metal0.

When updating the chart, check the upstream sidecar version against the local
image pin. After reconciliation, confirm the Argo CD revision and pod readiness.
Check that Grafana opens without a sign-in and still shows a dashboard from an
application namespace, that the datasource sidecar reports a successful reload,
and that Dex sign-in returns to Grafana.

### Tracing

Apps send OTLP traces to the Alloy DaemonSet through the `alloy` Service in the
`alloy` namespace. Set these in the app's manifest:

```text
OTEL_EXPORTER_OTLP_ENDPOINT=http://alloy.alloy.svc.cluster.local:4318
OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
```

For gRPC use `http://alloy.alloy.svc.cluster.local:4317` with
`OTEL_EXPORTER_OTLP_PROTOCOL=grpc`. Alloy limits its memory, batches spans and
forwards them to Tempo (`system/tempo`, single binary, 24-hour retention,
`emptyDir` storage with no backup, because traces are disposable). A Tempo
outage drops spans rather than growing Alloy, which also ships cluster logs.

Network policies admit OTLP only from the `shop-web`, `shop-web-dev`, `shop-api`
and `shop-api-dev` namespaces; add another sender's namespace to
`system/alloy/templates/networkpolicy.yaml`. `shop-web-dev` is also the namespace
for test senders.

Grafana's Tempo and Loki datasources come from the datasource sidecar
(`platform/grafana/templates/datasources.yaml`) only. A trace links to Loki lines
that contain its trace ID, and a Loki line with `trace_id=<hex>` (logfmt or JSON)
links back to the trace. Istio gateway tracing, Kiali, the OpenTelemetry
operator, and Tetragon stay removed.

To verify a change, run a pinned `telemetrygen` one-off Job in `shop-web-dev`
against the Alloy Service on both transports, find its spans in Grafana through
the Tempo datasource, and delete the Job.

## Operational workflows

The `argo-workflows-ops` application provides cluster-scoped templates:

- `freshlab-cluster-readiness` waits for nodes and Argo CD Applications to be
  Healthy.
- `freshlab-http-smoke` checks an explicitly supplied HTTP URL and status.

Both run with a dedicated read-only ServiceAccount. Workflow creation remains
limited to the Argo Workflows administrative group.

## Progressive delivery

`kindle-weather` uses Argo Rollouts with the blue-green strategy. The dashboard
at https://rollouts.kleinsorge.dev defaults to its namespace.

During a rollout:
The public `kindle-weather-service` remains on the active revision while the
next revision is made available through the private
`kindle-weather-preview` Service. After the preview is healthy, Rollouts waits
60 seconds and promotes it automatically, then removes the previous revision
after a 30-second safety delay.

To inspect or control a rollout from a workstation with the Rollouts kubectl
plugin installed:

```shell
kubectl -n kindle-weather port-forward service/kindle-weather-preview 8080:80
kubectl argo rollouts get rollout kindle-weather -n kindle-weather --watch
kubectl argo rollouts promote kindle-weather -n kindle-weather
kubectl argo rollouts abort kindle-weather -n kindle-weather
```

While a new revision is waiting for promotion, the port-forward above serves
the preview revision at `http://localhost:8080`; the public hostname continues
to serve the active revision.

### Argo CD UI extensions

The Argo CD API server loads two UI extensions at start-up (see
`server.extensions` in `system/argocd/values.yaml`):

- **Rollout** (`argoproj-labs/rollout-extension`): selecting a Rollout
  resource in an application shows a Rollout tab with its steps, revisions,
  and analysis runs. Promote, abort, and restart are on the resource's Actions
  menu, which Argo CD provides natively.
- **Metrics** (`argoproj-labs/argocd-extension-metrics`): Pod, Deployment, and
  Rollout resources get a Metrics tab with CPU, memory, restart, and
  throttling graphs. The API server proxies these requests to the
  `argocd-metrics-server` Deployment, which queries the kube-prometheus-stack
  Prometheus. Graphs show "Metric unavailable" while Prometheus is down.
  Dashboards are defined in `system/argocd/files/metrics-dashboard-rows.json`;
  a config change rolls the metrics server automatically.

The installer init containers download the extensions from GitHub, so an
`argocd-server` pod cannot start without outbound access to GitHub.

### Canary and Kargo demo

`rollout-demo` is a purpose-built app for exercising automated canaries and
Kargo promotions. It runs as two Kargo Stages built from one Kustomize base:

| Stage | URL | Argo CD app | Promotion |
| --- | --- | --- | --- |
| dev | https://rollout-demo-dev.kleinsorge.dev | `rollout-demo-dev` | automatic |
| prod | https://rollout-demo.kleinsorge.dev | `rollout-demo` | manual, after dev verifies |

Publish a release with the **Rollout demo image** workflow (Actions → Run
workflow). Set `error_rate` above 0.05 or `latency_ms` to 500 or more to publish
a deliberately bad build. Kargo promotes it to dev, the Rollout shifts Gateway
traffic 10% → 25% → 50% → 75% → 100%, and Prometheus analysis aborts a bad
canary back to stable. The setup checklist and demo scripts are in
`apps/rollout-demo/README.md`.

Argo CD ignores only the HTTPRoute backend weights of `rollout-demo`, `shop-web`
and `shop-api`, because the Rollouts controller owns them during a canary.

### Demo shop

The demo shop is a storefront and a cart API over a disposable Postgres, one
pair of Argo CD applications per service so an aborted canary in one cannot
hold the other's verification: `shop-web-dev` and `shop-web` (https://shop-dev.kleinsorge.dev
and https://shop.kleinsorge.dev) from `apps/shop-web`, and `shop-api-dev` and
`shop-api` (https://shop-api-dev.kleinsorge.dev and https://shop-api.kleinsorge.dev)
from `apps/shop-api`. Each namespace is named for its Application. Each service
is its own Kargo project, `kargo-shop-web` and `kargo-shop-api`, with Stages
named `dev` and `prod`, a SemVer Warehouse and an automatic dev Stage; prod
waits for the rollout portal's Promote after a two-minute soak. Both Warehouses
admit only the exact 1.1.1 release that every overlay pins. The rollout
portal's **Inject errors** runs the known-bad shop-api 1.2.1 in dev and
returns dev to its earlier build on its own. Admit shop-web 1.2.1 by hand, one
project at a time, and restore that dev Stage's verified 1.1.1 Freight and Git
pin before moving on.
The full sequence and cleanup are in `apps/shop-web/README.md`. The code is in
the private `joekleinsorge/demo-shop` repository; images are public, so no pull
secret exists.

### Kargo promotions

Eleven apps have a Kargo pipeline, each a project `kargo-<app>` defined in
`apps/<app>/kargo.yaml`: Disney alerts, Excalidraw, Immich, Kindle Weather, The
Long Table, OpenFI, Paperless-ngx, Remind, RomM and the rollout demo, plus the
demo shop, whose two services each have a project, `kargo-shop-web` and
`kargo-shop-api`. Each has a
Warehouse that turns new images into Freight and a `production` Stage (the
rollout demo and the shop have `dev` and `prod` Stages instead). Promoting Freight commits the image to the
app's manifest on `main` and syncs the Argo CD application. All but Kindle
Weather, the rollout demo and the shop (which checks its own metrics) then run the shared `web-check`
ClusterAnalysisTemplate (`system/kargo/templates/web-check.yaml`), a job that
fetches the app's URL; The Long Table's is the in-cluster Service, because its
gateway policy admits only the home network, and its NetworkPolicy admits the
`kargo-long-table` namespace for that. The pipeline file must be part of what
Argo CD renders: Kustomize apps list `kargo.yaml` under `resources`, and the
Helm apps (Immich, OpenFI) emit it from `templates/kargo.yaml`. The `openfi`
Argo CD project is widened to the `kargo-openfi` namespace and the Kargo
`Project` kind for this.

- **Deploy:** open the app's project in Kargo and promote its newest Freight to
  `production` (`prod` for the rollout demo and the shop). Disney alerts, Remind and the dev Stages of the rollout demo and the
  shop promote themselves when a new build arrives; every other app waits for a click. The
  Long Table and Kindle Weather stay manual by design, and so does OpenFI,
  because its publish workflow also pushes from a non-`main` branch.
- **Which card to click:** every promote action in a Stage card's truck menu
  promotes into that Stage. To move the rollout demo's verified Freight to
  prod, use the **prod** card's **Instant promote from upstream**, or the
  rollout portal's **Promote X to prod**. **Promote** on the dev card deploys to
  dev again and reports Succeeded while prod stays as it was; Kargo shows
  **Promote to downstream** only on a Stage with more than one downstream Stage.
- **Roll back:** promote the earlier Freight. This restores the image, not the
  database: after a bad Immich, Paperless-ngx or RomM upgrade, restore the data
  from VolSync (`docs/operations/backups.md`). Warehouses that follow a moving
  tag (`latest` or `main`: Disney alerts, Excalidraw, Kindle Weather, Remind)
  only hold builds they saw while the tag pointed at them, so a build deployed
  by hand, or before the pipeline existed, has no Freight.
- **Stage health:** every Application tracks `main`, so the `argocd-update`
  steps pin no `desiredRevision`. With one, any later commit on `main` (another
  app's promotion, a Renovate merge) moves the Application to a newer revision,
  and Kargo marks the Stage Unhealthy and skips its verification. Without it,
  the Stage reports the Application's health, and the sync Kargo starts after
  its push still applies the promoted commit. Promoting Freight that already
  runs commits nothing; it re-syncs the app and reruns the verification.
- **Git credential:** one Secret, `freshlab-git`, in Kargo's
  `kargo-shared-resources` namespace (`freshlab-secrets/kargo-shared-git.sops.yaml`)
  serves every project. It holds a fine-grained GitHub token limited to Contents
  read/write on `joekleinsorge/freshlab`, expiring on 2027-12-23. To rotate it, create a token with the
  same scope and replace `password` with
  `sops freshlab-secrets/kargo-shared-git.sops.yaml`. A missing or expired token
  fails a promotion at `git-push`; Kargo does not retry the same Freight, so
  promote again after fixing it.
- **Registry credential:** the private images (Disney alerts, The Long Table
  table and speech) are read with `ghcr-read`, also in `kargo-shared-resources`
  (`freshlab-secrets/kargo-shared-registry.sops.yaml`). It reuses the Long Table
  GHCR token, which can also push packages; a rotation replaces `password` with
  `sops freshlab-secrets/kargo-shared-registry.sops.yaml`. Public images need no
  credential.
- **Renovate** does not propose updates for images Kargo promotes (the
  "Kargo promotes these first-party and open-source images" rule in
  `renovate.json`); add each new image there. Kargo commits straight to `main`,
  so those images skip the checks a Renovate pull request gets.
- **New app:** declare its project Namespace (label
  `kargo.akuity.io/project: "true"`) in `freshlab-secrets/namespaces.yaml`,
  name its Stage in the `templatePatch` of `system/argocd/values.yaml`, or
  `argocd-update` refuses to sync it, and make sure Argo CD renders the pipeline
  (`- kargo.yaml` in the app's `kustomization.yaml`, or a chart template).

### Rollout portal

https://deploy.kleinsorge.dev (no login, like the Rollouts dashboard, so the shared Gateway admits only the home network) puts each Kargo pipeline and its live canary on one page: steps,
traffic split, analysis results, and buttons to pause, resume, skip a step,
promote fully, abort, retry, promote Freight, or roll back to the previous
Freight. Rollbacks and promotions go through Kargo, so they land in Git.
**Inject errors** deploys an app's build that fails on purpose (shop-api 1.2.1)
to dev so its canary fails and rolls back, then returns dev to its earlier
build: two commits to `main` per demo. Pipelines are listed in `platform/rollout-portal/config.json`; each grants the
portal a narrow Role. See `images/rollout-portal/README.md`.
