# Releasing genv

The main copy is `https://gitlab.peapod.fyi/ks1686/genv`, and GitHub is its mirror. Push the
release commit and its tag to GitLab in one command, `git push origin main vX.Y.Z`. GitLab
limits how often it mirrors, so a tag pushed right after its commit can stay behind until the
next push. If a tag has not reached GitHub after a few minutes, use **Update now** under
Settings > Repository > Mirroring repositories.

A pushed tag makes GitHub Actions publish the GitHub release, the Homebrew cask and the
Scoop manifest with GoReleaser. The AUR packages follow from the machine that makes the
release, with `scripts/aur/publish.sh`.

## The release key

One SSH key, "pea pod", signs the tags and pushes the AUR packages, from whichever machine
makes the release. Its fingerprint is `SHA256:78K5dvVmhPBb34YnPipfV3UjYeoDJzWWQIF+vDkcqXk`.
The private half is never a file or a CI secret: an SSH agent holds it, and `RELEASE_AGENT` is
the socket of that agent. The maintainer's `peapod-key` command finds the agent:

- `peapod-key check` tests a real signature. If it fails, stop before anything is public.
- `peapod-key tag vX.Y.Z -m "genv vX.Y.Z"` makes the signed tag and verifies it.
- `peapod-key run CMD` runs a command with `RELEASE_AGENT` set.

Without that command, set `RELEASE_AGENT` by hand, and sign with `SSH_AUTH_SOCK="$RELEASE_AGENT"`, `gpg.format=ssh`,
`user.signingkey=~/.ssh/peapod_release.pub` and `Pea Pod <k.smires101@peapod.fyi>`; GitLab
shows only that address as verified. Tags up to `v4.8.3` are older than this key and stay as
they are.

---

## Versioning

