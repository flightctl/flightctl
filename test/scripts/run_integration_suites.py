#!/usr/bin/env python3
"""Run integration Go test packages as bounded concurrent Ginkgo invocations."""

from __future__ import annotations

import argparse
import concurrent.futures
import json
import os
import signal
import subprocess
import sys
import tempfile
import threading
import time
import xml.etree.ElementTree as ET
from pathlib import Path


_active_processes = set()
_active_processes_lock = threading.Lock()


def register_process(process):
    with _active_processes_lock:
        _active_processes.add(process)


def unregister_process(process):
    with _active_processes_lock:
        _active_processes.discard(process)


def stop_active_processes():
    with _active_processes_lock:
        processes = list(_active_processes)
    for process in processes:
        if process.poll() is not None:
            continue
        try:
            os.killpg(process.pid, signal.SIGTERM)
        except (ProcessLookupError, PermissionError):
            pass


DEFAULT_SUITE_SECONDS = {
    "test/integration/store": 52,
    "test/integration/agent": 44,
    "test/integration/service": 39,
    "test/integration/tasks/vmrender": 23,
    "test/integration/alerts": 20,
    "test/integration/tasks": 13,
    "test/integration/imagebuilder_worker": 10,
    "test/integration/imagebuilder_store": 9,
    "test/integration/rollout/device_selection": 8,
    "test/integration/delta_worker": 8,
    "test/integration/restore": 8,
    "test/integration/periodic_checker": 6,
    "test/integration": 6,
    "test/integration/backup": 5,
    "test/integration/rollout/disruption_budget": 4,
    "test/integration/kvstore": 3,
    "test/integration/auth": 2,
    "test/integration/telemetry_gateway": 2,
    "test/integration/validation": 1,
    "test/integration/versioning": 1,
}


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ginkgo", required=True, help="Path to the installed Ginkgo executable")
    parser.add_argument("--suite-procs", required=True, type=int, help="Maximum concurrent Go test packages")
    parser.add_argument("--procs", required=True, type=int, help="Ginkgo spec workers in each package")
    parser.add_argument(
        "--compilers",
        required=True,
        type=int,
        help="Ginkgo compiler workers in multi-package or precompile mode",
    )
    parser.add_argument(
        "--build-procs", required=True, type=int, help="Go build jobs per test package compilation; 0 uses the Go default"
    )
    parser.add_argument(
        "--precompile",
        action="store_true",
        help="Build all test binaries with one bounded Ginkgo build before running suites",
    )
    parser.add_argument("--timeout", required=True, help="Ginkgo suite timeout")
    parser.add_argument("--output-dir", required=True, type=Path)
    parser.add_argument("--junit-report", required=True)
    parser.add_argument("--json-report", required=True)
    parser.add_argument("--race", required=True, type=int, choices=(0, 1))
    parser.add_argument("--repeat-count", type=int, default=1)
    parser.add_argument("--focus", action="append", default=[])
    parser.add_argument("--verbose", action="store_true")
    parser.add_argument("packages", nargs="+", help="Go package patterns accepted by go list")
    return parser.parse_args()


def discover_packages(patterns: list[str], cwd: Path) -> list[Path]:
    command = [
        "go",
        "list",
        "-f",
        "{{if or .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}",
        *patterns,
    ]
    result = subprocess.run(command, cwd=cwd, check=True, capture_output=True, text=True)
    packages = sorted({Path(line).resolve() for line in result.stdout.splitlines() if line.strip()})
    if not packages:
        raise RuntimeError(f"no Go test packages found for: {' '.join(patterns)}")
    return packages


def read_previous_timings(path: Path) -> dict[Path, float]:
    if not path.is_file():
        return {}
    try:
        report = json.loads(path.read_text())
    except (OSError, json.JSONDecodeError):
        return {}
    suites = report if isinstance(report, list) else [report]
    timings: dict[Path, float] = {}
    for suite in suites:
        if not isinstance(suite, dict) or not suite.get("SuitePath"):
            continue
        try:
            timings[Path(suite["SuitePath"]).resolve()] = float(suite.get("RunTime", 0)) / 1e9
        except (TypeError, ValueError):
            continue
    return timings


def order_packages(packages: list[Path], root: Path, history: dict[Path, float]) -> list[Path]:
    def estimated_duration(package: Path) -> float:
        if package in history:
            return history[package]
        try:
            relative = package.relative_to(root).as_posix()
        except ValueError:
            return 0
        return DEFAULT_SUITE_SECONDS.get(relative, 0)

    return sorted(packages, key=lambda package: (-estimated_duration(package), str(package)))


