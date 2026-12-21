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

"""Exercise installer reuse, release formats, and failures without network access."""

import hashlib
from http.client import HTTPResponse, IncompleteRead
import importlib.util
import io
import itertools
import os
from pathlib import Path
import re
import shutil
import ssl
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import call, patch
from urllib.error import HTTPError, URLError

SPEC = importlib.util.spec_from_file_location("installer", Path(__file__).with_name("install.py"))
installer = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(installer)
VERSION_SPEC = importlib.util.spec_from_file_location(
    "module_version", Path(__file__).with_name("module_version.py")
)
module_version = importlib.util.module_from_spec(VERSION_SPEC)
VERSION_SPEC.loader.exec_module(module_version)


class FakeSocket:
    def __init__(self, data):
        self.data = data

    def makefile(self, *args):
        return io.BytesIO(self.data)


def http_response(body, declared_length=None):
    """Build a real HTTPResponse; a larger declared length simulates a mid-body close."""
    if declared_length is None:
        declared_length = len(body)
    head = f"HTTP/1.1 200 OK\r\nContent-Length: {declared_length}\r\n\r\n"
    response = HTTPResponse(FakeSocket(head.encode() + body))
    response.begin()
    return response


CALLER_MAKE_SETTINGS = ("MAKEFLAGS", "GNUMAKEFLAGS", "MAKELEVEL")


def nested_make_env(**settings):
    inherited = {
        name: value for name, value in os.environ.items() if name not in CALLER_MAKE_SETTINGS
    }
    return {**inherited, **settings}


