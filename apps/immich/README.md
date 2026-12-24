# Immich

Immich is served at <https://photos.kleinsorge.dev>.

## Helm chart 0.14.0

The chart sets `IMMICH_CONFIG_MACHINE_LEARNING_URLS` to the in-cluster
machine-learning Service, overriding URLs entered in the admin UI. The
server's new `/cache` volume is temporary and is recreated with the pod.
The chart updates Valkey to 9.2.2 without changing the pinned Immich v4.0.0
images, the database StatefulSets, or the existing storage claims.

## Synology Memories

The `Synology Memories` external library belongs to the existing administrator
configured by `externalLibrary.ownerId` in `values.yaml`. Its import path is
`/media/Memories`, backed by the verified Synology NFS export
`192.168.1.208:/volume1/Media/Memories`. The existing `/media` mount is read-only,
so scans cannot modify or delete originals. Synology `@eaDir`, recycle folders,
and desktop metadata files are excluded.

The PostSync Job checks directory readability using the same read-only NFS
source, creates or reconciles the library through Immich's API, and queues a
scan. Repeated syncs reuse the library and refuse to
remove existing import paths or change its owner. Immich's normal scheduled
external-library scans discover later additions; NFS does not reliably provide
filesystem watcher notifications. A manual scan is also available under
Administration → External Libraries.

The job uses the pinned server image and existing database Secret to bootstrap
a temporary API credential with only library read/create/update permissions.
The credential exists only in memory and as a hash in PostgreSQL, is removed in
`finally`, and is never logged. A retry removes any matching credential left by
an interrupted job. This bootstrap depends on the pinned Immich `api_key` schema
and must be checked when upgrading Immich. Library operations use the API.

No PV, PVC, StorageClass, or source photo files are changed. `/data` remains the
existing writable NFS photo volume for uploads and generated files. PostgreSQL
VolSync backups preserve library configuration and indexed metadata; see
[backup operations](../../docs/operations/backups.md). The NAS originals and
generated files need Synology backup coverage separately. After a database
restore, syncing Immich recreates/reconciles the library and queues a scan;
restoring into a new installation also requires setting the correct admin ID.

PostgreSQL probes allow ten seconds per check and a minute of failed liveness
checks before restarting. A startup probe allows recovery after an interrupted
import. The first Memories scan exposed the previous one-second probe timeout
under bulk-import load; increasing this avoids restarting a busy database.
The database uses a read-only container filesystem with ephemeral writable
mounts for temporary files and its Unix socket. Its existing data PVC is retained.

Verify reconciliation with:

```sh
kubectl -n argocd get application immich
kubectl -n immich get pods,pvc
kubectl -n immich logs job/immich-external-library  # retained only on failure
```

## Deploy and roll back

Kargo (https://kargo.kleinsorge.dev, project `kargo-immich`, defined in
`kargo.yaml`) deploys new releases. The `immich` Warehouse watches the server
and machine-learning images below the next major version and records each pair
as one piece of Freight. Read the release notes first: releases migrate the
database one way, and the external-library job depends on the `api_key`
schema. Then promote the Freight to `production`: Kargo commits both tags and
digests to `values.yaml` on `main`, syncs the Argo CD application and runs a
web check against https://photos.kleinsorge.dev/api/server/ping. To roll back
the image, promote the earlier Freight; after a failed migration restore the
database from VolSync first.
