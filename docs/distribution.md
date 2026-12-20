# Distribution

How `mcp-proxy` ships today.

## Binary

Static Go binary, no runtime dependencies. Cross-compiled to four targets and attached to every GitHub Release:

- `mcp-proxy-darwin-arm64`
- `mcp-proxy-darwin-amd64`
- `mcp-proxy-linux-arm64`
- `mcp-proxy-linux-amd64`

Each release also carries a `checksums.txt` with SHA-256 sums. `make dist` cross-compiles release-style binaries with `CGO_ENABLED=0` and `-ldflags="-s -w -X main.version=$(VERSION)"` for a static build, stripped symbols, and a stamped version. Byte-for-byte reproducibility across machines depends on toolchain, dependency, and environment pinning that this Makefile does not enforce.

## Install channels

### Download and run the pinned installer

The canonical install command lives in the [README's Quick Start](../README.md#quick-start) and is pinned to the commit that last changed `install.sh`; the release process updates the pin. Do not copy an install command from this doc into other repositories — always refer downstream users at the README so they pick up the current pin.

`install.sh` and `install` fetch the platform binary and `checksums.txt` from
the same pinned release. Both require one exact SHA-256 entry and check
`--version` before replacing `~/.local/bin/mcp-proxy`. The manifest detects
corruption; it shares the release's trust boundary. Neither installer modifies
profiles or registers plugins.

### `go install`

```bash
CGO_ENABLED=0 go install github.com/punt-labs/mcp-proxy/cmd/mcp-proxy@v0.7.0
```

Module path is `github.com/punt-labs/mcp-proxy` with the binary entry point under `cmd/mcp-proxy/`; requires a Go toolchain matching the module's `toolchain` directive. Callers on v0.4.x and earlier used `go install github.com/punt-labs/mcp-proxy@latest` (main package at the repo root); that path stopped working when v0.5.0 moved the entry point under `cmd/mcp-proxy/` (DES-017).

### Manual download

Follow the README's manual instructions to verify the binary against its release manifest before installation.

### Homebrew

The [tap formula](https://github.com/punt-labs/homebrew-tap/blob/main/Formula/mcp-proxy.rb)
pins each binary and SHA-256 separately. Check its version before installing.
The GitHub release workflow does not update the tap.

## Release checks

1. Update both installers and the installer test together. Pin both README
   commands to the installer commit. Check the raw URL after pushing.
2. Move the unreleased changes into a dated changelog section. Confirm
   downstream launchers install profiles before using `--config`.
3. Run `make check test-e2e` and then `make dist VERSION=0.7.0`. In `dist/`,
   run `sha256sum mcp-proxy-* > checksums.txt` and `sha256sum -c checksums.txt`.
4. After review and merge, tag the approved main commit with an annotated
   `v0.7.0` tag. Pushing the tag triggers `.github/workflows/release.yml`.
   It runs `make lint test`, rebuilds with the tag's numeric version and
   publishes the four binaries and manifest with generated notes.
5. Verify the published assets and both installers in fresh homes. Update
   the tap using the published checksums and refresh downstream installer pins.

## Not yet shipped

- **Linux `.deb`.** Tracked as `mcp-proxy-e34`. Would be built by `nfpm` in the release workflow.

## Lifecycle

`mcp-proxy` is a short-lived process spawned by Claude Code, not a long-running daemon. There is no service unit to install, no launchd plist, no systemd file. Claude Code owns the process lifecycle; the proxy exits when stdin closes.
