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

import base64
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import provenance

SCRIPT = Path(__file__).resolve().parent / "wait_for_images.sh"

TAG = "v0.21.0"
CHART_VERSION = "0.21.0"
COMMIT = "0123456789abcdef0123456789abcdef01234567"
OTHER_COMMIT = "fedcba9876543210fedcba9876543210fedcba98"
# The tag object of an annotated tag. It is not a commit, so a script that does not
# peel the tag never matches a statement that records COMMIT.
TAG_OBJECT = "b" * 40
DIGEST_HEX = "7".rjust(64, "0")
DIGEST = f"sha256:{DIGEST_HEX}"
REGISTRY = "us-central1-docker.pkg.dev/k8s-staging-images/kueue"
IMAGES = ["kueue", "kueueviz-backend", "kueueviz-frontend", "kueue-populator", "kueue-priority-booster"]
CHARTS = ["kueue", "kueue-populator", "kueue-priority-booster"]
# The five images and the three charts, the artifacts attested in KEP-1466.
EXPECTED_REFS = [f"{REGISTRY}/{image}:{TAG}" for image in IMAGES] + [
    f"{REGISTRY}/charts/{chart}:{CHART_VERSION}" for chart in CHARTS
]
IDENTITY = "kueue-sa@k8s-staging-images.iam.gserviceaccount.com"
NEVER = 10**6
# Resolved before the stub directory is put first on PATH, so a hung stub can exec the real sleep.
REAL_SLEEP = shutil.which("sleep") or ""
HAS_REAL_TIMEOUT = bool(shutil.which("timeout") and REAL_SLEEP)

# Stubs replace the real tools on PATH. Each records its arguments under STUB_DIR.
# Time is a fake clock in STUB_DIR/clock. The script reads it through the date stub, and the
# sleep, cosign, crane and git stubs advance it, so timeouts do not depend on wall time.
# With HANG_EXIT set, a hung git or crane call exits at once with that status, as the fake
# `timeout` reports a killed call, so no real time passes.
STUBS = {
    "crane": r"""#!/bin/sh
echo "$*" >> "$STUB_DIR/crane.calls"
calls=$(wc -l < "$STUB_DIR/crane.calls")
if [ "$calls" -gt "$CRANE_HANG_AFTER_CALLS" ] && [ "$calls" -le $(( CRANE_HANG_AFTER_CALLS + CRANE_HANG_COUNT )) ]; then
  echo $(( $(cat "$STUB_DIR/clock") + CRANE_HANG_ADVANCE )) > "$STUB_DIR/clock"
  [ -z "$HANG_EXIT" ] || exit "$HANG_EXIT"
  exec "$REAL_SLEEP" 60
fi
echo "sha256:$DIGEST_HEX"
""",
    "curl": "#!/bin/sh\nexit 1\n",
    "date": r"""#!/bin/sh
cat "$STUB_DIR/clock"
""",
    "sleep": r"""#!/bin/sh
echo $(( $(cat "$STUB_DIR/clock") + $1 )) > "$STUB_DIR/clock"
""",
    "git": r"""#!/bin/sh
echo "$*" >> "$STUB_DIR/git.calls"
calls=$(wc -l < "$STUB_DIR/git.calls")
# A hung call advances the fake clock, then blocks. Each hang waits the real per-call limit,
# because GNU timeout kills the stub when that limit fires, unless HANG_EXIT is set, in which
# case the stub exits with that status at once.
if [ "$calls" -gt "$GIT_HANG_AFTER_CALLS" ] && [ "$calls" -le $(( GIT_HANG_AFTER_CALLS + GIT_HANG_COUNT )) ]; then
  echo $(( $(cat "$STUB_DIR/clock") + GIT_HANG_ADVANCE )) > "$STUB_DIR/clock"
  [ -z "$HANG_EXIT" ] || exit "$HANG_EXIT"
  exec "$REAL_SLEEP" 60
fi
if [ "$GIT_DELAY" -gt 0 ] && [ "$calls" -gt "$GIT_DELAY_AFTER_CALLS" ]; then
  echo $(( $(cat "$STUB_DIR/clock") + GIT_DELAY )) > "$STUB_DIR/clock"
fi
if [ "$calls" -gt "$GIT_MOVES_AFTER_CALLS" ]; then commit="$GIT_TAG_AFTER"; else commit="$GIT_TAG_BEFORE"; fi
[ -n "$commit" ] || exit 0
shift
for ref in "$@"; do
  case "$ref" in
    *'^{}')
      if [ "$GIT_ANNOTATED" = 1 ]; then printf '%s\t%s\n' "$commit" "$ref"; fi
      ;;
    *)
      if [ "$GIT_ANNOTATED" = 1 ]; then object="$TAG_OBJECT"; else object="$commit"; fi
      printf '%s\t%s\n' "$object" "$ref"
      ;;
  esac
done
""",
    "timeout": r"""#!/bin/sh
echo "$1" >> "$STUB_DIR/timeout.calls"
shift
exec "$@"
""",
    "cosign": r"""#!/bin/sh
echo "$*" >> "$STUB_DIR/cosign.calls"
calls=$(wc -l < "$STUB_DIR/cosign.calls")
if [ "$COSIGN_DELAY" -gt 0 ] && [ "$calls" -gt "$COSIGN_DELAY_AFTER_CALLS" ]; then
  echo $(( $(cat "$STUB_DIR/clock") + COSIGN_DELAY )) > "$STUB_DIR/clock"
fi
if [ "$calls" -gt "$COSIGN_HANG_AFTER_CALLS" ]; then
  echo $(( $(cat "$STUB_DIR/clock") + 1000 )) > "$STUB_DIR/clock"
  exec "$REAL_SLEEP" 60
fi
if [ -n "$COSIGN_FORCED_EXIT" ]; then
  echo "$COSIGN_ERROR" >&2
  exit "$COSIGN_FORCED_EXIT"
fi
if [ "$calls" -le "$COSIGN_FAILING_CALLS" ]; then
  echo "$COSIGN_ERROR" >&2
  exit 1
fi
cat "$ATTESTATION_FILE"
""",
}


