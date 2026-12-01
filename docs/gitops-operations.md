# GitOps Operations

## Secrets

All Kubernetes Secret manifests live in `freshlab-secrets` as SOPS-encrypted
files. Argo CD renders that directory through KSOPS and reconciles it before
the rest of the platform and application layers.

The local, gitignored `key.txt` is the bootstrap identity. `system/bootstrap.yml`
copies it to the `argocd/sops-age` Secret before Argo CD starts; do not commit
that file. If Argo CD is unavailable, use `freshlab-secrets/apply-all-k8s-secrets.sh`
only as a recovery measure.

## Deployment order

The root ApplicationSet uses progressive syncs:

1. Argo CD and Gateway API CRDs.
2. SOPS-managed Secrets.
3. Remaining system controllers.
4. Shared platform services.
5. User-facing applications.

Each layer must become Healthy before the next one starts. System workloads
remain trusted to manage cluster-scoped resources; platform and apps are
restricted by dedicated AppProjects.

## Access

Dex is the shared OIDC provider for Grafana, Argo CD, and Argo Workflows.
The built-in Dex administrator belongs to `freshlab-admins`; Argo CD maps that
group to the admin role while all other authenticated users are read-only.
Argo Workflows uses the same group for its administrative service account.

Keep the Argo CD local administrator enabled as break-glass access until an
interactive OIDC login to both Argo CD and Argo Workflows has been verified.
After that verification, set `argo-cd.configs.cm.admin.enabled: false`.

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

### Istio weighted traffic demo

The example at https://rollout-demo.kleinsorge.dev uses the existing Istio
Gateway and Argo Rollouts' Gateway API traffic router. Change the pinned image
in `apps/rollout-demo/app.yaml` from the blue demo image to the
green image below, then commit. Argo CD syncs the new Rollout revision; Istio
starts with 10% canary traffic and pauses. Promote one step to move to 50%,
then 90%; each stage pauses for manual review before the next promotion.
The Rollouts dashboard at https://rollouts.kleinsorge.dev is already scoped to
`rollout-demo`; use its namespace selector to switch to `kindle-weather`.

| Canary stage | Stable route weight | Canary route weight |
| --- | ---: | ---: |
| 10% | 90 | 10 |
| 50% | 50 | 50 |
| 90% | 10 | 90 |
| Complete | 0 | 100 |

Weights influence request distribution; a small number of refreshes will not
produce an exact percentage split.

```yaml
image: argoproj/rollouts-demo:green@sha256:2f14f355179c729dadc64cd61a8a9ae2bcdfc56ad607aaf50200fce4396fc242
```

Watch the revision and route weights, then promote one step at a time:

```shell
kubectl argo rollouts get rollout rollout-demo -n rollout-demo --watch
kubectl get httproute rollout-demo -n rollout-demo -o jsonpath='{range .spec.rules[0].backendRefs[*]}{.name}={.weight}{"\n"}{end}'
kubectl argo rollouts promote rollout-demo -n rollout-demo
```

At each pause, open the demo and inspect the route weights. Promote again to
advance each stage. The final 100% step completes the rollout. Restore the blue
image digest in Git to run another demo. A rollout that fails to make progress
past its deadline aborts automatically. Argo CD ignores only HTTPRoute backend
weights, because the Rollouts controller owns them during a canary.
