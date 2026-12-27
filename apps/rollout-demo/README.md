# Rollout demo

A small app for practising progressive delivery end to end:
**GHCR image → Kargo Freight → Git commit → Argo CD → Argo Rollouts canary →
Prometheus analysis → Kargo verification → prod.**

| Stage | URL | Argo CD app | Promotion |
| --- | --- | --- | --- |
| dev | https://rollout-demo-dev.kleinsorge.dev | `rollout-demo-dev` | automatic for every new tag |
| prod | https://rollout-demo.kleinsorge.dev | `rollout-demo` | manual, only Freight verified in dev |

Useful views while a demo runs:

- Rollout portal: https://deploy.kleinsorge.dev (pipeline, live canary and
  its controls on one page; see `images/rollout-portal/README.md`)
- Kargo pipeline: https://kargo.kleinsorge.dev (project `kargo-rollout-demo`)
- Rollouts dashboard: https://rollouts.kleinsorge.dev
- Grafana: dashboard **Rollout Demo / Canary** (traffic, success rate and p95 per version)
- The app itself: each square is one request, coloured by the version that served it

## Layout

| Path | What |
| --- | --- |
| `images/rollout-demo/` | Go source (standard library only), page, Dockerfile |
| `.github/workflows/rollout-demo-image.yml` | Tests PRs; manually publishes signed SemVer tags |
| `apps/rollout-demo/base/` | Rollout, canary AnalysisTemplate, Services, HTTPRoute, PodMonitor, load generator |
| `apps/rollout-demo/` | prod overlay, Kargo pipeline (`kargo.yaml`), Grafana dashboard |
| `apps/rollout-demo-dev/` | dev overlay (hostname, stage name, two replicas) |

How a canary is judged: the Rollout's background analysis queries the canary
ReplicaSet's own metrics every 30 seconds. A single result below 95% success
or above 500 ms p95 aborts the rollout and returns all traffic to stable. A
load generator sends about 5 requests per second through the Gateway, so the
analysis has data even when nobody has the page open.

After a Stage's rollout completes, Kargo runs `rollout-demo-stage-health`:
two minutes of at least 98% success across the whole namespace. Only verified
dev Freight becomes available to prod, and only after five minutes of soak.

## One-time setup

1. **Git credentials for Kargo.** Promotions commit to `main` with the
   shared Git credential in `kargo-shared-resources` (see
   `docs/gitops-operations.md`, Kargo promotions). It holds a fine-grained
   token limited to Contents read/write on `joekleinsorge/freshlab`. If `main`
   is protected, the token's owner must be allowed to push to it.

   A missing or expired token fails the deploy at its `git push` step ("could
   not read Username" or "Authentication failed"). Kargo does not retry a
   failed promotion of the same Freight by itself: after fixing the token,
   press **Retry the deploy** in the rollout portal or promote again in Kargo.

2. **Publish the first image.** Run the **Rollout demo image** workflow with
   version `1.0.0`. Then make the `rollout-demo` package public in GitHub
   (Packages → rollout-demo → Package settings → Change visibility). The
   cluster and Kargo pull it without credentials.

Until the first promotion, both stages run the stock `argoproj/rollouts-demo`
bootstrap image. Kargo replaces it with the first Freight.

## Demo scripts

**Happy path.** Publish `1.1.0` with no faults. Within about 2 minutes Kargo
creates Freight and promotes it to dev. Open the dev page: a second colour
appears at 10% and grows each minute. When dev is verified, promote it to prod
and watch the same canary in prod:

- in the rollout portal, press **Promote 1.1.0 to prod**; or
- in Kargo, open the truck menu on the **prod** Stage card and choose
  **Instant promote from upstream** (or **Promote from upstream** to review
  the Freight first).

Every promote action on a Stage card promotes *into* that Stage. **Promote** on
the dev card deploys Freight to dev again: Kargo reports Succeeded, dev's Last
Promotion updates and prod does not change. Kargo offers **Promote to
downstream** only on a Stage with more than one downstream Stage, so dev's menu
has no way to reach prod.

**Release with a changelog.** From a clean `main`, `NOTE="one line" scripts/release-image rollout-demo X [--push]`
writes the version's section to `images/rollout-demo/CHANGELOG.md`, commits it,
tags `rollout-demo/vX` and builds the image with that section in the
`dev.kleinsorge.changelog` label (`cliff.toml` decides the groups). Push `main`
and the tag, then sign the image as below. The portal's What changed then lists
the release instead of raw commits; images built without the label keep the
commit list.

**Local publish.** With Actions unavailable, build on a Mac. Push the commit
first: the portal's What changed list compares each image's revision label on
GitHub. Kargo treats a tag as immutable Freight, so check the tag is free
(`docker buildx imagetools inspect ghcr.io/joekleinsorge/rollout-demo:X` must
fail), then:

```shell
docker buildx build --platform linux/amd64 \
  --build-arg VERSION=X --build-arg NOTE="one line" \
  [--build-arg COLOR="hsl(145 60% 38%)" --build-arg LAYOUT=split] \
  --label org.opencontainers.image.source=https://github.com/joekleinsorge/freshlab \
  --label org.opencontainers.image.revision=<commit> \
  --label org.opencontainers.image.version=X \
  --label "org.opencontainers.image.description=Argo Rollouts and Kargo canary demo" \
  --push -t ghcr.io/joekleinsorge/rollout-demo:X images/rollout-demo
cosign sign --key <key> ghcr.io/joekleinsorge/rollout-demo@<digest>
```

`NOTE` and `COLOR` may not contain quotes. The page banner shows `NOTE`; `COLOR`
overrides the colour derived from the version and `LAYOUT` (`centered` or
`split`) changes the banner. The Dockerfile also stores the note as the
`dev.kleinsorge.rollout-demo.note` label. The key is a one-time local key whose
public half is trusted in `system/kyverno/templates/image-policies.yaml`; a later
local publish with a new key adds its public half there.

**Bad release.** Publish `1.3.0` with `error_rate` `0.3`. Dev starts the canary,
the hatched error squares appear in the new colour, and the first analysis
measurement fails. The Rollout aborts, traffic returns to stable, and the dev
Stage reports the failed promotion. Prod never sees `1.3.0`.

**Slow release.** Publish `1.4.0` with `latency_ms` `800`. The p95 check fails
instead of the success rate.

**Recover.** Publish a fixed `1.5.0`. Kargo promotes it over the failed one.
To roll prod back, promote earlier Freight to prod in Kargo.

## Watching from the CLI

```shell
kubectl argo rollouts get rollout rollout-demo -n rollout-demo-dev --watch
kubectl get httproute rollout-demo -n rollout-demo-dev -o jsonpath='{range .spec.rules[0].backendRefs[*]}{.name}={.weight}{"\n"}{end}'
kubectl get analysisruns -n rollout-demo-dev
kubectl get freight,stages,promotions -n kargo-rollout-demo
```

## Running the app locally

```shell
cd images/rollout-demo
go test ./...
ERROR_RATE=0.1 LATENCY_MS=20 go run -ldflags "-X main.version=1.0.0" . -listen 127.0.0.1:8080
```

Runtime settings: `STAGE`, `COLOR` (defaults to the build's `COLOR`, else a hue
derived from the version), `LAYOUT` (`centered` or `split`), `ERROR_RATE` (0 to 1)
and `LATENCY_MS`. Build arguments bake defaults for `COLOR`, `LAYOUT`,
`ERROR_RATE` and `LATENCY_MS` into the image; `NOTE` is build-time only.
