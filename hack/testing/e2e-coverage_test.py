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

"""Check coverage collection and runner teardown without Docker or Kubernetes."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
HELPER = ROOT / "hack/testing/e2e-coverage.sh"

STUB = r'''#!/usr/bin/env python3
import json, os, pathlib, sys
args = sys.argv[1:]
tool = pathlib.Path(sys.argv[0]).name
with open(os.environ["CALLS"], "a") as f:
    f.write(json.dumps([tool, *args]) + "\n")
fail = os.environ.get("FAIL", "")
if tool == "kind":
    assert args[:2] == ["get", "nodes"]
    cluster = args[args.index("--name") + 1]
    print(cluster + "-control-plane\n" + cluster + "-worker")
elif tool == "kubectl":
    if "patch" in args:
        assert "GOCOVERDIR" in args[-1] and "hostPath:" in args[-1]
    elif "rollout" in args:
        assert "status" in args and "--timeout=5m" in args
    elif "deployment" in args and "get" in args:
        print("control-plane=controller-manager,")
    elif "pods" in args:
        print("pod/manager-1\npod/manager-2")
    elif "wait" in args:
        if fail == "wait": sys.exit(1)
    else:
        assert "scale" in args and "--replicas=0" in args
elif tool == "docker":
    if args[0] == "cp":
        if fail == "copy": sys.exit(1)
        if "control-plane:" in args[1] and fail != "missing":
            dest = pathlib.Path(args[2])
            if fail != "metadata": (dest / "covmeta.test").touch()
            (dest / "covcounters.test.1").touch()
    else:
        assert args[0] == "exec" and args[2] in ("mkdir", "chmod")
elif tool == "go":
    if args[:3] == ["tool", "covdata", "textfmt"]:
        if fail == "convert": sys.exit(1)
        out = next(a[3:] for a in args if a.startswith("-o="))
        pathlib.Path(out).write_text(os.environ["PROFILE"])
    else:
        assert args[:2] == ["tool", "cover"]
        out = args[args.index("-o") + 1]
        pathlib.Path(out).write_text("coverage html")
elif tool == "gopherage":
    assert args[:3] == ["junit", "--threshold", "0"]
    if fail == "junit": sys.exit(1)
    print('<testsuite><testcase class_name="go_coverage" name="OVERALL"/></testsuite>')
else:
    sys.exit("unexpected tool: " + tool)
'''


class CoverageTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name)
        self.bin = self.path / "bin"
        self.bin.mkdir()
        for tool in ("kind", "kubectl", "docker", "go", "gopherage"):
            binary = self.bin / tool
            binary.write_text(STUB)
            binary.chmod(0o755)
        self.artifacts = self.path / "artifacts"
        self.env = {**os.environ, "PATH": f"{self.bin}:{os.environ['PATH']}",
                    "CALLS": str(self.path / "calls"), "ARTIFACTS": str(self.artifacts),
                    "KIND": str(self.bin / "kind"), "GO_CMD": str(self.bin / "go"),
                    "GOPHERAGE": str(self.bin / "gopherage"), "E2E_MODE": "ci",
                    "E2E_COVERAGE": "true", "KUEUE_NAMESPACE": "test-system",
                    "KUEUE_DEPLOYMENT_NAME": "test-manager", "FAIL": "",
                    "PROFILE": "mode: atomic\nsigs.k8s.io/kueue/pkg/a.go:1.1,2.1 1 2\n"
                               "sigs.k8s.io/kueue/test/a.go:1.1,2.1 1 2\n",
                    "UNIT_COVERAGE_EXCLUDE": "/zz_generated\\.|^sigs\\.k8s\\.io/kueue/(client-go|internal/mocks|cmd/kueuectl/app/testing|test)/"}

    def run_helper(self, script, **overrides):
        return subprocess.run(["bash", "-euc", 'source "$1"; ' + script, "coverage", str(HELPER)],
                              env={**self.env, **overrides}, cwd=self.path,
                              capture_output=True, text=True, timeout=60)

    def calls(self):
        return [json.loads(line) for line in (self.path / "calls").read_text().splitlines()]

    def test_opt_in_validation_and_stale_profile_removal(self):
        result = self.run_helper("e2e_coverage_init", E2E_COVERAGE="false")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(self.artifacts.exists())
        for overrides in ({"E2E_COVERAGE": "yes"}, {"E2E_MODE": "dev"}):
            with self.subTest(overrides=overrides):
                self.assertNotEqual(self.run_helper("e2e_coverage_init", **overrides).returncode, 0)
        self.artifacts.mkdir()
        for name in ("filtered.cov", "filtered.html", "junit_coverage.xml"):
            (self.artifacts / name).write_text("stale")
        result = self.run_helper("e2e_coverage_init; e2e_coverage_init")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(list(self.artifacts.glob("e2e-coverage.*"))), 2)
        self.assertFalse((self.artifacts / "filtered.cov").exists())

    def test_prepare_patch_and_merge_all_clusters(self):
        result = self.run_helper('''e2e_coverage_init
for cluster in manager worker1 worker2; do
    e2e_coverage_prepare "$cluster"
    e2e_coverage_patch "$cluster.config"
    e2e_coverage_collect "$cluster" "$cluster.config"
done
e2e_coverage_profile''')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        calls = self.calls()
        copies = [c for c in calls if c[:2] == ["docker", "cp"]]
        self.assertEqual(len(copies), 6)
        for cluster in ("manager", "worker1", "worker2"):
            stop = next(i for i, c in enumerate(calls) if c[0] == "kubectl" and "wait" in c and f"--kubeconfig={cluster}.config" in c)
            copy = next(i for i, c in enumerate(calls) if c[:2] == ["docker", "cp"] and c[2].startswith(cluster + "-"))
            self.assertLess(stop, copy)
        convert = next(c for c in calls if c[:4] == ["go", "tool", "covdata", "textfmt"])
        self.assertEqual(len(next(a for a in convert if a.startswith("-i=")).split(",")), 3)
        self.assertEqual((self.artifacts / "filtered.cov").read_text(),
                         "mode: atomic\nsigs.k8s.io/kueue/pkg/a.go:1.1,2.1 1 2\n")
        self.assertTrue((self.artifacts / "junit_coverage.xml").exists())
        self.assertIn('name="E2E OVERALL"', (self.artifacts / "junit_coverage.xml").read_text())

    def test_make_build_and_image_opt_in(self):
        env = {k: v for k, v in os.environ.items() if k not in ("MAKEFLAGS", "GNUMAKEFLAGS", "E2E_COVERAGE")}
        for enabled in ("false", "true"):
            with self.subTest(enabled=enabled):
                build = subprocess.run(["make", "--no-print-directory", "-n", "build", f"E2E_COVERAGE={enabled}"],
                                       cwd=ROOT, env=env, capture_output=True, text=True, timeout=30)
                self.assertEqual(build.returncode, 0, build.stderr)
                self.assertEqual("-covermode=atomic" in build.stdout, enabled == "true")
                self.assertEqual("-coverpkg=sigs.k8s.io/kueue/..." in build.stdout, enabled == "true")
                self.assertIn("./cmd/kueue", build.stdout)
                image = subprocess.run(["make", "--no-print-directory", "image-build", "IMAGE_BUILD_RETRY=env",
                                        "IMAGE_BUILD_CMD=echo", f"E2E_COVERAGE={enabled}"],
                                       cwd=ROOT, env=env, capture_output=True, text=True, timeout=30)
                self.assertEqual(image.returncode, 0, image.stderr)
                self.assertIn(f"--build-arg E2E_COVERAGE={enabled}", image.stdout)

    def test_collection_errors_do_not_publish_a_profile(self):
        for fail in ("wait", "copy", "missing", "metadata", "convert", "junit"):
            with self.subTest(fail=fail):
                result = self.run_helper('e2e_coverage_init; e2e_coverage_collect manager config; e2e_coverage_profile', FAIL=fail)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertFalse((self.artifacts / "filtered.cov").exists())

    def test_empty_and_non_atomic_profiles_are_rejected(self):
        for profile in ("mode: atomic\n", "mode: set\nsigs.k8s.io/kueue/pkg/a.go:1.1,2.1 1 1\n",
                        "mode: atomic\nsigs.k8s.io/kueue/test/a.go:1.1,2.1 1 1\n"):
            with self.subTest(profile=profile):
                result = self.run_helper('e2e_coverage_init; e2e_coverage_collect manager config; e2e_coverage_profile', PROFILE=profile)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertFalse((self.artifacts / "filtered.cov").exists())

    def test_real_go_counters_survive_graceful_shutdown_and_merge(self):
        real_go = shutil.which("go")
        self.assertIsNotNone(real_go, "Go is required for the coverage runtime regression test")
        (self.path / "go.mod").write_text("module sigs.k8s.io/kueue\n\ngo 1.27.0\n")
        package = self.path / "pkg/branch"
        package.mkdir(parents=True)
        (package / "branch.go").write_text('''package branch
func Run(left bool) int {
    if left { return 1 }
    return 2
}
''')
        (self.path / "main.go").write_text('''package main
import (
    "fmt"
    "os"
    "os/signal"
    "syscall"
    "sigs.k8s.io/kueue/pkg/branch"
)
func main() {
    signals := make(chan os.Signal, 1)
    signal.Notify(signals, syscall.SIGTERM)
    fmt.Println(branch.Run(os.Getenv("LEFT") == "true"))
    <-signals
}
''')
        env = {**os.environ, "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
        binary = self.path / "manager"
        subprocess.run([real_go, "build", "-cover", "-covermode=atomic", "-coverpkg=sigs.k8s.io/kueue/...", "-o", str(binary), "."],
                       cwd=self.path, env=env, check=True, capture_output=True, timeout=60)
        raw = self.artifacts / "raw"
        for cluster, left in (("manager", "true"), ("worker", "false")):
            output = raw / cluster
            output.mkdir(parents=True)
            with subprocess.Popen([str(binary)], env={**env, "GOCOVERDIR": str(output), "LEFT": left},
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as process:
                self.assertEqual(process.stdout.readline().strip(), "1" if left == "true" else "2")
                process.terminate()
                _, error = process.communicate(timeout=15)
                self.assertEqual(process.returncode, 0, error)
        result = self.run_helper("e2e_coverage_profile", GO_CMD=real_go, E2E_COVERAGE_DIR=str(raw))
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        profile = (self.artifacts / "filtered.cov").read_text()
        branch_counts = [int(line.split()[-1]) for line in profile.splitlines() if "/pkg/branch/" in line]
        self.assertEqual(len(branch_counts), 3)
        self.assertTrue(all(count > 0 for count in branch_counts), profile)

    def test_runner_cleanup_preserves_failures_and_deletes_every_cluster(self):
        common = self.path / "hack/testing"
        common.mkdir(parents=True)
        (common / "e2e-common.sh").write_text('''
e2e_timed_log_unfinished() { :; }
cluster_collect_artifacts() { echo "logs $1" >> "$CALLS"; }
e2e_coverage_collect() { echo "collect $1" >> "$CALLS"; [[ "$FAIL" != "$1" ]]; }
e2e_coverage_profile() { echo profile >> "$CALLS"; [[ "$FAIL" != profile ]]; }
e2e_should_delete_cluster() { return 0; }
cluster_cleanup() { echo "delete $1" >> "$CALLS"; }
''')
        for runner in ("e2e-test.sh", "e2e-multikueue-test.sh"):
            prefix = (ROOT / "hack/testing" / runner).read_text().split("function startup {", 1)[0]
            harness = common / runner
            harness.write_text(prefix + '\ntrap cleanup EXIT\nexit "$SUITE_STATUS"\n')
            clusters = ["kind"] if runner == "e2e-test.sh" else ["kind-manager", "kind-worker1", "kind-worker2"]
            for enabled, failure, status in (("false", "", 0), ("true", "", 0), ("true", "profile", 0),
                                             ("true", clusters[-1], 0), ("true", "", 19), ("true", "profile", 19)):
                with self.subTest(runner=runner, enabled=enabled, failure=failure, status=status):
                    Path(self.env["CALLS"]).write_text("")
                    result = subprocess.run(["bash", str(harness)], cwd=self.path,
                                            env={**self.env, "E2E_COVERAGE": enabled, "FAIL": failure,
                                                 "SUITE_STATUS": str(status), "KIND_CLUSTER_NAME": "kind"},
                                            capture_output=True, text=True, timeout=15)
                    self.assertEqual(result.returncode, status or int(bool(failure)), result.stdout + result.stderr)
                    events = Path(self.env["CALLS"]).read_text().splitlines()
                    self.assertEqual([e for e in events if e.startswith("delete ")], ["delete " + c for c in clusters])
                    if enabled == "true":
                        for cluster in clusters:
                            self.assertLess(events.index("logs " + cluster), events.index("collect " + cluster))
                            self.assertLess(events.index("collect " + cluster), events.index("delete " + clusters[0]))
                        self.assertEqual("profile" in events, failure not in clusters)
                    else:
                        self.assertFalse(any(e.startswith("collect ") or e == "profile" for e in events))


if __name__ == "__main__":
    unittest.main()
