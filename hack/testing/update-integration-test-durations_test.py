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

"""Exercise duration refresh with public-artifact fixtures and no network."""

import argparse
import copy
from datetime import datetime, timezone
import importlib.util
import io
from pathlib import Path
import os
import subprocess
import tempfile
import unittest
from unittest import mock
import urllib.error

SCRIPT = Path(__file__).with_name("update-integration-test-durations.py")
SPEC = importlib.util.spec_from_file_location("integration_durations", SCRIPT)
durations = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(durations)


class DurationRefreshTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.output = self.root / "durations.txt"
        self.output.write_text("original weights\n")
        self.output.chmod(0o644)
        self.args = argparse.Namespace(build=None, samples=3, days=14, lookback=20,
                                       output=self.output, check=False)
        self.expected = set()
        self.documents = {}
        self.logs = {}
        self.paths = []
        self.rounds = []
        for sample, runtime in enumerate((10000000, 30000000, 1000000000)):
            builds = []
            for shard in range(4):
                relative = durations.SUITES + f"suite{shard}"
                suite = self.root / relative / "suite_test.go"
                suite.parent.mkdir(parents=True, exist_ok=True)
                suite.touch()
                self.expected.add(durations.PREFIX + relative)
                path = f"logs/{durations.JOBS[shard]}/{100 + sample}"
                prowjob = {
                    "status": {"state": "success", "startTime": "2026-12-03T00:00:00Z"},
                    "spec": {"job": durations.JOBS[shard], "pod_spec": {"containers": [{
                        "image": "golang:1.27", "command": ["make"], "args": ["test-integration"],
                        "env": [{"name": "INTEGRATION_SHARD_INDEX", "value": str(shard)},
                                {"name": "INTEGRATION_TOTAL_SHARDS", "value": "4"},
                                {"name": "GOMAXPROCS", "value": "7"}],
                        "resources": {"requests": {"cpu": "7", "memory": "16Gi"},
                                      "limits": {"cpu": "7000m", "memory": "16Gi"}},
                    }]}}}
                report = [{
                    "SuitePath": "/checkout/" + relative,
                    "SuiteSucceeded": True, "SuiteHasProgrammaticFocus": False,
                    "RunTime": runtime + shard * 1000000,
                    "PreRunStats": {"TotalSpecs": 2, "SpecsThatWillRun": 2},
                    "SuiteConfig": {"ParallelTotal": 5, "LabelFilter": "", "DryRun": False},
                }]
                self.documents[durations.GCS + path + "/prowjob.json"] = prowjob
                self.documents[durations.GCS + path + "/artifacts/integration.json"] = report
                self.logs[durations.GCS + path + "/build-log.txt"] = (
                    b"preparing dependencies\n/checkout/bin/ginkgo -procs=5 --race "
                    b"--json-report=integration.json --output-dir=/logs/artifacts -v "
                    b"./test/integration/singlecluster/suite\n")
                self.paths.append(path)
                builds.append((path, prowjob))
            self.rounds.append(builds)
        self.addCleanup(mock.patch.stopall)
        mock.patch.object(durations, "ROOT", self.root).start()
        mock.patch.object(durations, "read_json", side_effect=self.documents.__getitem__).start()
        mock.patch.object(durations, "fetch", side_effect=lambda url: io.BytesIO(self.logs[url])).start()
        clock = mock.patch.object(durations, "datetime").start()
        clock.now.return_value = datetime(2026, 12, 4, tzinfo=timezone.utc)
        clock.fromisoformat.side_effect = datetime.fromisoformat

    def test_explicit_refresh_aggregates_before_rounding_and_keeps_provenance(self):
        self.args.build = [durations.PROW + path for path in self.paths]
        durations.refresh(self.args)
        text = self.output.read_text()
        rows = [line for line in text.splitlines() if not line.startswith("#")]
        self.assertEqual(rows, [
            "sigs.k8s.io/kueue/test/integration/singlecluster/suite0 30",
            "sigs.k8s.io/kueue/test/integration/singlecluster/suite1 31",
            "sigs.k8s.io/kueue/test/integration/singlecluster/suite2 32",
            "sigs.k8s.io/kueue/test/integration/singlecluster/suite3 33",
        ])
        self.assertIn("median of 3 samples", text)
        self.assertIn("Sampled on 2026-12-04", text)
        for path in self.paths:
            self.assertIn(durations.PROW + path, text)
        self.assertEqual(self.output.stat().st_mode & 0o777, 0o644)
        self.assertEqual(list(self.root.glob(".integration-durations-*")), [])

    def test_periodic_discovery_skips_unsuccessful_old_and_unavailable_builds(self):
        self.args.samples = 1
        listing = {}
        for shard, job in enumerate(durations.JOBS):
            good = self.paths[shard]
            failed, old, missing = [f"logs/{job}/{number}" for number in (104, 103, 102)]
            listing[job] = [failed, old, missing, good]
            self.documents[durations.GCS + failed + "/prowjob.json"] = {"status": {"state": "aborted"}}
            self.documents[durations.GCS + old + "/prowjob.json"] = {
                "status": {"state": "success", "startTime": "2026-11-01T00:00:00Z"}}
        def read_document(url):
            if url not in self.documents:
                raise urllib.error.HTTPError(url, 404, "not uploaded", {}, None)
            return self.documents[url]
        with mock.patch.object(durations, "recent_builds", side_effect=lambda job, count: listing[job]), \
                mock.patch.object(durations, "read_json", side_effect=read_document):
            durations.refresh(self.args)
        self.assertIn("median of 1 samples", self.output.read_text())

    def test_invalid_samples_leave_existing_weights_untouched(self):
        cases = {
            "CPU mismatch": ("cpu", "3500m"),
            "memory mismatch": ("memory", "8Gi"),
            "image mismatch": ("image", "golang:1.26"),
            "worker mismatch": ("ParallelTotal", 3),
            "filtered suite": ("LabelFilter", "!slow"),
            "dry run": ("DryRun", True),
            "focused suite": ("SuiteHasProgrammaticFocus", True),
            "failed suite": ("SuiteSucceeded", False),
            "invalid runtime": ("RunTime", 0),
            "duplicate suite": ("duplicate", True),
            "incomplete report": ("empty", True),
            "missing report": ("missing", True),
            "failed build": ("state", "aborted"),
            "wrong shard count": ("shards", "2"),
            "coverage instrumentation": ("command", b"/checkout/bin/ginkgo --race --cover --json-report=integration.json\n"),
            "missing race instrumentation": ("command", b"/checkout/bin/ginkgo --json-report=integration.json\n"),
        }
        path = self.paths[3]
        job_url = durations.GCS + path + "/prowjob.json"
        report_url = durations.GCS + path + "/artifacts/integration.json"
        log_url = durations.GCS + path + "/build-log.txt"
        original_job = copy.deepcopy(self.documents[job_url])
        original_report = copy.deepcopy(self.documents[report_url])
        original_log = self.logs[log_url]
        self.args.build = self.paths[:4]
        for name, (field, value) in cases.items():
            with self.subTest(name=name):
                job = copy.deepcopy(original_job)
                report = copy.deepcopy(original_report)
                container = job["spec"]["pod_spec"]["containers"][0]
                self.logs[log_url] = original_log
                if field in ("cpu", "memory"):
                    container["resources"]["limits"][field] = value
                elif field == "image":
                    container[field] = value
                elif field in ("ParallelTotal", "LabelFilter", "DryRun"):
                    report[0]["SuiteConfig"][field] = value
                elif field == "duplicate":
                    report.append(copy.deepcopy(report[0]))
                elif field == "empty":
                    report = []
                elif field == "state":
                    job["status"][field] = value
                elif field == "shards":
                    container["env"][1]["value"] = value
                elif field == "command":
                    self.logs[log_url] = value
                elif field != "missing":
                    report[0][field] = value
                self.documents[job_url] = job
                self.documents[report_url] = report
                if field == "missing":
                    del self.documents[report_url]
                with self.assertRaises((ValueError, KeyError)):
                    durations.refresh(self.args)
                self.assertEqual(self.output.read_text(), "original weights\n")
                self.assertEqual(list(self.root.glob(".integration-durations-*")), [])

    def test_missing_extra_or_overlapping_suites_are_rejected(self):
        cases = {
            "missing current suite": self.expected | {durations.PREFIX + durations.SUITES + "new"},
            "removed suite": self.expected - {durations.PREFIX + durations.SUITES + "suite0"},
        }
        for name, expected in cases.items():
            with self.subTest(name=name), self.assertRaises(ValueError):
                durations.generate(self.rounds[:1], expected)
        report = self.documents[durations.GCS + self.paths[1] + "/artifacts/integration.json"][0]
        report["SuitePath"] = "/checkout/" + durations.SUITES + "suite0"
        with self.assertRaises(ValueError):
            durations.generate(self.rounds[:1], self.expected)

    def test_duplicate_builds_or_missing_shards_are_rejected(self):
        for paths in (self.paths[:3], [self.paths[0]] * 4,
                      [self.paths[0], self.paths[1], self.paths[2], self.paths[4]]):
            with self.subTest(paths=paths):
                self.args.build = paths
                with self.assertRaises(ValueError):
                    durations.refresh(self.args)
                self.assertEqual(self.output.read_text(), "original weights\n")

    def test_recent_build_listing_follows_pages_and_sorts_ids(self):
        job = durations.JOBS[0]
        prefix = f"logs/{job}/"
        pages = [{"prefixes": [prefix + "100/", prefix + "latest/"], "nextPageToken": "next"},
                 {"prefixes": [prefix + "102/", prefix + "101/"]}]
        with mock.patch.object(durations, "read_json", side_effect=pages) as read:
            self.assertEqual(durations.recent_builds(job, 2), [prefix + "102", prefix + "101"])
            self.assertIn("pageToken=next", read.call_args.args[0])

    def test_insufficient_recent_builds_preserve_existing_weights(self):
        with mock.patch.object(durations, "recent_builds", return_value=[]):
            with self.assertRaises(ValueError):
                durations.refresh(self.args)
        self.assertEqual(self.output.read_text(), "original weights\n")

    def test_even_sample_median_is_rounded_after_aggregation(self):
        report = self.documents[durations.GCS + self.paths[0] + "/artifacts/integration.json"][0]
        report["RunTime"] = 10400000
        report = self.documents[durations.GCS + self.paths[4] + "/artifacts/integration.json"][0]
        report["RunTime"] = 30400000
        text = durations.generate(self.rounds[:2], self.expected)
        self.assertIn("sigs.k8s.io/kueue/test/integration/singlecluster/suite0 20\n", text)

    def test_http_reads_respect_retry_after_and_do_not_retry_missing_artifacts(self):
        # Exercise the real read helper independently of the artifact transport
        # mocks used by refresh tests; no network request or actual sleep occurs.
        cases = {
            "rate limited": (429, {"Retry-After": "7"}, 7),
            "rate limited with default": (429, {}, 20),
            "transient server failure": (503, {}, 2),
        }
        # setUp replaces fetch; obtain the source helper from an isolated module.
        module = importlib.util.module_from_spec(SPEC)
        SPEC.loader.exec_module(module)
        for name, (status, headers, delay) in cases.items():
            with self.subTest(name=name):
                error = urllib.error.HTTPError("https://example.invalid", status, "failed", headers, None)
                with mock.patch.object(module.urllib.request, "urlopen", side_effect=[error, io.BytesIO(b"ok")]) as read, \
                        mock.patch.object(module.time, "sleep") as sleep:
                    with module.fetch("https://example.invalid") as response:
                        self.assertEqual(response.read(), b"ok")
                    sleep.assert_called_once_with(delay)
                    self.assertEqual(read.call_count, 2)
        error = urllib.error.HTTPError("https://example.invalid", 404, "missing", {}, None)
        with mock.patch.object(module.urllib.request, "urlopen", side_effect=error) as read, \
                mock.patch.object(module.time, "sleep") as sleep:
            with self.assertRaises(urllib.error.HTTPError):
                module.fetch("https://example.invalid")
            read.assert_called_once()
            sleep.assert_not_called()

    def test_check_compares_existing_suites_and_preserves_weights(self):
        cases = {
            "unchanged": (30, 31, 32, 33),
            "increase exactly 25 percent": (24, 31, 32, 33),
            "decrease exactly 25 percent": (40, 31, 32, 33),
            "increase below 25 percent": (25, 31, 32, 33),
            "decrease below 25 percent": (39, 31, 32, 33),
            "new and removed suites": (None, 31, 32, 33),
        }
        self.args.build = self.paths
        self.args.check = True
        for name, weights in cases.items():
            with self.subTest(name=name):
                original = "# Old provenance is ignored.\n\n" + "".join(
                    f"{durations.PREFIX}{durations.SUITES}suite{shard} {weight}\n"
                    for shard, weight in enumerate(weights) if weight is not None)
                original += f"{durations.PREFIX}{durations.SUITES}removed 1\n"
                self.output.write_text(original)
                before = self.output.stat()
                with mock.patch("sys.stdout", new_callable=io.StringIO) as stdout:
                    durations.refresh(self.args)
                self.assertIn("within 25%", stdout.getvalue())
                self.assertEqual(self.output.read_text(), original)
                self.assertEqual(self.output.stat().st_mtime_ns, before.st_mtime_ns)
                self.assertEqual(self.output.stat().st_mode, before.st_mode)
                self.assertEqual(list(self.root.glob(".integration-durations-*")), [])

    def test_check_fails_for_drift_in_either_direction_without_updating(self):
        self.args.build = self.paths
        self.args.check = True
        original = (f"{durations.PREFIX}{durations.SUITES}suite0 20\n"
                    f"{durations.PREFIX}{durations.SUITES}suite1 50\n")
        self.output.write_text(original)
        with self.assertRaises(ValueError) as error:
            durations.refresh(self.args)
        message = str(error.exception)
        self.assertIn("suite0: 20 -> 30 ms (+50.0%)", message)
        self.assertIn("suite1: 50 -> 31 ms (-38.0%)", message)
        self.assertIn("make update-integration-test-durations", message)
        self.assertEqual(self.output.read_text(), original)
        self.assertEqual(list(self.root.glob(".integration-durations-*")), [])

    def test_check_rejects_invalid_or_unusable_baselines(self):
        suite = durations.PREFIX + durations.SUITES + "suite0"
        cases = {
            "empty": "# Header only\n",
            "no common suite": f"{durations.PREFIX}{durations.SUITES}removed 10\n",
            "invalid row": "original weights\n",
            "zero weight": f"{suite} 0\n",
            "negative weight": f"{suite} -1\n",
            "noninteger weight": f"{suite} 1.5\n",
            "out of range weight": f"{suite} 86400001\n",
            "extra column": f"{suite} 30 extra\n",
            "duplicate suite": f"{suite} 30\n{suite} 31\n",
        }
        self.args.build = self.paths
        self.args.check = True
        for name, original in cases.items():
            with self.subTest(name=name):
                self.output.write_text(original)
                with self.assertRaises(ValueError):
                    durations.refresh(self.args)
                self.assertEqual(self.output.read_text(), original)
                self.assertEqual(list(self.root.glob(".integration-durations-*")), [])
        self.output.unlink()
        with self.assertRaises(FileNotFoundError):
            durations.refresh(self.args)
        self.assertFalse(self.output.exists())
        self.assertEqual(list(self.root.glob(".integration-durations-*")), [])

    def test_check_cli_reports_failure_and_success_exit_status(self):
        suite = durations.PREFIX + durations.SUITES + "suite0"
        arguments = [str(SCRIPT), "--check", "--output", str(self.output)]
        for path in self.paths:
            arguments.extend(("--build", path))
        for weight, status in ((20, 1), (30, 0)):
            with self.subTest(weight=weight):
                original = f"{suite} {weight}\n"
                self.output.write_text(original)
                with mock.patch("sys.argv", arguments), \
                        mock.patch("sys.stderr", new_callable=io.StringIO) as stderr, \
                        mock.patch("sys.stdout", new_callable=io.StringIO):
                    if status:
                        with self.assertRaises(SystemExit) as error:
                            durations.main()
                        self.assertEqual(error.exception.code, status)
                        self.assertIn("Weights were not updated.", stderr.getvalue())
                    else:
                        durations.main()
                self.assertEqual(self.output.read_text(), original)

    def test_build_urls_are_restricted_to_integration_shards(self):
        path = "pr-logs/pull/kubernetes-sigs_kueue/20276/pull-kueue-test-integration-shard-0-main/123"
        for value in (path, durations.PROW + path, durations.GCS + path,
                      "gs://kubernetes-ci-logs/" + path):
            self.assertEqual(durations.build_path(value), path)
        for value in ("https://example.com/123", "logs/other/123", "logs/../123",
                      durations.PROW + path + "?query=value"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                durations.build_path(value)

    def test_make_target_forwards_refresh_arguments_without_test_dependencies(self):
        makefile = self.root / "Makefile"
        makefile.write_text(f"include {SCRIPT.parents[1]}/make/test.mk\n")
        for arguments in ("--samples 1 --days 7", "--check"):
            with self.subTest(arguments=arguments):
                result = subprocess.run(
                    ["make", "--no-print-directory", "-n", "-f", str(makefile),
                     "update-integration-test-durations", f"PROJECT_DIR={SCRIPT.parents[2]}",
                     f"INTEGRATION_DURATION_ARGS={arguments}"],
                    env={key: value for key, value in os.environ.items()
                         if key not in ("INTEGRATION_TOTAL_SHARDS", "UNIT_TOTAL_SHARDS", "MAKEFLAGS",
                                        "GNUMAKEFLAGS", "MAKEOVERRIDES")},
                    capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), f"python3 {SCRIPT} {arguments}")


if __name__ == "__main__":
    unittest.main()
