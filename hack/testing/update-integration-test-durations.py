#!/usr/bin/env python3
# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Refresh integration weights from comparable, successful public Prow builds."""

import argparse
from collections import defaultdict
from datetime import datetime, timedelta, timezone
from decimal import Decimal, InvalidOperation
from email.utils import parsedate_to_datetime
import json
from pathlib import Path, PurePosixPath
import re
import shlex
import statistics
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

ROOT = Path(__file__).resolve().parents[2]
PREFIX = "sigs.k8s.io/kueue/"
SUITES = "test/integration/singlecluster/"
GCS = "https://storage.googleapis.com/kubernetes-ci-logs/"
API = "https://storage.googleapis.com/storage/v1/b/kubernetes-ci-logs/o"
PROW = "https://prow.k8s.io/view/gs/kubernetes-ci-logs/"
JOBS = [f"periodic-kueue-test-integration-shard-{i}-main" for i in range(4)]


def fetch(url):
    """Retry public reads once; respect Retry-After on rate limiting."""
    for attempt in range(2):
        try:
            return urllib.request.urlopen(url, timeout=30)
        except (urllib.error.URLError, TimeoutError) as error:
            if isinstance(error, urllib.error.HTTPError):
                if error.code == 429:
                    value = error.headers.get("Retry-After", "20")
                    try:
                        delay = max(0, float(value))
                    except ValueError:
                        try:
                            delay = max(0, (parsedate_to_datetime(value) -
                                            datetime.now(timezone.utc)).total_seconds())
                        except (TypeError, ValueError):
                            delay = 20
                elif 500 <= error.code < 600:
                    delay = 2
                else:
                    raise
            else:
                delay = 2
            if attempt:
                raise
            time.sleep(delay)


def read_json(url):
    with fetch(url) as response:
        return json.load(response)


def build_path(value):
    for prefix in (PROW, GCS, "gs://kubernetes-ci-logs/"):
        if value.startswith(prefix):
            value = value[len(prefix):]
            break
    value = value.rstrip("/")
    if not re.fullmatch(
            r"(?:logs/periodic-kueue-test-integration-shard-[0-3]-main|"
            r"pr-logs/pull/kubernetes-sigs_kueue/[0-9]+/"
            r"pull-kueue-test-integration-shard-[0-3]-main)/[0-9]+", value):
        raise ValueError(f"Not a main integration shard build: {value}")
    return value


def recent_builds(job, lookback):
    # Use the same public GCS directory listing as prow-runtimes. Timestamps
    # come from prowjob.json; build IDs are used only to order candidates.
    prefix = f"logs/{job}/"
    params = {"prefix": prefix, "delimiter": "/",
              "fields": "prefixes,nextPageToken"}
    paths = []
    while True:
        page = read_json(API + "?" + urllib.parse.urlencode(params))
        paths.extend(path.rstrip("/") for path in page.get("prefixes", [])
                     if path.rstrip("/").split("/")[-1].isdigit())
        if not page.get("nextPageToken"):
            break
        params["pageToken"] = page["nextPageToken"]
    return sorted(set(paths), key=lambda path: int(path.split("/")[-1]),
                  reverse=True)[:lookback]


def test_command(path):
    # Stop reading once make prints the invocation; build logs can be tens of MB.
    with fetch(GCS + path + "/build-log.txt") as response:
        consumed = 0
        for raw in response:
            consumed += len(raw)
            if consumed > 2 * 1024 * 1024:
                break
            line = raw.decode("utf-8", errors="replace")
            if "/bin/ginkgo " not in line or "--json-report=integration.json" not in line:
                continue
            tokens = shlex.split(line)
            options = tokens[next(i for i, token in enumerate(tokens)
                                  if token.endswith("/bin/ginkgo")) + 1:]
            # Keep every build/compiler option in the signature, including
            # coverage when present. Refreshing after instrumentation changes
            # is supported, but mixing instrumented and plain builds is not.
            if "--race" not in options:
                raise ValueError(f"{path}: expected race instrumentation")
            return tuple(arg for arg in options if not arg.startswith("./") and
                         not arg.startswith("--output-dir="))
    raise ValueError(f"{path}: Ginkgo invocation missing from build log")


