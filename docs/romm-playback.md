# RomM playback recovery

RomM's library lives on the existing NFS mount. Folder names such as `Game Boy`
and `Game Boy Advance` need canonical platform bindings (`gb` and `gba`) for
EmulatorJS playback. `apps/romm/platform-bindings.yaml` owns these bindings; an
init container merges them into the persistent config while preserving other
settings. After changing bindings, run a library scan to refresh platform rows.

If the browser player reports **Network Error**, inspect the ROM content request
in RomM's logs. A 404 with `No files found for ROM` means the game record has no
file index entries, even when the ROM exists on NFS. Metadata-only scans do not
repair this condition. Run **Quick scan** across the library to reconcile file
entries with disk while preserving matched metadata and artwork. Verify the file
counts and launch representative games after the scan completes.

On October 15, 2026, Quick Scan restored 512 missing file entries across 533
games on eight platforms. All indexed files were readable and matched their
recorded sizes. Browser launches reached game screens for Pokémon Gold,
Pokémon FireRed, Tetris (NES), NHL Breakaway 99 (N64), and Super Mario World
(SNES). The Game Boy and Game Boy Advance platform rows now use `gb` and `gba`.

Game Boy, Game Boy Advance, NES, SNES, and Nintendo 64 support EmulatorJS browser
playback. GameCube, Wii, and PlayStation 2 require a compatible external emulator
or a separately configured emulator streaming service.

## Sign-in

RomM runs in kiosk mode (`KIOSK_MODE`), so anyone on the home network can
browse and play without signing in. Kiosk visitors are read-only: scanning,
uploading, editing and keeping saves or states on the server need a sign-in.

RomM signs in through Dex with the `romm-sso` client. Its client secret is
sealed twice, in `freshlab-secrets/romm-sso.sops.yaml` for RomM and
`freshlab-secrets/dex-romm-sso.sops.yaml` for Dex; rotate both together. RomM
asks Dex for the `groups` claim: members of `freshlab-admins` sign in as RomM
admins, and any other Dex user is refused. The username and password form stays
enabled, so the local `admin` account remains break-glass access while Dex is
unavailable.

RomM links a Dex sign-in to an existing account by the provider's subject, or
by email only for an account without a password. The local `admin` account has
a password and its own email, so it was linked to the Dex administrator once in
RomM's database: its `users` row has `oidc_issuer` set to
`https://dex.kleinsorge.dev` and `oidc_sub` set to `CgExEgVsb2NhbA`, Dex's
subject for static user ID `1` on the `local` connector. If a restore loses the
link, Dex sign-in fails with "Username 'admin' is already taken"; set the two
columns again on that row rather than renaming the account.
