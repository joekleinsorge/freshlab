# ADR 0003: Retire the detached Frigate recordings claim after a partial copy

Date: 2026-12-27
Status: Accepted

## Context

Frigate moved from the 110 GiB `frigate-media-interim-replicated` claim to
`frigate-media-replicated`, a 130 GiB claim that holds five-day alert and
detection retention. The old claim no longer serves Frigate and holds about
99.6 GB on one storage node. It has no backup. The detached historical archive
is a separate claim and does not contain this footage.

The migration used a throttled copy rather than expanding the old volume or
rebuilding another replica. Slow etcd WAL fsyncs triggered four pauses, even at
reduced rates, and one pause coincided with a brief node outage. The final
comparison verified 6,240 listed clips and the newest 1,634 recordings on the
replacement; 10,565 listed recordings (35.7 GiB) remained only on the source.
See the [migration notes](../longhorn-rebuild-recovery.md#frigates-copies-stay-off-metal1).

## Decision

End the copy and retire the unused source through GitOps once the source is
detached, the cluster can reconcile, and pruning cannot start an unguarded
rebuild of the replacement. Another copy attempt in a quieter window could
preserve more footage, but adds write load that can stall a control-plane node
again. Leaving the source detached would keep the footage on disk until it
ages out of Frigate's review list, but would not restore playback and would
leave less headroom for other replicas.

## Consequences

Argo CD prunes the claim when its template is removed. The PV's `Delete`
reclaim policy deletes the associated Longhorn volume and its replica. The
uncopied footage cannot be restored by reverting Git. Copied footage stays on
the active claim under the existing retention policy. The active claim,
configuration backup and historical archive are unchanged. Verify the
[prune and recovered capacity](../operations/sre-handoff.md#retire-the-110-gib-frigate-recordings-claim)
before scheduling another rebuild on that disk.
