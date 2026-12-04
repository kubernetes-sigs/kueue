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
import re
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
HELPER = ROOT / "hack/testing/e2e-coverage.sh"

STUB = r'''#!/usr/bin/env python3
import json, os, pathlib, shutil, sys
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
        assert "fieldPath: metadata.uid" in args[-1]
        assert "subPathExpr: $(E2E_COVERAGE_POD_UID)" in args[-1]
    elif "rollout" in args:
        assert "status" in args and "--timeout=5m" in args
    elif "deployment" in args and "get" in args:
        if fail == "deployment": sys.exit(1)
        if fail != "selector": print("control-plane=controller-manager,")
    elif "get" in args and "pods" in args:
        if fail == "pods": sys.exit(1)
        config = next(a for a in args if a.startswith("--kubeconfig="))
        state = pathlib.Path(os.environ["CALLS"] + config.replace("/", "_"))
        query = int(state.read_text()) + 1 if state.exists() else 1
        state.write_text(str(query))
        if fail in ("late", "late-force"):
            if query == 1: print("uid-1 0\nuid-2 0")
            if query == 3: print("uid-3 0")
        elif query == 1 or fail == "wait":
            print("uid-1 0\nuid-2 " + ("1" if fail in ("restart", "restart-ok") else "0"))
    elif "get" in args and "replicasets" in args:
        if fail == "replicasets": sys.exit(1)
        config = next(a for a in args if a.startswith("--kubeconfig="))
        query = int(pathlib.Path(os.environ["CALLS"] + config.replace("/", "_")).read_text())
        if fail in ("late", "late-force") and query == 1: print("manager-rs")
    elif "wait" in args:
        if fail == "wait": sys.exit(1)
    else:
        assert "scale" in args and "--replicas=0" in args
        if fail == "scale": sys.exit(1)
elif tool == "docker":
    if args[0] == "cp":
        if fail == "copy": sys.exit(1)
        if os.environ.get("RAW_DATA"):
            source = "manager" if "control-plane:" in args[1] else "worker"
            shutil.copytree(pathlib.Path(os.environ["RAW_DATA"]) / source, args[2], dirs_exist_ok=True)
            sys.exit(0)
        if fail != "missing":
            uid = "uid-1" if "control-plane:" in args[1] else "uid-2"
            if fail == "forced-absent" and uid == "uid-2": sys.exit(0)
            dest = pathlib.Path(args[2]) / uid
            dest.mkdir()
            if fail == "empty": sys.exit(0)
            if fail != "metadata": (dest / "covmeta.test").touch()
            if fail != "forced" or uid != "uid-2": (dest / "covcounters.test.1").touch()
            if fail == "restart-ok" and uid == "uid-2": (dest / "covcounters.test.2").touch()
            if fail in ("late", "late-force") and uid == "uid-1":
                late = dest.parent / "uid-3"
                late.mkdir()
                (late / "covmeta.test").touch()
                if fail != "late-force": (late / "covcounters.test.1").touch()
    else:
        assert args[0] == "exec" and args[2] in ("mkdir", "chmod")
elif tool == "go":
    if args[:3] == ["tool", "covdata", "textfmt"]:
        if fail == "convert": sys.exit(1)
        out = next(a[3:] for a in args if a.startswith("-o="))
        pathlib.Path(out).write_text(os.environ["PROFILE"])
    else:
        assert args[:2] == ["tool", "cover"]
        if fail == "html": sys.exit(1)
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
        for state in self.path.glob("calls--kubeconfig=*"):
            state.unlink()
        # Advance the shell's deadline deterministically for the timeout case.
        setup = 'source "$1"; sleep() { if [[ "$FAIL" == wait ]]; then SECONDS=$((SECONDS + 120)); fi; }; '
        return subprocess.run(["bash", "-euc", setup + script, "coverage", str(HELPER)],
                              env={**self.env, **overrides}, cwd=self.path,
                              capture_output=True, text=True, timeout=60)

    def calls(self):
        return [json.loads(line) for line in (self.path / "calls").read_text().splitlines()]

    def test_opt_in_validation_and_stale_profile_removal(self):
        result = self.run_helper("e2e_coverage_init", E2E_COVERAGE="false")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(self.artifacts.exists())
        for overrides in ({"E2E_COVERAGE": "yes"}, {"E2E_MODE": "dev"}, {"UNIT_COVERAGE_EXCLUDE": ""}):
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
            stop = max(i for i, c in enumerate(calls) if c[0] == "kubectl" and "get" in c
                       and ("pods" in c or "replicasets" in c) and f"--kubeconfig={cluster}.config" in c)
            copy = next(i for i, c in enumerate(calls) if c[:2] == ["docker", "cp"] and c[2].startswith(cluster + "-"))
            self.assertLess(stop, copy)
        convert = next(c for c in calls if c[:4] == ["go", "tool", "covdata", "textfmt"])
        self.assertEqual(len(next(a for a in convert if a.startswith("-i=")).split(",")), 6)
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

    def test_shutdown_templates_handle_pending_pods_and_stale_replica_sets(self):
        real_go = shutil.which("go")
        self.assertIsNotNone(real_go, "Go is required for the kubectl template regression test")
        # kubectl's Go template printer unmarshals JSON before text/template.
        # Execute the real template engine so the kubectl stubs cannot mask
        # missing fields, numeric comparison errors, or invalid syntax.
        source = self.path / "template.go"
        source.write_text('''package main
