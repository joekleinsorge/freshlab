# Testing and benchmarks

## Repository validation

The validation workflow renders and lints Helm charts, checks Ansible syntax,
validates Renovate configuration, and rejects obvious plaintext secrets.
`make validate-manifests` additionally renders Helm, Kustomize, and raw component
resources and applies strict Kubernetes 1.36 schemas. Custom-resource schemas come
from pinned chart CRDs; Argo Workflows schemas come from its chart-matched release.
Missing schemas fail validation. Generated Argo resource manifests are expanded
with validation parameter values and checked as Kubernetes objects too.
Pinned schema downloads retry timeouts and HTTP 408, 429, 500, 502, 503 and 504
answers five times with backoff.
Supply-chain workflows add vulnerability, configuration, SBOM, and dependency
checks.

`make verify-images` records each linux/amd64 digest it resolves in the file
named by `RENDERED_IMAGE_CACHE`, when that is set; the validation workflow keeps
it in the Actions cache. When a registry rate-limits the runner, as ECR Public
does once a shared runner address has pulled 500 GB in a month, an image whose
digest was verified in the past week passes with a warning. Any other registry
error, or a rate limit with no verification that recent, still fails.

## Live smoke test

Run this from a machine with cluster credentials and Freshlab DNS access:

```shell
make smoke-test
```

It waits for all nodes, requires every Argo CD Application to be `Synced` and
`Healthy`, discovers Gateway API hostnames, and checks every HTTPS endpoint. It also rejects node pressure, missing or stale
backups, insufficient independent replicas for important PVCs, and snapshot errors.
Claims in `replica_only_volumes`, such as Frigate's interim recordings, need
their copies but no backup.
A historical claim that is explicitly listed in `preserved_offline_claims` may
remain faulted only while it is Bound, detached and unused. A missing claim,
new Pod reference or attachment fails the check. This does not exempt any
active claim or route. The scheduled workflow expects `kubectl`, `jq`, `curl`,
DNS access, and a working kubeconfig on its self-hosted runner.

## Storage and security benchmarks

The manual RWO and RWX jobs each write and read 1 GiB through Longhorn. The
kube-bench job inspects host k3s configuration and requires privileged access.
These resources sit outside the Argo CD roots and should not be run during an
incident or while storage is constrained.

See [the benchmark runbook](../../test/benchmark/README.md) for commands.

## Checks outside Kubernetes

`metal/operations.yml` provisions an unprivileged `freshlab-ops` GitHub runner and
an independent five-minute systemd health timer on each host in the `ops_runners`
inventory group, which holds only metal3. Its second play removes the health timer,
its wrapper, its copy of the policy code and its metric file from every other
`metal` host, so a host taken out of the group stops reporting old results. To run
only that removal:

```shell
ansible-playbook -i metal/inventories/prod.yml -u lab metal/operations.yml \
  --limit 'metal:!ops_runners'
```

The smoke check runs outside Kubernetes and does not rely on ARC. GitHub's
independent watchdog still requires the latest completed main-branch smoke check
to have succeeded within two hours. A newer failed or cancelled run cannot be
hidden by an older success.

Provision its narrow API identity without printing credentials:

```shell
python3 scripts/provision-health-reader.py --output /tmp/freshlab-health-kubeconfig.yaml
ansible-playbook -i metal/inventories/prod.yml -u lab metal/operations.yml \
  -e operations_runner_kubeconfig=/tmp/freshlab-health-kubeconfig.yaml
```

The helper verifies that the credential cannot read Secrets or patch Longhorn
volumes. Its controller-generated token is stored encrypted with SOPS; the local
kubeconfig is mode 0600 and must stay outside Git. Regenerate this credential after
a cluster/ServiceAccount rebuild or token revocation. Remove the temporary local
kubeconfig after provisioning. The runner's registration token is short-lived and
never logged. Its service credentials and workspace remain outside the repository.

Only scheduled/manual operational jobs use `[self-hosted, freshlab-ops]`. Run
untrusted pull-request code on GitHub-hosted runners. Health jobs do not receive
cluster administrator access. Keep GitHub failure notifications enabled; the
independent watchdog has no dependency on the homelab API, DNS, or Prometheus.

The host timer publishes `freshlab_host_health_failed` and its last-run timestamp
to the existing node-exporter textfile directory. Inspect failures using
`journalctl -u freshlab-host-health`; Prometheus alerts on failing or missing checks.
For changes only to the health code or policy, use
`ansible-playbook -i metal/inventories/prod.yml -u lab metal/operations.yml --tags host-health-code`
to refresh the timer's local copy without reinstalling or registering the runner.

