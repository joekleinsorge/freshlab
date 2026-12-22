# The Long Table on Freshlab

The app runs at `https://table.kleinsorge.dev`. The shared gateway excludes this hostname from public DNS and denies requests outside the configured home network. The app uses the local speech service and stores its library, journal, and audio cache on the `long-table-data` Longhorn claim.

The table and speech images are built from the merged `long-table` default branch. `deployment.yaml` and `speech.yaml` name each image by its full revision tag, `391174f5e35fa733289ed7aa59635ba3ec99cbd7`, the tag the local builds carry. Once the images are published, write each registry digest into those image fields, where `scripts/check-image-pinning.sh` reads it, and keep the tag beside it. The table reads `CLAUDE_CODE_OAUTH_TOKEN` from the SOPS-managed `long-table-claude-token` Secret. No client bundle or served file contains that value.

## Redeploy

1. Update the image digest in `deployment.yaml` or `speech.yaml` after publishing the image.
2. Review the rendered app with `kustomize build apps/long-table` and validate the manifests.
3. Merge the change and let Argo CD reconcile the `long-table` application.
4. Check the Deployment and both containers become Ready, then open the HTTPS page from the home network.

## Roll back

1. Restore the previous image digest from the last known-good Git revision.
2. Merge the rollback and let Argo CD reconcile the `long-table` application.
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
