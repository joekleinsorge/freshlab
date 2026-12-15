---
name: freshlab-sre
description: Operate the Freshlab k3s homelab when investigating outages, triaging alerts, reviewing capacity, validating backup recovery or deploying reliability fixes. Use for Freshlab incident handoffs and recurring health reviews.
---

# Freshlab operations

Work from the repository root. Read AGENTS.md and docs/operations/sre-handoff.md.
Keep household services on Kubernetes. Preserve the production topology and
enterprise tooling unless the operator explicitly requests a redesign.

## Establish current impact

- Check the current context, API readiness including etcd, node leases and
  the live Argo revision. A dead node can make a collective kubectl wait
  time out for every name. Verify each Ready condition independently.
- Run `python3 scripts/sre-audit.py` and the read-only checks in the handoff.
  If the API is down, start with direct host checks and the independent Mac
  monitor. Keep the last complete inventory until reads succeed.
- Distinguish failed household requests from successful login redirects,
  paused workloads, and stale pods on offline nodes. Inspect endpoints and
  the serving workload. Check Prometheus readiness, rule evaluation time
  and target freshness before interpreting an empty Alertmanager response.
- Record UTC times, sources, boot and disk continuity, and monitoring gaps.
  RES-013 verifies the P300 fleet by 2026-09-26 01:25 UTC. Exclude earlier
  incidents from diagnosis of those SSDs. Compare sampled deltas and
  current-boot logs. Check a PCIe error's device and timestamp before
  attributing it to storage. Virtual iSCSI errors can reflect path failures.

## Recover without losing data

- Map claim to PV, Longhorn volume, engine RW modes and physical replica
  nodes. Distinguish detached, failed, rebuilding and temporary backup
  claims. Inspect the original and replacement claim independently.
- Verify quorum before maintenance. Capacity reports are aggregate estimates.
  Check actual memory, affinity, reserved disk space, rebuilding and WAL
  latency before adding work. Stop a rollout on quorum, storage or serving
  regression. Do not borrow adapters from live control-plane nodes.
- Use docs/operations/backups.md and the isolated restore drills. Confirm
  source, unique disposable target, cleanup scope and available resources
  first. Run one drill at a time. Capture failed step and redacted diagnostics
  before cleanup. A completed sync or matching ZIP is insufficient to close
  a recovery incident. Keep the original data through application validation.
- Respect publication and system-change authorization in AGENTS.md. Render
  the changed chart or overlay, run tests, review the diff, verify the merged
  revision and compare live resources. An older Argo operation may block the
  new revision. Never force a broad sync just to clear a stale operation.

## Leave a usable handoff

Update docs/operations/sre-handoff.md with impact, evidence, changes, validation,
remaining risks, the next bounded action and rollback conditions. Append
dated entries to docs/operations/freshlab-incidents.local.json when available.
Keep the private file ignored. On another workstation use the tracked ledger
and a fresh inventory. Never commit raw host output, credentials or session data.