def suite_name(package: Path, root: Path) -> str:
    try:
        return package.relative_to(root).as_posix()
    except ValueError:
        return package.name


def write_go_test_reports(package, root, output_dir, output, returncode, duration, args):
    converted = subprocess.run(
        ["go", "tool", "test2json", "-t"],
        input=output,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        cwd=root,
        check=True,
    )
    events = [json.loads(line) for line in converted.stdout.decode("utf-8", errors="replace").splitlines() if line.strip()]
    tests = {}
    order = []
    suite_start = None
    suite_end = None
    for event in events:
        timestamp = event.get("Time")
        if timestamp:
            suite_start = suite_start or timestamp
            suite_end = timestamp
        name = event.get("Test")
        action = event.get("Action")
        if action == "run" and name:
            order.append(name)
            tests[name] = {"state": "pending", "elapsed": 0.0, "start": timestamp, "end": timestamp, "output": []}
        elif name in tests:
            if action == "output":
                tests[name]["output"].append(event.get("Output", ""))
            elif action in ("pass", "fail", "skip"):
                tests[name].update(
                    state={"pass": "passed", "fail": "failed", "skip": "skipped"}[action],
                    elapsed=float(event.get("Elapsed", 0)),
                    end=timestamp,
                )

    spec_reports = []
    failures = 0
    skipped = 0
    for name in order:
        test = tests[name]
        state = test["state"]
        if state == "failed":
            failures += 1
        elif state == "skipped":
            skipped += 1
        spec = {
            "LeafNodeType": "It",
            "LeafNodeText": name,
            "State": state,
            "StartTime": test["start"],
            "EndTime": test["end"],
            "RunTime": int(test["elapsed"] * 1e9),
            "CapturedOutput": "".join(test["output"]),
        }
        if state == "failed":
            spec["Failure"] = {"Message": "".join(test["output"])[-4000:]}
        spec_reports.append(spec)

    suite = {
        "SuitePath": str(package),
        "SuiteDescription": suite_name(package, root),
        "SuiteLabels": [],
        "SuiteSucceeded": returncode == 0,
        "PreRunStats": {"TotalSpecs": len(order), "SpecsThatWillRun": len(order)},
        "StartTime": suite_start,
        "EndTime": suite_end,
        "RunTime": int(duration * 1e9),
        "SuiteConfig": {},
        "SpecReports": spec_reports,
    }
    json_path = output_dir / args.json_report
    json_path.parent.mkdir(parents=True, exist_ok=True)
    json_path.write_text(json.dumps([suite], indent=2) + "\n")

    junit_path = output_dir / args.junit_report
    junit_path.parent.mkdir(parents=True, exist_ok=True)
    testsuite = ET.Element(
        "testsuite",
        name=suite["SuiteDescription"],
        tests=str(len(order)),
        failures=str(failures),
        errors="0",
        skipped=str(skipped),
        time=f"{duration:.6f}",
    )
    for name in order:
        test = tests[name]
        testcase = ET.SubElement(
            testsuite,
            "testcase",
            name=name,
            classname=suite["SuiteDescription"],
            time=f"{test['elapsed']:.6f}",
        )
        if test["state"] == "skipped":
            ET.SubElement(testcase, "skipped")
        elif test["state"] != "passed":
            failure = ET.SubElement(testcase, "failure", message=f"test {test['state']}")
            failure.text = "".join(test["output"])[-4000:]
    ET.ElementTree(testsuite).write(junit_path, encoding="utf-8", xml_declaration=True)


