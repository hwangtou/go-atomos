"""Collect attribution files for the modules in the staged Go executables."""
import json
from pathlib import Path
import re
import subprocess
import sys

NOTICE = re.compile(r"(?:licen[cs]e|notice|patents|copyright|authors|copying)(?:\.(?:txt|md|libyaml))?", re.I)


def linked_modules(info):
    modules = set()
    for line in info.splitlines():
        fields = line.split()
        if not fields:
            continue
        if fields[0] == "=>":
            raise ValueError("Replaced dependency requires a separate attribution review")
        if fields[0] != "dep":
            continue
        if len(fields) != 4 or not fields[3].startswith("h1:"):
            raise ValueError("Expected immutable module build information")
        name, version = fields[1:3]
        if any(part in ("", ".", "..") for part in name.split("/")) or "/" in version:
            raise ValueError("Invalid module identifier")
        modules.add(name + "@" + version)
    if not modules:
        raise ValueError("No linked dependencies found")
    return sorted(modules)


def add_notices(output, title, root, candidates):
    files = sorted(p for p in candidates if NOTICE.fullmatch(p.name) and p.is_file())
    if not any(p.parent == root and p.stem.lower() in ("license", "licence", "copying") for p in files):
        raise ValueError(f"Missing license for {title}")
    for file in files:
        if not file.resolve().is_relative_to(root.resolve()):
            raise ValueError(f"Attribution file escapes {title}")
        contents = file.read_bytes()
        if not contents.strip():
            raise ValueError(f"Empty attribution file for {title}")
        output.write(f"\n=== {title} / {file.relative_to(root)} ===\n\n".encode())
        output.write(contents)
        output.write(b"\n")


def collect(pkg):
    env = json.loads(subprocess.check_output(["go", "env", "-json", "GOMODCACHE", "GOROOT", "GOVERSION"]))
    info = (pkg / "BUILDINFO.txt").read_text()
    versions = {line.split()[-1] for line in info.splitlines() if line.startswith("bin/")}
    if versions != {env["GOVERSION"]}:
        raise ValueError("Use the same Go version to build the tools and collect notices")
    modules = linked_modules(info)
    goroot = Path(env["GOROOT"])
    with (pkg / "THIRD_PARTY_NOTICES.txt").open("xb") as out:
        out.write(b"Go runtime and third-party attribution files for the packaged tools\n")
        out.write(("\n".join(modules) + "\n").encode())
        add_notices(out, env["GOVERSION"], goroot,
                    [*goroot.iterdir(), *(goroot / "src/vendor").rglob("*")])
        for label in modules:
            # Go encodes upper-case characters as ! followed by lower case.
            escaped = re.sub("[A-Z]", lambda m: "!" + m[0].lower(), label)
            root = Path(env["GOMODCACHE"]) / escaped
            add_notices(out, label, root, root.rglob("*"))
    print(f"Collected Go and {len(modules)} module notice sets")


if __name__ == "__main__":
    collect(Path(sys.argv[1]))
