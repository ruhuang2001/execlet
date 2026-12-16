"""Run the local Docker gates and record missing prerequisites separately."""

import argparse
import json
import os
import platform
import shutil
import subprocess
import sys
import time
from pathlib import Path


def docker_info():
    if not shutil.which("docker"):
        return {}, "Docker CLI is unavailable"
    try:
        info = subprocess.run(
            ["docker", "info", "--format", "{{json .}}"],
            capture_output=True,
            text=True,
            timeout=20,
            check=True,
        )
        return json.loads(info.stdout), ""
    except (subprocess.SubprocessError, ValueError) as exc:
        return {}, f"Docker Engine unavailable ({exc})"


def runtime_prerequisites(info):
    missing = []
    if platform.system() != "Linux" or os.geteuid() != 0:
        missing.append("root on the Linux Docker host")
    if str(info.get("CgroupVersion")) != "2":
        missing.append("cgroup v2")
    for runtime in ("runc", "runsc"):
        if runtime not in info.get("Runtimes", {}):
            missing.append(runtime)
    for tool in ("mkfs.ext4", "mount", "losetup"):
        if not shutil.which(tool):
            missing.append(tool)
    if not Path("/dev/loop-control").exists():
        missing.append("loop devices")
    return ", ".join(missing)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--make", default="make")
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    if not __debug__:
        parser.error("verification requires Python assertions")
    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=True)
    report = out / "verify.json"
    if report.exists():
        parser.error(f"use a fresh ARTIFACTS directory to preserve {report}")
    info, unavailable = docker_info()
    required = (
        "guest-test",
        "goleak-e2e",
        "verify-docker",
        "recovery-e2e",
        "feature-e2e",
        "verify-sdk",
    )
    images = {}
    if not unavailable:
        for image in ("python:3.12-alpine", "alpine:3.20", "alpine:3.21"):
            probe = subprocess.run(
                ["docker", "image", "inspect", "--format", "{{.Id}}", image],
                text=True,
                capture_output=True,
            )
            images[image] = probe.stdout.strip() if probe.returncode == 0 else None
    optional = {"runtime-e2e": runtime_prerequisites(info)}
    results = {}
    status = {
        "status": "running",
        "docker": info.get("ServerVersion"),
        "images": images,
        "suites": results,
    }

    def save():
        report.write_text(json.dumps(status, indent=2) + "\n")

    save()
    for target in (*required, *optional):
        reason = unavailable or optional.get(target)
        if target == "guest-test" and platform.system() == "Linux":
            reason = ""
        elif not reason:
            needed = {
                "guest-test": ["alpine:3.21"],
                "verify-docker": ["alpine:3.20", "alpine:3.21", "python:3.12-alpine"],
                "feature-e2e": ["alpine:3.21", "python:3.12-alpine"],
                "runtime-e2e": ["alpine:3.21", "python:3.12-alpine"],
            }.get(target, ["python:3.12-alpine"])
            missing = [image for image in needed if not images.get(image)]
            if missing:
                reason = f"local Docker images unavailable: {', '.join(missing)}"
        if reason:
            results[target] = {"status": "not_run", "reason": reason}
            print(f"{target} not_run ({reason})", flush=True)
        else:
            command = [args.make, target, f"ARTIFACTS={args.out}", f"PYTHON={sys.executable}"]
            log = out / (target + ".log")
            print(f"Running {target}, log at {log}", flush=True)
            started = time.monotonic()
            results[target] = {"command": command, "log": log.name, "status": "running"}
            save()
            try:
                with log.open("w") as output:
                    proc = subprocess.run(command, stdout=output, stderr=subprocess.STDOUT)
            except BaseException as exc:
                results[target].update(
                    seconds=round(time.monotonic() - started, 2),
                    status="failed",
                    error=f"{type(exc).__name__}: {exc}",
                )
                status["status"] = "failed"
                save()
                raise
            results[target].update(
                seconds=round(time.monotonic() - started, 2),
                exit_code=proc.returncode,
                status="failed" if proc.returncode else "passed",
            )
            if proc.returncode:
                print(log.read_text(errors="replace")[-1500:], file=sys.stderr)
        save()
    failed = [name for name, row in results.items() if row["status"] == "failed"]
    skipped = [name for name, row in results.items() if row["status"] == "not_run"]
    status["status"] = "failed" if failed else "partial" if skipped else "passed"
    save()
    print(f"{status['status']} — {report}")
    if failed or any(name in required for name in skipped):
        raise SystemExit(1)


if __name__ == "__main__":
    main()
