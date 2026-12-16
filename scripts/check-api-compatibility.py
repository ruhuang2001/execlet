"""Compare a release and the local build, preserving evidence and negative controls."""

import argparse
import json
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SDK = ROOT / "sandbox-ts"
TOOLS = ROOT / ".tools/bin"
LEGACY = "92d22400f12aa4d73a172866942d41cb8d9ebd8b"
REVIEW = "7448b9c47c6b41148ebe6260c7368b4c0c4c91df"


def run(*args, cwd=ROOT, log=None, expect_failure=False):
    proc = subprocess.run(args, cwd=cwd, text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if log:
        log.write_text(proc.stdout + (proc.stderr if expect_failure else ""), encoding="utf-8")
        if proc.stderr and not expect_failure:
            log.with_suffix(".stderr.log").write_text(proc.stderr, encoding="utf-8")
    if proc.returncode != int(expect_failure):
        raise RuntimeError(
            f"{args!r} exited {proc.returncode}\n{proc.stdout[-1500:]}\n{proc.stderr[-1500:]}"
        )
    return proc.stdout.strip()


def revision(ref):
    return run("git", "rev-parse", "--verify", "--end-of-options", ref + "^{commit}")


def choose_baseline(requested):
    if requested:
        return requested, revision(requested)
    if run("git", "rev-parse", "--is-shallow-repository") == "true":
        raise RuntimeError(
            "Release history is shallow. Fetch tags and full history or supply API_BASELINE."
        )
    tags = run("git", "tag", "--merged", "HEAD", "--sort=-version:refname").splitlines()
    head = revision("HEAD")
    for tag in tags:
        if re.fullmatch(r"v\d+\.\d+\.\d+", tag):
            commit = revision(tag)
            if commit != head:
                return tag, commit
    legacy_object = subprocess.run(
        ["git", "cat-file", "--batch-check"],
        cwd=ROOT,
        input=LEGACY + "\n",
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    if legacy_object.returncode != 0:
        raise RuntimeError(
            f"Cannot inspect legacy API baseline {LEGACY}: {legacy_object.stderr.strip()}"
        )
    legacy_entry = legacy_object.stdout.strip().split()
    if legacy_entry == [LEGACY, "missing"]:
        has_legacy = False
    elif (
        len(legacy_entry) == 3
        and legacy_entry[:2] == [LEGACY, "commit"]
        and legacy_entry[2].isdigit()
    ):
        has_legacy = True
    else:
        raise RuntimeError(
            f"Unexpected response while inspecting legacy API baseline: {legacy_entry!r}"
        )
    if has_legacy:
        ancestry = subprocess.run(
            ["git", "merge-base", "--is-ancestor", LEGACY, "HEAD"],
            cwd=ROOT,
            text=True,
            stderr=subprocess.PIPE,
        )
        if ancestry.returncode > 1:
            raise RuntimeError(
                f"Cannot check legacy API baseline ancestry: {ancestry.stderr.strip()}"
            )
        has_legacy = ancestry.returncode == 0
    if not has_legacy:
        if run("git", "remote"):
            raise RuntimeError(
                "Expected release tags are missing. Fetch the release tags before comparing."
            )
        return "initial", head
    if run("git", "remote"):
        raise RuntimeError(
            "No local release history. Fetch the release tags or supply API_BASELINE."
        )
    return "initial", LEGACY


def reviewed_openapi(issue, commit):
    if commit not in {LEGACY, REVIEW}:
        return False
    text = issue["text"]
    if issue["id"] == "response-property-enum-value-added" and commit == LEGACY:
        return bool(
            re.fullmatch(
                r"added the new `volume_(in_use|read_only|quota_exceeded)` enum value to the "
                r"`code` response property for the response status `\d{3}`",
                text,
            )
        )
    if issue["id"] != "request-property-max-set":
        return False
    fields = {
        ("POST", "/v1/sandboxes"): ("timeout_seconds", "idle_timeout_seconds"),
        ("PATCH", "/v1/sandboxes/{sandbox_id}"): ("timeout_seconds", "extend_seconds"),
    }
    if commit == LEGACY:
        fields["POST", "/v1/sandboxes/{sandbox_id}/executions"] = ("timeout_seconds",)
    return any(
        text == f"the `{field}` request property's max was set to `9223372036.00`"
        for field in fields.get((issue.get("operation"), issue.get("path")), ())
    )


def openapi(old, commit, out, temp):
    def diff(before, after, name):
        issues = json.loads(
            run(TOOLS / "oasdiff", "breaking", before, after, "--format", "json", log=out / name)
        )
        if not isinstance(issues, list):
            raise ValueError("Invalid oasdiff report")
        return issues

    current = ROOT / "api/openapi.yaml"
    issues = diff(old / "api/openapi.yaml", current, "openapi.json")
    unexpected = [row for row in issues if not reviewed_openapi(row, commit)]
    if unexpected:
        raise ValueError(f"Unreviewed OpenAPI differences ({len(unexpected)}): {unexpected[0]}")
    narrowed = temp / "narrowed.yaml"
    narrowed.write_text(current.read_text().replace("maximum: 9223372036", "maximum: 20"))
    controls = diff(current, narrowed, "openapi-control.json")
    if not any(
        "timeout_seconds" in row["text"]
        and "max" in row["id"]
        and not reviewed_openapi(row, commit)
        for row in controls
    ):
        raise ValueError("oasdiff missed a narrowed timeout")
    return len(issues)


def go_api(old, commit, out, temp):
    tool = TOOLS / "apidiff"

    def export(root, package, name):
        path = temp / name
        module = run("go", "list", "-m", cwd=root)
        run(tool, "-w", path, module + "/" + package, cwd=root)
        if not path.stat().st_size:
            raise ValueError("Missing Go export data")
        return path

    for pkg in ("api", "sandbox-go"):
        before = export(old, pkg, pkg + ".before")
        after = export(ROOT, pkg, pkg + ".after")
        findings = run(tool, "-incompatible", before, after, log=out / (pkg + ".txt"))
        if commit == LEGACY and pkg == "sandbox-go":
            findings = "\n".join(
                line
                for line in findings.splitlines()
                if line != "- Sandbox: old is comparable, new is not"
            )
        if findings:
            raise ValueError(f"Go API changes in {pkg}\n{findings}")
    fixture = temp / "fixture"
    (fixture / "api").mkdir(parents=True)
    (fixture / "go.mod").write_text("module fixture.invalid/contract\n\ngo 1.27\n")
    source = fixture / "api/api.go"
    source.write_text("package api\ntype Request struct { TimeoutSeconds int }\n")
    before = export(fixture, "api", "old.control")
    source.write_text("package api\ntype Request struct{}\n")
    after = export(fixture, "api", "new.control")
    if "Request.TimeoutSeconds: removed" not in run(
        tool, "-incompatible", before, after, log=out / "go-control.txt"
    ):
        raise ValueError("apidiff missed a removed field")


def python_api(old, out, temp):
    check = [sys.executable, ROOT / "scripts/check-sdk-python-api.py"]
    examples = temp / "examples"
    examples.mkdir()
    run(*check, "--baseline", old, "--examples", examples, log=out / "python.txt")
    run(ROOT / ".venv/quality/bin/pyright", "-p", examples, log=out / "python-examples.txt")
    copy = temp / "candidate"
    package = copy / "sandbox-python/src/execlet"
    shutil.copytree(
        ROOT / "sandbox-python/src/execlet", package, ignore=shutil.ignore_patterns("__pycache__")
    )
    model = package / "_models.py"
    model.write_text(
        model.read_text().replace("timeout_seconds: int | None", "timeout_seconds: int")
    )
    log = out / "python-control.txt"
    run(*check, "--baseline", ROOT, "--candidate", copy, log=log, expect_failure=True)
    if "changed or removed field timeout_seconds" not in log.read_text():
        raise ValueError("Python checker missed a narrowed request field")


def typescript(old, out, temp):
    baseline = old / "sandbox-ts"
    for config in SDK.glob("api-extractor*.json"):
        shutil.copy(config, baseline)
    tools = SDK / "node_modules/.bin"
    run(tools / "tsc", "--project", "tsconfig.json", "--emitDeclarationOnly", cwd=baseline)
    (baseline / "etc").mkdir(exist_ok=True)
    checker = SDK / "checks/api-report.mjs"
    for name, config in (
        ("execlet", "api-extractor.json"),
        ("execlet-e2b", "api-extractor.e2b.json"),
    ):
        run(
            tools / "api-extractor",
            "run",
            "--local",
            "--config",
            config,
            cwd=baseline,
            log=out / f"{name}.extractor.log",
        )
        before = out / f"{name}.before.md"
        after = out / f"{name}.after.md"
        shutil.copy(baseline / f"etc/{name}.api.md", before)
        shutil.copy(SDK / f"etc/{name}.api.md", after)
        run("node", checker, before, after, log=out / f"{name}.txt")
    original = out / "execlet.after.md"
    narrowed = temp / "narrowed.md"
    narrowed.write_text(
        original.read_text().replace(
            "getSandbox(sandboxID: string,", "getSandbox(sandboxID: 'single',"
        )
    )
    log = out / "typescript-control.txt"
    run("node", checker, original, narrowed, expect_failure=True, log=log)
    if "changed Client.getSandbox" not in log.read_text():
        raise ValueError("TypeScript checker missed a narrowed SDK parameter")
    original = out / "execlet-e2b.after.md"
    overloaded = temp / "overloaded.md"
    wait = "wait(): Promise<CommandResult>;"
    overloaded.write_text(
        original.read_text().replace(
            wait, wait + "\n    wait(options: { raw: true }): Promise<Uint8Array>;", 1
        )
    )
    log = out / "typescript-overload-control.txt"
    run("node", checker, original, overloaded, expect_failure=True, log=log)
    if "Added required interface signature CommandHandle.wait" not in log.read_text():
        raise ValueError("TypeScript checker missed a required overload")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", default="")
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    out = args.out.resolve()
    out.mkdir(parents=True, exist_ok=True)
    summary = {"passed": False, "stage": "baseline", "requested": args.baseline or "latest"}
    report = out / "baseline.json"
    report.write_text(json.dumps(summary, indent=2) + "\n")
    try:
        tag, commit = choose_baseline(args.baseline)
        summary.update(baseline=tag, commit=commit, source=revision("HEAD"))
        print(f"Comparing against {tag} ({commit})", flush=True)
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            old = temp / "release"
            old.mkdir()
            archive = temp / "sources.tar"
            run(
                "git",
                "archive",
                "-o",
                archive,
                commit,
                "go.mod",
                "go.sum",
                "api",
                "sandbox-go",
                "internal",
                "sandbox-python",
                "sandbox-ts",
            )
            run("tar", "-xf", archive, "-C", old)
            summary["stage"] = "openapi"
            summary["reviewed_openapi_differences"] = openapi(old, commit, out, temp)
            summary["stage"] = "go"
            go_api(old, commit, out, temp)
            summary["stage"] = "python"
            python_api(old, out, temp)
            summary["stage"] = "typescript"
            typescript(old, out, temp)
        summary.update(passed=True, stage="initial" if tag == "initial" else "compared")
    except Exception as exc:
        summary["error"] = str(exc)
        raise
    finally:
        report.write_text(json.dumps(summary, indent=2) + "\n")
    print(f"Verified OpenAPI, Go, Python and both TypeScript entry points. Evidence in {out}")


if __name__ == "__main__":
    main()
