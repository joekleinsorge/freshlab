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
depend on public DNS or the load balancer address. Each app runs its own
canary, and the Gateway sees both hops.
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

## Releases and the known-bad 1.2.1

| Exact tag | shop-web | shop-api |
| --- | --- | --- |
| 1.0.1 | bootstrap | bootstrap |
| 1.1.1 | new product page | discount codes |
| 1.2.1 | 600 ms pages from 70 s after start | half of requests fail from 70 s after start |

The `.1` builds carry the gateway dial, database recovery and release metadata
fixes. Each Warehouse's `constraint` selects a single tag, not a range. The
bootstrap digest is pinned in Git; let Kargo write the later digests so each
change goes through a canary. Before admitting a tag, confirm it still resolves
to the recorded digest. If it does not, leave the Warehouse unchanged.

```text
ghcr.io/joekleinsorge/shop-web:1.0.1@sha256:6835f5136f1f2e4fba7b4443a4c2f43c2e3c93b2751d90d36df58d9a27ae027e
ghcr.io/joekleinsorge/shop-web:1.1.1@sha256:369db31e82c3c295280d8ed15ad739cf57dc59de26a87cf6cf22f20c5df60b40
ghcr.io/joekleinsorge/shop-web:1.2.1@sha256:49693c237aed852222e8ec549cc17df1a5475666cd54fa9a6e332de2b169f91c
ghcr.io/joekleinsorge/shop-api:1.0.1@sha256:aad78fbc4659f894a8597e97043e291b111d8e81a02c2aa617b683709f0fb20b
ghcr.io/joekleinsorge/shop-api:1.1.1@sha256:93263d8d02362a3255988d9707f945ab18a2dac30e035df1e9746004514c5ab5
ghcr.io/joekleinsorge/shop-api:1.2.1@sha256:62475ffc4b5822b6f1fa2ac8aff9dc3a62905d41bf43319a100c0dd4cead2971
```

Steps 1 and 2 ran once, when the shop was first deployed. Git now pins 1.1.1
in every overlay and both Warehouses admit `"1.1.1"`, so a rebuilt cluster
starts at the end of step 2: dev registers 1.1.1 as Freight without a digest
change, and the portal offers **Promote 1.1.1 to prod** once it has verified
and soaked.

1. Start with `"1.0.1"` in both Warehouses. Dev registers the pinned image
   as Freight and verifies it without a digest change. If that first dev
   Promotion errors with `Argo CD Application ... is not authorized`, the shop
   Applications were generated before the root ApplicationSet added their
   `kargo.akuity.io/authorized-stage` annotation: once the `argocd`
   Application has synced, press **Retry the deploy** in the portal. Once dev
   has verified and soaked for two minutes, the portal offers **Promote 1.0.1
   to prod** even though both environments already serve it. Wait for that
   Freight to be current and verified in prod for both services before
   admitting 1.1.1.
2. Admit 1.1.1 in both projects, by merging `"1.1.1"` in both Warehouses or
   by creating its Freight (below). Let dev canary and verify each app, then
   press **Promote 1.1.1 to prod** after the soak. Wait for both prod Stages
   to verify and save each dev Freight name and exact stable digest from the
   verified 1.1.1 Freight before starting a fault demo.
3. For each app's dev and prod canary, check the app picker, named stable and
   canary versions, measured requests on both sides against the set weight,
   history and recent requests. After it settles, check new measured
   requests go to stable only. In **What changed**, compare the file and line
   counts for the release to `dev.kleinsorge.diffstat` on its running image.
