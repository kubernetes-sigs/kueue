# Tool installer

Make targets use `install.py` to install pinned upstream tool binaries and
verify their SHA256 checksums. Tool modules, release assets, and checksum
locations are defined in `data.json`; Make supplies the pinned version.

If a release download fails with HTTP 408, 429, 618, or 5xx, or a network connection
or response fails, the installer immediately falls back to building the same
pinned version from its Go module through `source.sh`. Missing releases and
unsupported platforms also use this source path. Source builds retain their
existing retry and cache behavior; checksum failures and other HTTP errors
still fail the installation.

Tools without a `module` in `data.json` are binary-only, for example lychee, and
never fall back to a source build. The installer retries HTTP 408, 429, 618, and
5xx responses and network failures with exponential backoff, for up to seven
attempts (2s doubling, matching `hack/testing/retry.sh`), then fails. Missing
releases (HTTP 404), unsupported platforms, and checksum failures fail
immediately without retrying.

Optional `data.json` fields:

- `targets` maps `<goos>/<goarch>` to a platform name exposed to the `tag`,
  `asset`, and `checksum` templates as `{target}`, for example a Rust target
  triple. Hosts missing from the map are unsupported platforms: binary-only
  tools fail, and tools with a module build from source.
- `checksums` maps each asset filename to its SHA256, pinning digests in
  `data.json` instead of downloading a checksum file. Each tool needs exactly one
  of `checksum` or `checksums`, and an asset without an entry fails. Update the
  digests together with the Make version.

Source installation requires the Go module and its dependencies to be available
through the configured Go module proxy or cache. A failed source installation
does not mark the requested release as installed.

Run `make verify-ci-tools` from the repository root to test installer behavior
without network access or containers. The same tests run in `make verify`.
