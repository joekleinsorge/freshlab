# Kindle Weather

For the 2012 Kindle Paperwhite (5th generation), firmware 5.6.1.1, use:

**http://192.168.1.100:30080/**

The active Rollouts Service exposes NodePort 30080. The app's LAN NetworkPolicy
permits `192.168.1.0/24` on target port 8080. The preview Service remains private,
and the public HTTPS endpoint uses the same active revision through Istio.
Do not forward port 30080 from the internet.

Layout regression tests live in `joekleinsorge/kindle-weather` and run before
container publication. They cover Paperwhite viewports with browser controls,
the photographed tide-time overlap, wider times, CSS/fonts, and ordinary
navigation with JavaScript disabled. Modern WebKit cannot reproduce every
firmware 5.6.1.1 behavior, so check the physical Kindle after layout changes.

## Deploying

Releases are promoted with Kargo (https://kargo.kleinsorge.dev, project
`kargo-kindle-weather`, defined in `kargo.yaml`). The `kindle-weather`
Warehouse records each digest CI publishes as `latest` as a piece of Freight.
Promoting Freight to the `production` Stage commits that digest to
`deployment.yaml` on `main`, syncs the Argo CD application, and waits for the
blue-green Rollout to become Healthy.

Promotion is manual. The `latest` tag can point at a build that was rolled back
in Git, so a new build is never deployed without someone choosing it.

After promoting, confirm that HTTP and HTTPS return the new CSS version and
that the tide time and chart stay separate on the Kindle. To roll back, promote
the earlier Freight in Kargo, or restore the previous digest in Git.

Kargo pushes to `main` with the `kargo-kindle-weather-git` Secret, which
freshlab-secrets creates in the `kargo-kindle-weather` namespace. The Secret
holds a fine-grained GitHub token limited to Contents read/write on
`joekleinsorge/freshlab`:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: kargo-kindle-weather-git
  namespace: kargo-kindle-weather
  labels:
    kargo.akuity.io/cred-type: git
stringData:
  repoURL: https://github.com/joekleinsorge/freshlab
  username: joekleinsorge
  password: <token>
```

Without this Secret, promotions fail at the `git-push` step.