class InstallTest(unittest.TestCase):
    def test_reuse_and_upgrade(self):
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
        ):
            binary = Path(temp) / "kind"
            with patch.object(installer, "release_binary", return_value=b"binary") as download:
                installer.install("kind", "v1", binary)
                installer.install("kind", "v1", binary)
                self.assertEqual(download.call_count, 1)
                installer.install("kind", "v2", binary)
                self.assertEqual(download.call_count, 2)
                with patch.object(
                    installer.subprocess, "check_output", return_value="darwin\narm64\n"
                ):
                    installer.install("kind", "v2", binary)
                    installer.install("kind", "v2", binary)
                self.assertEqual(download.call_count, 3)
                binary.unlink()
                installer.install("kind", "v2", binary)
                self.assertEqual(download.call_count, 4)

    def test_failed_upgrade_preserves_installed_version(self):
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
        ):
            binary = Path(temp) / "kind"
            binary.write_bytes(b"old")
            with (
                patch.object(
                    installer, "release_binary", side_effect=ValueError("SHA256 mismatch")
                ),
                patch.object(installer, "install_source") as source,
            ):
                with self.assertRaisesRegex(ValueError, "SHA256 mismatch"):
                    installer.install("kind", "v2", binary)
                source.assert_not_called()
            self.assertEqual(binary.read_bytes(), b"old")
            self.assertFalse(binary.with_name("kind.release-version").exists())

    def test_kind_uses_per_asset_checksum_without_api(self):
        content = b"release binary"
        checksum = hashlib.sha256(content).hexdigest().encode()
        with patch.object(installer, "download", side_effect=[checksum, content]) as download:
            self.assertEqual(installer.release_binary("kind", "v1", "linux", "amd64"), content)
            self.assertEqual(
                download.call_args_list,
                [
                    call(
                        "https://github.com/kubernetes-sigs/kind/releases/download/v1/kind-linux-amd64.sha256sum"
                    ),
                    call(
                        "https://github.com/kubernetes-sigs/kind/releases/download/v1/kind-linux-amd64"
                    ),
                ],
            )

    def test_corrupt_binary_is_rejected(self):
        with patch.object(
            installer,
            "download",
            side_effect=[hashlib.sha256(b"correct").hexdigest().encode(), b"corrupt"],
        ):
            with self.assertRaisesRegex(ValueError, "SHA256 mismatch"):
                installer.release_binary("kind", "v1", "linux", "amd64")

    def test_older_release_checksums(self):
        content = b"old binary"
        for checksum in (
            hashlib.sha256(content).hexdigest() + "  mdtoc-amd64-linux",
            "SHA256 (mdtoc-amd64-linux) = " + hashlib.sha256(content).hexdigest(),
        ):
            with self.subTest(checksum=checksum):
                with patch.object(installer, "download", side_effect=[checksum.encode(), content]):
                    self.assertEqual(
                        installer.release_binary("mdtoc", "v1", "linux", "amd64"), content
                    )

    def test_unavailable_release_binary_falls_back_to_source(self):
        checksum = f"{'a' * 64}  mdtoc-amd64-linux\n".encode()
        missing = HTTPError("https://github.com/example/release", 404, "not found", {}, None)
        other_host = f"{'a' * 64}  mdtoc-arm64-linux\n".encode()
        for responses in ([missing], [checksum, missing], [other_host]):
            with (
                self.subTest(responses=responses),
                tempfile.TemporaryDirectory() as temp,
                patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
            ):
                binary = Path(temp) / "mdtoc"
                with (
                    patch.object(installer, "download", side_effect=responses),
                    patch.object(installer, "install_source") as source,
                ):
                    installer.install("mdtoc", "v1", binary)
                    source.assert_called_once_with("mdtoc", "v1", binary)
                self.assertEqual(
                    binary.with_name("mdtoc.release-version").read_text(),
                    "v1 linux/amd64\nsource\n",
                )

    def test_install_errors_do_not_fall_back_to_source(self):
        checksum = f"{hashlib.sha256(b'correct').hexdigest()}  mdtoc-amd64-linux\n".encode()
        cases = {
            "checksum mismatch": ([checksum, b"corrupt"], ValueError),
            "invalid manifest": ([b"invalid checksum"], ValueError),
            "forbidden": ([HTTPError("url", 403, "forbidden", {}, None)], HTTPError),
            "bad request": ([HTTPError("url", 400, "bad request", {}, None)], HTTPError),
            "unauthorized": ([HTTPError("url", 401, "unauthorized", {}, None)], HTTPError),
        }
        for name, (responses, error) in cases.items():
            with (
                self.subTest(name=name),
                tempfile.TemporaryDirectory() as temp,
                patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
            ):
                binary = Path(temp) / "mdtoc"
                with (
                    patch.object(installer, "download", side_effect=responses),
                    patch.object(installer, "install_source") as source,
                ):
                    with self.assertRaises(error):
                        installer.install("mdtoc", "v1", binary)
                    source.assert_not_called()
                self.assertFalse(binary.with_name("mdtoc.release-version").exists())

    def test_network_failure_uses_source_without_repeating_release_requests(self):
        errors = {
            "request timeout": HTTPError("url", 408, "timeout", {}, None),
            "rate limit": HTTPError("url", 429, "rate limit", {}, None),
            "server error": HTTPError("url", 500, "server error", {}, None),
            "bad gateway": HTTPError("url", 502, "bad gateway", {}, None),
            "unavailable": HTTPError("url", 503, "unavailable", {}, None),
            "gateway timeout": HTTPError("url", 504, "gateway timeout", {}, None),
            "expired signed link": HTTPError("url", 618, "jwt:expired", {}, None),
            "connection failure": URLError("connection failed"),
            "timeout": TimeoutError("timed out"),
            "incomplete response": installer.HTTPException("incomplete response"),
            "connection reset": ConnectionError("reset"),
        }
        checksum = f"{'a' * 64}  mdtoc-amd64-linux\n".encode()
        for stage in ("checksum", "binary"):
            for name, error in errors.items():
                with (
                    self.subTest(stage=stage, error=name),
                    tempfile.TemporaryDirectory() as temp,
                    patch.object(
                        installer.subprocess, "check_output", return_value="linux\namd64\n"
                    ),
                ):
                    binary = Path(temp) / "mdtoc"

                    def source(*args):
                        binary.write_bytes(b"source binary")
                        binary.chmod(0o755)

                    responses = [error] if stage == "checksum" else [io.BytesIO(checksum), error]
                    with (
                        patch.object(installer, "urlopen", side_effect=responses) as request,
                        patch.object(installer, "install_source", side_effect=source) as build,
                        patch("time.sleep") as sleep,
                    ):
                        installer.install("mdtoc", "v1", binary)
                        build.assert_called_once_with("mdtoc", "v1", binary)
                        self.assertEqual(binary.read_bytes(), b"source binary")
                        self.assertEqual(
                            binary.with_name("mdtoc.release-version").read_text(),
                            "v1 linux/amd64\nsource\n",
                        )
                        # Reuse the source path on the next invocation, even while GitHub is down.
                        installer.install("mdtoc", "v1", binary)
                        self.assertEqual(request.call_count, len(responses))
                        self.assertEqual(build.call_count, 2)
                        sleep.assert_not_called()

    def test_failed_network_fallback_preserves_installed_version(self):
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
        ):
            binary = Path(temp) / "kind"
            binary.write_bytes(b"old binary")
            binary.chmod(0o755)
            marker = binary.with_name("kind.release-version")
            marker.write_text("v1 linux/amd64\n")
            failure = subprocess.CalledProcessError(1, "source.sh")
            with (
                patch.object(installer, "urlopen", side_effect=[URLError("offline")]),
                patch.object(installer, "install_source", side_effect=failure) as source,
                patch("time.sleep"),
            ):
                with self.assertRaises(subprocess.CalledProcessError) as raised:
                    installer.install("kind", "v2", binary)
                self.assertIs(raised.exception, failure)
                source.assert_called_once_with("kind", "v2", binary)
            self.assertEqual(binary.read_bytes(), b"old binary")
            self.assertEqual(marker.read_text(), "v1 linux/amd64\n")

    def test_unsupported_host_uses_cached_source_without_repeating_download(self):
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer.subprocess, "check_output", return_value="linux\ns390x\n"),
        ):
            binary = Path(temp) / "helm-docs"

            def source(*args):
                binary.write_bytes(b"host binary")
                binary.chmod(0o755)

            with (
                patch.object(
                    installer,
                    "release_binary",
                    side_effect=installer.NoReleaseBinary("no host asset"),
                ) as download,
                patch.object(installer, "install_source", side_effect=source) as compile_source,
            ):
                installer.install("helm-docs", "v1", binary)
                installer.install("helm-docs", "v1", binary)
                self.assertEqual(download.call_count, 1)
                self.assertEqual(compile_source.call_count, 2)
                compile_source.assert_called_with("helm-docs", "v1", binary)

    def test_source_fallback_uses_pinned_package(self):
        """Check every tool's fallback module/package and forward the pinned version.

        Keep these expectations independent of data.json so an incorrect package
        mapping cannot silently build the wrong executable on unsupported hosts.
        Mock the subprocess to check the source install command without compiling.
        """
        packages = {
            "golangci-lint": (
                "github.com/golangci/golangci-lint/v2",
                "github.com/golangci/golangci-lint/v2/cmd/golangci-lint",
            ),
            "gotestsum": ("gotest.tools/gotestsum", "gotest.tools/gotestsum"),
            "kind": ("sigs.k8s.io/kind", "sigs.k8s.io/kind"),
            "yq": ("github.com/mikefarah/yq/v4", "github.com/mikefarah/yq/v4"),
            "mdtoc": ("sigs.k8s.io/mdtoc", "sigs.k8s.io/mdtoc"),
            "helm-docs": (
                "github.com/norwoodj/helm-docs",
                "github.com/norwoodj/helm-docs/cmd/helm-docs",
            ),
        }
        for name, (module, package) in packages.items():
            with self.subTest(name=name), patch.object(installer.subprocess, "run") as run:
                installer.install_source(name, "v1", f"/tmp/{name}")
                self.assertEqual(
                    run.call_args.args[0],
                    [
                        "bash",
                        str(Path(__file__).with_name("source.sh")),
                        f"/tmp/{name}",
                        module,
                        "v1",
                        package,
                    ],
                )

    def test_source_build_failure_logs_compiler_output(self):
        result = subprocess.CompletedProcess(
            ["go", "install"], 1, stdout="compiler failure details\n"
        )
        with (
            patch.object(installer.subprocess, "run", return_value=result),
            self.assertLogs(installer.LOG, level="DEBUG") as logs,
        ):
            with self.assertRaises(subprocess.CalledProcessError):
                installer.install_source("helm-docs", "v1", "/tmp/helm-docs")
            self.assertIn("compiler failure details", "\n".join(logs.output))

    def test_archive_uses_only_binary_contents(self):
        buffer = io.BytesIO()
        with tarfile.open(fileobj=buffer, mode="w:gz") as archive:
            binary = tarfile.TarInfo("../../outside/gotestsum")
            binary.size = 4
            archive.addfile(binary, io.BytesIO(b"tool"))
        content = buffer.getvalue()
        asset = {
            "name": "gotestsum_1_linux_amd64.tar.gz",
            "browser_download_url": "https://example.test/archive",
            "digest": "sha256:" + hashlib.sha256(content).hexdigest(),
        }
        manifest = (hashlib.sha256(content).hexdigest() + "  " + asset["name"]).encode()
        with patch.object(installer, "download", side_effect=[manifest, content]):
            self.assertEqual(installer.release_binary("gotestsum", "v1", "linux", "amd64"), b"tool")

    def test_checksum_manifest_avoids_api_requests(self):
        for name in ("golangci-lint", "gotestsum", "yq", "mdtoc", "helm-docs"):
            with self.subTest(name=name):
                repo, tag, filename = installer.release(name, "v1", "linux", "amd64")
                content = b"binary"
                if filename.endswith(".tar.gz"):
                    buffer = io.BytesIO()
                    with tarfile.open(fileobj=buffer, mode="w:gz") as archive:
                        binary = tarfile.TarInfo(name)
                        binary.size = len(content)
                        archive.addfile(binary, io.BytesIO(content))
                    content = buffer.getvalue()
                manifest = f"SHA256 ({filename}) = {hashlib.sha256(content).hexdigest()}\n".encode()
                with patch.object(
                    installer, "download", side_effect=[manifest, content]
                ) as download:
                    self.assertEqual(
                        installer.release_binary(name, "v1", "linux", "amd64"), b"binary"
                    )
                    self.assertEqual(download.call_count, 2)
                    for request in download.call_args_list:
                        self.assertTrue(
                            request.args[0].startswith(
                                f"https://github.com/{repo}/releases/download/"
                            )
                        )

    def test_invalid_checksum_manifest_is_not_a_missing_binary(self):
        with patch.object(installer, "download", return_value=b"unrecognized format"):
            with self.assertRaisesRegex(ValueError, "No SHA256 checksums") as error:
                installer.release_binary("mdtoc", "v1", "linux", "amd64")
            self.assertNotIsInstance(error.exception, installer.NoReleaseBinary)

    def test_manifest_without_host_asset_allows_source_build(self):
        manifest = f"{'a' * 64}  mdtoc-arm64-linux\n".encode()
        with patch.object(installer, "download", return_value=manifest) as download:
            with self.assertRaises(installer.NoReleaseBinary):
                installer.release_binary("mdtoc", "v1", "linux", "s390x")
            download.assert_called_once_with(
                "https://github.com/kubernetes-sigs/mdtoc/releases/download/v1/checksums.txt"
            )

    def test_successful_download(self):
        with (
            patch.object(installer, "urlopen", return_value=io.BytesIO(b"binary")) as request,
            self.assertLogs(installer.LOG, level="DEBUG") as logs,
        ):
            self.assertEqual(installer.download("https://example.test/file"), b"binary")
            self.assertEqual(request.call_count, 1)
            self.assertIn("Downloaded 6 bytes", "\n".join(logs.output))

    def test_interrupted_response_allows_source_build(self):
        response = unittest.mock.MagicMock()
        failure = installer.HTTPException("interrupted read")
        response.__enter__.return_value.read1.side_effect = failure
        with patch.object(installer, "urlopen", return_value=response) as request:
            with self.assertRaises(installer.NoReleaseBinary) as raised:
                installer.release_binary("kind", "v1", "linux", "amd64")
            self.assertIs(raised.exception.__cause__, failure)
            self.assertEqual(request.call_count, 1)

    def test_missing_release_is_not_retried(self):
        for code in (400, 401, 403, 404):
            with (
                self.subTest(code=code),
                patch.object(
                    installer, "urlopen", side_effect=HTTPError("url", code, "missing", {}, None)
                ) as request,
            ):
                with self.assertRaises(HTTPError):
                    installer.download("https://example.test/file")
                self.assertEqual(request.call_count, 1)

    def test_binary_only_tool_resolves_target_and_uses_inline_checksum(self):
        content = b"lychee binary"
        buffer = io.BytesIO()
        with tarfile.open(fileobj=buffer, mode="w:gz") as archive:
            for member, data in (
                ("lychee-x86_64-unknown-linux-musl/lychee", content),
                ("lychee-x86_64-unknown-linux-musl/README.md", b"docs"),
            ):
                info = tarfile.TarInfo(member)
                info.size = len(data)
                archive.addfile(info, io.BytesIO(data))
        archive_bytes = buffer.getvalue()
        tools = {
            "lychee": {
                "repository": "example/lychee",
                "tag": "lychee-v{number}",
                "asset": "lychee-{target}.tar.gz",
                "targets": {"linux/amd64": "x86_64-unknown-linux-musl"},
                "checksums": {
                    "lychee-x86_64-unknown-linux-musl.tar.gz": hashlib.sha256(
                        archive_bytes
                    ).hexdigest()
                },
            }
        }
        with patch.object(installer, "TOOLS", tools):
            self.assertEqual(
                installer.release("lychee", "0.1.0", "linux", "amd64"),
                ("example/lychee", "lychee-v0.1.0", "lychee-x86_64-unknown-linux-musl.tar.gz"),
            )
            with patch.object(installer, "download", return_value=archive_bytes) as download:
                self.assertEqual(
                    installer.release_binary("lychee", "0.1.0", "linux", "amd64"), content
                )
                download.assert_called_once_with(
                    "https://github.com/example/lychee/releases/download/lychee-v0.1.0/lychee-x86_64-unknown-linux-musl.tar.gz"
                )

    def test_inline_checksum_mismatch_or_missing_entry_fails_fast(self):
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool-{goos}",
                "checksums": {"tool-linux": hashlib.sha256(b"correct").hexdigest()},
            }
        }
        with patch.object(installer, "TOOLS", tools):
            with patch.object(installer, "download", return_value=b"corrupt"):
                with self.assertRaisesRegex(ValueError, "SHA256 mismatch") as error:
                    installer.release_binary("tool", "v1", "linux", "amd64")
                self.assertNotIsInstance(error.exception, installer.NoReleaseBinary)
            with patch.object(installer, "download") as download:
                with self.assertRaisesRegex(
                    ValueError, "No pinned SHA256 for tool-darwin"
                ) as error:
                    installer.release_binary("tool", "v1", "darwin", "arm64")
                self.assertNotIsInstance(error.exception, installer.NoReleaseBinary)
                download.assert_not_called()

    def test_data_json_entries_are_well_formed(self):
        known_keys = {
            "repository",
            "tag",
            "asset",
            "checksum",
            "checksums",
            "targets",
            "module",
            "package",
        }
        platforms = [
            (goos, goarch) for goos in ("linux", "darwin") for goarch in ("amd64", "arm64")
        ]
        for name, tool in installer.TOOLS.items():
            with self.subTest(tool=name):
                self.assertLessEqual(set(tool), known_keys)
                self.assertEqual(("checksum" in tool) + ("checksums" in tool), 1)
                for platform in tool.get("targets", {}):
                    self.assertRegex(platform, r"^(linux|darwin)/(amd64|arm64)$")
                supported = [
                    (goos, goarch)
                    for goos, goarch in platforms
                    if "targets" not in tool or f"{goos}/{goarch}" in tool["targets"]
                ]
                self.assertTrue(supported)
                assets = set()
                for goos, goarch in supported:
                    assets.add(installer.release(name, "v1.2.3", goos, goarch)[2])
                    if "checksum" in tool:
                        values = installer.template_values(tool, "v1.2.3", goos, goarch)
                        tool["checksum"].format(**values, asset="asset")
                if "checksums" in tool:
                    self.assertEqual(set(tool["checksums"]), assets)
                    for digest in tool["checksums"].values():
                        self.assertRegex(digest, r"^[0-9a-f]{64}$")

    def test_retry_defaults_match_retry_script(self):
        text = (Path(__file__).resolve().parents[1] / "testing" / "retry.sh").read_text()

        def default(pattern):
            match = re.search(pattern, text, re.MULTILINE)
            self.assertIsNotNone(match, f"retry.sh no longer defines {pattern}")
            return match[1]

        attempts = int(default(r"^attempts=(\d+)$"))
        delay = int(default(r"^delay=(\d+)$"))
        self.assertEqual((installer.RETRY_ATTEMPTS, installer.RETRY_DELAY), (attempts, delay))
        self.assertEqual(default(r"^exponential=(\w+)$"), "true")
        self.assertEqual(default(r'^max_delay="(.*)"$'), "")

    def test_unsupported_target_platform_fails_without_download_or_retry(self):
        for tool, builds_from_source in (({"module": "example.test/tool"}, True), ({}, False)):
            tools = {
                "tool": {
                    **tool,
                    "repository": "example/tool",
                    "asset": "tool-{target}",
                    "targets": {"linux/amd64": "amd64"},
                    "checksums": {},
                }
            }
            with (
                self.subTest(tool=tool),
                tempfile.TemporaryDirectory() as temp,
                patch.object(installer, "TOOLS", tools),
                patch.object(installer.subprocess, "check_output", return_value="linux\ns390x\n"),
            ):
                binary = Path(temp) / "tool"
                with (
                    patch.object(installer, "urlopen") as request,
                    patch.object(installer, "install_source") as source,
                    patch("time.sleep") as sleep,
                ):
                    if builds_from_source:
                        installer.install("tool", "v1", binary)
                        source.assert_called_once_with("tool", "v1", binary)
                        self.assertEqual(
                            binary.with_name("tool.release-version").read_text(),
                            "v1 linux/s390x\nsource\n",
                        )
                    else:
                        with self.assertRaisesRegex(
                            installer.NoReleaseBinary, r"linux/s390x; supported: linux/amd64"
                        ):
                            installer.install("tool", "v1", binary)
                        source.assert_not_called()
                        self.assertFalse(binary.with_name("tool.release-version").exists())
                    request.assert_not_called()
                    sleep.assert_not_called()

    def test_binary_only_tool_retries_transient_failures(self):
        content = b"tool binary"
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool",
                "checksums": {"tool": hashlib.sha256(content).hexdigest()},
            }
        }
        errors = {
            "request timeout": HTTPError("url", 408, "timeout", {}, None),
            "rate limit": HTTPError("url", 429, "rate limit", {}, None),
            "unavailable": HTTPError("url", 503, "unavailable", {}, None),
            "expired signed link": HTTPError("url", 618, "jwt:expired", {}, None),
            "connection failure": URLError("connection failed"),
            "timeout": TimeoutError("timed out"),
            "connection reset": ConnectionError("reset"),
            "incomplete response": IncompleteRead(b"partial", 10),
        }
        for name, error in errors.items():
            with (
                self.subTest(error=name),
                tempfile.TemporaryDirectory() as temp,
                patch.object(installer, "TOOLS", tools),
                patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
            ):
                binary = Path(temp) / "tool"
                with (
                    patch.object(
                        installer, "urlopen", side_effect=[error, error, io.BytesIO(content)]
                    ) as request,
                    patch.object(installer, "install_source") as source,
                    patch("time.sleep") as sleep,
                ):
                    installer.install("tool", "v1", binary)
                    self.assertEqual(request.call_count, 3)
                    self.assertEqual(
                        [item.args[0] for item in sleep.call_args_list],
                        [installer.RETRY_DELAY, installer.RETRY_DELAY * 2],
                    )
                    source.assert_not_called()
                self.assertEqual(binary.read_bytes(), content)
                self.assertEqual(
                    binary.with_name("tool.release-version").read_text(), "v1 linux/amd64\n"
                )

    def test_binary_only_tool_fails_after_bounded_retries(self):
        tools = {
            "tool": {"repository": "example/tool", "asset": "tool", "checksums": {"tool": "a" * 64}}
        }
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer, "TOOLS", tools),
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
        ):
            binary = Path(temp) / "tool"
            with (
                patch.object(
                    installer, "urlopen", side_effect=HTTPError("url", 503, "unavailable", {}, None)
                ) as request,
                patch.object(installer, "install_source") as source,
                patch("time.sleep") as sleep,
            ):
                with self.assertRaisesRegex(
                    installer.NoReleaseBinary,
                    rf"unavailable.*gave up after {installer.RETRY_ATTEMPTS} attempts.*tool has no Go module",
                ):
                    installer.install("tool", "v1", binary)
                self.assertEqual(request.call_count, installer.RETRY_ATTEMPTS)
                self.assertEqual(
                    [item.args[0] for item in sleep.call_args_list], [2, 4, 8, 16, 32, 64]
                )
                source.assert_not_called()
            self.assertFalse(binary.exists())
            self.assertFalse(binary.with_name("tool.release-version").exists())

    def test_download_deadline_bounds_a_trickling_response(self):
        trickle = unittest.mock.MagicMock()
        trickle.__enter__.return_value.read1.return_value = b"x"
        with (
            patch.object(installer, "urlopen", return_value=trickle),
            patch("time.monotonic", side_effect=itertools.count(0, 100)),
        ):
            with self.assertRaisesRegex(TimeoutError, "exceeded 300s"):
                installer.download("https://example.test/file")

    def test_download_deadline_applies_to_final_eof(self):
        stalled = unittest.mock.MagicMock()
        stalled.__enter__.return_value.read1.side_effect = [b"x", b""]
        with (
            patch.object(installer, "urlopen", return_value=stalled),
            patch("time.monotonic", side_effect=itertools.chain([0, 100], itertools.repeat(400))),
        ):
            with self.assertRaisesRegex(TimeoutError, "exceeded 300s"):
                installer.download("https://example.test/file")

    def test_download_detects_truncated_content_length_response(self):
        with patch.object(installer, "urlopen", return_value=http_response(b"abcdef")):
            self.assertEqual(installer.download("https://example.test/file"), b"abcdef")
        with patch.object(installer, "urlopen", return_value=http_response(b"abc", 6)):
            with self.assertRaises(IncompleteRead):
                installer.download("https://example.test/file")

    def test_truncated_download_is_transient(self):
        content = b"tool binary"
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool",
                "checksums": {"tool": hashlib.sha256(content).hexdigest()},
            }
        }
        truncated = http_response(content[:4], len(content))
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer, "TOOLS", tools),
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
            patch.object(installer, "urlopen", side_effect=[truncated, http_response(content)]),
            patch("time.sleep") as sleep,
        ):
            binary = Path(temp) / "tool"
            installer.install("tool", "v1", binary)
            sleep.assert_called_once_with(installer.RETRY_DELAY)
            self.assertEqual(binary.read_bytes(), content)
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
            patch.object(installer, "urlopen", return_value=http_response(b"ab", 9)) as request,
            patch.object(installer, "install_source") as source,
            patch("time.sleep") as sleep,
        ):
            binary = Path(temp) / "kind"
            installer.install("kind", "v1", binary)
            source.assert_called_once_with("kind", "v1", binary)
            self.assertEqual(request.call_count, 1)
            sleep.assert_not_called()

    def test_binary_only_tool_retries_after_download_deadline(self):
        content = b"tool binary"
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool",
                "checksums": {"tool": hashlib.sha256(content).hexdigest()},
            }
        }
        trickle = unittest.mock.MagicMock()
        trickle.__enter__.return_value.read1.return_value = b"x"
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer, "TOOLS", tools),
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
            patch.object(installer, "urlopen", side_effect=[trickle, io.BytesIO(content)]),
            patch("time.monotonic", side_effect=itertools.count(0, 100)),
            patch("time.sleep") as sleep,
        ):
            binary = Path(temp) / "tool"
            installer.install("tool", "v1", binary)
            sleep.assert_called_once_with(installer.RETRY_DELAY)
            self.assertEqual(binary.read_bytes(), content)

    def test_binary_only_tool_retries_tls_failures_after_connect(self):
        content = b"tool binary"
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool",
                "checksums": {"tool": hashlib.sha256(content).hexdigest()},
            }
        }
        broken_body = unittest.mock.MagicMock()
        broken_body.__enter__.return_value.read1.side_effect = ssl.SSLError("bad record mac")
        failures = {
            "handshake": ssl.SSLError("handshake failure"),
            "unexpected eof": ssl.SSLEOFError("EOF occurred in violation of protocol"),
            "body": broken_body,
        }
        for name, failure in failures.items():
            responses = [failure, io.BytesIO(content)]
            with (
                self.subTest(failure=name),
                tempfile.TemporaryDirectory() as temp,
                patch.object(installer, "TOOLS", tools),
                patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
                patch.object(installer, "urlopen", side_effect=responses) as request,
                patch("time.sleep") as sleep,
            ):
                binary = Path(temp) / "tool"
                installer.install("tool", "v1", binary)
                self.assertEqual(request.call_count, 2)
                sleep.assert_called_once_with(installer.RETRY_DELAY)
                self.assertEqual(binary.read_bytes(), content)

    def test_certificate_verification_failure_is_not_retried(self):
        untrusted = ssl.SSLCertVerificationError("certificate verify failed")
        binary_only = {
            "tool": {"repository": "example/tool", "asset": "tool", "checksum": "sums.txt"}
        }
        for name, failure in {"direct": untrusted, "wrapped": URLError(untrusted)}.items():
            with (
                self.subTest(failure=name),
                tempfile.TemporaryDirectory() as temp,
                patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
                patch.object(installer, "urlopen", side_effect=failure) as request,
                patch.object(installer, "install_source") as source,
                patch("time.sleep") as sleep,
            ):
                binary = Path(temp) / "kind"
                installer.install("kind", "v1", binary)
                source.assert_called_once_with("kind", "v1", binary)
                self.assertEqual(request.call_count, 1)
                with patch.object(installer, "TOOLS", binary_only):
                    with self.assertRaisesRegex(
                        installer.NoReleaseBinary,
                        "certificate verify failed.*tool has no Go module",
                    ) as raised:
                        installer.install("tool", "v1", Path(temp) / "tool")
                    self.assertNotIsInstance(raised.exception, installer.TransientDownloadError)
                self.assertEqual(request.call_count, 2)
                source.assert_called_once()
                sleep.assert_not_called()

    def test_failure_after_replacing_binary_leaves_no_stale_marker(self):
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
        ):
            binary = Path(temp) / "kind"
            binary.write_bytes(b"old")
            binary.chmod(0o755)
            marker = binary.with_name("kind.release-version")
            marker.write_text("v1 linux/amd64\n")
            with (
                patch.object(installer, "release_binary", return_value=b"new"),
                patch.object(Path, "write_text", side_effect=OSError("disk full")),
            ):
                with self.assertRaisesRegex(OSError, "disk full"):
                    installer.install("kind", "v2", binary)
            self.assertEqual(binary.read_bytes(), b"new")
            self.assertFalse(marker.exists())

    def test_binary_only_tool_fails_fast_on_permanent_errors(self):
        content = b"corrupt"
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool",
                "checksums": {"tool": hashlib.sha256(b"correct").hexdigest()},
            }
        }
        cases = {
            "missing release": (
                HTTPError("url", 404, "not found", {}, None),
                installer.NoReleaseBinary,
                "404.*tool has no Go module",
            ),
            "forbidden": (HTTPError("url", 403, "forbidden", {}, None), HTTPError, "403"),
            "checksum mismatch": (io.BytesIO(content), ValueError, "SHA256 mismatch"),
        }
        for name, (response, error, message) in cases.items():
            with (
                self.subTest(name=name),
                tempfile.TemporaryDirectory() as temp,
                patch.object(installer, "TOOLS", tools),
                patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
            ):
                binary = Path(temp) / "tool"
                with (
                    patch.object(installer, "urlopen", side_effect=[response]) as request,
                    patch.object(installer, "install_source") as source,
                    patch("time.sleep") as sleep,
                ):
                    with self.assertRaisesRegex(error, message):
                        installer.install("tool", "v1", binary)
                    self.assertEqual(request.call_count, 1)
                    source.assert_not_called()
                    sleep.assert_not_called()
                self.assertFalse(binary.with_name("tool.release-version").exists())

    def test_binary_only_tool_ignores_stale_source_marker(self):
        content = b"release binary"
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool",
                "checksums": {"tool": hashlib.sha256(content).hexdigest()},
            }
        }
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer, "TOOLS", tools),
            patch.object(installer.subprocess, "check_output", return_value="linux\namd64\n"),
        ):
            binary = Path(temp) / "tool"
            binary.write_bytes(b"old")
            binary.chmod(0o755)
            marker = binary.with_name("tool.release-version")
            marker.write_text("v1 linux/amd64\nsource\n")
            with (
                patch.object(installer, "urlopen", return_value=io.BytesIO(content)),
                patch.object(installer, "install_source") as source,
            ):
                installer.install("tool", "v1", binary)
                source.assert_not_called()
            self.assertEqual(binary.read_bytes(), content)
            self.assertEqual(marker.read_text(), "v1 linux/amd64\n")

    def test_target_expands_in_remote_checksum_manifest_name(self):
        content = b"tool binary"
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool-{target}",
                "checksum": "sums-{target}.txt",
                "targets": {"linux/amd64": "x86_64", "linux/arm64": "aarch64"},
            }
        }
        with patch.object(installer, "TOOLS", tools):
            manifest = f"{hashlib.sha256(content).hexdigest()}  tool-x86_64\n".encode()
            with patch.object(installer, "download", side_effect=[manifest, content]) as download:
                self.assertEqual(installer.release_binary("tool", "v1", "linux", "amd64"), content)
                self.assertEqual(
                    download.call_args_list,
                    [
                        call(
                            "https://github.com/example/tool/releases/download/v1/sums-x86_64.txt"
                        ),
                        call("https://github.com/example/tool/releases/download/v1/tool-x86_64"),
                    ],
                )

    def test_binary_only_manifest_without_host_asset_fails_without_retry(self):
        tools = {
            "tool": {
                "repository": "example/tool",
                "asset": "tool-{target}",
                "checksum": "sums-{target}.txt",
                "targets": {"linux/amd64": "x86_64", "linux/arm64": "aarch64"},
            }
        }
        manifest = f"{'a' * 64}  tool-x86_64\n".encode()
        with (
            tempfile.TemporaryDirectory() as temp,
            patch.object(installer, "TOOLS", tools),
            patch.object(installer.subprocess, "check_output", return_value="linux\narm64\n"),
        ):
            binary = Path(temp) / "tool"
            with (
                patch.object(installer, "urlopen", return_value=io.BytesIO(manifest)) as request,
                patch.object(installer, "install_source") as source,
                patch("time.sleep") as sleep,
            ):
                with self.assertRaisesRegex(
                    installer.NoReleaseBinary, "no tool-aarch64.*tool has no Go module"
                ):
                    installer.install("tool", "v1", binary)
                self.assertEqual(request.call_count, 1)
                source.assert_not_called()
                sleep.assert_not_called()

    def test_lychee_release_assets(self):
        triples = {
            ("linux", "amd64"): "x86_64-unknown-linux-musl",
            ("linux", "arm64"): "aarch64-unknown-linux-musl",
            ("darwin", "amd64"): "x86_64-apple-darwin",
            ("darwin", "arm64"): "aarch64-apple-darwin",
        }
        self.assertNotIn("module", installer.TOOLS["lychee"])
        self.assertIn("checksums", installer.TOOLS["lychee"])
        self.assertEqual(
            set(installer.TOOLS["lychee"]["targets"]), {f"{os}/{arch}" for os, arch in triples}
        )
        for (goos, goarch), triple in triples.items():
            with self.subTest(goos=goos, goarch=goarch):
                self.assertEqual(
                    installer.release("lychee", "0.24.2", goos, goarch),
                    ("lycheeverse/lychee", "lychee-v0.24.2", f"lychee-{triple}.tar.gz"),
                )

    def test_cli_logs_are_separate_from_release_artifacts(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake_go = root / "go"
            fake_go.write_text("#!/bin/sh\nprintf 'linux\\namd64\\n'\n")
            fake_go.chmod(0o755)
            binary = root / "kind"
            binary.write_bytes(b"binary")
            binary.chmod(0o755)
            (root / "kind.release-version").write_text("v1 linux/amd64\n")
            artifacts = root / "release-artifacts"
            logs = root / "installation-logs"
            env = {
                **os.environ,
                "GO_CMD": str(fake_go),
                "ARTIFACTS": str(artifacts),
                "INSTALL_LOG_DIR": str(logs),
            }
            env.pop("PROW_JOB_ID", None)
            script = str(Path(__file__).resolve().with_name("install.py"))
            for name, status, message in [
                ("kind", 0, "Reusing kind"),
                ("unknown", 1, "No upstream binary configured"),
            ]:
                # Resolve the adjacent JSON independently of the caller's directory.
                result = subprocess.run(
                    [sys.executable, script, name, "v1", str(root / name)],
                    cwd=root,
                    env=env,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(result.returncode, status, result.stderr)
                log = (logs / f"install-{name}.log").read_text()
                self.assertIn(message, log)
                self.assertIn(message, result.stderr)
                self.assertIn("DEBUG", log)
                self.assertNotIn("DEBUG", result.stderr)
                if status:
                    self.assertIn("Traceback", log)
            self.assertFalse(artifacts.exists())
            (logs / "install-kind.log").write_text("obsolete previous invocation\n")
            subprocess.run(
                [sys.executable, script, "kind", "v1", str(binary)],
                cwd=root,
                env=env,
                capture_output=True,
                text=True,
                check=True,
            )
            self.assertNotIn(
                "obsolete previous invocation", (logs / "install-kind.log").read_text()
            )

    def test_prow_logs_can_be_collected_again_after_artifact_cleanup(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            fake_go = root / "go"
            fake_go.write_text("#!/bin/sh\nprintf 'linux\\namd64\\n'\n")
            fake_go.chmod(0o755)
            binary = root / "kind"
            binary.write_bytes(b"binary")
            binary.chmod(0o755)
            (root / "kind.release-version").write_text("v1 linux/amd64\n")
            artifacts = root / "artifacts"
            logs = root / "installation-logs"
            env = {
                **os.environ,
                "GO_CMD": str(fake_go),
                "ARTIFACTS": str(artifacts),
                "INSTALL_LOG_DIR": str(logs),
                "PROW_JOB_ID": "test-prow-job",
            }
            script = str(Path(__file__).resolve().with_name("install.py"))
            subprocess.run(
                [sys.executable, script, "kind", "v1", str(binary)],
                env=env,
                capture_output=True,
                text=True,
                check=True,
            )
            archived = artifacts / "tool-installation" / "install-kind.log"
            original = (logs / "install-kind.log").read_text()
            self.assertIn("DEBUG", original)
            self.assertEqual(archived.read_text(), original)
            archived.unlink()
            archived.parent.rmdir()
            (logs / "unrelated.txt").write_text("keep outside CI artifacts\n")
            env["GO_CMD"] = str(root / "missing-go")
            # Collection must survive cleanup without invoking Go or replacing the source log.
            subprocess.run(
                [sys.executable, script, "--collect-logs"],
                env=env,
                capture_output=True,
                text=True,
                check=True,
            )
            subprocess.run(
                [sys.executable, script, "--collect-logs"],
                env=env,
                capture_output=True,
                text=True,
                check=True,
            )
            self.assertEqual(archived.read_text(), original)
            self.assertEqual((logs / "install-kind.log").read_text(), original)
            self.assertEqual(list(archived.parent.iterdir()), [archived])

    def test_collection_does_not_write_release_artifacts_outside_prow(self):
        for settings in ({"ARTIFACTS": "release-artifacts"}, {"PROW_JOB_ID": "test-prow-job"}):
            with self.subTest(settings=settings), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                logs = root / "logs"
                logs.mkdir()
                (logs / "install-kind.log").write_text("diagnostics\n")
                env = {
                    **os.environ,
                    "INSTALL_LOG_DIR": str(logs),
                    "GO_CMD": str(root / "missing-go"),
                }
                env.pop("PROW_JOB_ID", None)
                env.pop("ARTIFACTS", None)
                env.update(
                    {
                        name: str(root / value) if name == "ARTIFACTS" else value
                        for name, value in settings.items()
                    }
                )
                script = str(Path(__file__).resolve().with_name("install.py"))
                subprocess.run(
                    [sys.executable, script, "--collect-logs"],
                    cwd=root,
                    env=env,
                    capture_output=True,
                    text=True,
                    check=True,
                )
                self.assertEqual(list(root.iterdir()), [logs])

    def test_collection_failure_does_not_hide_installation_result(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            logs = root / "logs"
            logs.mkdir()
            (logs / "install-kind.log").write_text("installation diagnostics\n")
            settings = {
                "INSTALL_LOG_DIR": str(logs),
                "ARTIFACTS": str(root / "artifacts"),
                "PROW_JOB_ID": "test-prow-job",
            }
            with (
                patch.dict(os.environ, settings),
                patch.object(
                    installer.shutil,
                    "copyfile",
                    side_effect=OSError("artifact storage unavailable"),
                ),
                self.assertLogs(installer.LOG, level="WARNING") as captured,
            ):
                installer.collect_logs()
            self.assertIn("artifact storage unavailable", "\n".join(captured.output))
            self.assertEqual((logs / "install-kind.log").read_text(), "installation diagnostics\n")

    def test_verify_failure_collects_logs_after_artifact_cleanup(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            repository = Path(__file__).resolve().parents[2]
            tool_dir = root / "hack/tools-installer"
            tool_dir.mkdir(parents=True)
            for name in ("install.py", "data.json"):
                shutil.copyfile(Path(__file__).with_name(name), tool_dir / name)
            logs = root / "logs"
            archived = root / "artifacts/tool-installation/install-kind.log"
            archived.parent.mkdir(parents=True)
            archived.write_text("obsolete diagnostics\n")
            summary = root / "hack/make-failure-summary.sh"
            summary.write_text("""#!/bin/sh
mkdir -p "$INSTALL_LOG_DIR"
printf 'failed verification diagnostics\\n' > "$INSTALL_LOG_DIR/install-kind.log"
rm "$ARTIFACTS/tool-installation/install-kind.log"
rmdir "$ARTIFACTS/tool-installation"
exit 1
""")
            summary.chmod(0o755)
            fake_git = root / "git"
            fake_git.write_text('#!/bin/sh\ntouch "$VERIFY_TEST_GIT_CALLED"\nexit 0\n')
            fake_git.chmod(0o755)
            (root / "Makefile").write_text(
                f"PROJECT_DIR := {root}\nTESTING_DIR := {repository / 'hack/testing'}\n"
                f"CONTAINER_ENGINE := true\nVERIFY_OUTPUT_SYNC :=\ninclude {repository / 'hack/make/verify.mk'}\n"
            )
            git_called = root / "git-called"
            env = nested_make_env(
                INSTALL_LOG_DIR=str(logs),
                ARTIFACTS=str(archived.parent.parent),
                PROW_JOB_ID="test-prow-job",
                VERIFY_TEST_GIT_CALLED=str(git_called),
                PATH=f"{root}{os.pathsep}{os.environ['PATH']}",
            )
            result = subprocess.run(
                ["make", "verify"], cwd=root, env=env, capture_output=True, text=True
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertFalse(git_called.exists())
            self.assertEqual(archived.read_text(), "failed verification diagnostics\n")

    def test_default_logs_are_relative_to_repository_root(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            script = root / "hack/tools-installer/install.py"
            with (
                patch.object(installer, "__file__", str(script)),
                patch.dict(os.environ, {}, clear=True),
                patch.object(installer.logging, "basicConfig") as configure,
            ):
                installer.configure_logging("kind")
                try:
                    self.assertTrue((root / ".cache/tool-installation/install-kind.log").is_file())
                finally:
                    for handler in configure.call_args.kwargs["handlers"]:
                        handler.close()

    def test_default_logs_are_ignored_by_git(self):
        with patch.dict(os.environ, {}, clear=True):
            log = installer.log_directory() / "install-kind.log"
        result = subprocess.run(
            ["git", "check-ignore", "--quiet", str(log)],
            cwd=Path(__file__).parent,
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_supported_release_names(self):
        expected = {
            "golangci-lint": (
                "golangci/golangci-lint",
                "v1.2.3",
                "golangci-lint-1.2.3-darwin-arm64.tar.gz",
            ),
            "gotestsum": (
                "gotestyourself/gotestsum",
                "v1.2.3",
                "gotestsum_1.2.3_darwin_arm64.tar.gz",
            ),
            "kind": ("kubernetes-sigs/kind", "v1.2.3", "kind-darwin-arm64"),
            "yq": ("mikefarah/yq", "v1.2.3", "yq_darwin_arm64"),
            "mdtoc": ("kubernetes-sigs/mdtoc", "v1.2.3", "mdtoc-arm64-darwin"),
            "helm-docs": ("norwoodj/helm-docs", "v1.2.3", "helm-docs_1.2.3_Darwin_arm64.tar.gz"),
        }
        for name, want in expected.items():
            with self.subTest(name=name):
                self.assertEqual(installer.release(name, "v1.2.3", "darwin", "arm64"), want)
        self.assertEqual(
            installer.release("helm-docs", "v1", "linux", "amd64")[2],
            "helm-docs_1_Linux_x86_64.tar.gz",
        )
        with self.assertRaisesRegex(ValueError, "No upstream binary"):
            installer.release("unknown", "v1", "linux", "amd64")

    def test_tool_registry_drives_release_and_source_installation(self):
        tool = {
            "module": "example.test/tools",
            "package": "example.test/tools/cmd/example-tool",
            "repository": "example/tools",
            "tag": "tool/{version}",
            "asset": "example-tool_{version}_{goos}_{goarch}",
            "checksum": "checksums-{number}.txt",
        }
        with patch.dict(installer.TOOLS, {"example-tool": tool}):
            repo, tag, asset = installer.release("example-tool", "v2.3.4", "linux", "amd64")
            self.assertEqual(
                (repo, tag, asset),
                ("example/tools", "tool/v2.3.4", "example-tool_v2.3.4_linux_amd64"),
            )
            content = b"custom binary"
            manifest = f"{hashlib.sha256(content).hexdigest()}  {asset}".encode()
            with patch.object(installer, "download", side_effect=[manifest, content]) as download:
                self.assertEqual(
                    installer.release_binary("example-tool", "v2.3.4", "linux", "amd64"), content
                )
                self.assertEqual(
                    download.call_args_list,
                    [
                        call(
                            "https://github.com/example/tools/releases/download/tool%2Fv2.3.4/checksums-2.3.4.txt"
                        ),
                        call(
                            "https://github.com/example/tools/releases/download/tool%2Fv2.3.4/example-tool_v2.3.4_linux_amd64"
                        ),
                    ],
                )
            with patch.object(installer.subprocess, "run") as run:
                installer.install_source("example-tool", "v2.3.4", "/tmp/example-tool")
                self.assertEqual(
                    run.call_args.args[0][-3:],
                    ["example.test/tools", "v2.3.4", "example.test/tools/cmd/example-tool"],
                )

    def test_source_tool_rebuilds_only_when_required(self):
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            fake_go = directory / "go"
            fake_go.write_text("""#!/usr/bin/env python3
import os, pathlib, sys
if sys.argv[1] == "env":
    values = {"GOVERSION": os.environ.get("SOURCE_TEST_VERSION", "go1.27.0"), "GOHOSTOS": "linux", "GOHOSTARCH": os.environ.get("SOURCE_TEST_ARCH", "amd64"), "GOFLAGS": os.environ.get("GOFLAGS", "")}
    print("\\n".join(values[key] for key in sys.argv[2:]))
else:
    assert os.environ["GOOS"] == "linux" and os.environ["GOARCH"] == os.environ.get("SOURCE_TEST_ARCH", "amd64")
    binary = pathlib.Path(os.environ["GOBIN"]) / "generator"
    with binary.with_suffix(".calls").open("a") as calls:
        calls.write(sys.argv[-1] + "\\n")
    binary.write_text("binary")
    binary.chmod(0o755)
""")
            fake_go.chmod(0o755)
            env = {
                **os.environ,
                "GO_CMD": str(fake_go),
                "GOOS": "windows",
                "GOARCH": "386",
                "GOFLAGS": "",
                "CGO_ENABLED": "1",
            }
            command = [
                "bash",
                str(Path(__file__).with_name("source.sh")),
                str(directory / "generator"),
                "example/generator",
                "v1",
                "example/generator",
            ]
            subprocess.run(command, env=env, check=True)
            subprocess.run(command, env=env, check=True)
            command[-2] = "v2"
            subprocess.run(command, env=env, check=True)
            env["GOFLAGS"] = "-tags=custom"
            subprocess.run(command, env=env, check=True)
            subprocess.run(command, env=env, check=True)
            command[-1] = "example/generator/cmd/generator"
            subprocess.run(command, env=env, check=True)
            env["SOURCE_TEST_VERSION"] = "go1.27.1"
            subprocess.run(command, env=env, check=True)
            env["SOURCE_TEST_ARCH"] = "arm64"
            subprocess.run(command, env=env, check=True)
            env["CGO_ENABLED"] = "0"
            subprocess.run(command, env=env, check=True)
            subprocess.run(command, env=env, check=True)
            self.assertEqual(
                (directory / "generator.calls").read_text().splitlines(),
                [
                    "example/generator@v1",
                    "example/generator@v2",
                    "example/generator@v2",
                    *["example/generator/cmd/generator@v2"] * 4,
                ],
            )

    def test_source_build_retries_without_marking_failed_installations(self):
        for failures in (1, 7):
            with self.subTest(failures=failures), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                fake_go = root / "go"
                fake_go.write_text("""#!/usr/bin/env python3
import os, pathlib, sys
if sys.argv[1] == "env":
    values = {"GOVERSION": "go1.27.0", "GOHOSTOS": "linux", "GOHOSTARCH": "amd64", "GOFLAGS": ""}
    print("\\n".join(values[key] for key in sys.argv[2:]))
else:
    binary = pathlib.Path(os.environ["GOBIN"]) / "generator"
    calls = binary.with_suffix(".calls")
    count = int(calls.read_text()) + 1 if calls.exists() else 1
    calls.write_text(str(count))
    if count <= int(os.environ["SOURCE_TEST_FAILURES"]):
        print("temporary source download failure", file=sys.stderr)
        sys.exit(1)
    binary.write_text("binary")
    binary.chmod(0o755)
""")
                fake_go.chmod(0o755)
                sleep = root / "sleep"
                sleep.write_text("#!/bin/sh\nexit 0\n")
                sleep.chmod(0o755)
                env = {
                    **os.environ,
                    "GO_CMD": str(fake_go),
                    "SOURCE_TEST_FAILURES": str(failures),
                    "PATH": f"{root}{os.pathsep}{os.environ['PATH']}",
                }
                binary = root / "generator"
                command = [
                    "bash",
                    str(Path(__file__).with_name("source.sh")),
                    str(binary),
                    "example/generator",
                    "v1",
                    "example/generator",
                ]
                result = subprocess.run(command, env=env, capture_output=True, text=True)
                self.assertIn("temporary source download failure", result.stderr)
                self.assertEqual(int((root / "generator.calls").read_text()), min(failures + 1, 7))
                marker = root / "generator.source-version"
                if failures < 7:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertTrue(marker.is_file())
                    subprocess.run(command, env=env, capture_output=True, text=True, check=True)
                    self.assertEqual(int((root / "generator.calls").read_text()), failures + 1)
                else:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertFalse(marker.exists())
                    self.assertFalse(binary.exists())

    def test_codegen_downloads_module_before_querying_source_directory(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            script = root / "hack/tools/code-generator/generate.sh"
            script.parent.mkdir(parents=True)
            shutil.copyfile(
                Path(__file__).resolve().parents[1] / "tools/code-generator/generate.sh", script
            )
            retry = root / "hack/testing/retry.sh"
            retry.parent.mkdir()
            shutil.copyfile(Path(__file__).resolve().parents[1] / "testing/retry.sh", retry)
            module = root / "module"
            module.mkdir()
            (module / "kube_codegen.sh").write_text(
                "\n".join(
                    f"kube::codegen::{name}() {{ :; }}"
                    for name in ["gen_helpers", "gen_openapi", "gen_client"]
                )
            )
            fake_go = root / "go"
            fake_go.write_text("""#!/usr/bin/env python3
import os, pathlib, sys
root = pathlib.Path(os.environ["CODEGEN_TEST_ROOT"])
if sys.argv[1:] == ["mod", "download", "k8s.io/code-generator"]:
    calls = root / "download-calls"
    count = int(calls.read_text()) + 1 if calls.exists() else 1
    calls.write_text(str(count))
    if count == 1:
        print("temporary module download failure", file=sys.stderr)
        sys.exit(1)
    (root / "downloaded").touch()
elif sys.argv[1] == "list" and (root / "downloaded").exists():
    print(root / "module")
else:
    sys.exit(1)
""")
            fake_go.chmod(0o755)
            sleep = root / "sleep"
            sleep.write_text("#!/bin/sh\nexit 0\n")
            sleep.chmod(0o755)
            env = {
                **os.environ,
                "CODEGEN_TEST_ROOT": str(root),
                "PATH": f"{root}{os.pathsep}{os.environ['PATH']}",
            }
            result = subprocess.run(
                ["bash", str(script), str(fake_go)],
                env=env,
                capture_output=True,
                text=True,
                check=True,
            )
            self.assertIn("temporary module download failure", result.stderr)
            self.assertEqual((root / "download-calls").read_text(), "2")
            self.assertTrue((root / "downloaded").exists())

    def test_custom_linter_rebuilds_on_configuration_toolchain_and_version_changes(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            config = root / "hack/testing/kal-linter/.custom-gcl.yaml"
            config.parent.mkdir(parents=True)
            config.write_text("name: kal-v1\n")
            (root / "bin").mkdir()
            fake_go = root / "go"
            fake_go.write_text(
                '#!/bin/sh\nprintf "%s\\n" "${KAL_TEST_VERSION:-go1.27.0}"\nif [ "$#" -gt 2 ]; then printf "%s\\n" linux amd64; fi\n'
            )
            fake_go.chmod(0o755)
            linter = root / "bin/golangci-lint"
            linter.write_text("""#!/bin/sh
set -e
if [ "$1" = version ]; then echo test-linter; exit 0; fi
mkdir -p bin
printf '#!/bin/sh\\nexit 0\\n' > bin/golangci-lint-kube-api-linter
chmod +x bin/golangci-lint-kube-api-linter
echo "built $*" >> "$KAL_TEST_LOG"
""")
            linter.chmod(0o755)
            makefile = root / "Makefile"
            makefile.write_text(
                f"GO_CMD := {fake_go}\nGOLANGCI_LINT_VERSION := v9.9.9\nBIN_DIR := {root / 'bin'}\nNETWORK_INSTALL_RETRY := env\ninclude {Path(__file__).resolve().parents[1] / 'make/deps.mk'}\n"
            )
            env = nested_make_env(KAL_TEST_LOG=str(root / "builds"))
            command = [
                "make",
                "-s",
                "-o",
                "golangci-lint",
                "NETWORK_INSTALL_RETRY=env",
                "golangci-lint-kal",
            ]
            for _ in range(2):
                subprocess.run(command, cwd=root, env=env, check=True)
            self.assertEqual(
                (root / "builds").read_text().splitlines(), ["built custom --version v9.9.9"]
            )
            config.write_text("name: kal-v2\n")
            subprocess.run(command, cwd=root, env=env, check=True)
            subprocess.run(
                command, cwd=root, env={**env, "KAL_TEST_VERSION": "go1.27.1"}, check=True
            )
            self.assertEqual(
                (root / "builds").read_text().splitlines(), ["built custom --version v9.9.9"] * 3
            )
            subprocess.run(
                [*command, "GOLANGCI_LINT_VERSION=v9.9.10"],
                cwd=root,
                env={**env, "KAL_TEST_VERSION": "go1.27.1"},
                check=True,
            )
            self.assertEqual(
                (root / "builds").read_text().splitlines(),
                ["built custom --version v9.9.9"] * 3 + ["built custom --version v9.9.10"],
            )

    def test_empty_version_is_rejected_before_download(self):
        with (
            patch.object(installer.subprocess, "check_output") as go_env,
            patch.object(installer, "release_binary") as download,
            patch.object(installer, "install_source") as source,
        ):
            for version in ("", "   "):
                with self.subTest(version=version):
                    with self.assertRaisesRegex(ValueError, "pinned version"):
                        installer.install("yq", version, "/tmp/yq")
            go_env.assert_not_called()
            download.assert_not_called()
            source.assert_not_called()

    def test_source_build_rejects_empty_version(self):
        for version in ("", "   "):
            with self.subTest(version=version):
                result = subprocess.run(
                    [
                        "bash",
                        str(Path(__file__).with_name("source.sh")),
                        "/tmp/yq",
                        "github.com/mikefarah/yq/v4",
                        version,
                        "github.com/mikefarah/yq/v4",
                    ],
                    capture_output=True,
                    text=True,
                )
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("pinned version", result.stderr)
                self.assertNotIn("retry", result.stderr)

    def test_module_version_reads_go_mod_offline(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "go.mod").write_text(
                "module example.com/tools\n\ngo 1.21\n\nrequire github.com/mikefarah/yq/v4 v4.54.3\n"
            )
            env = {
                "GOPROXY": "off",
                "GOSUMDB": "off",
                "GOMODCACHE": str(root / "modcache"),
                "GOFLAGS": "",
            }
            with patch.dict(os.environ, env):
                self.assertEqual(
                    module_version.module_version(root, "github.com/mikefarah/yq/v4"), "v4.54.3"
                )
                with self.assertRaisesRegex(ValueError, "example.com/missing"):
                    module_version.module_version(root, "example.com/missing")
            self.assertEqual(
                (root / "go.mod").read_text(),
                "module example.com/tools\n\ngo 1.21\n\nrequire github.com/mikefarah/yq/v4 v4.54.3\n",
            )
            self.assertFalse((root / "modcache").exists())

    def test_make_reads_module_version_without_go_list(self):
        callers = {
            "unchanged environment": {},
            "make verify sub-make": {"MAKEFLAGS": "w", "MAKELEVEL": "2"},
            "dry run in GNUMAKEFLAGS": {"GNUMAKEFLAGS": "n"},
        }
        for name, settings in callers.items():
            with (
                self.subTest(caller=name),
                patch.dict(os.environ, settings),
                tempfile.TemporaryDirectory() as temp,
            ):
                root = Path(temp)
                repository = Path(__file__).resolve().parents[2]
                log = root / "go-args"
                fake_go = root / "go"
                fake_go.write_text("""#!/usr/bin/env python3
import json, os, pathlib, sys
pathlib.Path(os.environ["MODULE_VERSION_TEST_LOG"]).open("a").write(" ".join(sys.argv[1:]) + "\\n")
if "list" in sys.argv[1:]:
    print("net/http: TLS handshake timeout", file=sys.stderr)
    sys.exit(1)
if sys.argv[1:] == ["mod", "edit", "-json"]:
    json.dump({"Require": [
        {"Path": "github.com/mikefarah/yq/v4", "Version": "v4.54.3"},
        {"Path": "sigs.k8s.io/kind", "Version": "v0.33.0"},
    ]}, sys.stdout)
    sys.exit(0)
sys.exit(1)
""")
                fake_go.chmod(0o755)
                (root / "Makefile").write_text(
                    f"PROJECT_DIR := {repository}\nTOOLS_DIR := {root}\nBIN_DIR := {root / 'bin'}\nGO_CMD := {fake_go}\n"
                    "E2E_K8S_FULL_VERSION := 1.33.0\n"
                    f"include {repository / 'hack/make/deps.mk'}\n"
                    "versions:\n"
                    "\t@printf '%s %s\\n' '$(YQ_VERSION)' '$(KIND_VERSION)'\n"
                )
                env = nested_make_env(MODULE_VERSION_TEST_LOG=str(log))
                result = subprocess.run(
                    ["make", "-s", "versions"],
                    cwd=root,
                    env=env,
                    capture_output=True,
                    text=True,
                    timeout=30,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.strip(), "v4.54.3 v0.33.0")
                commands = log.read_text().splitlines()
                self.assertEqual(commands, ["mod edit -json", "mod edit -json"])
                self.assertNotIn("list", "\n".join(commands))

    def test_make_stops_when_module_version_lookup_fails(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            repository = Path(__file__).resolve().parents[2]
            fake_go = root / "go"
            fake_go.write_text("""#!/usr/bin/env python3
import sys
print("net/http: TLS handshake timeout", file=sys.stderr)
sys.exit(1)
""")
            fake_go.chmod(0o755)
            (root / "Makefile").write_text(
                f"PROJECT_DIR := {repository}\nTOOLS_DIR := {root}\nBIN_DIR := {root / 'bin'}\nGO_CMD := {fake_go}\n"
                "E2E_K8S_FULL_VERSION := 1.33.0\n"
                f"include {repository / 'hack/make/deps.mk'}\n"
            )
            result = subprocess.run(
                ["make", "-s", "yq"],
                cwd=root,
                env=nested_make_env(),
                capture_output=True,
                text=True,
                timeout=30,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("failed to resolve github.com/mikefarah/yq/v4", result.stderr)
            self.assertIn("TLS handshake timeout", result.stderr)
            self.assertNotIn("install.py", result.stdout)
            self.assertNotIn("Downloading", result.stderr)
            self.assertFalse((root / "bin" / "yq").exists())


if __name__ == "__main__":
    unittest.main()
