"""Run a single committed build and retain evidence, or verify an existing run."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import signal
import sys
import time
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


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def verify_file(log):
    exit_file = log.with_suffix(".exit")
    if not exit_file.exists():
        raise ValueError("Incomplete run: no recorded exit status")
    result = verify(log.read_text(), int(exit_file.read_text()))
    manifest = log.with_name("run.json")
    if manifest.exists():
        meta = json.loads(manifest.read_text())
        if meta.get("state") != "passed" or meta.get("log_sha256") != digest(log):
            raise ValueError("Missing final approval or mismatched log checksum")
        result["commit"] = meta["commit"]
    return result


def alive(pid):
    # kill(pid, 0) alone reports success for a defunct process.
    if sys.platform.startswith("linux"):
        try:
            state = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()[0]
            return state not in ("Z", "X")
        except FileNotFoundError:
            return False
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False


def status(dest):
    meta = json.loads((dest / "run.json").read_text())
    log = dest / "endurance.log"
    if meta["state"] == "passed":
        verify_file(log)
    elif meta["state"] in ("building", "started"):
        pid = meta.get("recorder_pid")
        if not pid or not alive(pid) or time.time() - meta.get("heartbeat", 0) > 90:
            return dict(meta, state="interrupted", error="Recorder missing or heartbeat stale")
        if meta["state"] == "started":
            if not alive(meta["test_pid"]) or time.time() - log.stat().st_mtime > 90:
                return dict(meta, state="interrupted", error="Test missing or log stale")
    return meta


def supervise(argv, source, dest, meta, testing):
    """Record the child result even when the recorder receives a stop signal."""
    log = dest / "endurance.log" if testing else dest / "build.log"
    with log.open("x") as output, subprocess.Popen(
            argv, cwd=source, stdout=output, stderr=subprocess.STDOUT) as proc:
        if testing:
            meta.update(state="started", test_pid=proc.pid)
        try:
            while True:
                now = time.time()
                if now - meta["heartbeat"] > 90:
                    raise ValueError("Recorder gap exceeded 90 seconds")
                meta.update(heartbeat=now)
                if testing:
                    if now - log.stat().st_mtime > 90:
                        raise ValueError("No endurance sample for 90 seconds")
                    lines = log.read_text().splitlines()
                    meta["latest"] = next((s for s in reversed(lines) if SAMPLE.fullmatch(s)), "")
                save(dest / "run.json", meta)
                try:
                    proc.wait(timeout=10)
                    break
                except subprocess.TimeoutExpired:
                    continue
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
            if testing:
                (dest / "endurance.exit").write_text(f"{proc.returncode}\n")
            meta["test_exit" if testing else "build_exit"] = proc.returncode
    return proc.returncode


def run(source, dest):
    def command(*args):
        return subprocess.check_output(args, cwd=source, text=True).strip()

    if dest.is_relative_to(source) or dest.is_relative_to(ROOT):
        raise ValueError("Store endurance evidence outside the checkout")
    if command("git", "status", "--porcelain"):
        raise ValueError("Expected a clean committed checkout")
    meta = dict(commit=command("git", "rev-parse", "HEAD"), go=command("go", "version"),
                recorder_pid=os.getpid(), recorder_sha256=digest(Path(__file__)),
                state="building", heartbeat=time.time())
    dest.mkdir(parents=True, exist_ok=False)
    save(dest / "run.json", meta)

    def stop(signum, frame):
        raise InterruptedError(f"Recorder received {signal.Signals(signum).name}")

    for sig in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
        signal.signal(sig, stop)
    try:
        with tempfile.TemporaryDirectory(dir=dest) as work:
            binary = Path(work) / "endurance"
            build = ["go", "test", "-mod=readonly", "-tags", "integration release rc2",
                     "-c", "-o", binary, "."]
            if supervise(build, source, dest, meta, False):
                raise ValueError("Compilation failed, see build.log")
            if command("git", "rev-parse", "HEAD") != meta["commit"] or command("git", "status", "--porcelain"):
                raise ValueError("Build changed during compilation")
            meta["binary_sha256"] = digest(binary)
            log = dest / "endurance.log"
            argv = [binary, "-test.run", "^"+CASE+"$", "-test.v", "-test.timeout=25h", "-test.count=1"]
            code = supervise(argv, source, dest, meta, True)
            result = verify(log.read_text(), code)
            meta.update(result, state="passed", log_sha256=digest(log))
    except (Exception, KeyboardInterrupt) as exc:
        meta.update(state="interrupted" if isinstance(exc, (InterruptedError, KeyboardInterrupt))
                    else "failed", error=str(exc))
        raise
    finally:
        meta.update(finished=time.time())
        save(dest / "run.json", meta)
    print(json.dumps(result))


def detach(source, dest):
    # The launcher can exit without taking the recorder or its stdio with it.
    if dest.exists() or dest.is_relative_to(source) or dest.is_relative_to(ROOT):
        raise ValueError("Use a fresh directory outside both checkouts")
    dest.parent.mkdir(parents=True, exist_ok=True)
    with dest.with_name(dest.name + ".launcher.log").open("x") as output:
        child = subprocess.Popen([sys.executable, "-B", str(Path(__file__).resolve()),
                                  "--source", source, dest], stdin=subprocess.DEVNULL,
                                 stdout=output, stderr=subprocess.STDOUT, start_new_session=True)
    for _ in range(100):
        if child.poll() is not None:
            raise ValueError("Recorder exited at launch, see launcher log")
        manifest = dest / "run.json"
        if manifest.exists() and json.loads(manifest.read_text())["recorder_pid"] == child.pid:
            print(f"Recorder {child.pid} started in a new session. Evidence in {dest}")
            return
        time.sleep(.1)
    raise ValueError(f"Recorder {child.pid} did not confirm startup. Inspect launcher log")


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser()
    parser.add_argument("path", type=Path, help="new evidence directory, or existing .log with --verify")
    parser.add_argument("--source", type=Path, default=ROOT, help="clean source checkout to test")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--verify", action="store_true")
    modes.add_argument("--detach", action="store_true")
    modes.add_argument("--status", action="store_true")
    args = parser.parse_args()
    try:
        if args.verify:
            print(json.dumps(verify_file(args.path)))
        elif args.status:
            report = status(args.path)
            print(json.dumps(report, indent=2))
            if report["state"] not in ("building", "started", "passed"):
                sys.exit(1)
        elif args.detach:
            detach(args.source.resolve(), args.path.resolve())
        else:
            run(args.source.resolve(), args.path.resolve())
    except (OSError, ValueError, subprocess.CalledProcessError) as exc:
        parser.exit(1, f"{exc}\n")
