# Disney alerts

Deployed from `apps/disney-alerts` by the root Argo CD ApplicationSet.

## Deploy and roll back

Kargo (https://kargo.kleinsorge.dev, project `kargo-disney-alerts`, defined in
`kargo.yaml`) deploys new builds. The `disney-alerts` Warehouse tracks the
digest behind `latest`, which CI in `joekleinsorge/disney-availability-alerts`
moves on every push to `main`; the image is private, so Kargo needs a registry read
credential (cred-type `image`) in `kargo-shared-resources` to read its tags. Promotion is automatic: Kargo commits
the new digest to `deployment.yaml` on `main`, syncs the Argo CD application and
runs a web check against https://disney-alerts.kleinsorge.dev/. To roll back,
promote the earlier Freight in Kargo. The next push to `main` deploys again;
set `autoPromotionEnabled: false` in the `ProjectConfig` in `kargo.yaml` on `main` to hold a rollback (a change made only in Kargo's page is reset by Argo CD).
