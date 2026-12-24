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

"""Exercise integration package selection without compiling or running Go tests."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "hack/testing/shard-integration-tests.sh"
PREFIX = "sigs.k8s.io/kueue/"


class IntegrationSelectionTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)
        self.packages = self.directory / "packages"
        self.packages.write_text("".join(PREFIX + name + "\n" for name in ("a", "b", "c", "d")))
        self.durations = self.directory / "durations"
        self.durations.write_text("".join(PREFIX + row + "\n" for row in ("a 40", "b 30", "c 20", "d 10")))
        self.bin = self.directory / "bin"
        self.bin.mkdir()
        go = self.bin / "go"
        go.write_text('''#!/bin/bash
if [[ "$#" != 2 || "$1" != list || "$2" != "$SELECTION_PATTERN" ]]; then
    exit 42
fi
cat "$SELECTION_PACKAGES"
exit "${SELECTION_EXIT:-0}"
''')
        go.chmod(0o755)
        self.env = {key: value for key, value in os.environ.items()
                    if key not in ("MAKEFLAGS", "GNUMAKEFLAGS", "MAKEOVERRIDES",
                                   "INTEGRATION_TOTAL_SHARDS", "INTEGRATION_SHARD_INDEX",
                                   "INTEGRATION_FILTERS", "GINKGO_ARGS", "UNIT_TOTAL_SHARDS")}
        self.env.update(PATH=str(self.bin) + os.pathsep + os.environ["PATH"],
                        INTEGRATION_TEST_PACKAGE_DURATIONS=str(self.durations),
                        SELECTION_PACKAGES=str(self.packages),
                        SELECTION_PATTERN="./test/integration/singlecluster/...")

    def select(self, index, total, *args):
        return subprocess.run(["bash", str(SCRIPT), str(index), str(total), *args],
                              cwd=ROOT, env=self.env, text=True, capture_output=True)

    def test_longest_first_and_deterministic_ties(self):
        for names in (("a", "b", "c", "d"), ("d", "c", "b", "a")):
            self.packages.write_text("".join(PREFIX + name + "\n" for name in names))
            for shard, expected in enumerate(("./a\n./d\n", "./b\n./c\n")):
                with self.subTest(order=names, shard=shard):
                    result = self.select(shard, 2)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout, expected)
        self.durations.write_text("".join(PREFIX + name + " 10\n" for name in ("a", "b", "c", "d")))
        for shard, expected in enumerate(("./a\n./c\n", "./b\n./d\n")):
            result = self.select(shard, 2)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout, expected)

    def test_each_package_once_including_new_packages(self):
        self.packages.write_text(self.packages.read_text() + PREFIX + "new\n")
        # Stale duration entries must not become selected packages.
        self.durations.write_text(self.durations.read_text() + PREFIX + "deleted 50\n")
        for total in (1, 2, 4, 16):
            with self.subTest(shards=total):
                combined = []
                for shard in range(total):
                    result = self.select(shard, total)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn("sigs.k8s.io/kueue/new (30ms)", result.stderr)
                    combined.extend(result.stdout.splitlines())
                self.assertEqual(sorted(combined), ["./a", "./b", "./c", "./d", "./new"])

    def test_focused_target_and_lower_median(self):
        self.packages.write_text(PREFIX + "new\n" + PREFIX + "a\n")
        self.env["SELECTION_PATTERN"] = "./focused/..."
        result = self.select("00", "01", "./focused/...")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "./a\n./new\n")
        self.assertIn("sigs.k8s.io/kueue/new (20ms)", result.stderr)

    def test_invalid_parameters_produce_no_packages(self):
        for index, total in (("", ""), (-1, 4), (0, 0), (4, 4), (0, 17),
                             ("x", 4), (0, "1+1"), ("999999999999999999999", 4)):
            with self.subTest(index=index, total=total):
                result = self.select(index, total)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")

    def test_discovery_errors_produce_no_packages(self):
        for output, status in (("", "0"), (PREFIX + "a\n", "1")):
            with self.subTest(output=output, status=status):
                self.packages.write_text(output)
                self.env["SELECTION_EXIT"] = status
                result = self.select(0, 4)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")

    def test_invalid_weights_produce_no_packages(self):
        for contents in ("", "# comment only\n", PREFIX + "a nope\n", PREFIX + "a 0\n",
                         PREFIX + "a -1\n", PREFIX + "a 86400001\n", PREFIX + "a 1 extra\n",
                         PREFIX + "a 1\n" + PREFIX + "a 2\n", "invalid 10\n"):
            with self.subTest(contents=contents):
                self.durations.write_text(contents)
                result = self.select(0, 4)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")
        self.durations.unlink()
        result = self.select(0, 4)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")

    def test_checked_in_weights_preserve_discovered_packages(self):
        self.env.pop("INTEGRATION_TEST_PACKAGE_DURATIONS")
        packages = sorted({PREFIX + str(path.parent.relative_to(ROOT))
                           for path in (ROOT / "test/integration/singlecluster").rglob("*.go")})
        self.packages.write_text("\n".join(packages) + "\n")
        combined = []
        for shard in range(4):
            result = self.select(shard, 4)
            self.assertEqual(result.returncode, 0, result.stderr)
            combined.extend(result.stdout.splitlines())
        self.assertEqual(sorted(combined), ["./" + package.removeprefix(PREFIX) for package in packages])

    def test_make_preserves_filters_race_workers_and_kueuectl_dependency(self):
        self.packages.write_text(PREFIX + "test/integration/singlecluster/kueuectl\n" + PREFIX + "other\n")
        self.durations.write_text(PREFIX + "test/integration/singlecluster/kueuectl 40\n" + PREFIX + "other 10\n")
        ginkgo = self.bin / "ginkgo"
        ginkgo.write_text('''#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
Path(os.environ["SELECTION_ARGS"]).write_text(json.dumps(sys.argv[1:]))
''')
        ginkgo.chmod(0o755)
        top = self.bin / "ginkgo-top"
        top.write_text("#!/bin/bash\nexit 0\n")
        top.chmod(0o755)
        arguments = self.directory / "arguments.json"
        dependency = self.directory / "kueuectl-built"
        self.env["SELECTION_ARGS"] = str(arguments)
        makefile = self.directory / "Makefile"
        makefile.write_text(f'''include {ROOT}/hack/make/test.mk
.PHONY: compile-crd-manifests envtest ginkgo dep-crds ginkgo-top kueuectl
compile-crd-manifests envtest ginkgo dep-crds ginkgo-top:
\t@:
kueuectl:
\ttouch {dependency}
''')
        cases = {"test-integration": [],
                 "test-integration-baseline": ["--label-filter=!slow && !redundant"],
                 "test-integration-extended": ["--label-filter=slow || redundant"]}
        for target, filters in cases.items():
            for shard, package in ((0, "./test/integration/singlecluster/kueuectl"), (1, "./other")):
                with self.subTest(target=target, shard=shard):
                    dependency.unlink(missing_ok=True)
                    result = subprocess.run(
                        ["make", "--no-print-directory", "-f", str(makefile), target,
                         f"PROJECT_DIR={ROOT}", f"BIN_DIR={self.bin}", f"GINKGO={ginkgo}",
                         f"ARTIFACTS={self.directory}/artifacts", "KUBEBUILDER_ASSETS=/unused",
                         "INTEGRATION_TOTAL_SHARDS=2", f"INTEGRATION_SHARD_INDEX={shard}",
                         "INTEGRATION_NPROCS=5", "GINKGO_ARGS=", "GOFLAGS="],
                        cwd=ROOT, env=self.env, text=True, capture_output=True)
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertEqual(json.loads(arguments.read_text()), filters + [
                        "-procs=5", "--race", "--json-report=integration.json",
                        "--output-interceptor-mode=none", f"--output-dir={self.directory}/artifacts",
                        "-v", package])
                    self.assertEqual(dependency.exists(), shard == 0)


if __name__ == "__main__":
    unittest.main()