def load_build(path, prowjob):
    if prowjob["status"]["state"] != "success":
        raise ValueError(f"{path}: build did not succeed")
    spec = prowjob["spec"]
    if spec["job"] != path.split("/")[-2]:
        raise ValueError(f"{path}: job metadata does not match artifact path")
    containers = spec["pod_spec"]["containers"]
    if len(containers) != 1:
        raise ValueError(f"{path}: expected one test container")
    container = containers[0]
    if container.get("command") != ["make"] or container.get("args") != ["test-integration"]:
        raise ValueError(f"{path}: expected the unfiltered test-integration target")
    env = {item["name"]: item.get("value") for item in container.get("env", [])}
    shard = int(env["INTEGRATION_SHARD_INDEX"])
    if env.get("INTEGRATION_TOTAL_SHARDS") != "4" or shard not in range(4):
        raise ValueError(f"{path}: expected four integration shards")
    if not spec["job"].endswith(f"-shard-{shard}-main"):
        raise ValueError(f"{path}: shard metadata does not match job name")
    resources = container["resources"]
    cpu = []
    for kind in ("requests", "limits"):
        value = resources[kind]["cpu"]
        cpu.append(Decimal(value[:-1]) / 1000 if value.endswith("m") else Decimal(value))
    signature = {"cpu": cpu, "memory": [resources[kind]["memory"] for kind in ("requests", "limits")],
                 "image": container["image"],
                 "env": {key: value for key, value in env.items()
                         if key in ("GOMAXPROCS", "GOFLAGS", "GINKGO_ARGS", "GO_TEST_FLAGS",
                                    "INTEGRATION_NPROCS", "INTEGRATION_FILTERS", "GOTOOLCHAIN",
                                    "INTEGRATION_API_LOG_LEVEL", "TEST_LOG_LEVEL")},
                 "command": test_command(path)}
    reports = read_json(GCS + path + "/artifacts/integration.json")
    if not isinstance(reports, list) or not reports:
        raise ValueError(f"{path}: empty or invalid integration report")
    durations = {}
    parallel = set()
    for report in reports:
        config = report["SuiteConfig"]
        if (report.get("SuiteSucceeded") is not True or report.get("SuiteHasProgrammaticFocus") or
                config.get("DryRun") or any(config.get(key) for key in (
                    "FocusStrings", "SkipStrings", "FocusFiles", "SkipFiles", "LabelFilter", "SemVerFilter")) or
                report["PreRunStats"]["SpecsThatWillRun"] != report["PreRunStats"]["TotalSpecs"]):
            raise ValueError(f"{path}: failed, focused, or filtered suite")
        parallel.add(config["ParallelTotal"])
        _, separator, relative = report["SuitePath"].partition("/" + SUITES)
        if not separator or not relative or ".." in PurePosixPath(relative).parts:
            raise ValueError(f"{path}: invalid suite path")
        package = PREFIX + SUITES + relative
        runtime = report["RunTime"]
        if type(runtime) is not int or not 0 < runtime <= 86400000000000:
            raise ValueError(f"{path}: invalid suite runtime")
        if package in durations:
            raise ValueError(f"{path}: duplicate suite {package}")
        durations[package] = runtime
    if len(parallel) != 1 or next(iter(parallel)) < 1:
        raise ValueError(f"{path}: inconsistent worker counts")
    signature["workers"] = next(iter(parallel))
    return shard, signature, durations


def generate(rounds, expected):
    if not rounds:
        raise ValueError("No complete samples were provided")
    samples = defaultdict(list)
    sources = []
    reference = None
    for builds in rounds:
        shards = set()
        measured = {}
        for path, prowjob in builds:
            shard, signature, durations = load_build(path, prowjob)
            if shard in shards:
                raise ValueError("Each sample must contain exactly one build of each shard")
            shards.add(shard)
            if reference is None:
                reference = signature
            if signature != reference:
                differences = "; ".join(f"{key}: {reference[key]} != {signature[key]}"
                                        for key in reference if reference[key] != signature[key])
                raise ValueError(f"{path}: incomparable samples ({differences}); "
                                 "align periodic job resources or use --build with comparable builds")
            if measured.keys() & durations.keys():
                raise ValueError(f"{path}: suites appear in more than one shard")
            measured.update(durations)
            sources.append(PROW + path)
        if shards != {0, 1, 2, 3} or measured.keys() != expected:
            missing = sorted(expected - measured.keys())
            extra = sorted(measured.keys() - expected)
            raise ValueError(f"Incomplete four-shard sample; missing suites: {missing}; extra suites: {extra}")
        for package, runtime in measured.items():
            samples[package].append(runtime)
    header = [
        "# Suite wall-clock milliseconds, including setup/teardown, excluding compilation",
        "# and shared preparation. Generated by make update-integration-test-durations.",
        "# Maintainers: refresh when shards drift, suites change substantially, or CI",
        "# resources, workers, or instrumentation change. Review and commit the diff.",
        "# Default: 3 recent successful periodic builds per shard within 14 days.",
        "# Check without updating: make update-integration-test-durations INTEGRATION_DURATION_ARGS=--check",
        "# Check fails above 25% drift for recorded suites; headers and new suites are ignored.",
        "# All source builds must have comparable resources and instrumentation.",
        "# If periodic resources differ, align them first or specify four comparable",
        "# Prow URLs: make update-integration-test-durations INTEGRATION_DURATION_ARGS='--build URL ...'.",
        f"# Sampled on {datetime.now(timezone.utc).date()}; median of {len(rounds)} samples per suite.",
        f"# CPU requests/limits: {'/'.join(map(str, reference['cpu']))}; "
        f"memory: {'/'.join(reference['memory'])}; workers: {reference['workers']}.",
        f"# Image: {reference['image']}; Ginkgo options: {shlex.join(reference['command'])}",
        "# RunTime nanoseconds are aggregated before rounding to milliseconds.",
        "# These weights estimate load, not a measured CI speedup. Unreported helper",
        "# packages remain selected and use the lower median measured duration.",
    ]
    header.extend("# " + source for source in sources)
    header.append("# package milliseconds")
    rows = [f"{package} {max(1, (int(statistics.median(values)) + 500000) // 1000000)}"
            for package, values in sorted(samples.items())]
    return "\n".join(header + rows) + "\n"


