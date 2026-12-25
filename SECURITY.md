# Security

## Which versions get fixes

Only the newest release. Install updates in **Settings → About**.

## Report a security problem

Please do not write details of a security problem that is not fixed yet in a public issue.

There is no private form for reports yet. Until there is one, open an
[issue](https://github.com/professionalman/GoDownloader/issues) that only says that you found a security problem, without
any details. You will be told there how to send them privately.

Helpful in the report itself: the version (Settings → About), what an attacker could do, and the steps to show it.

## What protects you

- **Updates** are accepted only with a valid signature of this project, and the installer must match the signed checksum.
- **yt-dlp, FFmpeg and Deno** come from fixed places at GitHub and are checked before they are used: yt-dlp by the signature
  of its project, FFmpeg and Deno by the published checksum.
- **Passwords and cookies** are stored encrypted. The key is in the Windows Credential Manager.
- **The window** talks to the program directly. The Windows program does not open a port.

## Known weak points

- The installer and the program do not have a Windows code signature yet. Download them only from the
  [Releases page](https://github.com/professionalman/GoDownloader/releases).
- Links are stored without encryption, also when they contain a password or an access code.
