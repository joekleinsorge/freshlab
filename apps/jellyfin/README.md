# Jellyfin on Freshlab

Jellyfin runs at `https://jellyfin.kleinsorge.dev` beside Plex and serves the same libraries. It mounts Plex's NAS share, `192.168.1.208:/volume1/Media`, read-only at `/media`. Plex is unchanged and remains the primary media server.

| Jellyfin library | Type | Folder | Plex section |
| --- | --- | --- | --- |
| Movies | movies | `/media/Movies` | Movies |
| TV Shows | tvshows | `/media/TVShows` | TV Shows |
| Music Videos | musicvideos | `/media/MusicVideos` | Music Videos |
| Stand Up | homevideos | `/media/StandUp` | Stand Up |
| Shorts | movies | `/media/Shorts` | Shorts |
| MoviesSongs | movies | `/media/MovieSongs` | MoviesSongs |

Plex's Music Videos and Stand Up sections use no online metadata, so they map to Jellyfin types that need no movie match. Real-time monitoring is off because the NAS share is mounted over NFS. The scheduled library scan picks up new files instead. Trickplay and chapter images are off to spare the cluster's CPU and memory.

Transcoding uses VA-API on the Intel GPU slot the pod is allocated (`gpu.intel.com/i915`), as Plex does.

## Sizing

The pod requests 256Mi of memory and 100m CPU, with limits of 1536Mi and two CPUs. When it was added, the nodes had under 720Mi of memory request headroom each, before the planned RAM upgrade. The request fits any node. Jellyfin's working set exceeds its request during library scans. Because its usage is furthest above its request, the kubelet evicts it, or the kernel OOM-kills it, before other apps under memory pressure. After the RAM upgrade, raise the request to Jellyfin's measured working set.

`JELLYFIN_FFmpeg__probesize` caps ffprobe's probe size at 100M. With Jellyfin's 1G default, a single probe of a file whose subtitle streams start late buffered about 950Mi, and the first full library scan was OOM-killed at the 1536Mi limit. Raise the cap only together with the memory limit.

The Deployment uses the `Recreate` strategy and has no PodDisruptionBudget, so node drains are not blocked by it.

## First setup and rebuilds

`scripts/jellyfin-setup` completes the first-run wizard, adds the six libraries, enables GPU transcoding, sets up the passwordless `freshlab` account and Dex sign-in, and starts a library scan. It reads the admin password from the `jellyfin-admin` Secret, which comes from `freshlab-secrets/jellyfin-admin.sops.yaml`. It is safe to re-run: the wizard step runs only while the wizard is open, only missing libraries are added, and the SSO plugin is installed only while it is missing.

```shell
./scripts/jellyfin-setup
```

Until the script has run, anyone on the home network who opens the site can create the first admin account. Run it as soon as the first rollout is Ready, and again after rebuilding from an empty claim.

## Sign-in

Jellyfin is reachable only from the home network and opens without a password or Dex. Jellyfin has no anonymous mode, so the login page lists a passwordless account, `freshlab`: click its tile, then **Sign In** with the password field left empty. **Remember Me** is on by default, so the browser stays signed in afterwards. The account sees every library and can play and transcode, but it is not an administrator and cannot delete media. Its lockout is off, because any password typed for it fails and three failures would otherwise disable it. Set `JELLYFIN_HOME_USER` to give the account another name.

People can still sign in with **Sign in with Dex** on the login page, using their Dex account. The script installs the SSO Authentication plugin 5.1.1 from [k0lin/jellyfin-plugin-sso](https://github.com/k0lin/jellyfin-plugin-sso), and refuses to install it unless the repository's checksum matches the reviewed release. Installing it restarts Jellyfin once. The script then points the plugin's `dex` provider at `https://dex.kleinsorge.dev` with the `jellyfin-sso` client.

- Only members of Dex's `freshlab-admins` group can sign in, and they are Jellyfin administrators with every library.
- Each Dex user gets a Jellyfin account named after their email, such as `admin@kleinsorge.dev`. The account has a random password, so only Dex can sign in to it.
- The client secret lives in the `dex-jellyfin-client` Secret in the `dex` namespace, from `freshlab-secrets/dex-jellyfin-client.sops.yaml`. Dex reads it from there, and so does the setup script, which copies it into the plugin's settings on the configuration claim.
- TV and phone apps that cannot open the Dex page sign in with Quick Connect: start it in the app, then approve the code from a browser session.

The local `admin` account is the break-glass login if Dex is down. Sign in with the User and Password fields as `admin`, with the password from:

```shell
make jellyfin-password
```

To rotate the client secret, replace it in `dex-jellyfin-client.sops.yaml`, let Argo CD restart Dex, then run the setup script again.

## Restore

VolSync backs up `jellyfin-config` every six hours to the restic REST server. It reads the live claim beside the Jellyfin pod (`copyMethod: Direct`), so `jellyfin.db` is not a point-in-time copy; if a restored database fails its integrity check, restore an earlier snapshot. The restic Secret is `jellyfin-config-volsync-restic` in the `jellyfin` namespace. The mover runs beside the Jellyfin pod, so a backup that comes due while Jellyfin is scaled to zero waits for it. When Jellyfin returns, VolSync replaces that waiting Job to pin it to the pod's node, which can kill a mover that has just started and leave its Restic lock. The next backups then save snapshots but fail at the `forget` step with `repository is already locked`. Change `unlock` on Jellyfin's entry in `system/volsync-system/values.yaml`; VolSync then removes stale locks before each retry, and Restic counts a lock as stale 30 minutes after its last refresh.

Restore with the shared workflow from `docs/operations/backups.md`, which always creates a new claim:

```shell
make restore \
  NAMESPACE=jellyfin \
  SOURCE_PVC=jellyfin-config \
  RESTORE_PVC=<new claim> \
  CAPACITY=10Gi
```

Scale `jellyfin` to zero, point the Deployment at the restored claim, and check users and libraries before deleting the old claim. Losing the claim without a backup loses users, watch history and settings. The library itself can be rebuilt by running the setup script and a new scan.

## Roll back

Restore the previous image digest in `deployment.yaml` from Git and let Argo CD reconcile. Jellyfin migrates its database on upgrade, so rolling back across a version that changed the database needs a restore from a backup taken before the upgrade.
