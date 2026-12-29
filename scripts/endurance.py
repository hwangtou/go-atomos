"""Run a single committed build and retain evidence, or verify an existing run."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
CASE = "TestRC2Endurance"
SAMPLE = re.compile(
    r"^elapsed=(?:(\d+)h)?(?:(\d+)m)?([\d.]+)(ms|µs|ns|s) calls=(\d+) "
    r"heap=(\d+) goroutines=(\d+) queued=(\d+) pending=(\d+)$", re.M)
SCALE = {"s": 1, "ms": .001, "µs": 1e-6, "ns": 1e-9}


def verify(log, status):
    start = re.findall(r"^start=(\S+) duration=24h0m0s short=false$", log, re.M)
    if status != 0 or len(start) != 1 or "short=true" in log or "--- FAIL:" in log:
        raise ValueError("Expected one successful full-length run")
    if not re.search(r"^--- PASS: TestRC2Endurance \(", log, re.M) or log.splitlines()[-1] != "PASS":
        raise ValueError("Missing successful test or process result")
    samples = SAMPLE.findall(log)
    if len(samples) < 1441:
        raise ValueError("Missing minute samples")
    last, count, bad = -1, 0, 0
    for index, (hours, minutes, sec, unit, *data) in enumerate(samples):
        elapsed = int(hours or 0)*3600 + int(minutes or 0)*60 + float(sec)*SCALE[unit]
        calls, heap, goroutines, queued, pending = map(int, data)
        if index == 0:
            base_heap, base_g = heap, goroutines
            if calls != 0 or elapsed > 5:
                raise ValueError("Missing initial sample")
        if elapsed <= last or calls < count or elapsed-last > 90:
            raise ValueError("Interrupted or non-monotonic sample stream")
        last, count = elapsed, calls
        bad = bad+1 if (queued or pending or heap > base_heap+(64 << 20)
                        or goroutines > base_g+64) else 0
        if bad >= 3:
            raise ValueError("Persistent resource growth or unfinished work")
    if last < 86400 or count < 9*86400 or bad:
        raise ValueError("Incomplete duration, insufficient calls or dirty final sample")
    return dict(start=start[0], seconds=last, calls=count, samples=len(samples),
                heap=heap, goroutines=goroutines, queued=queued, pending=pending)


def save(path, data):
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(data, indent=2) + "\n")
    tmp.replace(path)


def command(*args):
    return subprocess.check_output(args, cwd=ROOT, text=True).strip()


def run(dest):
    dest = dest.resolve()
    if dest.is_relative_to(ROOT):
        raise ValueError("Store endurance evidence outside the checkout")
    if command("git", "status", "--porcelain"):
        raise ValueError("Expected a clean committed checkout")
    dest.mkdir(parents=True, exist_ok=False)
    meta = dict(commit=command("git", "rev-parse", "HEAD"), go=command("go", "version"))
    save(dest/"run.json", dict(meta, state="building"))
    with tempfile.TemporaryDirectory() as work:
        binary = Path(work)/"endurance"
        subprocess.run(["go", "test", "-mod=readonly", "-tags", "integration release rc2",
                        "-c", "-o", binary, "."], cwd=ROOT, check=True)
        if command("git", "rev-parse", "HEAD") != meta["commit"] or command("git", "status", "--porcelain"):
            raise ValueError("Build changed during compilation")
        meta["binary_sha256"] = hashlib.sha256(binary.read_bytes()).hexdigest()
        save(dest/"run.json", dict(meta, state="started"))
        log = dest/"endurance.log"
        print("Writing", log, flush=True)
        with log.open("x") as output:
            result = subprocess.run([binary, "-test.run", "^"+CASE+"$", "-test.v",
                                     "-test.timeout=25h", "-test.count=1"], cwd=ROOT,
                                    stdout=output, stderr=subprocess.STDOUT)
        (dest/"endurance.exit").write_text(str(result.returncode)+"\n")
        meta["log_sha256"] = hashlib.sha256(log.read_bytes()).hexdigest()
        try:
            summary = verify(log.read_text(), result.returncode)
        except ValueError as err:
            save(dest/"run.json", dict(meta, state="failed", error=str(err)))
            raise
        save(dest/"run.json", dict(meta, state="passed", **summary))
        print(json.dumps(summary))


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser()
    parser.add_argument("path", type=Path, help="new evidence directory, or existing .log with --verify")
    parser.add_argument("--verify", action="store_true")
    args = parser.parse_args()
    if args.verify:
        print(json.dumps(verify(args.path.read_text(), int(args.path.with_suffix(".exit").read_text()))))
    else:
        run(args.path)
