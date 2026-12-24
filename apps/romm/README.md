# RomM

Deployed from `apps/romm` by the root Argo CD ApplicationSet. The image for
both the init container and the main container is set by the `images` entry in
`kustomization.yaml`.

## Deploy and roll back

Kargo (https://kargo.kleinsorge.dev, project `kargo-romm`, defined in
`kargo.yaml`) deploys new releases. The `romm` Warehouse records each stable
RomM release as Freight. Promote it to `production`: Kargo commits the tag and
digest to `kustomization.yaml` on `main`, syncs the Argo CD application and runs
a web check against https://romm.kleinsorge.dev/api/heartbeat. Promotion is
manual because a release can migrate the database one way. To roll back the
image, promote the earlier Freight; after a failed migration restore the data
from VolSync first.
