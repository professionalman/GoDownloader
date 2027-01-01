# Releasing GoDownloader

This is how a new version reaches users. Installed copies check GitHub Releases at startup and daily. They
offer it in **Settings → About**, and install it only when the user clicks.

## One-time setup

- **Update-signing key.** It was created with `go run ./tools/release genkey -out <folder outside the repository>`.
  - The public key is built into the app (`releaseKeyBase64` in `internal/updater/key.go`).
  - Keep `update-signing.key` secret, with an offline backup.
  - Anyone holding it can publish updates that installed copies accept.
- **Second key.** It exists since 0.9.8, for the day the first one is lost: without any key, installed copies can never be updated again and every user has to install by hand.
  - Its public key is `backupPublicKeyBase64` in `internal/updater/key.go`. Copies from 0.9.8 on accept a release signed by either key; older copies know only the first one.
  - Keep its private half offline, away from the first key, and do not use it while the first key exists.
- **NSIS.** Install it (`makensis`) and the Wails CLI (`wails3`) in the version of `go.mod`.
- **C compiler.** Install MSYS2 and put its `mingw64\bin` **first** on PATH. Another `gcc`, such as the one of Git, breaks the build.

## Each release

1. **Set the version** (plain `MAJOR.MINOR.PATCH`, higher than the last release):

   ```powershell
   go run ./tools/release setversion -version <version>
   ```

   This updates the version everywhere it appears: `build/config.yml`, the Windows version resources, the application manifest, the NSIS installer script and the Windows build task. `TestSourceMetadata_VersionConsistency` fails if any file disagrees.

   For a change between beta and stable, edit `channel` in `build/config.yml` first (see "Channels").

2. **Regenerate the licence notices** if dependencies changed, and the bindings between the window and the Go code. Then run the tests:

   ```powershell
   go run ./tools/notices
   wails3 generate bindings -d web/src/bindings -ts -i ./cmd/desktop
   go test ./...
   cd web; npx vitest run; cd ..
   ```

3. **Commit the version change and everything else.** The build records its commit, and only a build without uncommitted or new files can be signed.