## Scheduled run freshness

GitHub drops or delays scheduled runs, so the watchdog and smoke schedules can go
quiet without any health failure. The watchdog cron is offset to `7,22,37,52 * * * *`
(still every 15 minutes) and the smoke cron stays at `23 * * * *` as a comparison;
both keep `workflow_dispatch`, runner labels, concurrency, the two-hour smoke-health
gate, and restore verification.

`scripts/monitor-nodes.py` can also read public GitHub Actions history on its
existing five-minute tick. It is off unless `--github-repo OWNER/REPO` is passed.
It makes one unauthenticated, ten-second, size-capped read per workflow, filtered to
`branch=main&event=schedule`, and uses no credential. It warns separately when:

- no scheduled watchdog run completed with success or failure in 45 minutes
  (a cancelled or still-running attempt does not count; a red result does, because
  red health is not scheduler silence);
- no scheduled smoke run was created in two hours;
- the API data is unavailable (rate limit, network, malformed or oversized reply),
  reported as unavailable rather than as silence.

Notifications are local macOS notifications from the existing `--notify` path,
sent only when a check's flags change, with `checks normal` as the recovery message.
Whoever runs the Mac timer owns them. Repository cron owners do not receive them.

Separately, GitHub sends a scheduled workflow's failure notifications to the user who last
edited its cron line. Changing the watchdog cron (and reverting it) therefore moves those
watchdog failure notifications to that user; keep their GitHub notifications enabled.

Activation (separate approval; not done by the repository change): add
`--github-repo joekleinsorge/freshlab` to the Mac timer's invocation. Rollback: remove
that argument; the stored `github watchdog` and `github smoke` entries in
`status.json` are ignored and harmless. Rolling back the cron offset is a revert of the
one `cron` line in `.github/workflows/cluster-watchdog.yml`.

After merge, count schedule-only run creations over seven days against 672 watchdog
and 168 smoke weekly slots and report the longest gaps. Do not call cadence restored
while slots are missing.

## Upgrade gate

Run `make lint`, `make validate`, and `make verify-images`, then render the changed
charts and run health regression tests. The image check verifies linux/amd64
availability for rendered containers, hooks, Argo resource Jobs, and generated
mover arguments. It catches a missing digest even when its syntax is valid.

Before infrastructure upgrades, require a successful current smoke check, recent
backups, two surviving etcd members for maintenance, and capacity to rebuild after
one node loss. Upgrade one critical component/node at a time, verify its functional
recovery and restore path, then observe it for 24 hours before the next unrelated
infrastructure upgrade. Database upgrades need a backup and a tested migration/
rollback plan; do not treat them as routine image replacements.

## Reconciliation verification

A successful main-branch manifest-validation run triggers a smoke workflow on the
host operations runner. It first waits up to 15 minutes for Freshlab main-branch
Applications to report the exact tested commit, `Synced`, and `Healthy`, then
checks workloads and HTTPS routes. Scheduled and manual runs verify their own
main revision too. Third-party charts and the separate secrets repository retain
their own version semantics. Newer smoke runs cancel superseded runs.

The infrastructure PR gate and independent watchdog use the same tested
`check-health-run.py` policy. Skipped runs are ignored; the latest non-skipped
completed run must succeed and be fresh. Running checks cannot replace a
completed failure. Only scheduled, manual, or post-validation runs on main
qualify as evidence.

## One-node maintenance rehearsal

```shell
python3 scripts/node-maintenance-drill.py metal1
python3 scripts/node-maintenance-drill.py metal1 --execute --require-backup-load
```

The default is read-only preflight. Execution requires every node Ready without
pressure, no existing cordons, two surviving control-plane members, a passing
smoke test, and aggregate capacity after loss of the target. It cordons and drains
one node, respects disruption budgets, verifies service recovery while cordoned,
and always attempts to uncordon afterward. The backup-load option requires running
VolSync movers both before evacuation and at verification. It does not trigger
extra backups. The final record reports elapsed recovery time and mover counts.

This is a graceful drain rehearsal, not proof of recovery after power loss.
It exercises real scheduling and volume reattachment rather than predicting them
from aggregate requests. Use `metal/rolling-node-maintenance.sh` for physical disk
work that also requires Longhorn replica evacuation. A hard-failure exercise
still requires a separate, one-node physical shutdown and recovery observation.