import ("encoding/json"; "os"; "text/template")
func main() {
    var data any
    if err := json.NewDecoder(os.Stdin).Decode(&data); err != nil { panic(err) }
    t := template.Must(template.New("kubectl").Parse(os.Args[1]))
    if err := t.Execute(os.Stdout, data); err != nil { panic(err) }
}
''')
        binary = self.path / "template"
        env = {**os.environ, "GOWORK": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
        subprocess.run([real_go, "build", "-o", str(binary), str(source)], env=env,
                       check=True, capture_output=True, timeout=60)
        templates = re.findall(r"go-template='([^']+)'", HELPER.read_text())
        pod_template = next(t for t in templates if ".status.containerStatuses" in t)
        rs_template = next(t for t in templates if ".status.observedGeneration" in t)
        cases = (
            (pod_template, {"items": [
                {"metadata": {"uid": "running"}, "status": {"containerStatuses": [
                    {"name": "manager", "restartCount": 1, "state": {"running": {}}}]}},
                {"metadata": {"uid": "pending"}, "status": {}},
                {"metadata": {"uid": "backoff"}, "status": {"containerStatuses": [
                    {"name": "manager", "restartCount": 2, "state": {"waiting": {}},
                     "lastState": {"terminated": {"exitCode": 137}}}]}},
            ]}, "running 1\npending \nbackoff 2\n"),
            (rs_template, {"items": [
                {"metadata": {"name": "stale", "generation": 2}, "spec": {"replicas": 0},
                 "status": {"replicas": 0, "observedGeneration": 1}},
                {"metadata": {"name": "unobserved", "generation": 1}, "spec": {"replicas": 0}, "status": {}},
                {"metadata": {"name": "scaling", "generation": 1}, "spec": {"replicas": 1},
                 "status": {"replicas": 0, "observedGeneration": 1}},
                {"metadata": {"name": "terminating", "generation": 2}, "spec": {"replicas": 0},
                 "status": {"replicas": 1, "observedGeneration": 2}},
                {"metadata": {"name": "stopped", "generation": 2}, "spec": {"replicas": 0},
                 "status": {"replicas": 0, "observedGeneration": 2}},
            ]}, "stale\nunobserved\nscaling\nterminating\n"),
        )
        for template, fixture, expected in cases:
            with self.subTest(expected=expected):
                result = subprocess.run([str(binary), template], input=json.dumps(fixture), env=env,
                                        capture_output=True, text=True, timeout=15)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, expected)

    def test_collection_errors_do_not_publish_a_profile(self):
        for fail in ("deployment", "selector", "scale", "pods", "replicasets", "wait", "copy",
                     "missing", "metadata", "empty", "forced", "forced-absent", "restart", "late-force", "convert", "junit"):
            with self.subTest(fail=fail):
                result = self.run_helper('e2e_coverage_init; e2e_coverage_collect manager config; e2e_coverage_profile', FAIL=fail)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertFalse((self.artifacts / "filtered.cov").exists())

    def test_shutdown_errors_still_copy_every_node(self):
        for fail in ("deployment", "selector", "scale", "pods", "replicasets", "wait"):
            with self.subTest(fail=fail):
                Path(self.env["CALLS"]).write_text("")
                result = self.run_helper('e2e_coverage_init; e2e_coverage_collect manager config', FAIL=fail)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                copies = [call[2] for call in self.calls() if call[:2] == ["docker", "cp"]]
                self.assertEqual(copies, ["manager-control-plane:/var/lib/kueue-e2e-coverage/.",
                                          "manager-worker:/var/lib/kueue-e2e-coverage/."])
                self.assertTrue(list(self.artifacts.glob("e2e-coverage.*/manager/*/uid-1/covcounters.*")))

    def test_late_pods_and_replica_set_reconciliation_finish_before_copy(self):
        result = self.run_helper('e2e_coverage_init; e2e_coverage_collect manager config', FAIL="late")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        calls = self.calls()
        queries = [i for i, call in enumerate(calls) if call[0] == "kubectl" and "pods" in call]
        self.assertEqual(len(queries), 4)
        copy = next(i for i, call in enumerate(calls) if call[:2] == ["docker", "cp"])
        self.assertLess(queries[-1], copy)
        last_controller_check = max(i for i, call in enumerate(calls) if call[0] == "kubectl" and "replicasets" in call)
        self.assertLess(last_controller_check, queries[-1])
        expected = next(self.artifacts.glob("e2e-coverage.*/manager/manager-pods")).read_text()
        self.assertIn("uid-3 0", expected)

    def test_every_manager_process_must_flush(self):
        for fail, status in (("forced", 1), ("forced-absent", 1), ("restart", 1), ("late-force", 1), ("restart-ok", 0)):
            with self.subTest(fail=fail):
                result = self.run_helper('e2e_coverage_init; e2e_coverage_collect manager config; e2e_coverage_profile', FAIL=fail)
                self.assertEqual(result.returncode, status, result.stdout + result.stderr)
                self.assertTrue(list(self.artifacts.glob("e2e-coverage.*/manager/*/uid-1/covcounters.*")))
                self.assertEqual((self.artifacts / "filtered.cov").exists(), status == 0)

    def test_missing_exclusions_return_to_the_cleanup_caller(self):
        for command in ("unset UNIT_COVERAGE_EXCLUDE", "UNIT_COVERAGE_EXCLUDE=''"):
            with self.subTest(command=command):
                result = self.run_helper('''e2e_coverage_init; ''' + command + '''
