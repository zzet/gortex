# Fork Linux builds

Built with Gortex by [Andrey Kumanyaev](https://github.com/zzet/gortex).

The `Fork Linux binaries` workflow builds two static Linux executables: `amd64`
(Intel and AMD x86-64) and `arm64`. Both include the same web export from the
full `rcarmo/gortex-web` commit in [`gortex-web.ref`](../gortex-web.ref).

GitHub Actions runs it for pull requests to `main`, pushes to `main`,
`rcarmo-v*` tags, and manual dispatch. The workflow smoke-tests each executable
on a runner of the matching architecture. The test starts the daemon in an
empty directory, loads two UI pages and a JavaScript asset, indexes a Git
fixture, and checks the graph preview APIs. It needs no publication credentials.

Download `gortex-linux-amd64` or `gortex-linux-arm64` from the workflow run.
Each artifact contains a tarball and its SHA-256 checksum. The archive has a
single executable, licence files, and `BUILD-REVISIONS` with both source SHAs.
For example:

```sh
sha256sum -c gortex_linux_amd64.tar.gz.sha256
tar -xzf gortex_linux_amd64.tar.gz
./gortex daemon start --http-addr 127.0.0.1:7411
```

Open <http://127.0.0.1:7411/>. Node.js is needed only at build time.

For a GitHub prerelease, tag the tested backend revision as
`rcarmo-v<version>-pre.<number>`. After the tag's build succeeds, dispatch
`Publish fork Linux prerelease` from `main` with that tag and the build run ID:

```sh
gh workflow run fork-linux-publish.yml -R rcarmo/gortex --ref main \
  -f tag="$TAG" -f run-id="$RUN_ID"
```

Set `TAG` to the prerelease tag and `RUN_ID` to its successful build run ID. The workflow verifies the
archives, both source revisions, and the uploaded checksums before publishing.
It can use an existing draft with custom notes. Keep the upstream `v*` tags for
upstream's signed release workflow, which uses its own credentials.

## Updating either fork

1. Fetch and merge `upstream/main` in the relevant fork: `gortexhq/web` for
   `gortex-web`, or `zzet/gortex` for `gortex`. Keep fork changes on topic
   branches and open PRs against the appropriate fork's `main`.
2. For a web or paired API change, test the two local checkouts together.
   Merge the web change first and put the full SHA of the resulting web
   commit in the backend's `gortex-web.ref`. The SHA must be reachable in
   `rcarmo/gortex-web` before backend CI can fetch it. For a paired change
   still under review, a pushed web feature commit can be pinned provisionally;
   update the pin to the merged SHA if it changes.
3. Run the backend workflow with that pin before merging. Backend-only merges
   leave the pin alone. If upstream rewrites history, identify the equivalent
   fork point and inspect the merge before updating `main`; don't force-reset
   the fork to upstream.

## Build locally

With the repos side by side, use Node.js 24 and the Go version in `go.mod`.
Check out the pinned web commit for a release build, or use your working web
checkout to test changes to both repos. Each `make fork-linux-release` stages
the web export temporarily; run the two targets sequentially in one checkout.
On a 4 GiB workspace, stop idle previews and do not overlap Go builds, Next
builds, browser tests, or race tests. The local Go target uses one compiler
job and limits Go runtime parallelism to two threads. Increase
`GO_BUILD_JOBS` only on a runner with memory to spare. Use targeted tests
locally and CI for the full architecture matrix.

```sh
make -C ../gortex-web install check
make fork-linux-release LINUX_ARCH=amd64
make fork-linux-release LINUX_ARCH=arm64
bash scripts/smoke-fork-linux.sh dist/linux-amd64/gortex
bash scripts/smoke-fork-linux.sh dist/linux-arm64/gortex qemu-aarch64
```

These compiler defaults assume an x86-64 Linux host with GCC, G++, `readelf`,
and GNU AArch64 cross compilers (`gcc-aarch64-linux-gnu` and
`g++-aarch64-linux-gnu`). On native ARM64, pass `LINUX_CC=gcc LINUX_CXX=g++` and
omit `qemu-aarch64` for the ARM64 smoke test. Use `WEB_DIST=/path/to/out` if the
web repo is not next to `gortex`. Upstream's Go build targets still work without
web assets.