def run_package(
    index: int,
    package: Path,
    root: Path,
    temp_root: Path,
    args: argparse.Namespace,
    precompiled_binaries: dict[Path, Path] | None = None,
) -> tuple[Path, int, Path, Path, float]:
    name = suite_name(package, root)
    output_dir = temp_root / f"{index:03d}"
    output_dir.mkdir(parents=True)
    log_path = output_dir / "run.log"
    is_precompiled_go_test = precompiled_binaries is not None and package == root / "test/integration"
    if is_precompiled_go_test:
        command = [str(precompiled_binaries[package]), f"-test.timeout={args.timeout}", "-test.v"]
    elif precompiled_binaries is not None:
        command = [
            str(precompiled_binaries[package]),
            f"-test.timeout={args.timeout}",
            f"--ginkgo.junit-report={output_dir / args.junit_report}",
            f"--ginkgo.json-report={output_dir / args.json_report}",
        ]
        if args.verbose:
            command.append("-test.v")
    else:
        command = [args.ginkgo, "run"]
        command.extend(
            [
                f"--procs={args.procs}",
                f"--timeout={args.timeout}",
                f"--output-dir={output_dir}",
                f"--junit-report={args.junit_report}",
                f"--json-report={args.json_report}",
                "--keep-going",
            ]
        )
        if args.race:
            command.append("--race")
        if args.verbose:
            command.append("--vv")
        command.extend(f"--focus={focus}" for focus in args.focus)
        if args.repeat_count > 1:
            command.append(f"--repeat={args.repeat_count - 1}")
        command.append(str(package))

    start = time.monotonic()
    build_env = os.environ.copy()
    if precompiled_binaries is None:
        existing_goflags = build_env.get("GOFLAGS", "").strip()
        if args.build_procs > 0:
            build_env["GOFLAGS"] = f"{existing_goflags} -p={args.build_procs}".strip()
    package_cwd = package if is_precompiled_go_test else root
    returncode = None
    with log_path.open("wb") as log_file:
        run_count = args.repeat_count if is_precompiled_go_test else 1
        for _ in range(run_count):
            process = subprocess.Popen(
                command,
                cwd=package_cwd,
                env=build_env,
                stdout=subprocess.PIPE if is_precompiled_go_test else log_file,
                stderr=subprocess.STDOUT,
                start_new_session=True,
            )
            register_process(process)
            try:
                if is_precompiled_go_test:
                    output, _ = process.communicate()
                    log_file.write(output)
                else:
                    process.wait()
            finally:
                unregister_process(process)
            returncode = process.returncode
            if returncode != 0:
                break
    assert returncode is not None
    duration = time.monotonic() - start
    if is_precompiled_go_test:
        write_go_test_reports(package, root, output_dir, output, returncode, duration, args)
    return package, returncode, log_path, output_dir, duration


def compile_packages(
    packages: list[Path], root: Path, args: argparse.Namespace, temporary_root: Path
) -> tuple[dict[Path, Path], dict[Path, set[Path]], float]:
    existing_binaries = {package: set(package.glob("*.test")) for package in packages}
    occupied = [str(path) for paths in existing_binaries.values() for path in paths]
    if occupied:
        raise RuntimeError("refusing to overwrite existing test binaries: " + ", ".join(occupied))

    try:
        command = [args.ginkgo, "build", f"--compilers={args.compilers}"]
        if args.race:
            command.append("--race")
        command.extend(str(package.relative_to(root)) for package in packages)

        build_env = os.environ.copy()
        existing_goflags = build_env.get("GOFLAGS", "").strip()
        if args.build_procs > 0:
            build_env["GOFLAGS"] = f"{existing_goflags} -p={args.build_procs}".strip()
        log_path = temporary_root / "precompile.log"
        start = time.monotonic()
        with log_path.open("wb") as log_file:
            completed = subprocess.run(command, cwd=root, env=build_env, stdout=log_file, stderr=subprocess.STDOUT)
        compile_seconds = time.monotonic() - start

        if completed.returncode != 0:
            lines = log_path.read_text(errors="replace").splitlines()
            print("\n--- precompile output ---", file=sys.stderr)
            print("\n".join(lines[-120:]), file=sys.stderr)
            raise RuntimeError(f"Ginkgo precompile failed (exit {completed.returncode})")

        binaries: dict[Path, Path] = {}
        problems = []
        for package in packages:
            created = set(package.glob("*.test")) - existing_binaries[package]
            if len(created) != 1:
                problems.append(f"{package}: expected one test binary, found {len(created)}")
                continue
            binaries[package] = created.pop()

        if problems:
            raise RuntimeError("Ginkgo precompile did not create the expected binaries: " + "; ".join(problems))

        return binaries, existing_binaries, compile_seconds
    except BaseException:
        remove_precompiled_binaries(packages, existing_binaries)
        raise


def remove_precompiled_binaries(packages: list[Path], existing_binaries: dict[Path, set[Path]]) -> None:
    for package in packages:
        for path in set(package.glob("*.test")) - existing_binaries[package]:
            path.unlink(missing_ok=True)


def require_reports(report_paths: list[Path]) -> None:
    missing = [str(path) for path in report_paths if not path.is_file()]
    if missing:
        raise RuntimeError("missing test reports: " + ", ".join(missing))


def merge_json_reports(report_paths: list[Path], destination: Path) -> None:
    require_reports(report_paths)
    reports = []
    for path in report_paths:
        value = json.loads(path.read_text())
        reports.extend(value if isinstance(value, list) else [value])
    destination.write_text(json.dumps(reports, indent=2) + "\n")


