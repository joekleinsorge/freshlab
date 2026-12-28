# The Long Table on Freshlab

The app runs at `https://table.kleinsorge.dev`. The shared gateway excludes this hostname from public DNS and denies requests outside the configured home network. The app uses the local speech service and stores its library, journal, and audio cache on the `long-table-data` Longhorn claim.

The web Deployment runs at one replica with a 1 GiB memory request. Its container peaked at 326 MiB over two weeks with daily sessions enabled. The journal and voice list are available without a model call. `TABLE_DAILY_ENABLED` is set to `1` to run daily sessions independently of the local speech service.

The table and speech images are built from the merged `long-table` default branch. `deployment.yaml` and `speech.yaml` name the images, and the `images` entries in `kustomization.yaml` (written by Kargo) set the deployed commit id and registry digest of each image. Read the deployed builds from `kubectl kustomize apps/long-table`; the tags in `deployment.yaml` and `speech.yaml` are only the starting values. The table reads `CLAUDE_CODE_OAUTH_TOKEN` from the SOPS-managed `long-table-claude-token` Secret. No client bundle or served file contains that value.

## Speech memory

The speech service loads Kokoro on its first speech request and faster-whisper on its first transcription, then keeps both loaded. A local run of speech build `391174f5e35fa733289ed7aa59635ba3ec99cbd7` used 86 MiB idle, about 1.5 GiB after speech, about 3.2 GiB once transcription had loaded, and 4.2 GiB at peak with speech and transcription at once. It never reached the 5Gi limit.

The speech Deployment runs one replica on `metal0`, requests 4608Mi (4.5 GiB) and keeps its 5Gi limit. The worker had 22.5 GiB available before restoration; the voters that run workloads had only 6.4 and 4.0 GiB. With a 2 GiB kubelet soft-eviction threshold and daily variation in available memory, neither voter is a safe fallback. If `metal0` is unavailable, new speech pods stay Pending rather than run on a voter. The speech pod uses temporary local storage, not the web app's Longhorn claim.

After reconciliation, check that the speech Deployment has one Ready replica on `metal0` and the Service has a Ready endpoint. From the table, verify that reading aloud produces playable audio and transcription returns the words of a short recording. Treat the first requests separately from later ones because the first requests load the models. Check for OOM kills or evictions and confirm that the worker remains above the kubelet's soft-eviction threshold.

## Redeploy

Kargo (https://kargo.kleinsorge.dev, project `kargo-long-table`, defined in `kargo.yaml`) deploys new builds. The `long-table` Warehouse watches both private images and records each new pair of full-commit tags as one piece of Freight.

1. Publish the table and speech images. Both are private, so Kargo reads their tags with the `ghcr-read` registry credential in `kargo-shared-resources`.
2. In Kargo, promote the Freight to `production`. Kargo commits both tags and digests to the `images` entries in `kustomization.yaml` on `main` and syncs the `long-table` application.
3. Check the Deployment and both containers become Ready, then open the HTTPS page from the home network.

Promotion stays manual because the first start of a new build spends Claude allowance (below).

## Roll back

1. In Kargo, promote the earlier Freight to `production`, or restore the previous `images` entries in `kustomization.yaml` from the last known-good Git revision.
2. Let Argo CD reconcile the `long-table` application.
3. Keep `long-table-data`; deleting or replacing it loses the journal and locally added voices. The current database and audio cache are on this single claim.

The daily table is not a separate test. The table server convenes a three-voice Opus table on its first start after 08:00 container time, so the first rollout with `long-table-claude-token` makes the first token-backed request. Roll out only after Claude allowance is above the 20% reserve, or set `TABLE_DAILY_ENABLED=0` in the Deployment until then.

## Restore

VolSync backs up `long-table-data` every six hours to the restic REST server, in the repository `/freshlab/long-table-data` under the same login as the Remind backups. The restic secret is `long-table-data-volsync-restic` in the `long-table` namespace.

To restore, use the shared workflow from `docs/operations/backups.md`, which always creates a new claim and never replaces the live one:

```shell
make restore \
  NAMESPACE=long-table \
  SOURCE_PVC=long-table-data \
  RESTORE_PVC=<new claim> \
  CAPACITY=10Gi
```

Check the journal in the restored claim before pointing the Deployment at it, scaling `long-table` to zero first. Replacing the live claim without a checked copy loses the journal and locally added voices.
