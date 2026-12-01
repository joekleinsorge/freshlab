# Retired services

## Removed

Mealie, KitchenOwl, Grocy, Omni Tools (`tools`), Flask Cache (`flask`), NGINX Web
(`nginx`, `web.kleinsorge.dev`), PairDrop, and Seafile have been removed from
GitOps entirely: application directories, routes, namespace declarations,
NetworkPolicy/Pod Security entries, VolSync sources, NAS backup namespaces,
blackbox targets, Hajimari links, and SOPS secrets are gone.

The root ApplicationSet sets `preserveResourcesOnDeletion: true`, so deleting an
application directory removes the Argo CD Application but leaves its live
resources in place. After removing an application from Git, delete its namespace
by hand once the Application is gone:

```bash
kubectl get applications -n argocd   # confirm the Application no longer exists
kubectl delete namespace <name>
```

Deleting a namespace deletes its PVCs and, with the `longhorn` StorageClass's
`Delete` reclaim policy, the underlying volume data. Restic repositories on the
NAS (`/volume1/kube`) are not removed automatically.

## Retired (data retained)

FreshRSS and Uptime Kuma remain as Kustomize retirement manifests. Syncing these
nonempty manifests prunes their Deployments, Services, and policies while keeping
the Application available to reconcile.

The shared gateway retains namespace declarations with `retired: true` and renders
no HTTPRoute for them. Do not remove these namespace declarations while retained
PVCs or Secrets still matter: pruning a Namespace deletes its contents.

Their PVCs retain their original names, sizes, and StorageClasses and explicitly
disable Argo pruning/deletion. Existing SOPS Secrets, NAS backup repositories, and
restore access are preserved. Their VolSync sources are paused and removed from
active backup-age requirements.

After publishing, verify each retirement Application is Synced/Healthy, its
namespace has no serving workloads, retained PVCs remain Bound, and retired routes
and blackbox targets are absent.
