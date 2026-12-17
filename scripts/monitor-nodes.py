"""Read-only SSH health checks independent of Kubernetes and its storage."""
import argparse
import concurrent.futures
import datetime
import hashlib
import http.client
import json
import logging
import logging.handlers
import os
from pathlib import Path
import subprocess
import urllib.request

PROBE = r"""
set -eu
hostname -s
cat /proc/sys/kernel/random/boot_id
lsblk -rsnpo NAME,TYPE "$(findmnt -no SOURCE /)" | awk '$2=="disk"{print $1}'
"""


def sample(pair):
    name, address = pair
    ssh = ["ssh", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes",
           "-oConnectTimeout=5", "lab@" + address]
    try:
        result = subprocess.check_output(ssh + [PROBE], timeout=12, text=True)
        host, boot, disk = result.splitlines()
        if host != name or not disk.startswith("/dev/") or not disk[5:].isalnum():
            return {"error": "unexpected host or root device"}
        read = subprocess.run(ssh + ["sudo", "-n", "smartctl", "-j", "-n", "standby",
                                     "-a", disk], stdout=subprocess.PIPE, text=True, timeout=15)
        data = json.loads(read.stdout)
        nvme = data.get("nvme_smart_health_information_log", {})
        attrs = data.get("ata_smart_attributes", {}).get("table", [])
        unsafe = nvme.get("unsafe_shutdowns")
        for attr in attrs:
            if attr["name"] == "Power_Off_Retract_Count":
                unsafe = attr["raw"]["value"]
        return dict(boot=boot, drive=hashlib.sha256(data["serial_number"].encode()).hexdigest(),
                    model=data["model_name"], firmware=data["firmware_version"],
                    temp=data["temperature"]["current"], healthy=data["smart_status"]["passed"],
                    errors=nvme.get("media_errors"), warning=nvme.get("critical_warning"),
                    unsafe=unsafe, read_error=bool(read.returncode & 7))
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError):
        return {"error": "SSH or SMART unavailable"}


def issues(now, last):
    if "error" in now:
        return [now["error"]]
    flags = []
    if now["read_error"] or not now["healthy"] or now["errors"] or now["warning"]:
        flags.append("SMART warning")
    if now["temp"] > 65:
        flags.append("hot disk")
    if last and now["boot"] != last["boot"]:
        flags.append("reboot")
    if now["unsafe"] is None:
        flags.append("shutdown counter unavailable")
    elif last and now["drive"] == last["drive"] and last["unsafe"] is not None:
        if now["unsafe"] > last["unsafe"]:
            flags.append("unsafe shutdown count increased")
    return flags


API = "https://api.github.com/repos/{repo}/actions/workflows/{workflow}/runs"
# name: (workflow file, window in seconds, which timestamp must fall in it)
FRESHNESS = {
    "github watchdog": ("cluster-watchdog.yml", 45 * 60, "completed"),
    "github smoke": ("cluster-smoke.yml", 2 * 3600, "created"),
}
MAX_BODY = 1_000_000


def fetch_runs(repo, workflow):
    """Unauthenticated, bounded read of recent main-branch scheduled runs; None when unavailable."""
    url = API.format(repo=repo, workflow=workflow) + "?branch=main&event=schedule&per_page=30"
    request = urllib.request.Request(url, headers={
        "Accept": "application/vnd.github+json", "User-Agent": "freshlab-node-monitor"})
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            body = response.read(MAX_BODY + 1)
        if len(body) > MAX_BODY:
            return None
        runs = json.loads(body)["workflow_runs"]
        return runs if isinstance(runs, list) else None
    except (OSError, http.client.HTTPException, ValueError, KeyError, TypeError):
        return None


def parse_time(value):
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))


def freshness(runs, now, workflow, window, kind):
    """Flags for scheduler silence; an unreadable record list is a separate flag, never silence.

    Only main-branch schedule runs of the named workflow count. A completed red
    run proves the scheduler fired, so health failures are not silence; a
    cancelled run is not a completed attempt for the watchdog.
    """
    if runs is None:
        return ["GitHub Actions data unavailable"]
    for run in runs:
        try:
            if run["head_branch"] != "main" or run["event"] != "schedule":
                continue
            if not str(run.get("path", "")).endswith("/" + workflow):
                continue
            if kind == "completed":
                if run["status"] != "completed" or run["conclusion"] not in ("success", "failure"):
                    continue
                stamp = parse_time(run["updated_at"])
            else:
                stamp = parse_time(run["created_at"])
            if -300 <= (now - stamp).total_seconds() <= window:
                return []
        except (KeyError, TypeError, ValueError, AttributeError):
            continue
    return ["no scheduled run %s in %d minutes" % (
        "completed" if kind == "completed" else "created", window // 60)]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("hosts", nargs="+", help="metalN=address")
    parser.add_argument("--state", type=Path, required=True)
    parser.add_argument("--notify", action="store_true")
    parser.add_argument("--github-repo", metavar="OWNER/REPO",
                        help="also check public GitHub Actions schedule freshness (opt-in)")
    args = parser.parse_args()
    os.umask(0o077)
    args.state.mkdir(parents=True, exist_ok=True)
    state = args.state / "status.json"
    old = json.loads(state.read_text()) if state.exists() else {}
    log = logging.handlers.RotatingFileHandler(args.state / "history.log", maxBytes=4000000,
                                              backupCount=3)
    logging.basicConfig(handlers=[log], level=logging.INFO, format="%(message)s")
    hosts = dict(item.split("=", 1) for item in args.hosts)
    changes = []
    with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
        for name, row in zip(hosts, pool.map(sample, hosts.items())):
            prior = old.get(name, {})
            flags = issues(row, prior.get("last"))
            if flags != prior.get("flags", []):
                changes.append(name + " " + (", ".join(flags) or "checks normal"))
            timestamp = datetime.datetime.now(datetime.timezone.utc).isoformat()
            entry = dict(time=timestamp, node=name, sample=row, flags=flags)
            logging.info(json.dumps(entry))
            print(json.dumps(entry))
            old[name] = dict(entry, last=prior.get("last") if "error" in row else row)
    if args.github_repo:
        now = datetime.datetime.now(datetime.timezone.utc)
        for name, (workflow, window, kind) in FRESHNESS.items():
            prior = old.get(name, {})
            flags = freshness(fetch_runs(args.github_repo, workflow), now, workflow, window, kind)
            if flags != prior.get("flags", []):
                changes.append(name + " " + (", ".join(flags) or "checks normal"))
            entry = dict(time=now.isoformat(), node=name, flags=flags)
            logging.info(json.dumps(entry))
            print(json.dumps(entry))
            old[name] = entry
    tmp = state.with_suffix(".tmp")
    tmp.write_text(json.dumps(old))
    tmp.replace(state)
    if changes and args.notify:
        subprocess.run(["osascript", "-e", "on run argv", "-e",
                        'display notification (item 1 of argv) with title "Freshlab"',
                        "-e", "end run", " / ".join(changes)], check=True)


if __name__ == "__main__":
    main()