4. To show automatic rollback in shop-api, press **Inject errors** in the
   portal's shop-api dev column. It admits 1.2.1, deploys it to dev, returns
   dev to the build before it once the canary has been stopped, and deletes
   the 1.2.1 Freight, all on its own (see the portal's
   [Error demo](../../images/rollout-portal/README.md#error-demo)). For
   shop-web, admit 1.2.1 by creating its Freight (below): the Warehouse then
   stays on `"1.1.1"` and recovery needs no merge. Run one fault at a time
   and leave the other project on 1.1.1: a bad API also makes the storefront
   answer 502s.
   Record the selected app's dev portal: 1.2.1 serves cleanly at 10%, then both
   named versions have measured traffic during the configured 25% pause.
   Capture the history and recent requests, then the failed analysis and new
   measured requests on stable 1.1.1 alone. Set weight does not prove traffic.
   Do not start the other fault until the first app has completed recovery.

### Admit one exact tag by creating its Freight

A Warehouse admits a tag only after a merge and a discovery. To admit one
release without changing the Warehouse, create its Freight in the app's
project; dev auto-promotes it as if the Warehouse had found it. Confirm the
tag still resolves to the recorded digest first. Kargo names discovered
Freight by the SHA-1 of `Warehouse/<app>:<repoURL>:<tag>@<digest>`; use the
same name so a later Warehouse discovery of that tag finds this Freight
instead of adding a second one.

```shell
app=shop-web tag=1.1.1 digest=sha256:369db31e82c3c295280d8ed15ad739cf57dc59de26a87cf6cf22f20c5df60b40
repo=ghcr.io/joekleinsorge/$app
name=$(printf 'Warehouse/%s:%s:%s@%s' "$app" "$repo" "$tag" "$digest" | shasum -a 1 | cut -d' ' -f1)
kubectl --context freshlab create -f - <<EOF
apiVersion: kargo.akuity.io/v1alpha1
kind: Freight
metadata:
  name: $name
  namespace: kargo-$app
origin:
  kind: Warehouse
  name: $app
images:
  - repoURL: $repo
    tag: "$tag"
    digest: $digest
EOF
```

### Recover dev after each fault

Inject errors recovers shop-api dev itself. The rest of this section is for a
fault started by hand. The Rollout abort sends traffic to stable; it does not
restore the digest in Git. A Warehouse constraint also does not withdraw existing Freight. Wait
for the fault Promotion to become terminal before restoring the digest. It
already is when the canary fails: the Promotion succeeds once Argo CD syncs.
The portal then shows **Canary failed** with **Retry 1.2.1**, and no button
returns dev to 1.1.1.

If the fault Freight was created by hand, the Warehouse never admitted 1.2.1
and Kargo does not auto-promote a Freight again once a Promotion of it to dev
exists, so skip steps 1 and 4. Run steps 2 and 3 with auto-promotion left on.
Without the `kargo` CLI, step 2 is a Promotion object:

```shell
kubectl --context freshlab create -f - <<EOF
apiVersion: kargo.akuity.io/v1alpha1
kind: Promotion
metadata:
  name: dev.recover.${stable_freight:0:7}
  namespace: $project
spec:
  stage: dev
  freight: $stable_freight
EOF
```

1. Merge the affected Warehouse back to `"1.1.1"` and set its dev
   `autoPromotionEnabled` to `false` in the same change. Wait for both changes
   to reconcile and confirm the Stage reports auto-promotion disabled, with
   no running or pending Promotions.
2. Manually promote the verified 1.1.1 Freight back to **dev** in that Kargo
   project (`kargo promote --project "$project" --stage dev --freight "$stable_freight"`).
   This puts its digest back in the dev overlay through Git. Check the Git
   pin, Rollout pod template and stable ReplicaSet, dev Stage's current and
   verified Freight, and a successful endpoint response before proceeding.
3. Check the fault Freight's tag and digest and confirm no Stage or in-flight
   Promotion uses it. Delete only that Freight by name in its project; leave
   the verified Freight and the terminal Promotion record intact. If the
   delete is refused, stop and check the referencing Stage; do not force it.
4. After a Warehouse discovery passes without recreating 1.2.1, merge dev
   `autoPromotionEnabled: true` again. Confirm dev remains healthy on 1.1.1,
   with no new bad Freight or Promotion. Repeat the fault and recovery in the
   other project. A later demo using a previously failed tag needs a manual
   dev Promotion of that exact Freight: Kargo does not auto-retry a failed
   Promotion of the same Freight.

## Database

Each environment has one Postgres StatefulSet (`shop-postgres`) on an
`emptyDir` with no backup. It holds demo data only: carts, orders and a
catalogue that `shop-api` creates and seeds whenever it finds the database
empty, so a replaced Postgres pod needs no manual restart. Stable and canary
pods share it, so the API's migrations only add. `shop-api` keeps only the
newest `SYNTHETIC_RETAIN` carts and orders that the load generator created, so
the volume stays bounded, and never deletes a visitor's. Postgres uses trust
authentication, so no password is stored in Git; the NetworkPolicy admits only
`shop-api` pods on its port. Verify recovery on disposable dev data only with
approval: record the API pod identity and restart count, replace the dev
Postgres pod, then check catalogue and checkout work without an API restart.
In a disposable database, drive marked carts and orders past the retention
limit and check counts for each stay bounded while an unmarked control order
and cart survive.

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
