# Demo shop

A storefront and a cart API for practising progressive delivery with two apps
that call each other, so one checkout crosses two canaries:
**GHCR image → Kargo Freight → Git commit → Argo CD → Argo Rollouts canary →
Prometheus analysis → Kargo verification → prod.**

| Environment | Storefront | API | Argo CD app | Promotion |
| --- | --- | --- | --- | --- |
| dev | https://shop-dev.kleinsorge.dev | https://shop-api-dev.kleinsorge.dev | `shop-dev` | automatic for every release the Warehouse admits |
| prod | https://shop.kleinsorge.dev | https://shop-api.kleinsorge.dev | `shop` | the rollout portal's Deploy, only for releases verified in dev |

The code is in the private repository `joekleinsorge/demo-shop` (Go services
`shop-web` and `shop-api`, with their release script and changelogs). Its
images, `ghcr.io/joekleinsorge/shop-web` and `shop-api`, are public, so the
cluster and Kargo pull them without credentials and this app has no `ghcr-pull`
secret. Make a new package public in GitHub (Packages → Package settings →
Change visibility) before Kargo can see it.

Useful views while a canary runs:

- Rollout portal: https://deploy.kleinsorge.dev, with `?app=shop-web` or
  `?app=shop-api` (pipeline, live traffic split and controls)
- Kargo: https://kargo.kleinsorge.dev, projects `kargo-shop-web` and
  `kargo-shop-api`
- Grafana: traces of a checkout (Explore → Tempo, service `shop-web`)

## Layout

| Path | What |
| --- | --- |
| `apps/shop/base/` | Rollouts, canary AnalysisTemplates, Services and HTTPRoutes for both apps, Postgres, load generator, PodMonitor, NetworkPolicies, RBAC |
| `apps/shop/` | prod overlay and the Kargo pipelines (`kargo.yaml`) |
| `apps/shop-dev/` | dev overlay (hostnames, namespace of the traffic router, API address) |

Both overlays pin each image by digest in `kustomization.yaml`: `images[0]` is
`shop-web` and `images[1]` is `shop-api`. Kargo's `promote` task rewrites the
digest of the app it promotes; edit them by hand only to roll back outside
Kargo.

## How traffic flows

Browsers and the load generator reach the storefront through the shared Istio
Gateway. The storefront has no way to set a `Host` header apart from its URL,
so it calls `https://shop-api.kleinsorge.dev` (`shop-api-dev` in dev); cluster
DNS answers with the Gateway's address, so the call goes through the same
Gateway and the API's own HTTPRoute splits it between the stable and canary
Services. Each app therefore runs its own canary, and the Gateway sees both
hops. The ambient mesh stays off in both namespaces.

The load generator in each namespace shops through the Gateway's in-cluster
Service at about five requests a second (catalogue, two product pages, two
adds, checkout), so analysis has data when nobody has the store open.

## How a canary is judged

Each Rollout has the rollout demo's steps: 10%, 25%, 50%, 75%, 100%, with a
60 second pause after each of the first four. Its background analysis starts at
the first pause and, every 30 seconds, reads the canary ReplicaSet's own
metrics (`shop_http_requests_total` and `shop_http_request_duration_seconds`,
without `/healthz` and `/metrics`). One measurement below 95% of requests not
answered 5xx, or a p95 of 500 ms or more, aborts the rollout and returns all
traffic to stable (`failureLimit: 0`). After a Stage's rollout completes, Kargo
runs `shop-web-stage-health` or `shop-api-stage-health`: two minutes of at
least 98% success across that app's pods.

## Releases and the known-bad 1.2.0

| Version | shop-web | shop-api |
| --- | --- | --- |
| 1.0.0 | base (what both overlays start on) | base |
| 1.1.0 | new product page | discount codes |
| 1.2.0 | 600 ms pages from 70 s after start | half of requests fail from 70 s after start |

The Warehouses admit only `<1.2.0`, so after the first sync dev promotes 1.1.0
of each app by itself. In the portal, open each app and press **Promote 1.1.0
to prod** once dev has settled and soaked for two minutes.

To show an automatic rollback, change `constraint` in both Warehouses in
`kargo.yaml` to `">=1.0.0"` and merge. Kargo creates 1.2.0 Freight and
promotes it to dev. The canary starts at 10%; 70 seconds after the new pods
start, the injected fault shows up in the first analysis measurement taken at
25%, the Rollout aborts and the portal shows the traffic back on 1.1.0. The
promotion reports failed and prod never sees 1.2.0. Put the cap back
afterwards, or the next released tag deploys to dev unreviewed; to roll back by
hand, promote the earlier Freight.

Tags are immutable Freight, so a fix ships as a new version.

## Database

Each environment has one Postgres StatefulSet (`shop-postgres`) on an
`emptyDir` with no backup. It holds demo data only: carts, orders and a
catalogue that `shop-api` creates and seeds each time it starts, so every start
of Postgres is a fresh database. Stable and canary pods share it, so the
API's migrations only add. It uses trust authentication, so no password is
stored in Git; the NetworkPolicy admits only `shop-api` pods on its port. If
the Postgres pod restarts while `shop-api` keeps running, the tables are gone:
restart `shop-api` (`kubectl argo rollouts restart shop-api -n shop-dev`) to
migrate again.

## Telemetry

Both apps send OTLP over HTTP to Alloy
(`http://alloy.alloy.svc.cluster.local:4318`), which forwards to Tempo; the
`shop` and `shop-dev` namespaces are admitted by Alloy's NetworkPolicy. The
trace context travels from the storefront through the Gateway to the API and
its database queries. Logs are JSON with `trace_id`, so Grafana links a trace
to its log lines.

## Verify

```shell
kubectl --context freshlab get applications -n argocd shop shop-dev
kubectl --context freshlab argo rollouts get rollout shop-web -n shop-dev --watch
kubectl --context freshlab get httproute shop-web shop-api -n shop-dev -o jsonpath='{range .items[*]}{.metadata.name}{": "}{range .spec.rules[0].backendRefs[*]}{.name}={.weight} {end}{"\n"}{end}'
kubectl --context freshlab get freight,stages,promotions -n kargo-shop-web
curl -s https://shop-dev.kleinsorge.dev/info; curl -s https://shop-api-dev.kleinsorge.dev/api/info
```
