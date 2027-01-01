# Installing Gortex

Pre-built binaries are published to [GitHub Releases](https://github.com/zzet/gortex/releases) for linux/amd64, linux/arm64, darwin/amd64 (Intel Mac), darwin/arm64 (Apple Silicon), and windows/amd64. Every release is **cosign-signed**, ships **SLSA-3 provenance**, and is **VirusTotal-scanned** — see [Verifying releases](#verifying-releases-supply-chain-security) below.

**New to Gortex?** After installing, see [onboarding.md](onboarding.md) for the 15-minute walkthrough: `gortex install` (once per machine) → `gortex init` (once per repo) → verify your AI assistant uses graph tools → what to do if it doesn't.

## One-line install (Linux / macOS)

```bash
curl -fsSL https://get.gortex.dev | sh
```

Detects OS/arch, downloads the signed release tarball, verifies the SHA256 against `checksums.txt` (and the cosign signature if `cosign` is installed), drops the binary in `$HOME/.local/bin`, and adds that directory to your shell rc (`.zshrc` / `.bashrc` / fish config) inside an idempotent `# >>> gortex installer >>>` block. Re-runs upgrade in place and back up the previous binary as `gortex.previous`. No silent sudo.

**On macOS, if `brew` is on `PATH`, the script delegates to Homebrew automatically** (`brew install zzet/tap/gortex`, or `brew upgrade --cask gortex` on re-runs) so updates flow through `brew upgrade`. Set `GORTEX_NO_BREW=1` to force the tarball path instead.

Override defaults via env vars: `GORTEX_VERSION=v0.15.0` (pin a version — also disables Homebrew), `GORTEX_INSTALL_DIR=/usr/local/bin` (system-wide; you'll need write permission — also disables Homebrew), `GORTEX_NO_BREW=1` (skip Homebrew on macOS), `GORTEX_NO_PATH=1` (skip rc edits), `GORTEX_NO_VERIFY=1` (skip checksum + cosign), `GORTEX_FORCE=1` (overwrite without backup). Source: [`scripts/install.sh`](../scripts/install.sh).

## macOS — Homebrew

```bash
brew install zzet/tap/gortex
```

Homebrew strips the `homebrew-` prefix from tap repositories, so `zzet/homebrew-tap` is installed as `zzet/tap`. Updates via `brew upgrade`. No Gatekeeper prompt — `brew` doesn't set the quarantine attribute on downloads.

## Windows — one-line install (PowerShell)

```powershell
irm https://get.gortex.dev/install.ps1 | iex
```

Detects the architecture, downloads the signed `gortex_windows_amd64.zip`, verifies the SHA256 against `checksums.txt`, installs `gortex.exe` to `%LOCALAPPDATA%\Programs\gortex`, and adds that directory to your user `PATH`. Re-runs upgrade in place and back up the previous binary as `gortex.exe.previous`. `gortex upgrade` recognises this install and re-runs the installer (`gortex upgrade --run` executes it through `powershell`; pass a version to pin one).

Override defaults via environment variables: `GORTEX_VERSION=v0.15.0` (pin a version), `GORTEX_INSTALL_DIR` (custom install directory), `GORTEX_NO_PATH=1` (skip the PATH update), `GORTEX_NO_VERIFY=1` (skip checksum verification), `GORTEX_FORCE=1` (overwrite without backup). Source: [`scripts/install.ps1`](../scripts/install.ps1).

Windows on ARM is supported via x64 emulation — the installer downloads the amd64 build there too. The daemon uses an AF_UNIX socket, which requires Windows 10 1803 or newer.

## Windows — Scoop

```powershell
scoop bucket add gortex https://github.com/gortexhq/scoop-bucket
scoop install gortex
```

The bucket holds the `gortex` manifest, which points at the signed GitHub Release archives. `scoop update gortex` upgrades in place.

## Linux — Debian / Ubuntu (.deb)

```bash
ARCH=$(dpkg --print-architecture)  # amd64 or arm64
curl -LO "https://github.com/zzet/gortex/releases/latest/download/gortex_linux_${ARCH}.deb"
sudo dpkg -i "gortex_linux_${ARCH}.deb"
```

## Linux — RHEL / Fedora / CentOS (.rpm)

```bash
ARCH=$(uname -m); [ "$ARCH" = x86_64 ] && ARCH=amd64; [ "$ARCH" = aarch64 ] && ARCH=arm64
curl -LO "https://github.com/zzet/gortex/releases/latest/download/gortex_linux_${ARCH}.rpm"
sudo rpm -ivh "gortex_linux_${ARCH}.rpm"
```

## Linux — Alpine (.apk)

```bash
ARCH=$(uname -m); [ "$ARCH" = x86_64 ] && ARCH=amd64; [ "$ARCH" = aarch64 ] && ARCH=arm64
curl -LO "https://github.com/zzet/gortex/releases/latest/download/gortex_linux_${ARCH}.apk"
sudo apk add --allow-untrusted "gortex_linux_${ARCH}.apk"
```

## Direct binary download (any Linux or macOS)

```bash
# Pick the right asset for your OS/arch
OS=$(uname -s | tr '[:upper:]' '[:lower:]')  # linux or darwin
ARCH=$(uname -m)
case $ARCH in
  x86_64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
esac

curl -LO "https://github.com/zzet/gortex/releases/latest/download/gortex_${OS}_${ARCH}.tar.gz"
tar -xzf "gortex_${OS}_${ARCH}.tar.gz"
sudo mv gortex /usr/local/bin/
```

On macOS, if you downloaded via browser (not `curl`), remove the quarantine flag once:

```bash
xattr -d com.apple.quarantine /usr/local/bin/gortex
```

## Verify the install

```bash
gortex version
```

## Claude Code plugin

Gortex also ships as a Claude Code plugin with the MCP server, workflow skills, sub-agents and hooks. With the `gortex` binary installed, add the marketplace and install the plugin:

```bash
claude plugin marketplace add gortexhq/claude-plugin
claude plugin install gortex@gortex
```

The plugin covers Claude Code's MCP server, workflow skills, sub-agents and hooks. While it is enabled, `gortex install` (enabled in your user settings) and `gortex init` (enabled in your user or project settings) leave those to it and write only what a plugin cannot: the permission rule for the plugin's read-only tools, the `CLAUDE.md` blocks and the per-repo community skills under `.claude/skills/generated/`. `gortex doctor` reports a setup that registers Gortex twice. If you remove the plugin, run `gortex install` again to restore the user-level setup.

The plugin has two settings. Claude Code asks for them when you enable the plugin in a session; `claude plugin install` keeps the defaults. To change them, open `/plugin`, select the plugin and choose **Configure options**, then run `/reload-plugins`:

| Option | Values | Overridden by |
|--------|--------|---------------|
| `tools_preset` | `default`, `core`, `full` ([presets](mcp.md#restricting-the-tool-surface-presets)) | `GORTEX_TOOLS` |
| `hook_mode` | `deny` (default), `enrich`, `consult-unlock`, `nudge` (the postures of `gortex install --hook-mode`) | `GORTEX_HOOK_MODE` |

With `default` the plugin asks for no preset, so your `mcp.tools` config or instruction profile applies, or else the compact 21-tool surface. The LLM provider and telemetry are not plugin options, because the shared daemon reads them: set them in the [Gortex config](llm.md) and with `gortex telemetry`.

The environment variables win over the options, so a value you already export keeps working, for example in the `env` block of Claude Code's `settings.json`: `{ "env": { "GORTEX_HOOK_MODE": "enrich" } }`. Type an option as it is listed: a value that gortex does not recognise is ignored with a warning and the default applies. Only the plugin reads `GORTEX_HOOK_MODE`: hooks written by `gortex install` keep the posture they were installed with. `deny` blocks a call only under [these conditions](agents.md#when-claude-codes-deny-posture-blocks-a-call).

The hooks start `gortex` directly rather than through a shell, so on Windows they don't need Git Bash. This needs Claude Code 2.1.139 or newer: older versions run plain `gortex` instead of `gortex hook`, so the hooks do nothing and the help text ends up in the session. If `gortex` is not on `PATH`, Claude Code shows a hook error and carries on. Update the plugin and the binary together: an older binary ignores the settings of a newer plugin.

The workflows appear as `/gortex:<name>`, for example `/gortex:explore`. The marketplace at [gortexhq/claude-plugin](https://github.com/gortexhq/claude-plugin) is generated from this repository by `gortex plugin emit` on each release.

To measure whether the plugin's skills and hooks lead Claude to use Gortex, run `make claude-plugin-eval` in a checkout. It calls a model on your account; [bench/plugin-eval](../bench/plugin-eval/README.md) covers the cost and how to read the result.

### For a team or an organization

To give everyone who works in a repository the plugin, run `gortex init --team` there and commit `.claude/settings.json`. It adds the marketplace and the enabled plugin to that file and keeps every other key:

```json
{
  "extraKnownMarketplaces": {
    "gortex": {
      "source": { "source": "github", "repo": "gortexhq/claude-plugin" },
      "autoUpdate": true
    }
  },
  "enabledPlugins": { "gortex@gortex": true }
}
```

Claude Code [registers the marketplace](https://code.claude.com/docs/en/plugins/org#require-plugins-per-repository) for a collaborator once they trust the folder. Enabling a plugin in the project settings does not install it, so each collaborator then runs `claude plugin install gortex@gortex --scope project` once in their clone. After that, updates arrive through plugin auto-update. Each machine still needs the `gortex` binary on `PATH`, and `gortex init` leaves the MCP server and the hooks to the plugin from that run on. To opt out on one machine, set `"gortex@gortex": false` in `.claude/settings.local.json`. What `gortex init --team` commits, `.mcp.json` and the permission rule in `.claude/settings.json`, follows that shared file alone: your local and user settings decide only whether the run installs the hooks in your `.claude/settings.local.json`.

`--team` only adds what is missing. A `gortex` marketplace entry the file already has stays as it is, with its own source and auto-update setting, and the plugin is enabled from it. When the file sets `"gortex@gortex"` to `false`, or enables a `gortex` plugin from another marketplace, `--team` adds nothing and says so; change that entry yourself to switch, because `--force` does not. A `.claude/settings.json` that is not valid JSON, or whose `permissions` is not an object with a list under `allow`, is left unchanged and `gortex init --team` stops with an error.

An organization can cover every machine instead by putting the same two keys in Claude Code's [managed settings](https://code.claude.com/docs/en/plugins/org#require-a-marketplace-and-its-plugins): server-managed settings, an MDM policy or a `managed-settings.json` file. Claude Code then registers the marketplace and installs the plugin at the start of each user's next session, users cannot turn the plugin off in their own settings, and `"autoUpdate": true` on the managed marketplace entry keeps auto-update on for everyone. Gortex itself reads `enabledPlugins` from the user and project settings only. Where the plugin comes from managed settings alone, each developer also sets `"gortex@gortex": true` under `enabledPlugins` in their own `~/.claude/settings.json`; without it, `gortex install` and `gortex init` register Gortex a second time. Claude Code keeps applying the managed value either way.

## System requirements

Every published binary is self-contained — there is no runtime dependency to
install, and no minimum glibc or `libstdc++` version.

| Platform | Requirement |
|---|---|
| Linux (amd64 / arm64) | Any kernel ≥ 3.7. Statically linked — runs unchanged on glibc distros of any vintage (Debian 11, Ubuntu 20.04, RHEL 8, Astra …) and on musl distros like Alpine. |
| macOS (amd64 / arm64) | macOS 11+. Links only against system frameworks. |
| Windows (amd64) | Windows 10+. The mingw C/C++ runtime is linked in, so no DLLs to ship. |

Linux builds up to and including v0.61.4 were dynamically linked and so
inherited the build host's `GLIBCXX`/`GLIBC` floor — on anything older than
Ubuntu 24.04 / Debian 13 they failed at startup with:

```
gortex: /lib/x86_64-linux-gnu/libstdc++.so.6: version `GLIBCXX_3.4.32' not found
```

If you hit that, upgrade to a later release; no workaround is needed.

**One caveat to the static linux build:** custom tree-sitter grammars
(`index.grammars` in `.gortex.yaml`) load a shared object at runtime, which a
static binary cannot do. Gortex logs a warning and skips those entries — the
257 built-in grammars are unaffected. If you need a custom grammar on Linux,
[build from source](#from-source); that build is dynamically linked and
supports them.

## Verifying releases (supply-chain security)

Every GitHub release is:

- **Signed with [cosign](https://github.com/sigstore/cosign)** — keyless via GitHub's OIDC identity. Each artifact ships with matching `.sig` and `.pem` files that cryptographically prove the binary came from this repo's release workflow.
- **Attested with [SLSA-3 provenance](https://slsa.dev/spec/v1.0/levels#build-l3)** — a `multiple.intoto.jsonl` file attached to each release records the exact commit, builder, and workflow that produced every artifact. Tamper-evident and non-forgeable.
- **Scanned against ~72 AV engines via [VirusTotal](https://virustotal.com)** — the detection count (e.g. `0 / 72`) is posted in each release's notes, with a link to the full per-engine report.

You don't need to verify manually if you're installing via `brew` / `dpkg` / `rpm` — those paths go through package managers that check integrity themselves. Verification matters when you're redistributing Gortex downstream, running it inside a locked-down enterprise environment, or writing your own installer.

**cosign** — install once via `brew install cosign`, `apt install cosign`, or from [the cosign releases page](https://github.com/sigstore/cosign/releases). Then:

```bash
TAG=v0.14.0                          # replace with the release you downloaded
FILE=gortex_linux_amd64.tar.gz       # pick your artifact

BASE="https://github.com/zzet/gortex/releases/download/${TAG}"
curl -LO "${BASE}/${FILE}"
curl -LO "${BASE}/${FILE}.sig"
curl -LO "${BASE}/${FILE}.pem"

cosign verify-blob \
  --certificate "${FILE}.pem" \
  --signature "${FILE}.sig" \
  --certificate-identity-regexp 'https://github\.com/zzet/gortex/\.github/workflows/.+@refs/tags/v.+' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "${FILE}"
```

Expected output: `Verified OK`. Anything else — stop and delete the binary.

**SLSA-3** — install [`slsa-verifier`](https://github.com/slsa-framework/slsa-verifier/releases) once. Then:

```bash
curl -LO "${BASE}/multiple.intoto.jsonl"

slsa-verifier verify-artifact "${FILE}" \
  --provenance-path multiple.intoto.jsonl \
  --source-uri github.com/zzet/gortex \
  --source-tag "${TAG}"
```

Expected output ends with `PASSED: SLSA verification passed`.

**VirusTotal** — open the release page on GitHub. The notes include a per-asset scan table like `gortex_linux_amd64.tar.gz — 0 / 72` with a link to the full report. A non-zero detection on a Go binary is usually a false positive (Go's static linking + stripped symbols trips heuristics), but you should still compare against prior releases before trusting the download.

## From source

Requires Go 1.26+ and a C toolchain (the tree-sitter extractors are CGO — no way around it).

When building with gcc, set both flags below to avoid tree-sitter heap corruption
from strict aliasing ([#821](https://github.com/zzet/gortex/issues/821)). Keep
`-O2 -g`, because these variables replace Go's default C/C++ flags. Alternatively,
use `make build`, which sets the flags automatically, or use clang
(`CC=clang CXX=clang++`).

```bash
git clone https://github.com/zzet/gortex.git
cd gortex
CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing" \
  go build -o gortex ./cmd/gortex/
sudo mv gortex /usr/local/bin/
```

`go install github.com/zzet/gortex/cmd/gortex@latest` works from the first release whose `go.mod` has no `replace`
line. Go refuses to install an earlier release this way. It needs the same C toolchain and flags as the build above.

## Telemetry

Gortex's anonymous usage telemetry is **off by default** and fully opt-in. The first run of `gortex init` prints a one-time notice. Enable, disable, or inspect it with `gortex telemetry on | off | status`, or disable globally with `DO_NOT_TRACK=1`. Full details — what is and isn't collected, where state lives, and transmission gating — are in [telemetry.md](telemetry.md).
