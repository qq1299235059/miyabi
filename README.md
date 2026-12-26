# Miyabi

A one-stop Jav management platform.

Miyabi supports direct integration with 115, Guangya, PikPak, Google Drive, and local media for scraping and subscriptions, and can also serve as an underlying service for Emby / Jellyfin.

[Telegram Channel](https://t.me/miyabi_cn) | [中文](README_CN.md)

> [!IMPORTANT]
> We strongly recommend deploying this project with AI. In mainland China, you can use [https://docker.1ms.run](https://docker.1ms.run) for Docker image acceleration.

## Project Preview

![Movies](./screenshots/ScreenShot_2026-09-19_131853_357.png)

![Actors](./screenshots/ScreenShot_2026-12-04_155917_922.png)

## Quick Start

Create a `docker-compose.yml` file:

```yaml
services:
  miyabi:
    image: ghcr.io/ppxb/miyabi:latest
    container_name: miyabi
    restart: unless-stopped
    security_opt:
      - no-new-privileges:true
    ports:
      # When using a reverse proxy, change this to "127.0.0.1:8080:8080" to listen on the host loopback only
      - "8080:8080"
    volumes:
      - /path/to/data:/app/data
    environment:
      - MIYABI_ACCESS_PASSWORD=change-this-password
```

Start the service and view logs:

```bash
docker compose up -d
docker logs -f miyabi
```

After startup, visit `http://<server-ip>:8080`.

Upgrade:

```bash
docker compose pull && docker compose up -d
```

## Configuration

All settings are configured through environment variables. Defaults are used when a variable is unset; the listen address and data directory cannot be explicitly empty.

> [!IMPORTANT]
> Leaving `MIYABI_ACCESS_PASSWORD` empty disables the access gate. **We strongly recommend enabling it**, especially when the service is exposed to the public internet.

| Variable                 | Purpose                                                                 | Default                                               |
| ------------------------ | ----------------------------------------------------------------------- | ----------------------------------------------------- |
| `MIYABI_ACCESS_PASSWORD` | Web access password                                                     | Empty; access gate disabled                           |
| `MIYABI_TRUSTED_PROXIES` | Trusted proxy IPs or CIDRs used to identify client IPs, comma-separated | Empty; trust no proxies                               |
| `MIYABI_LOG_LEVEL`       | Log level: `debug`, `info`, `warn`, or `error`                          | `info`                                                |
| `MIYABI_LISTEN`          | HTTP listen address                                                     | `:8080`                                               |
| `MIYABI_DATA_DIR`        | SQLite and image cache directory                                        | `/app/data` in the container, `./data` for the binary |
| `MIYABI_EMBY_DIR`        | STRM and media export directory shared by Emby and Jellyfin             | `$MIYABI_DATA_DIR/emby`                               |
| `MIYABI_GDRIVE_CLIENT_ID` | Google Cloud OAuth client ID for Google Drive                        | Empty; Google Drive login stays unavailable           |
| `MIYABI_GDRIVE_CLIENT_SECRET` | Google Cloud OAuth client secret. Required for a Web application client | Empty                                            |
| `MIYABI_GDRIVE_REDIRECT_URI` | Exact OAuth redirect URI registered on that client                   | Empty; must match the Google Cloud client             |

If deployed behind a reverse proxy such as nginx, set `MIYABI_TRUSTED_PROXIES` to the IP used by the proxy to connect to Miyabi so client IPs are identified correctly.

> [!NOTE]
> Emby and Jellyfin settings (STRM/metadata output directory, server address, API key, library path, etc.) and the Miyabi external service address are configured in the Web UI under Settings → Output Targets after startup; when the external address is left empty it is inferred from the listen port and LAN IP. The default output directory is `/app/data/emby` (host: `/path/to/data/emby`); mount it into the Emby and Jellyfin containers as a media library. The Emby/Jellyfin **Preload media info** switch is off by default; enable it when server deployments fetch raw media slowly.

## Google Drive

Google Drive is a library source: connect an account, mount folders, scan and scrape files already stored there, play them, and export STRM for Emby / Jellyfin. Google Drive has no magnet offline download, so Miyabi does not offer Drive as a download target.

This repository does not include a Google OAuth client. Create your own:

1. In [Google Cloud Console](https://console.cloud.google.com/), create a project and enable the **Google Drive API**.
2. Configure the OAuth consent screen. While the app is in testing, add the Google accounts that will sign in. The scope used is `https://www.googleapis.com/auth/drive.readonly` (see and download Drive files). That scope is restricted; a published app that serves other users needs Google's verification. Personal or testing use can stay in testing mode.
3. Create an OAuth client of type **Web application**. Do not use **TVs and Limited Input devices**: that device flow rejects `drive.readonly`.
4. Add an authorized redirect URI that exactly matches the URI Miyabi will send, for example `http://127.0.0.1:8080/api/pan/gdrive/oauth/callback`. If you open Miyabi by another host or port, register that URI instead.
5. Set `MIYABI_GDRIVE_CLIENT_ID`, `MIYABI_GDRIVE_CLIENT_SECRET`, and `MIYABI_GDRIVE_REDIRECT_URI`, then restart Miyabi.
6. In Settings → Storage sources, add a Google Drive source and sign in. Open the Google authorization page (or scan the QR code), approve access, then mount the folders that contain the videos.

Drive does not issue a public CDN link for a private file. Playback and STRM are relayed through Miyabi with the account token, so the Miyabi host carries that video traffic. Google Docs, Sheets, and Drive shortcuts are skipped during listing. Shared drives appear as folders at the Drive root.

## FAQ

1. **Online playback goes black while audio or progress continues**

   The online player does not support the current video source. Switch the quality or use the local MPV player instead.

2. **Will Miyabi retry a failed offline download submission? Why can't I always cancel immediately?**

   An invalid magnet link creates no task. If the cloud drive rejects a submission and no earlier attempt is pending, the task shows as failed and you can cancel it immediately. For temporary errors, Miyabi retries each magnet up to five times, normally after intervals of 1, 2, 4, 8, and 16 minutes. The drive may require a longer wait when rate limiting applies. Restarting Miyabi preserves the retry count.

   A timed-out request may have reached the drive. Miyabi checks the drive's task list before trying again. If retries stop while the outcome is still unknown, check the task in the drive's app before selecting **Cancel**. If the task still doesn't appear, select **Cancel** again at least 10 minutes after your first cancellation request to close the local record.

3. **Playing a Guangya movie fails, or SenPlayer reports it cannot get the playback stream?**

   Guangya does not support transcoding (HTTP 502 from `/api/play/qualities` is expected) and rate-limits URL generation and CDN downloads by source IP:
   - Do not call `api.guangyapan.com` directly from the server IP (it returns throttled links); route both `api.guangyapan.com` and `*.guangyacdn.com` through a proxy node by domain.
   - Emby runs ffprobe synchronously during the first PlaybackInfo and can exceed SenPlayer's 30-second timeout; enable **Preload media info** (`warm_media`, off by default) so Miyabi warms missing `.strm` media info in the background.
   - Use MediaInfoKeeper for direct playback (see below); older fntv-proxy builds drop `PlaySessionId`, which breaks progress sync.

4. **How should MediaInfoKeeper be used with Miyabi?**

   Use MediaInfoKeeper only to make Emby return 302 for `.strm` streams (it leaves PlaybackInfo and `PlaySessionId` intact):
   - Enable only `Enhance` → **Video Strm direct redirect** (`EnableStrmVideoDirectRedirect`); disable **Follow 302** (`StrmVideoDirectRedirectFollow302`), which can add about 3 seconds to a slow cold link resolution.
   - Keep preloading in Miyabi; disable the plugin's `EnableMediaInfoPrefetch`, `ExtractMediaInfoOnItemDetail`, and the item-added media-info extraction/refresh tasks on the main page.
   - Disable enhancements that may conflict with Miyabi's metadata/NFO export/refresh notifications: `EnableNfoMetadataEnhance`, `EnableNotificationEnhance`, `TakeOverRefreshQueue`, `EnableEpisodeImageAspectRatioOptimize`, `EnableEpisodeBackdropFallback`, `EnableAudioAlbumPrimaryFallback`, `EnableIntroMarkerCards`, `EnableDetailedNetworkRequestLogging`, and under `MetaData` the title/TVDB fallbacks, episode group, and missing-episodes enhancement.

5. **Actor filmography does not load, or logs show `resolved to private/loopback IP 198.18.0.x`?**

   When Clash / mihomo on the server runs TUN with DNS in `fake-ip` mode, source domains (such as `avactress.net` and `minnano-av.com`) resolve to Fake-IP addresses in `198.18.0.0/15`. Miyabi's SSRF protection rejects private/loopback addresses, so the actor filmography endpoint returns 500; avatars, scraping, and actor enrichment may also fail. Change mihomo's `dns.enhanced-mode` to `redir-host` (or exclude the affected domains in `fake-ip-filter`) so domains resolve to real public IPs, then reload mihomo and refresh the page.

## NSFW Warning

This software may contain nudity, violence, sexual content, or other offensive material. Do not use it in public places to avoid unnecessary conflict.

## Acknowledgements

Thanks to [莫愁](https://github.com/zk020106) for the token and [老罗](https://github.com/luoqiz) for the 115 account.

This project references parts of [javdb-cli](https://github.com/FlanChanXwO/javdb-cli). Thanks also to the [LinuxDO](https://linux.do) community for its support.

## Disclaimer

This project is intended for learning, research, and technical exchange only. The project author is not affiliated with any third-party service, application, or content provider.
Users are responsible for complying with local laws and regulations and applicable terms of service. Any legal, copyright, account, data, or financial risks arising from the use of this project are borne solely by the user.

## License

[GNU GPL v3](./LICENSE)
