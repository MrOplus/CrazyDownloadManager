# Changelog

## 0.1.0

First release.

- Segmented HTTP(S) and FTP downloads with dynamic splitting, resume after
  crashes and restarts, queues, a scheduler and speed limits.
- Streams (HLS, DASH, MMS, RTMP, RTSP) through ffmpeg, and video sites through
  yt-dlp. *Options → Media* can download ffmpeg, yt-dlp and deno for you, with
  checksums verified, and keeps yt-dlp up to date.
- Browser extension for Chrome, Edge, Brave, Opera and Firefox: takes over
  file downloads, adds link menus and finds videos on the page.
- Site grabber, network shares (UNC and `smb://`), proxy and NTLM sign-in.
- Tray icon on Windows and a menu bar icon on macOS; closing the window keeps
  the app running.
- Checks GitHub for new versions at startup.
