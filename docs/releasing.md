# Release procedure

Release from a reviewed commit. Keep binary/source checksums tied to that exact packaging input.

## Validate

Run `go run ./tools/dev validate` natively on Windows, Linux and macOS with the pinned patched Go release (1.27.4). Record architecture and skipped tests; cross-compilation is not native execution. See [validation status](validation.md) and [compiler prerequisites](../CONTRIBUTING.md#validation-prerequisites).

CI runs formatting, vet, race tests, real CLI/MCP workflows, selected .NET and offline Node fixtures, and vulnerability scanning. Scanner/network failures fail the check. Consumer project builds still require their own inputs and approved dependency policy.

## Package

```sh
go run ./tools/dev clean
go run ./tools/dev package "$tag"
```

Set `tag` to the reviewed release tag. Full release packaging checks its version against the Git-source plugin manifests before writing any outputs. The developer and CI option `--native` packages only the current OS/architecture and can use a temporary candidate version. Packaging requires the pinned patched Go release (1.27.4 or newer). See the [version and rollback rules](AGENT_PLUGIN_PUBLICATION.md#version-and-rollback-rules) when updating the plugin version.

The task produces six directly runnable per-platform binaries, a matching `_source.tar.gz` archive, and `dist/SHA256SUMS`. It also produces the agent plugin ZIPs and `dist/AGENT_PLUGIN_SHA256SUMS`. Binary names are `paragit_<version>_<os>_<arch>` with `.exe` on Windows. The source archive includes public source, build scripts, pinned vendored module source and compiler information. Vendoring happens in a private disposable copy. Use an approved cache for offline builds.

All binary downloads retain ParaGit's GPL notice through the corresponding source release. Publish the source archive and checksums alongside the bare binaries. Never substitute a source archive from another commit. The source archive rebuilds with `-mod=vendor`; its `BUILDINFO.txt` records the version and command.

Cross-build success does not certify target runtime behaviour. Download candidate binaries directly, verify checksums, make non-Windows files executable where required, and exercise `version`, `doctor`, help and representative workflows on native hosts. Do not suppress a platform failure or replace a shared link with a copy.

## First push

Binaries belong in Releases, not Git history. The repository holds no prebuilt executables.

The first push to `main` or `master` triggers native CI and temporary native download artifacts. Those expire after 14 days and require GitHub sign-in. Live README badges report actual workflow/release state; before execution or publication they may show no result.

## Draft and publish

Create and push a reviewed version tag yourself. From Actions, select **Draft release**, select that same tag as the workflow ref, and enter its version. The workflow rejects a tag that differs from the checked-out commit, validates natively, packages all targets, verifies extracted binaries on six native runners and opens a draft. Unavailable runners block the workflow. It never creates a tag or publishes a draft automatically.

Versions containing a hyphen create prerelease drafts. Review native results, architecture coverage, vulnerability scan, licence/source bundles, checksums and release notes. Publish the draft yourself only after these checks pass. Durable public downloads appear in [Releases](https://github.com/thecodingrasta/paragit/releases).

## Repository settings

Enable private vulnerability reporting, protect the default branch, require native validation and review workflow changes. Enable secret scanning where available. Confirm the right to license all source under GNU GPL v3 or later. Local tools do not change remote settings or publish anything.

## Maintain

`go run ./tools/dev clean` removes only recognized owned `dist` outputs. It refuses unknown files and directory links; it never cleans user lanes or shared package caches. Review pinned dependency/action updates and rerun affected protocol, safety and packaging checks.

## Vulnerability gate

Do not package or publish from a Go toolchain whose `govulncheck` result reports reachable standard-library or dependency vulnerabilities. The local Windows Go 1.27.2 environment used for development is not release evidence when the current vulnerability database identifies fixes in a later patched toolchain. Run the scan with the exact patched toolchain used for packaging, retain its output with the release evidence, and require the reusable CI vulnerability job to pass before draft creation.

