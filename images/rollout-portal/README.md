# Rollout portal

A small page for steering progressive deliveries: Kargo's pipeline view plus
the live Argo Rollouts canary and its controls, at https://deploy.kleinsorge.dev.

For each configured app it shows the Warehouse's newest Freight, each Stage's
current version and canary state, the canary steps with a countdown, the
traffic split, every analysis measurement, and recent Rollout events.

| Control | What it does |
| --- | --- |
| Pause / Resume | Sets `spec.paused` on the Rollout. Resume keeps waiting out a timed pause step. |
| Skip step | Advances `status.currentStepIndex` (`kubectl argo rollouts promote`). |
| Promote fully | Sets `status.promoteFull` (`promote --full`). |
| Abort / Retry | Sets `status.abort` to true or false (`abort` / `retry rollout`). |
| Roll back | Creates a Kargo Promotion of the Stage's previous Freight. Kargo commits it to Git and holds auto-promotion for that Stage until the hold is released in Kargo. |
| Promote | Creates a Kargo Promotion of any Freight available to the Stage. Kargo refuses Freight that is not available (for example, still soaking); the page shows Kargo's reason. |

Rollout controls change the Rollout's live state, as the Argo Rollouts CLI and
the Argo CD actions do. Argo CD does not report them as drift because Git
never sets those fields. Every action is logged with the user and leaves an
Event on the Rollout (reason `PortalAction` or `PortalPromotion`).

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
- in the Kargo project, a Role in `kargo.yaml`: get and `promote` the named
  Stages, read Freight, create Promotions.

## Adding a pipeline

1. Add the app and its Stages to `platform/rollout-portal/config.json`.
2. Add the two Roles above to the app, binding
   `system:serviceaccount:rollout-portal:rollout-portal`.

The portal shows nothing outside its config, whatever RBAC allows.

## Releasing

1. Run the **Rollout portal image** workflow with a new SemVer version.
2. Put the printed `image:` reference in `platform/rollout-portal/portal.yaml`,
   and set `replicas: 1` the first time.

## Running locally

```shell
cd images/rollout-portal
go test ./...
kubectl proxy --port=8001 &
go run . -config ../../platform/rollout-portal/config.json \
  -kube-api http://127.0.0.1:8001 -auth=none -listen 127.0.0.1:8080
```

Against a real cluster the buttons really act, with your kubeconfig's rights.
