"""Read-only SSH health checks independent of Kubernetes and its storage."""
import argparse
import concurrent.futures
import datetime
import hashlib
import json
import logging
import logging.handlers
import os
from pathlib import Path
import subprocess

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


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("hosts", nargs="+", help="metalN=address")
    parser.add_argument("--state", type=Path, required=True)
    parser.add_argument("--notify", action="store_true")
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
    tmp = state.with_suffix(".tmp")
    tmp.write_text(json.dumps(old))
    tmp.replace(state)
    if changes and args.notify:
        subprocess.run(["osascript", "-e", "on run argv", "-e",
                        'display notification (item 1 of argv) with title "Freshlab"',
                        "-e", "end run", " / ".join(changes)], check=True)


if __name__ == "__main__":
    main()