status=0
e2e_coverage_profile || status=$?
echo "cleanup continued: $status"''')
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn("cleanup continued: 1", result.stdout)
                self.assertIn("UNIT_COVERAGE_EXCLUDE", result.stderr)
                self.assertFalse((self.artifacts / "filtered.cov").exists())

    def test_html_generation_is_best_effort(self):
        result = self.run_helper('e2e_coverage_init; e2e_coverage_collect manager config; e2e_coverage_profile', FAIL="html")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertTrue((self.artifacts / "filtered.cov").exists())
        self.assertTrue((self.artifacts / "junit_coverage.xml").exists())
        self.assertFalse((self.artifacts / "filtered.html").exists())
        self.assertIn("WARNING: filtered.html not written", result.stderr)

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
        for cluster, uid, left in (("manager", "uid-1", "true"), ("worker", "uid-2", "false")):
            output = raw / cluster / uid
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
        # A killed restart must not be hidden by this pod's earlier successful
        # process or by the other replica's real Go counters.
        output = raw / "worker/uid-2"
        counters = list(output.glob("covcounters.*"))
        self.assertEqual(len(counters), 1)
        with subprocess.Popen([str(binary)], env={**env, "GOCOVERDIR": str(output), "LEFT": "false"},
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as process:
            self.assertEqual(process.stdout.readline().strip(), "2")
            process.kill()
            process.communicate(timeout=15)
            self.assertEqual(process.returncode, -9)
        self.assertEqual(list(output.glob("covcounters.*")), counters)
        result = self.run_helper('e2e_coverage_init; e2e_coverage_collect manager config',
                                 FAIL="restart", RAW_DATA=str(raw))
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        self.assertIn("Missing coverage flush for manager pod uid-2", result.stderr)
        self.assertTrue(list(self.artifacts.glob("e2e-coverage.*/manager/*/uid-2/covcounters.*")))
        self.assertFalse((self.artifacts / "filtered.cov").exists())

    def test_runner_cleanup_preserves_failures_and_deletes_every_cluster(self):
        common = self.path / "hack/testing"
        common.mkdir(parents=True)
        (common / "e2e-common.sh").write_text('''