| Tag | Meaning |
| --- | --- |
| `v0.1.0-beta.1` | First public prerelease (shipped) |
| `v0.1.0` | First stable release — M1 and M2 complete on Linux |
| `v0.2.0` | M3–M5 complete (scan, status, JSON output, --yes/--timeout/--debug, macOS + WSL2 validation) |
| `v1.0.0` | M6 and M7 complete (stable API/quality bar + UX command set) |
| `v2.0.0` | M8 and M9 complete (env and shell configuration management) |
| `v2.1.0` | M10 complete (services management, new adapters: zypper/xbps/emerge, historical Snap Store publishing) |
| `v2.2.0` | Scoped M13 surface (schema v5 `files`/`hooks`, host selectors, `pull` / `status --files` / `adopt --files`) |
| `v2.3.0` | Native Windows support (`windows` host, `winget`/`scoop`/`choco`, merge-dir file links) |
| `v3.0.0` | M11 updates checker, M12 named profiles, full M13 lifecycle hooks, upgrade JSON/filtering, tracked ecosystem adapters |
| `v3.2.x` | Outdated-aware `genv upgrade` / `updates check` (default plan only packages with detected updates) |
| `v4.0.0` | Schema v7 PowerShell parity + schema v8 portable multi-target (`defaults`/`targets`, migrate/export/map, foreign-lock gate) |
| `v4.0.1` | Fix schemaVersion 8 materialize gaps (`status` / `upgrade` / `updates` / hooks / env·shell·service reads) + Arch CLI matrix CI |
| `v4.0.2` | Apply continues past file mismatches; human file plans + `--backup`; brew-formula service status; updates `--help`; launchd re-register after genv upgrade |
| `v4.0.3` | Explicit skip message for post-apply hooks on file mismatch; `scan --dry-run` + confirmation/`--yes` |
| `v4.0.4` | Prefer PATH-stable genv path for updates LaunchAgent/systemd; agent dangling-path checks in status/validate; AUR publish retry + aur-only repair |
| `v4.0.5` | Brew bin derivation without SameFile mid-upgrade; strip Homebrew shims from scheduled PATH; `__run-once` / brew / notify timeouts so launchd cannot wedge |
| `v4.0.6` | Per-manager outdated timing in updates.log to diagnose slow launchd checks vs timeout fallback |
| `v4.0.7` | `__run-once` no longer hangs on osascript notify until 5m deadline (exit 4) |
| `v4.0.8` | `add`/`adopt` Tab completions via `genv __complete repo-packages` (cached dumps + search fallback) |
| `v4.0.9` | Lifecycle hooks inherit stdin + receive `GENV_YES` when `--yes` is set |
| `v4.0.10` | Darwin GitHub Release / Homebrew binaries are Developer ID signed and notarized |
| `v4.0.11` | Fail-closed `add`, schema v8 defaults, native apt/dnf/apk, Windows CI/test hardening (tag exists; GitHub Release aborted on Pro-only GoReleaser keys) |
| `v4.0.12` | Drop Pro-only winget/chocolatey GoReleaser keys so OSS publish can succeed |
| `v4.0.13` | Self-hosted Scoop bucket (`ks1686/scoop-bucket`) |
| `v4.1.0` | First tagged Scoop upload from CI (token template matches Homebrew) |
| `v4.2.0` | Windows apply skip-if-present, 10m timeout, live status, `--skip-packages`, `external` manager |
| `v4.2.1` | Apply/status list only needed managers; 30s listing timeout so hung Composer cannot stall Windows CI |
| `v4.2.2` | Every manager probe bounded (scan/search/upgrade/outdated/services); crash-safe fsync'd spec & lock writes; atomic pull; docs/completions/CI fixes; updates worker shutdown grace |
| `v4.3.0` | Windows updates scheduler, vscode stable-only outdated detection, lock/apply recovery, and `genv upgrade` OS/firmware steps |
| `v4.3.1` | Index refresh before outdated; user-facing `scan` default; apply `--skip-packages` quiet; vscode prefers `cursor`; hidden Windows updates host; upgrade `--json`/`--only` polish |
| `v4.3.2` | Spec adapters; apply `--source-root`; file `contentHash` / `perm` / per-entry backup; `files adopt`; launchd/systemd service templates; hook `continueOnError`; lock/adopt/disown fixes |
| `v4.3.3` | Drop legacy Homebrew cask `postflight` hook (PreferStable + caveat); silences brew `postflight_steps` deprecation |
| `v4.4.0` | Schema v9 managed external releases (replace Snap ship); Windows schtasks per-user + WUA ResultCode messaging |
| `v4.4.1` | Non-interactive scheduled updates + system-scope elevate for managed external installs (Fixes #173); grpc 1.83.2 |
| `v4.5.0` | Hook changed/skipped/error contract; status/export `--verify`; export manager-not-supported FPs; help no longer hardcodes schemaVersion 8; unmatched skip/only config-drift WARN |
| `v4.5.1` | Template backup:true without --force (#190); uv git URL tool-name matching (#191) |
| `v4.5.2` | Correctness and hardening pass over #195–#211: private spec writes, shell-wrapper and export/pull escape fixes, `apply --json` consent gate, lock-mutation coverage, bounded subprocess waits, WUA result-code separation, systemd `%` escaping, unique service unit names |
| `v4.6.0` | Schema block for Windows `services.*.scheduled_task` |
| `v4.7.0` | Schema v10 local modules and verified service changes |
| `v4.7.1` | `genv service restart`, stricter version and spec-size validation, lint gate |
| `v4.7.2` | `genv clean` skips a busy uv cache and an empty pip cache |
| `v4.7.3` | Go 1.26.9 stdlib security fixes; SHA-pinned, least-privilege release workflow; Homebrew cask installs bash/zsh/fish completions |
| `v4.7.4` | Spec writes preserve a symlinked `genv.json`; hermetic tests on unclassified Linux hosts; current upload-artifact |
| `v4.7.5` | Apply no longer duplicates rc source lines; status treats missing env, shell, and services as not yet applied |
| `v4.7.6` | External archive install skips an unused hard link or symlink |
| `v4.8.0` | Opt-in privileged update helper, `genv updates preflight`, specs are no longer HTML-escaped, Go 1.27 |
| `v4.8.1` | Fixes for the privileged update helper (full upgrades on Arch, safe stop, no lost restarts) |
| `v4.8.2` | No partial upgrades on Arch, hardened update helper |
| `v4.8.3` | Update helper on macOS: complete uninstall and correct version status |
| `v4.8.4` | Maintenance: new release key, AUR packages published outside GitHub Actions |

Use pre-release suffixes (`-beta.N`, `-rc.N`) for any release that is not fully
validated. GoReleaser's `skip_upload: auto` setting skips the Homebrew and Scoop
publishers for pre-release tags, and the AUR publish job skips pre-release
versions itself — so only stable tags reach those channels.

---

## One-time setup (before the first stable release)

These steps only need to be done once. After that, every `v*` tag publishes
automatically.

### 1. GitHub Actions permissions

In the repository settings → Actions → General, confirm:

- "Allow all actions" or allow the specific actions used
- "Read and write permissions" for the default `GITHUB_TOKEN` (needed to create releases)

### 2. Apple Developer ID signing and notarization

Darwin release binaries are signed with a **Developer ID Application** certificate
and notarized via App Store Connect (GoReleaser → anchore/quill on `ubuntu-latest`).
Cosign continues to sign `checksums.txt` separately.

Without these secrets, GoReleaser skips `notarize.macos` and ships adhoc-signed
Darwin binaries (the pre-v4.1 behavior).

**2a. Create a Developer ID Application certificate**

1. Open [Certificates](https://developer.apple.com/account/resources/certificates/list).
2. Create a certificate of type **Developer ID Application**.
3. Upload a Certificate Signing Request (CSR). Generate one locally:

   ```bash
   mkdir -p .local/apple-signing
   openssl req -new -newkey rsa:2048 -nodes \
     -keyout .local/apple-signing/DeveloperID.key \
     -out .local/apple-signing/DeveloperID.csr \
     -subj "/emailAddress=YOU@example.com/CN=Developer ID Application/C=US"
   ```

4. Download the `.cer`, double-click to import into Keychain Access (keep the
   private key that matched the CSR on the same Mac).
5. In Keychain Access, select the **Developer ID Application** identity →
   Export → `.p12`, and choose a strong password. Store the `.p12` and password
   outside the repo (`.local/` is gitignored).

**2b. Create an App Store Connect API key**

1. Open [Users and Access → Integrations → Team Keys](https://appstoreconnect.apple.com/access/integrations/api).
2. Generate a key with **Developer** access (or App Manager).
3. Download the `.p8` once (`AuthKey_<KEY_ID>.p8`). Note the **Key ID** and
   **Issuer ID** (UUID on the same page).

**2c. Add GitHub Actions secrets**

The `MACOS_*` secrets live in the **`release`** GitHub environment, not as
repository secrets. That environment only deploys from `v*` tags, so a branch,
pull request, or manual run from a non-tag ref cannot read them. Upload them
with `--env release`:

```bash
# Password from Keychain (or omit the variable to be prompted, input hidden):
MACOS_P12_PASSWORD="$(security find-generic-password -w -s <item>)" \
./scripts/set-macos-signing-secrets.sh \
  --p12 /path/to/Certificates.p12 \
  --p8 /path/to/AuthKey_XXXXXXXXXX.p8 \
  --key-id XXXXXXXXXX \
  --issuer-id 00000000-0000-0000-0000-000000000000 \
  --env release
```

Secrets created (environment `release`):

| Secret | Contents |
| --- | --- |
| `MACOS_SIGN_P12` | base64 of the `.p12` |
| `MACOS_SIGN_PASSWORD` | password that opens the `.p12` |
| `MACOS_NOTARY_KEY` | base64 of the `.p8` |
| `MACOS_NOTARY_KEY_ID` | API Key ID |
| `MACOS_NOTARY_ISSUER_ID` | Issuer UUID |

**2d. Verify a Darwin artifact after the next release**

Team ID for this project: `7R2VPW8GH4`  
Identity: `Developer ID Application: KARIM SMIRES (7R2VPW8GH4)`

```bash
codesign -dv --verbose=4 ./genv
# Expect: Authority=Developer ID Application: KARIM SMIRES (7R2VPW8GH4)
#         TeamIdentifier=7R2VPW8GH4

# Bare CLI tools often report "does not seem to be an app" from spctl -a;
# that is normal. Prefer exec assessment / successful launch under quarantine:
spctl -a -t exec -vv ./genv
./genv version
```

**2e. Shared signing credentials**

The Apple Developer ID Application certificate, App Store Connect API key, and
notarytool setup on Karim's Mac are shared with umbilical
([ks1686/umbilical](https://github.com/ks1686/umbilical), see
[docs/RELEASE.md](https://github.com/ks1686/umbilical/blob/main/docs/RELEASE.md))
and the other app (PeaProxy). Rotating, revoking or moving them can break the
other apps' signing, so test a signed build of genv, PeaProxy and umbilical
before any such change.

In this repo, Darwin signing and notarization run in CI: the tagged Release
workflow runs GoReleaser (anchore/quill on `ubuntu-latest`) using the
`MACOS_*` GitHub Actions secrets, which `scripts/set-macos-signing-secrets.sh`
uploads from the local `.p12` and `.p8`. If you rotate the certificate or API
key, re-upload these secrets here and update the other apps too. Keep the raw
key files out of the repo and out of any other CI.

### 3. Homebrew tap

GoReleaser pushes the formula to a separate `homebrew-tap` repo.

1. Create the repo **`ks1686/homebrew-tap`** on GitHub (public, empty is fine).
2. In the **`ks1686/genv`** repository settings → Secrets and variables → Actions,
   add a repository secret named **`HOMEBREW_TAP_GITHUB_TOKEN`**.
   - Generate a fine-grained PAT at GitHub Settings → Developer Settings → Personal access tokens → Fine-grained tokens.
   - Grant it **Contents: Read and write** on the `ks1686/homebrew-tap` repository only.
   - No other permissions are needed.

Users install after setup:

```bash
brew tap ks1686/tap
brew install --cask genv
```

### 4. Scoop bucket

GoReleaser pushes a Scoop manifest to a separate `scoop-bucket` repo. It does
not create that repo; create it first (`gh repo create`). The release workflow
`GITHUB_TOKEN` cannot push to another repository.

1. Create the repo **`ks1686/scoop-bucket`** on GitHub (public). Do **not** add
   the `scoop-bucket` GitHub topic — that lists the bucket on scoop.sh.
2. In the **`ks1686/genv`** repository settings → Secrets and variables → Actions,
   add a repository secret named **`SCOOP_BUCKET_GITHUB_TOKEN`**.
   - Generate a fine-grained PAT at GitHub Settings → Developer Settings → Personal access tokens → Fine-grained tokens.
   - Grant it **Contents: Read and write** on the `ks1686/scoop-bucket` repository only.
   - Do not reuse `HOMEBREW_TAP_GITHUB_TOKEN` unless that token is also granted
     on `scoop-bucket`.
   - Do not put a `gh` OAuth token (`gho_…`) into Actions secrets.
3. Leave `scoops.directory` unset so manifests live at the bucket root
   (`scoop install genv` cannot find the manifest otherwise).
4. If the secret is missing, GoReleaser skips the Scoop upload (`skip_upload: true`)
   and the rest of the release still publishes. With the secret set, `skip_upload`
   is `auto` (stable tags upload; prereleases do not).

Users install after a tagged release has pushed `genv.json`:

```powershell
scoop bucket add ks1686 https://github.com/ks1686/scoop-bucket
scoop install genv
```

### 5. AUR (`genv-bin` and `genv`)

Two AUR packages are published on every stable release, with the release key.

- **`genv-bin`** — installs a pre-compiled binary downloaded from the GitHub release. Fast to install; no Go toolchain required.
- **`genv`** — compiles from source using `go build`. Takes longer but lets users audit the build on their own machine.

The two packages `conflict` with each other so users can only have one installed at a time.

`scripts/aur/<package>/` holds the `PKGBUILD` and `SRCINFO` of each package with placeholders for
the version and the checksums. A change to one of the two files usually needs the same change in
the other; on Arch, `makepkg --printsrcinfo` shows what `SRCINFO` should be.

```bash
peapod-key run scripts/aur/publish.sh X.Y.Z --dry-run   # everything except the push
peapod-key run scripts/aur/publish.sh X.Y.Z
```

The script needs the GitHub release to exist, refuses prereleases and older versions, and leaves a
package alone that is already up to date, so it can be run again after a failed connection. The
AUR's host key is pinned in `scripts/aur/known_hosts`. Compare a new one with the fingerprints on
<https://aur.archlinux.org/> before changing it.

Users install with:

```bash
paru -S genv-bin   # pre-compiled binary (fast)
paru -S genv       # builds from source
```

---

## Release checklist

1. **Make sure `main` is the commit you want to ship.**

2. **Run local CI** to catch any issues before tagging:

   ```bash
   go test ./...
   goreleaser release --clean --snapshot  # dry-run: builds artifacts, no publish
   ```

3. **Update CHANGELOG.md** — move the `Unreleased` section to the new version with today's date.

4. **Check the release key, then create and push a signed tag** to GitLab (`origin`). The mirror copies it to GitHub, where the release workflow runs:

   ```bash
   git checkout main
   git pull --ff-only origin main
   peapod-key check
   peapod-key tag v0.1.0 -m "genv v0.1.0"
   git push origin v0.1.0
   ```

5. **Watch GitHub Actions → Release workflow.** It will:
   - Run `go test ./...`
   - Build binaries for linux/darwin/windows × amd64/arm64
   - Bundle them as `.tar.gz` (`.zip` for Windows)
   - Generate `checksums.txt`
   - Publish a GitHub Release with all artifacts
   - Push the Homebrew formula to `ks1686/homebrew-tap`
   - Push `genv.json` to `ks1686/scoop-bucket` (Scoop pipe continues on error — confirm the file landed)

   Then publish the AUR packages (skip this for a prerelease):

   ```bash
   peapod-key run scripts/aur/publish.sh 0.1.0
   ```

6. **Verify** by downloading one artifact and running:

   ```bash
   ./genv version
   # Expected: genv v0.1.0
   ```

7. **Verify Homebrew** (if you have brew):

   ```bash
   brew update && brew upgrade genv
   genv version
   ```

8. **Verify Scoop** (on Windows, after the bucket has `genv.json`):

   ```powershell
   scoop bucket add ks1686 https://github.com/ks1686/scoop-bucket
   scoop update
   scoop install genv
   genv version
   ```

9. **Verify AUR** (on any Arch machine):

   ```bash
   paru -Syu genv-bin && genv version   # pre-compiled
   # or
   paru -Syu genv && genv version       # from source
   ```

---

## Release note framing

For each release, the notes should cover:

- what milestone is complete
- any known limitations or partially-validated surfaces (e.g., adapters not tested in CI)
- any breaking changes to `genv.json` schema or lock format

GoReleaser auto-generates a changelog for the release body from commit messages,
excluding `docs:`, `test:`, and `chore:` commits. Edit it on GitHub after
publish, or provide a custom body in the GoReleaser changelog config before
tagging.

---

## If you want to dry-run packaging locally

Install GoReleaser, then run:

```bash
goreleaser release --clean --snapshot
```

Artifacts land in `./dist/`. Nothing is published.

---

## Future distribution channels

Scoop is live as a self-hosted bucket (`ks1686/scoop-bucket`), not Scoop extras.
winget and Chocolatey stay unpublished (community review + GoReleaser Pro).
GitHub Release zips remain a supported Windows path.

| Channel | Status | Notes |
| --- | --- | --- |
| winget | Deferred | Publisher is GoReleaser Pro-only; default source needs microsoft/winget-pkgs review |
| Chocolatey | Deferred | Publisher is GoReleaser Pro-only; community repo has the same review gate |
| apt PPA | Deferred | `.deb` artifacts already ship via GitHub Releases |