def _attestation(commit: str = COMMIT, build_type: str | None = None) -> str:
    """Return one cosign verify-attestation output line for a build of TAG at commit.

    The line has the shape of a DSSE envelope: payloadType, base64 payload and signatures.
    build_type replaces the buildType of the predicate when it is set.
    """
    predicate = provenance.predicate(TAG, commit, "build-123", "k8s-staging-images", "123456789012")
    if build_type is not None:
        predicate["buildDefinition"]["buildType"] = build_type
    statement = {
        "_type": "https://in-toto.io/Statement/v1",
        "subject": [{"name": "kueue", "digest": {"sha256": DIGEST_HEX}}],
        "predicateType": provenance.PREDICATE_TYPE,
        "predicate": predicate,
    }
    payload = base64.b64encode(json.dumps(statement).encode("utf-8")).decode("ascii")
    envelope = {
        "payloadType": "application/vnd.in-toto+json",
        "payload": payload,
        "signatures": [{"keyid": "", "sig": "MEUCIQDdummysignatureforfixture"}],
    }
    return json.dumps(envelope)


class WaitForImagesTest(unittest.TestCase):
    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.state = Path(tmp.name) / "state"
        self.state.mkdir()
        self.bin = Path(tmp.name) / "bin"
        self.bin.mkdir()
        for name, body in STUBS.items():
            path = self.bin / name
            path.write_text(body)
            path.chmod(0o755)

    def run_script(
        self,
        args: list[str],
        *,
        attestation: str | None = None,
        attested_commit: str = COMMIT,
        tag_before: str = COMMIT,
        tag_after: str = COMMIT,
        tag_moves_after_calls: int = NEVER,
        annotated: bool = False,
        cosign_failing_calls: int = 0,
        cosign_forced_exit: int | None = None,
        cosign_delay: int = 0,
        cosign_delay_after_calls: int = 0,
        cosign_hang_after_calls: int = NEVER,
        cosign_error: str = "Error: no matching attestations found for the given digest",
        crane_hang_after_calls: int = NEVER,
        crane_hang_count: int = NEVER,
        crane_hang_advance: int = 1000,
        git_hang_after_calls: int = NEVER,
        git_hang_count: int = NEVER,
        git_hang_advance: int = 1000,
        git_delay: int = 0,
        git_delay_after_calls: int = 0,
        hang_exit: int | None = None,
        path: str | None = None,
    ) -> subprocess.CompletedProcess:
        attestation_file = self.state / "attestation.json"
        attestation_file.write_text(attestation or _attestation(attested_commit))
        (self.state / "clock").write_text("1000000\n")
        env = {
            **os.environ,
            "PATH": path if path is not None else f"{self.bin}{os.pathsep}{os.environ['PATH']}",
            "STUB_DIR": str(self.state),
            "ATTESTATION_FILE": str(attestation_file),
            "GIT_TAG_BEFORE": tag_before,
            "GIT_TAG_AFTER": tag_after,
            "GIT_MOVES_AFTER_CALLS": str(tag_moves_after_calls),
            "GIT_ANNOTATED": "1" if annotated else "0",
            "TAG_OBJECT": TAG_OBJECT,
            "COSIGN_FAILING_CALLS": str(cosign_failing_calls),
            "COSIGN_FORCED_EXIT": "" if cosign_forced_exit is None else str(cosign_forced_exit),
            "COSIGN_DELAY": str(cosign_delay),
            "COSIGN_DELAY_AFTER_CALLS": str(cosign_delay_after_calls),
            "COSIGN_HANG_AFTER_CALLS": str(cosign_hang_after_calls),
            "COSIGN_ERROR": cosign_error,
            "GIT_HANG_AFTER_CALLS": str(git_hang_after_calls),
            "GIT_HANG_COUNT": str(git_hang_count),
            "GIT_HANG_ADVANCE": str(git_hang_advance),
            "GIT_DELAY": str(git_delay),
            "GIT_DELAY_AFTER_CALLS": str(git_delay_after_calls),
            "CRANE_HANG_AFTER_CALLS": str(crane_hang_after_calls),
            "CRANE_HANG_COUNT": str(crane_hang_count),
            "CRANE_HANG_ADVANCE": str(crane_hang_advance),
            "DIGEST_HEX": DIGEST_HEX,
            "HANG_EXIT": "" if hang_exit is None else str(hang_exit),
            "REAL_SLEEP": REAL_SLEEP,
        }
        return subprocess.run(
            ["bash", str(SCRIPT), *args],
            env=env,
            text=True,
            capture_output=True,
            timeout=120,
        )

    def calls(self, tool: str) -> list[str]:
        path = self.state / f"{tool}.calls"
        if not path.exists():
            return []
        return path.read_text().splitlines()

    def test_passes_when_attestations_record_tag_and_commit(self) -> None:
        result = self.run_script(["--check-provenance", "--timeout", "10s", TAG])
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        cosign = self.calls("cosign")
        self.assertEqual(len(EXPECTED_REFS), len(cosign), cosign)
        for ref in EXPECTED_REFS:
            self.assertTrue(
                any(f"{ref}@{DIGEST}" in call for call in cosign),
                f"no cosign call for {ref}@{DIGEST}",
            )
        for call in cosign:
            self.assertIn("--type slsaprovenance1", call)
            self.assertIn(f"--certificate-identity {IDENTITY}", call)
            self.assertIn("--certificate-oidc-issuer https://accounts.google.com", call)
        # One call resolves the tag for the poll and one rechecks it before the poll passes.
        self.assertEqual(2, len(self.calls("git")))
        self.assertIn("refs/tags/v0.21.0^{}", self.calls("git")[0])

    def test_annotated_tag_uses_peeled_commit(self) -> None:
        result = self.run_script(["--check-provenance", "--timeout", "10s", TAG], annotated=True)
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertEqual(len(EXPECTED_REFS), len(self.calls("cosign")))

    def test_keeps_polling_until_tag_moves(self) -> None:
        # Each poll sleeps 5 fake seconds, so the tag moves on the third poll.
        result = self.run_script(
            ["--check-provenance", "--timeout", "30s", TAG],
            attested_commit=OTHER_COMMIT,
            tag_before=COMMIT,
            tag_after=OTHER_COMMIT,
            tag_moves_after_calls=2,
        )
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertIn("NOT_READY", result.stdout)
        self.assertGreaterEqual(len(self.calls("git")), 3)

    def test_keeps_polling_without_verified_attestation(self) -> None:
        result = self.run_script(
            ["--check-provenance", "--timeout", "10s", TAG],
            cosign_failing_calls=1,
        )
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertIn("No verified SLSA provenance attestation yet: Error: no matching attestations", result.stdout)
        self.assertEqual(1, result.stdout.count("No verified SLSA provenance attestation yet"))

    def test_fails_at_once_on_mismatched_build_type(self) -> None:
        result = self.run_script(
            ["--check-provenance", "--timeout", "10s", TAG],
            attestation=_attestation(build_type="https://example.com/other"),
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertIn("!!! Error: SLSA provenance check failed for", result.stdout)
        self.assertIn("buildType", result.stdout)
        self.assertEqual(1, len(self.calls("cosign")))
        self.assertNotIn("Try again", result.stdout)

    def test_fails_at_once_on_cosign_usage_error(self) -> None:
        # cobra prints the diagnostic as "Error: <msg>", then the log repeats it with a timestamp.
        cases = {
            "unknown flag": "Error: unknown flag: --certificate-identity",
            "unknown shorthand flag": "Error: unknown shorthand flag: 't' in -t",
            "flag needs an argument": "Error: flag needs an argument: --type",
            "invalid argument": 'Error: invalid argument "x" for "--timeout" flag: time: invalid duration "x"',
            "invalid predicate type": "Error: invalid predicate type: foo",
        }
        for name, error in cases.items():
            with self.subTest(name):
                (self.state / "cosign.calls").unlink(missing_ok=True)
                message = error.removeprefix("Error: ")
                result = self.run_script(
                    ["--check-provenance", "--timeout", "10s", TAG],
                    cosign_failing_calls=NEVER,
                    cosign_error=f"{error}\n2026/12/06 10:00:00 error during command execution: {message}",
                )
                self.assertEqual(1, result.returncode, result.stdout + result.stderr)
                self.assertIn("!!! Error: cosign verify-attestation rejected its arguments for", result.stdout)
                self.assertEqual(1, len(self.calls("cosign")))
                self.assertNotIn("Try again", result.stdout)

    def test_reports_cosign_timeout_as_reason(self) -> None:
        # The limit is capped to the 3s timeout, not 120s.
        result = self.run_script(
            ["--check-provenance", "--timeout", "3s", TAG],
            cosign_forced_exit=124,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        # The first poll runs at the start of the budget, so its reason is logged. Polls after
        # the deadline make no calls, so the first poll's reason is kept.
        reason = r"cosign verify-attestation timed out after 3s"
        self.assertRegex(result.stdout, rf"No verified SLSA provenance attestation yet: {reason}")
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)

    def test_caps_each_call_to_time_left_before_timeout(self) -> None:
        result = self.run_script(["--check-provenance", "--timeout", "5s", TAG])
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        limits = [int(line) for line in self.calls("timeout")]
        # Two git calls resolve the tag. Each image and chart is checked with crane and then
        # verified with cosign, and each of those calls is bounded by timeout.
        self.assertEqual(2 + 2 * len(EXPECTED_REFS), len(limits), limits)
        self.assertTrue(all(limit <= 5 for limit in limits), limits)

    def test_skips_crane_and_cosign_once_timeout_has_passed(self) -> None:
        # The delay advances the fake clock past the 2s timeout during the first cosign call,
        # so the second image is not checked: neither crane nor cosign runs for it.
        result = self.run_script(
            ["--check-provenance", "--timeout", "2s", TAG],
            cosign_delay=2,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertEqual(1, len(self.calls("crane")))
        self.assertEqual(1, len(self.calls("cosign")))
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn(f"{REGISTRY}/kueueviz-backend:{TAG} for commit {COMMIT}: not checked before the timeout", error_lines[0])

    def test_timeout_labels_reason_from_previous_poll(self) -> None:
        # The first poll finds no attestation for kueue. The second poll passes kueue after the
        # delay, so the timeout cuts off kueueviz-backend and the message keeps the earlier reason.
        # The delay advances the fake clock past the 6s timeout, whatever the first poll took.
        result = self.run_script(
            ["--check-provenance", "--timeout", "6s", TAG],
            cosign_failing_calls=1,
            cosign_delay=7,
            cosign_delay_after_calls=1,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertEqual(2, len(self.calls("cosign")))
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn(
            f"{REGISTRY}/kueueviz-backend:{TAG} for commit {COMMIT}: not checked before the timeout; "
            f"previous poll: {REGISTRY}/kueue:{TAG}@{DIGEST}",
            error_lines[0],
        )

    def test_keeps_polling_on_cosign_error_quoting_usage_text(self) -> None:
        # A registry 503 can quote usage text in its body. Only the start of the Error line counts.
        registry_error = (
            "Error: GET https://us-central1-docker.pkg.dev/v2/k8s-staging-images/kueue/kueue/manifests: "
            "unexpected status code 503 Service Unavailable: invalid predicate type; unknown flag: --type"
        )
        result = self.run_script(
            ["--check-provenance", "--timeout", "10s", TAG],
            cosign_failing_calls=1,
            cosign_error=f"{registry_error}\n2026/12/06 10:00:00 error during command execution: {registry_error}",
        )
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertNotIn("rejected its arguments", result.stdout)
        self.assertEqual(len(EXPECTED_REFS) + 1, len(self.calls("cosign")))
        self.assertEqual(1, result.stdout.count("Try again in 5 seconds..."), result.stdout)

    def test_cosign_timeout_is_not_a_usage_error(self) -> None:
        result = self.run_script(
            ["--check-provenance", "--timeout", "3s", TAG],
            cosign_forced_exit=124,
            cosign_error="Error: unknown flag: --type",
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertNotIn("rejected its arguments", result.stdout)
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn("cosign verify-attestation timed out after 3s", error_lines[0])

    @unittest.skipUnless(HAS_REAL_TIMEOUT, "GNU timeout and sleep are required")
    def test_timeout_keeps_previous_reason_when_cosign_is_interrupted(self) -> None:
        # The second poll's cosign call hangs. GNU timeout kills it after the 2s left on the clock.
        (self.bin / "timeout").unlink()
        result = self.run_script(
            ["--check-provenance", "--timeout", "7s", TAG],
            cosign_failing_calls=1,
            cosign_hang_after_calls=1,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertEqual(2, len(self.calls("cosign")))
        previous = (
            f"{REGISTRY}/kueue:{TAG}@{DIGEST} for commit {COMMIT}: no verified attestation: "
            "Error: no matching attestations found for the given digest"
        )
        expected = (
            f"{REGISTRY}/kueue:{TAG}@{DIGEST} for commit {COMMIT}: "
            "cosign verify-attestation was interrupted by the timeout after 2s; "
            f"previous poll: {previous}"
        )
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn(expected, error_lines[0])

    @unittest.skipUnless(HAS_REAL_TIMEOUT, "GNU timeout and sleep are required")
    def test_timeout_keeps_previous_reason_when_crane_is_interrupted(self) -> None:
        # The second poll's crane digest call hangs. GNU timeout kills it after the 2s left on the clock.
        (self.bin / "timeout").unlink()
        result = self.run_script(
            ["--check-provenance", "--timeout", "7s", TAG],
            cosign_failing_calls=1,
            crane_hang_after_calls=1,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertEqual(1, len(self.calls("cosign")))
        previous = (
            f"{REGISTRY}/kueue:{TAG}@{DIGEST} for commit {COMMIT}: no verified attestation: "
            "Error: no matching attestations found for the given digest"
        )
        expected = (
            f"{REGISTRY}/kueue:{TAG} for commit {COMMIT}: "
            "crane digest was interrupted by the timeout after 2s; "
            f"previous poll: {previous}"
        )
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn(expected, error_lines[0])

    @unittest.skipUnless(HAS_REAL_TIMEOUT, "GNU timeout and sleep are required")
    def test_timeout_keeps_previous_reason_when_tag_lookup_is_interrupted(self) -> None:
        # The second poll's tag lookup hangs, so the timeout cuts it short.
        (self.bin / "timeout").unlink()
        result = self.run_script(
            ["--check-provenance", "--timeout", "7s", TAG],
            cosign_failing_calls=1,
            git_hang_after_calls=1,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertEqual(1, len(self.calls("cosign")))
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        error = error_lines[0]
        self.assertIn(
            f"lookup of tag {TAG} in https://github.com/kubernetes-sigs/kueue was interrupted by the timeout; "
            f"previous poll: {REGISTRY}/kueue:{TAG}@{DIGEST} for commit {COMMIT}: "
            "no verified attestation: Error: no matching attestations found for the given digest",
            error,
        )
        self.assertNotIn("could not be resolved", error)

    @unittest.skipUnless(HAS_REAL_TIMEOUT, "GNU timeout and sleep are required")
    def test_reports_interrupted_tag_recheck(self) -> None:
        # All artifacts pass, and the last one ends at 8s. The recheck's tag lookup then hangs.
        (self.bin / "timeout").unlink()
        result = self.run_script(
            ["--check-provenance", "--timeout", "10s", TAG],
            cosign_delay=8,
            cosign_delay_after_calls=len(EXPECTED_REFS) - 1,
            git_hang_after_calls=1,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn(
            f"artifacts verified for commit {COMMIT}, but the recheck of tag {TAG} was interrupted by the timeout",
            error_lines[0],
        )
        self.assertNotIn("could not be resolved", error_lines[0])

    def test_times_out_when_tag_recheck_ends_after_deadline(self) -> None:
        # All artifacts pass without using fake time. The recheck's tag lookup then takes 11s, so
        # it returns after the 10s timeout. The poll is rejected, and the wait ends without another poll.
        result = self.run_script(
            ["--check-provenance", "--timeout", "10s", TAG],
            git_delay=11,
            git_delay_after_calls=1,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn(
            f"artifacts verified for commit {COMMIT}, but the recheck of tag {TAG} finished after the timeout",
            error_lines[0],
        )
        self.assertEqual(2, len(self.calls("git")))
        self.assertNotIn("Try again", result.stdout)

    def test_keeps_polling_when_tag_lookup_times_out(self) -> None:
        # The first lookup is given the 60s limit, which is less than the 100s timeout, so the
        # fake timeout kills it (HANG_EXIT 124) after 60 fake seconds. The timeout has not passed,
        # so the next poll runs 5 fake seconds later and passes.
        result = self.run_script(
            ["--check-provenance", "--timeout", "100s", TAG],
            git_hang_after_calls=0,
            git_hang_count=1,
            git_hang_advance=60,
            hang_exit=124,
        )
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertEqual("60", self.calls("timeout")[0])
        self.assertIn(
            f'Lookup of release tag "{TAG}" in https://github.com/kubernetes-sigs/kueue timed out.',
            result.stdout,
        )
        self.assertNotIn("could not be resolved", result.stdout)
        self.assertEqual(len(EXPECTED_REFS), len(self.calls("cosign")))

    def test_keeps_polling_when_tag_recheck_times_out(self) -> None:
        # The recheck of the first poll is given the 60s limit, which is less than the 100s
        # timeout, so the fake timeout kills it (HANG_EXIT 124) after 60 fake seconds. The
        # timeout has not passed, so the second poll runs and passes.
        result = self.run_script(
            ["--check-provenance", "--timeout", "100s", TAG],
            git_hang_after_calls=1,
            git_hang_count=1,
            git_hang_advance=60,
            hang_exit=124,
        )
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertIn(f'Recheck of release tag "{TAG}" timed out; checking again.', result.stdout)
        self.assertNotIn("could not be resolved", result.stdout)
        self.assertEqual(1, result.stdout.count("Try again in 5 seconds..."), result.stdout)
        # Both polls verify every artifact, and only the first poll's recheck hangs.
        self.assertEqual(2 * len(EXPECTED_REFS), len(self.calls("cosign")))
        self.assertEqual(4, len(self.calls("git")))

    def test_keeps_polling_when_crane_digest_times_out(self) -> None:
        # The first crane digest call is given the 60s limit, which is less than the 100s timeout,
        # so the fake timeout kills it (HANG_EXIT 124) after 60 fake seconds. The next poll runs
        # 5 fake seconds later and passes.
        result = self.run_script(
            ["--check-provenance", "--timeout", "100s", TAG],
            crane_hang_after_calls=0,
            crane_hang_count=1,
            crane_hang_advance=60,
            hang_exit=124,
        )
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertIn(f'Digest lookup of "{REGISTRY}/kueue:{TAG}" timed out.', result.stdout)
        self.assertNotIn("is not found", result.stdout)
        self.assertEqual(len(EXPECTED_REFS), len(self.calls("cosign")))

    def test_rejects_poll_when_tag_moves_while_verifying(self) -> None:
        # The attestations of both commits are served, so each poll finds a pass for the commit it resolved.
        attestations = "\n".join([_attestation(COMMIT), _attestation(OTHER_COMMIT)])
        result = self.run_script(
            ["--check-provenance", "--timeout", "10s", TAG],
            attestation=attestations,
            tag_before=COMMIT,
            tag_after=OTHER_COMMIT,
            tag_moves_after_calls=1,
        )
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertIn(f'Release tag "{TAG}" moved from {COMMIT} to {OTHER_COMMIT} while verifying', result.stdout)
        self.assertEqual(1, result.stdout.count("Try again in 5 seconds..."), result.stdout)
        # Two polls: each resolves the tag, verifies every artifact, and rechecks the tag.
        self.assertEqual(2 * len(EXPECTED_REFS), len(self.calls("cosign")))
        self.assertEqual(4, len(self.calls("git")))

    def test_passes_when_one_attestation_passes_beside_a_stale_one(self) -> None:
        stale_and_current = "\n".join([_attestation(OTHER_COMMIT), _attestation(COMMIT)])
        result = self.run_script(
            ["--check-provenance", "--timeout", "10s", TAG],
            attestation=stale_and_current,
        )
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertIn("NOT_READY", result.stdout)
        self.assertEqual(len(EXPECTED_REFS), len(self.calls("cosign")))

    def test_fails_when_one_attestation_fails_beside_a_passing_one(self) -> None:
        passing_and_malformed = "\n".join(
            [_attestation(COMMIT), _attestation(COMMIT, build_type="https://example.com/other")]
        )
        result = self.run_script(
            ["--check-provenance", "--timeout", "10s", TAG],
            attestation=passing_and_malformed,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertIn("!!! Error: SLSA provenance check failed for", result.stdout)
        self.assertEqual(1, len(self.calls("cosign")))

    def test_timeout_names_digest_ref_and_commits_last_seen(self) -> None:
        result = self.run_script(
            ["--check-provenance", "--timeout", "3s", TAG],
            attested_commit=OTHER_COMMIT,
            tag_before=COMMIT,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        error = error_lines[0]
        self.assertIn(f"{REGISTRY}/kueue:{TAG}@{DIGEST}", error)
        self.assertIn(COMMIT, error)
        self.assertIn(OTHER_COMMIT, error)

    def test_truncates_cosign_reason_in_timeout_message(self) -> None:
        # The deadline comes from the fake clock: the second poll starts after the 5s sleep.
        long_error = "Error: " + "x" * 500
        result = self.run_script(
            ["--check-provenance", "--timeout", "3s", TAG],
            cosign_failing_calls=NEVER,
            cosign_error=long_error,
        )
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn("... (truncated)", error_lines[0])
        self.assertNotIn("x" * 201, error_lines[0])
        # The log line of the poll keeps the full reason.
        self.assertIn("x" * 500, result.stdout)

    def test_waits_while_tag_is_not_on_remote(self) -> None:
        result = self.run_script(["--check-provenance", "--timeout", "3s", TAG], tag_before="")
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertIn("could not be resolved", result.stdout)
        error_lines = [line for line in result.stdout.splitlines() if line.startswith("!!! Error: Timed out")]
        self.assertEqual(1, len(error_lines), result.stdout)
        self.assertIn(f"tag {TAG} could not be resolved in https://github.com/kubernetes-sigs/kueue", error_lines[0])
        self.assertEqual([], self.calls("cosign"))

    def test_without_flag_makes_no_provenance_calls(self) -> None:
        result = self.run_script([TAG], attested_commit=OTHER_COMMIT)
        self.assertEqual(0, result.returncode, result.stdout + result.stderr)
        self.assertEqual([], self.calls("cosign"))
        self.assertEqual([], self.calls("git"))
        self.assertEqual([], self.calls("timeout"))
        self.assertNotIn("SLSA", result.stdout)

    def test_rejects_check_provenance_with_prod(self) -> None:
        result = self.run_script(["--prod", "--check-provenance", TAG])
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertIn("--check-provenance applies to staging images only", result.stdout)
        self.assertEqual([], self.calls("cosign"))

    def test_requires_timeout_with_check_provenance(self) -> None:
        # Without GNU timeout on PATH, the script stops before any provenance call.
        (self.bin / "timeout").unlink()
        (self.bin / "python3").symlink_to(sys.executable)
        (self.bin / "bash").symlink_to(shutil.which("bash"))
        result = self.run_script(["--check-provenance", "--timeout", "10s", TAG], path=str(self.bin))
        self.assertEqual(1, result.returncode, result.stdout + result.stderr)
        self.assertIn("!!! timeout is not installed. It is required by --check-provenance.", result.stdout)
        self.assertEqual([], self.calls("cosign"))


if __name__ == "__main__":
    unittest.main()