e2e_timed_log_unfinished() { :; }
cluster_collect_artifacts() { echo "logs $1" >> "$CALLS"; }
e2e_coverage_collect() { echo "collect $1" >> "$CALLS"; [[ "$FAIL" != "$1" ]]; }
e2e_coverage_profile() {
    echo profile >> "$CALLS"
    if [[ "$FAIL" == prerequisite ]]; then
        source "$COVERAGE_HELPER"
        unset UNIT_COVERAGE_EXCLUDE
        e2e_coverage_profile
    else
        [[ "$FAIL" != profile ]]
    fi
}
e2e_should_delete_cluster() { return 0; }
cluster_cleanup() { echo "delete $1" >> "$CALLS"; [[ "$DELETE_FAILURE" != all && "$DELETE_FAILURE" != "$1" ]]; }
''')
        for runner in ("e2e-test.sh", "e2e-multikueue-test.sh"):
            prefix = (ROOT / "hack/testing" / runner).read_text().split("function startup {", 1)[0]
            harness = common / runner
            harness.write_text(prefix + '\ntrap cleanup EXIT\nexit "$SUITE_STATUS"\n')
            clusters = ["kind"] if runner == "e2e-test.sh" else ["kind-manager", "kind-worker1", "kind-worker2"]
            for enabled, failure, status, delete_failure, expected_status in (
                    ("false", "", 0, "", 0), ("true", "", 0, "", 0), ("true", "profile", 0, "", 1),
                    ("true", clusters[-1], 0, "", 1), ("true", "", 19, "", 19), ("true", "profile", 19, "", 19),
                    ("false", "", 0, "all", 0), ("true", "", 0, "all", 0), ("false", "", 19, "all", 19),
                    ("true", "profile", 0, "all", 1), ("true", "profile", 19, "all", 19),
                    ("true", "prerequisite", 0, "", 1), ("true", "prerequisite", 19, "", 19)):
                with self.subTest(runner=runner, enabled=enabled, failure=failure, status=status, delete_failure=delete_failure):
                    Path(self.env["CALLS"]).write_text("")
                    result = subprocess.run(["bash", str(harness)], cwd=self.path,
                                            env={**self.env, "E2E_COVERAGE": enabled, "FAIL": failure,
                                                 "SUITE_STATUS": str(status), "KIND_CLUSTER_NAME": "kind",
                                                 "DELETE_FAILURE": delete_failure, "COVERAGE_HELPER": str(HELPER),
                                                 "E2E_COVERAGE_DIR": str(self.artifacts)},
                                            capture_output=True, text=True, timeout=15)
                    self.assertEqual(result.returncode, expected_status, result.stdout + result.stderr)
                    events = Path(self.env["CALLS"]).read_text().splitlines()
                    self.assertEqual([e for e in events if e.startswith("delete ")], ["delete " + c for c in clusters])
                    if delete_failure:
                        for cluster in clusters:
                            self.assertIn("WARNING: failed to delete kind cluster '" + cluster + "'", result.stderr)
                    if enabled == "true":
                        for cluster in clusters:
                            self.assertLess(events.index("logs " + cluster), events.index("collect " + cluster))
                            self.assertLess(events.index("collect " + cluster), events.index("delete " + clusters[0]))
                        self.assertEqual("profile" in events, failure not in clusters)
                    else:
                        self.assertFalse(any(e.startswith("collect ") or e == "profile" for e in events))


if __name__ == "__main__":
    unittest.main()
