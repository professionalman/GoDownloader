<p align="center">
  <strong>GoDownloader</strong>
</p>

<p align="center">
  A download manager for Windows: files, videos and torrents in one window.
</p>

<p align="center">
  <a href="https://github.com/professionalman/GoDownloader/actions/workflows/ci.yml"><img src="https://github.com/professionalman/GoDownloader/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <img src="https://img.shields.io/badge/license-Apache--2.0-blue" alt="License: Apache-2.0">
</p>

GoDownloader is free and open source. It has no advertising, no account and no usage statistics. It is still a **beta**: it
works, but some things are missing (see [Known limits](#known-limits)).

## Install

You need 64-bit Windows 10 or 11. GoDownloader is tested on Windows 11.

1. Open the [Releases page](https://github.com/professionalman/GoDownloader/releases) and download the file that ends in
   `-setup.exe`.
2. Start it. **The installer is not signed yet**, so Windows may show "Windows protected your PC". Continue with **More
   info** and **Run anyway**, but only if the file comes from the page above.
3. Setup installs GoDownloader for your Windows account. It needs no administrator rights.

If setup says that the Microsoft Edge WebView2 Runtime is missing, install it from
[Microsoft](https://developer.microsoft.com/microsoft-edge/webview2/) and start setup again. Most PCs already have it.

## What it can download

| What | What you need |
|---|---|
| **Files** from `https://`, `http://`, `ftp://` and `ftps://` links | Nothing else. GoDownloader downloads them itself |
| **Videos and music** from web pages | yt-dlp, and for many videos also FFmpeg and Deno. Install them with a click in **Settings → Dependencies** |
| **Torrents**: magnet links and `.torrent` files | Nothing else. GoDownloader downloads them itself |

Paste a link and GoDownloader chooses the right way by itself. You can also paste many links at once, one per line.

**From your browser.** With the extension for Chrome, Edge, Brave and other Chromium browsers, the files that you download in
the browser go to GoDownloader by themselves. This includes **Save link as**: the browser then asks for no folder, and the file
goes to the folder of GoDownloader. To turn this off, click the icon of the extension. You can also right-click a link, a
picture, a video or a page and choose **Download … with GoDownloader**. If GoDownloader is closed, it starts by itself. Switch
your browser on in **Settings → Browser**; the steps for adding the extension are shown there. It comes with GoDownloader and
not from a web store, so you load it by hand and leave the developer mode of the browser's extensions page on.

These downloads stay in the browser:

- what only your browser can load, for example after a sign-in
- files of unknown size, `.torrent` files and downloads in a private window
- what could not begin in GoDownloader at once: outside of your download times, while all places are taken, when the drive is
  too full, or when aria2 is chosen and does not run or cannot use your proxy
- everything, while the settings of GoDownloader contain a secret header, such as `Authorization`

**If you use a VPN or proxy extension in your browser, turn the takeover off.** GoDownloader does not go through such an
extension: the website would see your own IP address. A VPN for the whole PC is no problem.

**Files.** GoDownloader uses up to 4 connections to a server, which is faster where a server limits each one. After a lost
connection, a restart of the PC or a pause it continues where it stopped, when the server supports that. When a sign-in page
arrives instead of the file, it tells you instead of saving the page.

**Built-in engine or aria2.** Web links are loaded by the built-in engine, unless you choose
[aria2](https://aria2.github.io/). The built-in engine is faster for large files and needs nothing else. aria2 is faster for
many small files, and you can try it when a link does not work with the built-in engine. You install aria2 yourself and keep it
running with its RPC server on: `aria2c --enable-rpc`. Choose the engine for all new web links in **Settings → Direct
Downloads**, or for a single download in the options below the link box. A download keeps its engine. If aria2 does not run,
its downloads wait for it. aria2 works only with HTTP proxies that you enter in GoDownloader. With another proxy, or when
GoDownloader is to use the proxy of Windows and one is set there, its downloads do not start and say why.

**Expired links.** Some sites make links that work only for a while. If a download stops because of that, get a new link for
the same file from the site, choose **Use a new link** at the download and paste it. GoDownloader compares parts of the file
and continues where it stopped. This works with the built-in engine, not with aria2.

**Checksums.** Some sites publish a checksum of their files, for example SHA-256. Open the details of the finished download and
paste it there: GoDownloader tells you whether the file arrived unchanged.

**FTP.** Links that begin with `ftp://` or `ftps://` work like web links, with several connections, pause and continue. If the
server wants a user name and password, write them into the link: `ftp://name:password@server/file.zip`. GoDownloader stores
them encrypted. Only `ftps://` is encrypted on the way: with `ftp://`, others in the same network could read the password and
the file. For a server that starts the encryption on port 21, write the port into the link: `ftps://server:21/file.zip`. The
built-in engine always does this.

**Google Drive.** Paste the share link of a file or a folder that is shared with "Anyone with the link". For a folder,
GoDownloader lists the files in it and in all folders below it. You choose which ones to download, and they are saved in the
same folders as on Google Drive. A right-click on the link of a folder in your browser opens the same list. The built-in
engine always does this.

**Videos.** After you install yt-dlp, FFmpeg or Deno, quit GoDownloader with its icon next to the clock and start it again.
Only then are they used. You choose the quality before the download starts, and subtitles where the page offers them. Some
sites want you to sign in: see **Settings → Media Auth**. You can pause a video and continue it later, also after you quit
GoDownloader.

**Torrents.** You choose the files before the download starts, and how long to share them afterwards. The built-in engine
uses the proxy from **Settings → Network**. When it is first used, Windows may ask whether to allow GoDownloader on your
networks, because other people can connect to it. Torrents also work if you decline, only with fewer connections. If you
prefer [qBittorrent](https://www.qbittorrent.org/) 5.0 or newer, choose it in **Settings → Torrents**: switch on its Web UI,
enter its address, user name and password there, and keep it running. If you already used qBittorrent with GoDownloader, new
torrents still go to it until you change that. GoDownloader changes only torrents that it added itself.

## Good to know

- **Where are my files?** In `Downloads\GoDownloader`. If you used version 0.9.2 or older, your folder stays as it was. You
  can choose another folder in **Settings → Storage**, and one for each category.
- **Windows may ask before a downloaded program starts**, and Office may open a document in Protected View. GoDownloader marks
  finished files as coming from the internet, as browsers do.
- **Closing the window does not stop the downloads.** GoDownloader keeps running next to the clock. To close it, right-click
  its icon there and choose **Quit GoDownloader**. You can change this in **Settings → General**, where you can also let
  GoDownloader start with Windows.
- **Order.** Downloads wait in a queue with three priorities. You decide how many run at the same time.
- **Download times.** In **Settings → General** you can let GoDownloader download only at certain times, for example at night.
  Outside of them, downloads wait; **Start now** lets a single one run anyway. What you download in your browser then stays
  there and does not wait.
- **Notifications.** When a download is finished or has stopped, Windows tells you, unless you are looking at GoDownloader. You
  can switch this off in **Settings → General**. When you quit GoDownloader, its notifications disappear, because a click on
  them would do nothing any more.
- **Sleep and shutdown.** While something is downloaded and the PC is plugged in, it does not fall asleep. With **Shut down
  when finished** above the list, it shuts down after the last download. You have one minute to stop that.
- **Speed and proxy.** You can limit the speed and set a proxy, for everything or for one download. GoDownloader can use the
  proxy that is set in Windows.

## Updates

GoDownloader looks for a new version one minute after it starts and then once a day. It never installs one by itself: go to
**Settings → About**, download the update and choose **Install and restart**.

- Only updates that are signed by this project are accepted.
- Downloads that are running continue afterwards where they stopped.
- If the new version does not start, the old one comes back by itself, after two minutes at the latest.

## If something goes wrong

- **GoDownloader does not start.** It shows a message with the reason and the place of its log file.
- **"GoDownloader cannot read your saved passwords".** If the key for your saved passwords is lost, GoDownloader asks before
  it removes them. It first keeps a copy of its data as `downloader.db.before-secret-reset.bak`.
- **"This data was last used by a newer version".** An older version does not touch the data of a newer one, so that nothing
  is damaged. Install the newer version again.
- **Report a problem.** Open an [issue](https://github.com/professionalman/GoDownloader/issues). **Settings → Diagnostics**
  saves a support file that contains no links, file names or passwords. Look into it before you attach it. For security
  problems see [SECURITY.md](SECURITY.md).

Your list, settings and logs are in `%APPDATA%\GoDownloader` (paste this into the address bar of Explorer). When you uninstall
GoDownloader in the Windows settings, this folder and your downloads stay. Delete the folder yourself if you do not need it
any more; first check that `%APPDATA%\GoDownloader\downloads` holds none of your files.

## Known limits

- The installer and the program are not signed yet, so Windows can warn about them.
- From an FTP server, only single files can be loaded, not whole folders.
- A video starts again from the beginning after a power cut or a crash of Windows. When only GoDownloader crashed, the video
  continues at the next start, as long as Windows was not restarted. After an error, for example without a network, it is
  paused, and **Resume** continues it; if less than 1 MB was there, it starts again. Live streams cannot be paused or
  continued. While it loads, a video can take up twice its size on the drive.
- From Google Drive, only files and folders can be loaded that are shared with "Anyone with the link", and no Google documents
  (Docs, Sheets, Slides). Google offers no official list of a folder without an account, so this can stop working when Google
  changes its pages. The list shows no file sizes.
- qBittorrent is not included. You need it only if you choose it for torrents.
- The built-in torrent engine does not use a VPN or proxy that is set in qBittorrent, and no HTTPS proxies.
- The browser extension does not pass on your sign-in. A file behind a sign-in stays in the browser, and may not load with the
  right-click menu. There is no extension for Firefox.
- Your browser does not check files for viruses that GoDownloader takes over. Windows does, as for every download.
- There are no versions for macOS and Linux.

What is planned is in the [roadmap](ROADMAP.md).

## Privacy

Everything stays on your PC. [PRIVACY.md](docs/PRIVACY.md) lists every connection that GoDownloader makes by itself and what
it stores.

## For administrators and scripts

| Setup | |
|---|---|
| `/S` | Installs without a window |
| `/ALLOWDOWNGRADE` | Replaces a newer version without asking |
| `/D=<folder>` | Installs into this folder; must come last, without quotation marks |

| Exit code of setup | Meaning |
|---|---|
| 0 | Installed |
| 1 | Cancelled |
| 2 | Refused, for example because GoDownloader is running or the WebView2 Runtime is missing |
| 3 | A newer version is installed and was kept |
| 4 | The program file could not be replaced; the installed version still works |

| `GoDownloader.exe` | |
|---|---|
| `--background` | Starts without showing the window |
| `--trigger-quit` | Closes the running GoDownloader |
| `--trigger-update` | Checks for an update and installs it |
| `--set-autostart=true` or `=false` | Starts GoDownloader with Windows, or not |
| `--set-close-to-tray=true` or `=false` | Keeps it running when the window is closed, or not |
| `--print-build-info` | Writes version, channel and commit to its standard output; redirect it to a file to see it |

The commands `--trigger-…` and `--set-…` are for a GoDownloader that is already running. **Exit code 3** means that none is
running. The logs are in `%APPDATA%\GoDownloader\logs`: `godownloader.log`, and after a crash also `crash-last.log`.

## For developers

GoDownloader is written in Go, with a [Wails](https://v3.wails.io/) window and pages in React. You need Go, Node.js 24, a C
compiler (MSYS2, with `mingw64\bin` first on PATH), and the Wails CLI in the version of `go.mod`.

```powershell
wails3 dev -config ./build/config.yml     # run it while you work on it
go test ./...                             # Go tests
cd web; npm ci; npm run typecheck; npm test -- --run; npm run lint; npm run build
```

- [docs/RELEASING.md](docs/RELEASING.md): how a version is built, signed and published
- [docs/API.md](docs/API.md): the browser version (`cmd/server`), its API and its settings
- [docs/implementation](docs/implementation): reports about how the parts work and how they were tested

## Licence

GoDownloader is licensed under the [Apache License, Version 2.0](LICENSE). Copyright 2026 The GoDownloader Authors.

It includes third-party software under its own licences; see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). yt-dlp, FFmpeg,
Deno, aria2 and qBittorrent are separate programs that GoDownloader does not ship.
