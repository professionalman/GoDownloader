# Releasing GoDownloader

This is how a new version reaches users. Installed copies check GitHub Releases at startup and daily. They show
"Update available" in **Settings → About**, and install only when the user clicks.

## One-time setup

- **Update-signing key.** It was created with `go run ./tools/release genkey -out <folder outside the repository>`.
  - The public key is built into the app (`internal/updater/key.go`).
  - Keep `update-signing.key` secret, with an offline backup.
  - Anyone holding it can publish updates that installed copies accept. If it is lost, installed copies can no longer be updated. They then need a manual reinstall of a build with a new key.
- **NSIS.** Install it (`makensis`) and the Wails CLI (`wails3`), as for any Windows build.

## Each release

1. **Set the version** (plain `MAJOR.MINOR.PATCH`, higher than the last release):

   ```powershell
   go run ./tools/release setversion -version 0.9.2
   ```

   This updates the version everywhere it appears: `build/config.yml`, the Windows version resources, the application manifest, the NSIS installer script and the Windows build task. `TestSourceMetadata_VersionConsistency` fails if any file disagrees.

2. **Regenerate the licence notices** if dependencies changed, then run the tests:

   ```powershell
   go run ./tools/notices
   go test ./...
   cd web; npx vitest run; cd ..
   ```

3. **Build and package the installer:**

   ```powershell
   wails3 task windows:package
   ```

   The output is `bin\GoDownloader-<version>-beta-windows-amd64-setup.exe`.

4. **Sign the update files:**

   ```powershell
   go run ./tools/release package -installer bin\GoDownloader-0.9.2-beta-windows-amd64-setup.exe `
       -key <key folder>\update-signing.key -notes "What changed, in a sentence or two" -out release-0.9.2
   ```

   `release-0.9.2\` then holds the installer, `update-manifest.json` and `update-manifest.json.sig`. The command checks that the version, the installer name and the build files agree, and that the signature verifies with the key built into the app.

5. **Publish** a GitHub release of `professionalman/GoDownloader` (tag `v0.9.2`) and attach the three files. Draft releases are ignored by the app, so you can prepare one as a draft and publish it when ready.

## What installed copies do

- They offer a release only if its manifest is signed by the built-in key and names a newer version. They then download the installer and check its size and SHA-256 against the signed manifest.
- **Install and restart**:
  - GoDownloader closes; running downloads are checkpointed and continue afterwards.
  - A helper backs up the installed program and runs the installer silently.
  - It starts the new version and waits for it to report a healthy start.
  - If the installer fails, or the new version does not start correctly within two minutes, the previous program is restored and started again.
  - The outcome is shown in Settings → About.
- Updates are offered only for release builds running from the installed location (`%LOCALAPPDATA%\Programs\GoDownloader`).

## Not covered yet

- **Code signing (Authenticode).** Without it Windows SmartScreen may warn on first install. Updates are verified by the update key either way.
- **Release channels** (beta / stable) beyond "newest signed release".

## Release history

| Version | Date | Commit | Installer SHA-256 | Notes |
|---|---|---|---|---|
| 0.9.2 (beta, pre-release) | 2026-12-12 | `1167ac3` | `9b301b00…4e034` | First release with signed self-updates. The built-in engine is the default. Apache-2.0. The live updater check against GitHub passed. |

**Licence decision (2026-12-12, delegated by the owner).** GoDownloader is licensed under **Apache-2.0**.
- It is permissive, with an explicit patent grant.
- It is compatible with every component GoDownloader ships (MIT, BSD, ISC, MPL-2.0); yt-dlp is not shipped.
- The licence text is the canonical `LICENSE-2.0.txt` (sha256 `cfc7749b…`).
