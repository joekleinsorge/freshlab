# The Long Table on Freshlab

The app runs at `https://table.kleinsorge.dev`. The shared gateway excludes this hostname from public DNS and denies requests outside the configured home network. The app uses the local speech service and stores its library, journal, and audio cache on the `long-table-data` Longhorn claim.

The table and speech images are built from the merged `long-table` default branch. `kustomization.yaml` pins both to registry digests; update those digests only after building and publishing the corresponding image. The table reads `CLAUDE_CODE_OAUTH_TOKEN` from the SOPS-managed `long-table-claude-token` Secret. No client bundle or served file contains that value.

## Redeploy

1. Update the appropriate image digest in `kustomization.yaml` after publishing the image.
2. Review the rendered app with `kustomize build apps/long-table` and validate the manifests.
3. Merge the change and let Argo CD reconcile the `long-table` application.
4. Check the Deployment and both containers become Ready, then open the HTTPS page from the home network.

## Roll back

1. Restore the previous image digest from the last known-good Git revision.
2. Merge the rollback and let Argo CD reconcile the `long-table` application.
3. Keep `long-table-data`; deleting or replacing it loses the journal and locally added voices. The current database and audio cache are on this single claim.

The first real Claude request is intentionally separate from deployment validation: wait until Claude allowance is above the 20% reserve before testing a token-backed table.