def merge_junit_reports(report_paths: list[Path], destination: Path) -> None:
    require_reports(report_paths)
    suites = []
    for path in report_paths:
        document = ET.parse(path).getroot()
        if document.tag == "testsuite":
            suites.append(document)
        elif document.tag == "testsuites":
            suites.extend(child for child in document if child.tag == "testsuite")

    root = ET.Element("testsuites")
    for key in ("tests", "disabled", "errors", "failures"):
        root.set(key, str(sum(int(suite.get(key, "0")) for suite in suites)))
    root.set("time", f"{sum(float(suite.get('time', '0')) for suite in suites):.6f}")
    root.extend(suites)
    ET.ElementTree(root).write(destination, encoding="utf-8", xml_declaration=True)


def main() -> int:
    args = parse_args()
    if args.suite_procs < 2:
        print("--suite-procs must be greater than 1 for the parallel runner", file=sys.stderr)
        return 2
    if min(args.procs, args.compilers, args.repeat_count) < 1 or args.build_procs < 0:
        print("--procs, --compilers, and --repeat-count must be positive; --build-procs cannot be negative", file=sys.stderr)
        return 2

    root = Path.cwd().resolve()
    report_dir = args.output_dir.resolve()
    report_dir.mkdir(parents=True, exist_ok=True)
    previous = read_previous_timings(report_dir / args.json_report)
    packages = order_packages(discover_packages(args.packages, root), root, previous)
    concurrent_suites = min(args.suite_procs, len(packages))
    start = time.monotonic()
    results = {}
    existing_binaries: dict[Path, set[Path]] = {}
    try:
        with tempfile.TemporaryDirectory(prefix=".integration-ginkgo-", dir=report_dir) as temporary:
            temp_root = Path(temporary)
            precompiled_binaries = None
            if args.precompile:
                precompiled_binaries, existing_binaries, compile_seconds = compile_packages(
                    packages, root, args, temp_root
                )
                build_limit = (
                    f" and Go -p={args.build_procs}"
                    if args.build_procs > 0
                    else " with Go's default package-build parallelism"
                )
                print(
                    f"Precompiled {len(packages)} packages in {compile_seconds:.1f}s "
                    f"with Ginkgo --compilers={args.compilers}{build_limit}",
                    flush=True,
                )

            print(
                f"Running {len(packages)} integration test packages with {concurrent_suites} concurrent suites, "
                f"{args.procs} Ginkgo workers per suite, race={args.race}",
                flush=True,
            )

            futures = {}
            executor = concurrent.futures.ThreadPoolExecutor(max_workers=concurrent_suites)
            try:
                for index, package in enumerate(packages):
                    future = executor.submit(
                        run_package,
                        index,
                        package,
                        root,
                        temp_root,
                        args,
                        precompiled_binaries,
                    )
                    futures[future] = package
                for future in concurrent.futures.as_completed(futures):
                    package, returncode, log_path, output_dir, package_time = future.result()
                    results[package] = (returncode, log_path, output_dir)
                    state = "passed" if returncode == 0 else f"failed (exit {returncode})"
                    print(f"{state}: {suite_name(package, root)} in {package_time:.1f}s", flush=True)
            finally:
                for future in futures:
                    future.cancel()
                stop_active_processes()
                executor.shutdown(wait=True)

            ordered_outputs = [results[package][2] for package in packages]
            failed = [package for package in packages if results[package][0] != 0]
            if failed:
                for package in failed:
                    _, log_path, _ = results[package]
                    lines = log_path.read_text(errors="replace").splitlines()
                    print(f"\n--- {suite_name(package, root)} output ---", file=sys.stderr)
                    print("\n".join(lines[-80:]), file=sys.stderr)

            report_paths = [path / args.json_report for path in ordered_outputs]
            merge_json_reports(report_paths, report_dir / args.json_report)
            merge_junit_reports([path / args.junit_report for path in ordered_outputs], report_dir / args.junit_report)

            if failed:
                print(f"{len(failed)} of {len(packages)} integration packages failed", file=sys.stderr)
                return 1

        print(f"All {len(packages)} integration packages passed in {time.monotonic() - start:.1f}s", flush=True)
        return 0
    except RuntimeError as error:
        print(str(error), file=sys.stderr)
        return 1
    finally:
        if existing_binaries:
            remove_precompiled_binaries(packages, existing_binaries)


if __name__ == "__main__":
    raise SystemExit(main())
