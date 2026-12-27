# Demo shop

A storefront and a cart API for practising progressive delivery with two apps
that call each other, so one checkout crosses two canaries:
**GHCR image → Kargo Freight → Git commit → Argo CD → Argo Rollouts canary →
Prometheus analysis → Kargo verification → prod.**

| Environment | Storefront | API | Argo CD apps | Promotion |
| --- | --- | --- | --- | --- |
| dev | https://shop-dev.kleinsorge.dev | https://shop-api-dev.kleinsorge.dev | `shop-web-dev`, `shop-api-dev` | automatic for every release the Warehouse admits |
| prod | https://shop.kleinsorge.dev | https://shop-api.kleinsorge.dev | `shop-web`, `shop-api` | the rollout portal's Deploy, only for releases verified in dev |

Each service has its own Argo CD application, namespace and Kargo project, so
an aborted canary in one service cannot keep the other from verifying.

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
| `apps/shop-web/base/` | storefront Rollout, canary AnalysisTemplate, Services, HTTPRoute, load generator, PodMonitor, NetworkPolicies, RBAC |
| `apps/shop-web/` | prod overlay and the storefront's Kargo pipeline (`kargo.yaml`) |
| `apps/shop-web-dev/` | dev overlay (hostname, API address, traffic router namespace) |
| `apps/shop-api/base/` | API Rollout, canary AnalysisTemplate, Services, HTTPRoute, Postgres, PodMonitor, NetworkPolicies, RBAC |
| `apps/shop-api/` | prod overlay and the API's Kargo pipeline |
| `apps/shop-api-dev/` | dev overlay |

Each overlay pins its one image by digest in `kustomization.yaml`
(`images[0]`). Kargo's `promote` task rewrites it when it promotes that app;
edit it by hand only to roll back outside Kargo.

## How traffic flows

Browsers and the load generator reach the storefront through the shared Istio
Gateway. The storefront calls the API under its own hostname,
`https://shop-api.kleinsorge.dev` (`shop-api-dev` in dev), so the API's HTTPRoute
splits each call between the stable and canary Services and TLS checks that
name. `API_DIAL_ADDR` points the connection itself at the Gateway's in-cluster
Service, `freshlab-istio.istio-system.svc.cluster.local:443`, so it does not
depend on public DNS or the load balancer address; it needs a shop-web release
that reads it. Each app runs its own canary, and the Gateway sees both hops.
The ambient mesh stays off in every shop namespace.

The load generator in each storefront namespace shops through the Gateway's
in-cluster Service at about five requests a second (catalogue, two product
pages, two adds, checkout), so analysis has data when nobody has the store
open. It marks its requests as synthetic.

## How a canary is judged

Each Rollout has the rollout demo's steps: 10%, 25%, 50%, 75%, 100%, with a
60 second pause after each of the first four. Its background analysis starts at
the first pause and, every 30 seconds, reads the canary ReplicaSet's own
metrics (`shop_http_requests_total` and `shop_http_request_duration_seconds`,
without `/healthz` and `/metrics`), scraped every 5 seconds. One measurement
below 95% of requests not answered 5xx, or a p95 of 500 ms or more, aborts the
rollout and returns all traffic to stable (`failureLimit: 0`). If every
observed response is a 5xx the success rate is 0; with no traffic at all the
query returns nothing, which counts as a measurement error. After a Stage's
rollout completes, Kargo runs `shop-web-stage-health` or `shop-api-stage-health`:
two minutes of at least 98% success across that app's pods.

## Releases and the known-bad 1.2.0

| Version | shop-web | shop-api |
| --- | --- | --- |
| 1.0.0 | base | base |
| 1.1.0 | new product page | discount codes |
| 1.2.0 | 600 ms pages from 70 s after start | half of requests fail from 70 s after start |

Each Warehouse admits only `<1.1.0`, so the first release both apps run is
1.0.0. Introduce releases in this order, one app at a time for step 4:

1. After merge, dev promotes 1.0.0 (the digest is already in Git, so Kargo
   skips the commit and still syncs and verifies it). In the portal, press
   **Promote 1.0.0 to prod** once dev has been verified for two minutes. Prod
   then has a verified release to roll back to.
2. Change `constraint` to `"<1.2.0"` in both Warehouses and merge. Dev canaries
   1.1.0; press **Promote 1.1.0 to prod** when it has settled and soaked.
3. Check in the portal for each canary, in dev and again in prod: both apps
   appear in the picker; the stable and canary versions are named; the
   measured traffic split follows the set weight within the sampling delay;
   the history and the recent requests list fill in; and after the rollout
   measured traffic is back on stable only.
4. To show an automatic rollback, change one Warehouse's `constraint` to
   `">=1.0.0"` and merge, with the other still at `"<1.2.0"`. Kargo promotes
   that app's 1.2.0 to dev. The canary serves cleanly at 10%; 70 seconds after
   its pods start, the fault begins, the first analysis measurement taken at
   25% fails, the Rollout aborts and the portal shows traffic back on 1.1.0.
   Restore that Warehouse's cap and wait for the app to settle on 1.1.0 before
   doing the other app: a bad API also makes the storefront answer 502s, which
   would abort the storefront's canary for the wrong reason.

Put the caps back afterwards, or the next released tag deploys to dev
unreviewed. Tags are immutable Freight, so a fix ships as a new version.

## Database

Each environment has one Postgres StatefulSet (`shop-postgres`) on an
`emptyDir` with no backup. It holds demo data only: carts, orders and a
catalogue that `shop-api` creates and seeds whenever it finds the database
empty, so a replaced Postgres pod needs no manual restart. Stable and canary
pods share it, so the API's migrations only add. `shop-api` keeps only the
newest `SYNTHETIC_RETAIN` carts and orders that the load generator created, so
the volume stays bounded, and never deletes a visitor's. Recovery and the cap
need shop-api releases that have them. Postgres uses trust authentication, so
no password is stored in Git; the NetworkPolicy admits only `shop-api` pods on
its port.

## Telemetry

Both apps send OTLP over HTTP to Alloy
(`http://alloy.alloy.svc.cluster.local:4318`), which forwards to Tempo; the
`shop-web`, `shop-web-dev`, `shop-api` and `shop-api-dev` namespaces are admitted by Alloy's NetworkPolicy. The
trace context travels from the storefront through the Gateway to the API and
its database queries. Logs are JSON with `trace_id`, so Grafana links a trace
to its log lines.

## Verify

```shell
kubectl --context freshlab get applications -n argocd shop-web shop-web-dev shop-api shop-api-dev
kubectl --context freshlab argo rollouts get rollout shop-web -n shop-web-dev --watch
kubectl --context freshlab get httproute shop-web -n shop-web-dev -o jsonpath='{range .spec.rules[0].backendRefs[*]}{.name}={.weight} {end}'
kubectl --context freshlab get freight,stages,promotions -n kargo-shop-web
curl -s https://shop-dev.kleinsorge.dev/info; curl -s https://shop-api-dev.kleinsorge.dev/api/info
```

The rollout portal is reachable only from the home network. Hajimari links the
storefronts and both API `/api/info` endpoints; open each after a rollout.
