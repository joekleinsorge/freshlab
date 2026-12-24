# Excalidraw

Deployed from `apps/excalidraw` by the root Argo CD ApplicationSet. It keeps no
data.

## Deploy and roll back

Kargo (https://kargo.kleinsorge.dev, project `kargo-excalidraw`, defined in
`kargo.yaml`) deploys new images. The `excalidraw` Warehouse tracks the digest
behind `latest` on Docker Hub. Promote it to `production`: Kargo commits the
digest to `deployment.yaml` on `main`, syncs the Argo CD application and runs a
web check against https://draw.kleinsorge.dev/. To roll back, promote the
earlier Freight.
