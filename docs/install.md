# Install and verify

ParaGit is one executable per platform. Needs Git 2.43 or newer on `PATH` (or named by `PARAGIT_GIT`). Nothing else is required to run it; Go is needed only to build from source.

## Download

Take the files from [Releases](https://github.com/thecodingrasta/paragit/releases) for the version you want:

| Platform | File |
| --- | --- |
| Windows x64 / arm64 | `paragit_<version>_windows_amd64.exe`, `paragit_<version>_windows_arm64.exe` |
| Linux x64 / arm64 | `paragit_<version>_linux_amd64`, `paragit_<version>_linux_arm64` |
| macOS Intel / Apple silicon | `paragit_<version>_darwin_amd64`, `paragit_<version>_darwin_arm64` |

Also download `SHA256SUMS` and the matching `paragit_<version>_source.tar.gz` from the same release. The checksums file lists every file of that release, so one `SHA256SUMS` covers the binaries and the source. Never mix a checksums file with binaries from another release.

## Verify

Windows (PowerShell):

```powershell
$name = 'paragit_v0.1.5_windows_amd64.exe'
$want = (Get-Content .\SHA256SUMS | Where-Object { $_.EndsWith("  $name") }).Split(' ')[0]
$got  = (Get-FileHash .\$name -Algorithm SHA256).Hash.ToLowerInvariant()
if ($got -ne $want) { throw "Checksum mismatch for $name" }
```

Linux:

```sh
grep '  paragit_v0.1.5_linux_amd64$' SHA256SUMS | sha256sum -c -
```

macOS:

```sh
grep '  paragit_v0.1.5_darwin_arm64$' SHA256SUMS | shasum -a 256 -c -
```

Replace the version and architecture with yours. A line that does not print `OK` (or a thrown mismatch) means the file is not the one that was released; do not run it.

## Put it on your PATH

Rename or link the file to `paragit` (`paragit.exe` on Windows) in a directory on your `PATH`. On Linux and macOS make it executable with `chmod +x`. Then check:

```sh
paragit version     # the version you downloaded, plus platform and Go runtime
paragit doctor      # Git program, line endings, filesystem warnings
```

On Windows with WSL, install the Windows build for repositories on a Windows drive and the Linux build for repositories in WSL; either accepts `C:\...` and `/mnt/c/...` paths. See [Windows, WSL and `/mnt/c`](wsl.md).

## Upgrade

1. Pause agents using the root. Let active operations finish and recover interrupted lanes with the current version.
2. Stop every ParaGit MCP host using that root and wait for its server process to exit. An idle host still runs the executable it originally started.
3. Back up the lane root, replace the executable, and run `paragit version` and `paragit doctor --root ROOT` from the source checkout. Start each MCP host again using the updated executable.

Current writers record and check the root coordination protocol and operating-system runtime on mutation. Compatible builds still use the ordinary registry and lane locks. Historical binaries ignore the coordination record, so the shutdown step is required. Use one runtime per root. A Windows executable launched from WSL still uses the Windows runtime.

Before downgrading, use a separate root or restore a backup from the version you plan to resume. Older binaries may ignore the guard and fail to read newer lane state or journals. If the coordination record is incomplete, stop all clients and inspect the root and its backup before any repair.

## Build from source

```sh
go run ./tools/dev setup
go run ./tools/dev build
```

The executable lands in `dist/`. Packaging for release is described in [releasing](releasing.md).