4. **Build and package the installer:**

   ```powershell
   wails3 task windows:package
   ```

   `bin\` then holds the program, the installer `GoDownloader-<version>-beta-windows-amd64-setup.exe` (without `-beta` for a stable release) and a build manifest `…-build-manifest.json` with the commit and the checksums. The step stops when the program contains the user folder of the build PC, and with it the Windows account name. The usual cause is a wrong C compiler on PATH.

   The build generates the bindings again and updates the dependency lists. If `git status` shows changed files afterwards, commit them and build again.

5. **Try the installer in Windows Sandbox**, never on a PC with real data: a new installation, and the update from the version that is published now.

6. **Sign the update files,** without a commit since step 4:

   ```powershell
   go run ./tools/release package -installer bin\GoDownloader-<version>-beta-windows-amd64-setup.exe `
       -key <key folder>\update-signing.key -notes "What changed, in a sentence or two" -out release-<version>
   ```

   `release-<version>\` then holds the installer, `update-manifest.json`, `update-manifest.json.sig` and the component list (SBOM, `*.cdx.json`). Nothing is signed unless the build manifest next to the installer says that it is a clean build of the current commit, with the right version and channel, and the checksum of the installer matches. A test build (see "Setup") is refused too. The signature must also verify with a key built into the app.

7. **Publish** a GitHub release of `professionalman/GoDownloader` and attach the four files. The tag must be exactly `v<version>`: installed copies skip a release whose tag is not higher than their own version. Draft releases are ignored by the app, so you can prepare one as a draft and publish it when ready.

## Channels

| `channel` in `build/config.yml` | File names | Offered to |
|---|---|---|
| `beta` | `GoDownloader-<version>-beta-windows-amd64-…` | Beta copies |
| `stable` | `GoDownloader-<version>-windows-amd64-…` | Beta copies and stable copies |

- The channel is built into the program (`GoDownloader.exe --print-build-info` shows it) and into the signed manifest. A copy keeps its channel until it installs a release of another one.
- **A stable version needs a higher number than all of its betas.** Versions are plain numbers, so a beta 1.1.0 and a stable 1.1.0 are the same version, and beta testers would never get the stable one. Use for example 1.0.9 for the last beta and 1.1.0 for the stable release.
- Releases without a channel (0.9.2) count as beta.

## What installed copies do

- They offer a release only if its manifest is signed by a built-in key and names a newer version. They then download the installer and check its size and SHA-256 against the signed manifest. Badly signed or incomplete releases are skipped and noted in the log.
- **Install and restart**:
  - GoDownloader closes. The downloads continue afterwards where they stopped. (Up to 0.9.4, videos start again from the beginning.)
  - A helper backs up the installed program and runs the installer silently.
  - It starts the new version and waits until its window has loaded.
  - If the installer fails, the previous program is restored and started again. The same happens at once when the new version ends with an error, and after two minutes when its window has not loaded, also while it shows an error message that nobody closes.
  - The outcome is shown in Settings → About.
- If the PC loses power during an update, a complete program is there afterwards, either the old or the new one. The next start tells which, after 15 minutes at the latest.
- A check that cannot reach GitHub says so and is repeated once after 30 minutes. An update that was already found stays offered.
- Updates are offered only for release builds running from the installed location (`%LOCALAPPDATA%\Programs\GoDownloader`).

## Setup

`/S` installs without a window. Setup refuses to replace a newer version: without a window it ends with exit code 3, otherwise it asks. `/ALLOWDOWNGRADE` allows it. Only versions after 0.9.2 have this protection, because it is part of the setup that is started. The exit codes are listed in the [README](../README.md#for-administrators-and-scripts).

Test builds can use their own key and release server, so that an update can be tried without publishing: see the variables in `internal/updater/key.go` and `internal/updater/client.go`. Never publish such a build: a copy of it cannot be updated by a real release. `--print-build-info` shows `"releaseUpdates": false` for it.

## Stress test

`go run ./tools/soak` downloads for a minute from a local server that breaks connections, refuses requests and changes files, while it pauses, resumes, cancels, retries and deletes at random. Run it for ten minutes (`-duration 10m`) before a release. It uses a folder and a key of its own and needs about 1 GB of free disk space.

## Pages in a real browser

`npm run test:browser -- <program>` opens the built pages in Microsoft Edge, without a window, and uses them like a person: it starts a download from a local server and compares its checksum, opens every section of the settings, changes a setting and makes the window narrow. It takes about five seconds. It does not build anything, so build the headless program and the pages first:

```powershell
go build -o "$env:TEMP\godownloader-server.exe" ./cmd/server
cd web; npm run build; npm run test:browser -- "$env:TEMP\godownloader-server.exe"; cd ..
```

Each check prints one line. When one fails, the line names the reason and a picture of the page. It uses folders and a key of its own and needs no internet.

## Speed and memory

`go run ./tools/perf -compare <file>` measures the start with a long list, downloads from a local server, memory and processor time in about a minute, and says which values are clearly worse than the saved ones. `-out <file>` saves new values. Values of different PCs cannot be compared, so keep a file for each PC, close other programs first, and measure the last release and the new version one after the other. It needs about 1 GB of free disk space.

With `-aria2 <path of aria2c.exe>` it compares GoDownloader with aria2 instead, and `-link <address>` loads a file from the internet. Programs from the internet run only in Windows Sandbox.

## Checks on GitHub

- **Windows Product Build** (`ci.yml`) builds the program and the installer of every change like step 4, compares the generated bindings and opens the pages in Microsoft Edge. It signs and uploads nothing.
- **Known Vulnerabilities** (`audit.yml`) runs once a week and blocks nothing. GitHub starts it only from the branch `main`.

## Not covered yet

- **Code signing (Authenticode).** Without it Windows SmartScreen may warn on first install. Updates are verified by the update key either way.

## Release history

| Version | Date | Commit | Installer SHA-256 | Notes |
|---|---|---|---|---|
| 0.9.2 (beta, pre-release) | 2026-12-12 | `1167ac3` | `9b301b00…4e034` | First release with signed self-updates. The built-in engine is the default. Apache-2.0. The live updater check against GitHub passed. |
| 0.9.3 (beta, pre-release) | 2026-12-25 | `68bdde6` | `a032ea59…8d58f13` | Faster engine, clearer window, safer updates. The published 0.9.2 updated itself to it in the Sandbox. |
| 0.9.6 (beta, pre-release) | 2026-12-26 | `e7ca973` | `7f0fca39…e4eafe1b` | Browser extension, videos can be paused, share links of Google Drive. Contains 0.9.4 and 0.9.5, which were not published separately. The published 0.9.3 updated itself to it in the Sandbox. |
| 0.9.7 (beta, pre-release) | 2026-12-26 | `598c12a` | `c707e0c9…a9bfc9c2` | Shared folders of Google Drive, videos continue after an error. The published 0.9.6 updated itself to it in the Sandbox. |
| 0.9.11 (beta, pre-release) | 2027-01-02 | `241239f` | `9ad691eb…adfeb7d1` | Torrents without qBittorrent, FTP links, download times, a new link for a download, notifications, checksums. Contains 0.9.8, 0.9.9 and 0.9.10, which were not published separately. The published 0.9.7 updated itself to it in the Sandbox. |

**Licence decision (2026-12-12, delegated by the owner).** GoDownloader is licensed under **Apache-2.0**.
- It is permissive, with an explicit patent grant.
- It is compatible with every component GoDownloader ships (MIT, BSD, ISC, MPL-2.0); yt-dlp is not shipped.
- The licence text is the canonical `LICENSE-2.0.txt` (sha256 `cfc7749b…`).
