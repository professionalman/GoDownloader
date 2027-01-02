# Privacy

GoDownloader has no account, no advertising and no usage statistics. Nothing about you or your downloads is sent to the
makers of GoDownloader. This page lists what the Windows program does.

## Connections it makes by itself

| When | To | Why |
|---|---|---|
| One minute after the start, then once a day; once more 30 minutes after a failed check | GitHub (`api.github.com` and its download servers) | To look for a new version. GitHub sees your IP address. There is no switch to turn this off yet |
| Regularly, but only if you added tracker lists in Settings → Tracker Sources | The addresses you entered | To keep the lists up to date |
| After the start | The servers of unfinished downloads; for torrents see below | To continue them |
| At the start and while it runs | aria2, and qBittorrent at the address in Settings if you use it for torrents; normally both are on your own PC | To see whether they are running and to show the progress of downloads |

The window is drawn by Microsoft Edge WebView2, a part of Windows. It may contact Microsoft by itself, for example for its own
updates. GoDownloader does not control that.

## Connections it makes when you ask for something

- **Downloads** go to the servers of the links you add. They see your IP address, like in a browser. A link that begins with
  `ftp://` or `http://` is not encrypted: others on the way can see the file, and a user name and password if the link has one.
- **Videos** are read and downloaded by yt-dlp from the site of the video. **The preview pictures are loaded by the window
  directly from the site, not through the proxy you may have set in GoDownloader.**
- **Torrents** are downloaded by the built-in engine, or by qBittorrent if you choose it.
  - While a torrent is downloaded or shared, the built-in engine connects to its trackers, to web servers named in it, to the
    public network for finding other people (DHT), and to the PCs of those people. **All of them see your IP address and which
    torrent it is.** You also upload to those people while you download.
  - The addresses in a torrent come from strangers. The engine does not use trackers and web servers that are on your PC or in
    your own network, except for trackers that you add yourself or with a tracker list. With your own proxy, the proxy looks up the names.
  - A torrent marked as private uses only its trackers, not the public network.
  - With a proxy that you enter in GoDownloader, everything goes through the proxy. What a proxy cannot carry is left out: the
    public network and some trackers. If the proxy does not work, nothing is connected directly.
  - With the setting "system proxy", only trackers and web servers use the proxy of Windows. The connections to other people are
    direct.
  - The engine does not change your router. Windows can ask once whether GoDownloader may accept connections; torrents also
    work if you say no.
  - With qBittorrent, its own settings count, also for a proxy or VPN.
- **Updates, yt-dlp, FFmpeg and Deno** are downloaded from GitHub, only when you click on it.

Update checks and the downloads of these programs use the proxy that is set in Windows, not the one in the settings of
GoDownloader.

## The browser extension

The extension is optional and off until you add it. It works when you download a file in the browser, when you choose one of
its entries in the right-click menu and when you click its icon.

- **Downloads of the browser:** when a download begins, the extension passes on its address, also the one after redirects, its
  name, its size and the address of the page, only to GoDownloader on this PC. GoDownloader asks the same server for the file,
  without the cookies of the browser. When it gets the same file, it takes the download over, and the extension removes it from
  the browser. Otherwise the browser goes on. The server sees one or two more requests for that. Downloads in a private window
  and files of unknown size are not passed on. You can turn this off: click the icon of the extension. If the settings of
  GoDownloader contain a secret header, for example `Authorization` or `Cookie`, all these downloads stay in the browser: a
  web page can begin a download by itself and would get the header.
- **VPN and proxy extensions:** GoDownloader does not go through them. It connects directly, or with the proxy in its own
  settings. **With such an extension in your browser, a website that begins a download, even without a click, sees your own IP
  address.** Turn the takeover off if you do not want that. The extension cannot check it for you: it would need a permission
  that, as browsers say, can also read and change your data on all websites. A VPN for the whole PC also counts for
  GoDownloader.
- **Menu entry:** it passes on the address you clicked and the address of the page you were on, only to GoDownloader on this
  PC. GoDownloader then asks the server of the file for it, like a browser: a server gets the full address of the page only
  if the page is its own, and otherwise only the name of the site. This is the usual rule of browsers. If a page asks browsers
  for a stricter one, the extension cannot see that.
- **Icon:** it asks GoDownloader for its version.
- Your browser says that the extension may "manage your downloads". With this permission it could also see the list of your
  earlier downloads. It looks only at the download that has just begun. It stores nothing but the switch.
- It cannot read pages, cookies, passwords or your history, and it sends nothing over the internet.

## What is stored on your PC

Everything is in `%APPDATA%\GoDownloader`, in your Windows profile. In some companies this folder is copied to a server when
you sign out of Windows (a "roaming" profile).

- **The list of downloads with their links**, and your settings, in `downloader.db`. The links are not encrypted, so an access
  code in a link can be read there. A user name and password in a link are taken out and stored encrypted, except in downloads
  with aria2 and in those that were added with version 0.9.2 or older.
- **Passwords, secret headers and imported cookies**, encrypted. The key is in the Windows Credential Manager.
- **Log files** in the folder `logs`, about 15 MB at most. They contain server names, file names and error messages. Known
  passwords, the part of a link after the `?`, magnet links and the path of your Windows profile are removed before writing.
  A log can still say something about what you downloaded. It stays on your PC.
- **Torrents of the built-in engine**, in the folder `torrents`: the content list of each torrent, the folder where it is
  saved, and what is loaded. This is deleted when the torrent is finished or removed.
- **Unfinished downloads**, and the installers of updates. When a file will be saved to another drive, its unfinished part can
  also be there, in a hidden folder `.godownloader` next to your downloads.

Notifications about downloads contain their names. Windows keeps them in its notification centre until you remove them or
quit GoDownloader. If GoDownloader ends in another way, for example when the PC shuts down, they are removed at its next start.
You can switch notifications off in Settings → General. For them, GoDownloader is entered in the registry of Windows with its
name and icon. Uninstalling removes this entry.

Finished files get the Windows mark "from the internet" with the name of the server they came from (not the whole link).

WebView2, which draws the window, keeps its own files in `%APPDATA%\GoDownloader.exe`. Your downloads and settings are not in there.
Updates keep this folder, and uninstalling removes it.

Uninstalling removes the program. It keeps `%APPDATA%\GoDownloader`, the hidden folders `.godownloader` next to your downloads,
and the key `GoDownloader/MasterKey` in the Windows Credential Manager. Delete them yourself if you want everything to be gone.

## The support file

**Settings → Diagnostics** saves a ZIP file on your PC. It is sent nowhere; you decide who gets it. It contains the version,
the state of the engines and tools, a part of your settings, and how many downloads are in which state. It contains no links,
file names, folders, passwords or logs.