def read_weights(path):
    weights = {}
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        fields = line.split()
        if not fields or fields[0].startswith("#"):
            continue
        if (len(fields) != 2 or not fields[0].startswith(PREFIX) or
                not re.fullmatch(r"[0-9]+", fields[1]) or
                not 0 < int(fields[1]) <= 86400000 or fields[0] in weights):
            raise ValueError(f"{path}:{number}: invalid or duplicate package duration")
        weights[fields[0]] = int(fields[1])
    return weights


def check_weights(output, generated):
    previous = read_weights(output)
    current = read_weights(generated)
    common = previous.keys() & current.keys()
    if not common:
        raise ValueError(f"{output}: no recorded suites to compare")
    drifted = []
    for package in sorted(common):
        old, new = previous[package], current[package]
        # Compare integers so an exact 25% change passes in both directions.
        if abs(new - old) * 4 > old:
            drifted.append(f"{package}: {old} -> {new} ms ({(new - old) / old:+.1%})")
    if drifted:
        raise ValueError("Suite weights drifted by more than 25%:\n" + "\n".join(drifted) +
                         "\nRun make update-integration-test-durations and commit the refreshed weights.")
    print(f"Checked {len(common)} recorded suite weights: all within 25% of {output}.")


def refresh(args):
    expected = {PREFIX + str(path.parent.relative_to(ROOT))
                for path in (ROOT / SUITES).rglob("suite_test.go")}
    if not expected:
        raise ValueError("No integration suites found in the checkout")
    if args.build:
        paths = [build_path(value) for value in args.build]
        if len(paths) != len(set(paths)) or len(paths) % 4:
            raise ValueError("Pass distinct --build URLs in groups of four, one build per shard")
        builds = [(path, read_json(GCS + path + "/prowjob.json")) for path in paths]
        rounds = [builds[i:i + 4] for i in range(0, len(builds), 4)]
    else:
        cutoff = datetime.now(timezone.utc) - timedelta(days=args.days)
        by_shard = []
        for job in JOBS:
            builds = []
            for path in recent_builds(job, args.lookback):
                try:
                    prowjob = read_json(GCS + path + "/prowjob.json")
                except urllib.error.HTTPError as error:
                    if error.code == 404:
                        continue
                    raise
                status = prowjob["status"]
                if status.get("state") != "success":
                    continue
                if datetime.fromisoformat(status["startTime"].replace("Z", "+00:00")) < cutoff:
                    continue
                builds.append((path, prowjob))
                if len(builds) == args.samples:
                    break
            if len(builds) != args.samples:
                raise ValueError(f"{job}: need {args.samples} successful recent builds; found {len(builds)}")
            by_shard.append(builds)
        rounds = list(zip(*by_shard))
    content = generate(rounds, expected)
    # Validate everything before replacing the old file; a failed refresh must
    # never leave partial weights in the working tree.
    output = args.output.resolve()
    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=output.parent,
                                     prefix=".integration-durations-", delete=False) as temporary:
        temporary_path = Path(temporary.name)
        try:
            temporary.write(content)
            temporary.close()
            if args.check:
                check_weights(output, temporary_path)
                return
            temporary_path.chmod(output.stat().st_mode & 0o777 if output.exists() else 0o644)
            temporary_path.replace(output)
        finally:
            temporary_path.unlink(missing_ok=True)
    print(f"Updated {output} from {len(rounds)} complete four-shard samples.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--build", action="append", help="Prow build URL; repeat in groups of four to bypass discovery")
    parser.add_argument("--samples", type=int, default=3, help="successful periodic builds per shard (default: 3)")
    parser.add_argument("--days", type=int, default=14, help="periodic lookback window in days (default: 14)")
    parser.add_argument("--lookback", type=int, default=20, help="maximum recent builds inspected per shard (default: 20)")
    parser.add_argument("--output", type=Path, default=ROOT / "hack/testing/integration_test_package_durations.txt")
    parser.add_argument("--check", action="store_true",
                        help="fail if a recorded suite weight drifts more than 25%%; do not update weights")
    args = parser.parse_args()
    if min(args.samples, args.days, args.lookback) < 1 or args.samples > args.lookback:
        parser.error("Require positive samples, days, and lookback, with samples <= lookback")
    try:
        refresh(args)
    except (ValueError, KeyError, TypeError, InvalidOperation, OSError, urllib.error.URLError) as error:
        parser.exit(1, f"Error: {error}\nWeights were not updated.\n")


if __name__ == "__main__":
    main()
