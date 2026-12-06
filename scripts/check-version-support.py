#!/usr/bin/env python3
"""Compare the Go and Terraform versions this repository targets with the
releases that are still supported upstream, according to endoflife.date.

Checks:
  - Go: the `go` directive in go.mod (the minimum Go version) is not end of life.
  - Go: the `toolchain` directive in go.mod (the version CI and releases build
    with) is the latest patch release of its minor version.
  - Terraform: every version in the acceptance test matrix in
    .github/workflows/test.yml is supported, and every supported version is tested.

Prints a Markdown report of what needs updating to stdout and exits 10 if
anything needs updating, 0 if everything is current. Other non-zero exit codes
mean the check itself failed. Uses only the standard library.
"""

import json
import re
import sys
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
API = "https://endoflife.date/api/v1/products/{}"


def releases(product):
    """Return {"1.26": {"eol": bool, "latest": "1.26.11"}, ...} for a product."""
    req = urllib.request.Request(
        API.format(product), headers={"User-Agent": "version-support-check"}
    )
    with urllib.request.urlopen(req, timeout=30) as resp:
        data = json.load(resp)
    return {
        r["name"]: {"eol": r["isEol"], "latest": r["latest"]["name"]}
        for r in data["result"]["releases"]
    }


def minor(version):
    return ".".join(version.split(".")[:2])


def version_key(version):
    return tuple(int(p) for p in version.split("."))


def supported(rels):
    return sorted((v for v, r in rels.items() if not r["eol"]), key=version_key)


def check_go(rels):
    problems = []
    gomod = (ROOT / "go.mod").read_text()

    go = re.search(r"^go (\S+)$", gomod, re.M).group(1)
    if rels.get(minor(go), {"eol": True})["eol"]:
        problems.append(
            f"The `go` directive in `go.mod` is `{go}`, and Go {minor(go)} is end of life. "
            f"Raise it to a supported version: {', '.join(supported(rels))}."
        )

    toolchain = re.search(r"^toolchain go(\S+)$", gomod, re.M)
    if toolchain:
        tc = toolchain.group(1)
        rel = rels.get(minor(tc))
        if rel is None or rel["eol"]:
            problems.append(
                f"The `toolchain` directive in `go.mod` is `go{tc}`, and Go {minor(tc)} is end of life."
            )
        elif version_key(rel["latest"]) > version_key(tc):
            problems.append(
                f"The `toolchain` directive in `go.mod` is `go{tc}`, but Go {rel['latest']} is out. "
                f"Update it to `toolchain go{rel['latest']}` so CI and releases build with the latest patch release."
            )
    return problems


def check_terraform(rels):
    problems = []
    workflow = (ROOT / ".github/workflows/test.yml").read_text()
    tested = sorted(
        set(re.findall(r'^\s*-\s*terraform:\s*"(\d+\.\d+)\.\*"', workflow, re.M)),
        key=version_key,
    )
    if not tested:
        return ["Could not find the Terraform versions in the test matrix of `.github/workflows/test.yml`."]

    sup = supported(rels)
    eol = [v for v in tested if rels.get(v, {"eol": True})["eol"]]
    missing = [v for v in sup if v not in tested]
    if eol:
        problems.append(
            f"The acceptance test matrix in `.github/workflows/test.yml` runs Terraform "
            f"{', '.join(eol)}, which is end of life. Remove it and reuse its test domain and contacts."
        )
    if missing:
        problems.append(
            f"Terraform {', '.join(missing)} is supported but not in the acceptance test matrix in "
            f"`.github/workflows/test.yml`. Add it (each entry needs its own test domain and contacts)."
        )
    if eol or missing:
        problems.append(
            f"If the oldest tested version changes, decide whether to update `required_version` "
            f"in `example/main.tf` and `docs/index.md`."
        )
    return problems


def main():
    go_rels = releases("go")
    tf_rels = releases("terraform")
    go_problems = check_go(go_rels)
    tf_problems = check_terraform(tf_rels)
    if not go_problems and not tf_problems:
        print("Go and Terraform versions are current.", file=sys.stderr)
        return 0

    lines = [
        "The weekly version support check found versions to update.",
        "",
        "Supported upstream (source: [endoflife.date/go](https://endoflife.date/go), "
        "[endoflife.date/terraform](https://endoflife.date/terraform)):",
        "",
        "- Go: " + ", ".join(f"{v} (latest {go_rels[v]['latest']})" for v in reversed(supported(go_rels))),
        "- Terraform: " + ", ".join(f"{v} (latest {tf_rels[v]['latest']})" for v in reversed(supported(tf_rels))),
    ]
    for title, problems in (("Go", go_problems), ("Terraform", tf_problems)):
        if problems:
            lines += ["", f"## {title}", ""] + [f"- [ ] {p}" for p in problems]
    lines += [
        "",
        "Opened by the `Version support` workflow (`.github/workflows/version-support.yml`). "
        "It does not open another issue while this one is open, so close it once these are "
        "handled; the next run reports anything still out of date.",
    ]
    print("\n".join(lines))
    return 10


if __name__ == "__main__":
    sys.exit(main())
