# rlb-stats [![Build Status](https://github.com/umputun/rlb-stats/workflows/CI%20Build/badge.svg)](https://github.com/umputun/rlb-stats/actions?query=workflow%3A%22CI+Build%22) [![Coverage Status](https://coveralls.io/repos/github/umputun/rlb-stats/badge.svg?branch=master)](https://coveralls.io/github/umputun/rlb-stats?branch=master) [![Go Report Card](https://goreportcard.com/badge/github.com/umputun/rlb-stats)](https://goreportcard.com/report/github.com/umputun/rlb-stats)

Download stats collector with REST interface and WEB UI. Two ingest modes:

- **Nginx tail mode**: tails an nginx access log, parses each line, counts downloads and bandwidth per vhost and file, and per country with `--geoip-db` or behind Cloudflare with `--nginx-cloudflare`.
- **RLB mode** (legacy): accepts individual `POST /api/insert` payloads from [RLB](https://github.com/umputun/rlb). Still supported for existing setups.

## Nginx tail mode

Configure nginx with the required `log_format` (name it anything you like — this example uses `rlbstats`):

```nginx
log_format rlbstats '$remote_addr - - [$time_local] "$request" '
                    '$status $body_bytes_sent "$http_host" '
                    '"$http_referer" "$http_user_agent" $scheme '
                    '"$http_cf_connecting_ip" "$http_cf_ipcountry" "$http_range" '
                    '$request_time';

access_log /var/log/nginx/access.log rlbstats;
```

Then point rlb-stats at the log file:

```sh
docker run --rm \
    -p 8080:8080 \
    -v /var/log/nginx:/var/log/nginx:ro \
    -v /tmp:/tmp \
    -e NGINX_LOG=/var/log/nginx/access.log \
    ghcr.io/umputun/rlb-stats:master
```

Mount the directory, not the file: logrotate renames `access.log` and nginx reopens a new file with a new inode. A single-file bind mount is pinned to the host inode at container start, so after the first rotation rlb-stats would keep reading the old (now rotated-away) inode and silently stop counting. With the directory mount, the tailer's inode-change detection takes over.

Open http://127.0.0.1:8080/ for the dashboard.

**Field notes:**

- `$http_cf_connecting_ip` and `$http_cf_ipcountry` are Cloudflare's client IP and country headers. rlb-stats uses them only with `--nginx-cloudflare`, meant for nginx reachable through Cloudflare alone: there `$remote_addr` is a Cloudflare edge server, and without the option clients behind one edge with the same user agent count as one listener. Any client that reaches nginx directly can send these headers with any value, so without the option the client is `$remote_addr` and the country comes only from `--geoip-db`. Country codes need Cloudflare's IP Geolocation, on by default on all plans.
- `$http_range` is kept in the request records; the counting rule uses it to leave out the two-byte probes (`bytes=0-1`) players send before playing.
- `$request_time` is how long nginx served the request. A live stream is logged once, when the listener disconnects, so the duration is what turns that line into a listening interval, which the Live Stream section is built from. A log in the earlier format, which ends at `"$http_range"`, is still accepted; its lines count as before, with no duration. Upgrade rlb-stats before switching nginx to this format: an older binary rejects lines with the extra field, logging them only at debug level, and the tailer starts at the end of the log, so those downloads are never counted. To roll rlb-stats back, switch nginx to the earlier format first.

**Read position and restarts:** with every save rlb-stats records in its bolt file how far it has counted the log, keyed by the log's absolute path, so after a restart the lines nginx wrote while rlb-stats was stopped are counted, and nothing is counted twice. If the log was rotated in the meantime, by renaming or by `copytruncate`, rlb-stats finds the rest of what it was reading by the file's first line among the rotated files next to the log whose names start with the log's (`access.log.1`, `access.log.2`), reads it, then every rotated file written after it, oldest first, then the current log from its beginning. Compressed rotated files are not read, so keep the newest rotation uncompressed (logrotate's `delaycompress`) if rlb-stats can be down across a rotation. On its first start rlb-stats reads from the end of the log, or from its beginning with `--nginx-from-start`; a log that does not exist yet is read from its beginning once it appears. A backlog is saved in batches, so weeks of log take seconds to import.

**What counts as a download:** in nginx tail mode, one listener (client IP and user agent) downloads a file at most once in a rolling 24-hour window that starts with their first request for it, and only once their requests in that window have transferred at least `--nginx-min-bytes` (1 MiB by default, about one minute of 128 kbit/s MP3). Range requests add up, and probes for the first two bytes (`bytes=0-1`) neither count nor start a window. This follows the IAB Podcast Measurement Technical Guidelines v2.2, sections 5.4.1 to 5.4.4. Bandwidth still sums every request. A restart picks up the open windows from the stored requests, so it does not count a listener twice. Minutes stored before this rule keep the counts they had, and RLB mode keeps its own rule (one download per file and IP per minute), so numbers from before the change and from RLB are not comparable with today's.

**Live stream:** a live stream is one long request that nginx logs once, when the listener disconnects, with `$request_time` saying how long they stayed. With `--stream-host` (and `--stream-path`, `/` by default) set to the stream's host and path, those requests skip the path and host filters, are kept as listening sessions in the request records and are never downloads, so the stream adds nothing to the download counts, Top Files or Nodes. The dashboard's Live Stream section groups the sessions of the last ten weeks into broadcasts, split by a pause of 30 minutes with nobody connected, and shows how many listeners were connected in each minute of the latest one, and for each broadcast its peak, distinct listeners and average listening time. Listeners still connected are not in it yet, and sessions logged without the request time are left out.

**Country and city:** with `--geoip-db` pointing at a MaxMind DB file, rlb-stats looks up each request's client IP as it reads the log, and stores the country with the minute counts and the country and city in the request record, with the city's latitude and longitude from a city edition, rounded to two decimal places (about a kilometre). The country and city editions of [DB-IP Lite](https://db-ip.com/db/lite.php) (free, CC BY 4.0) and [MaxMind GeoLite2](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data) (free with an account) both work; rlb-stats does not download either, and shows the credit each licence asks for under Top Countries. rlb-stats maps the file into memory at start and reads it on every lookup, so never overwrite it in place: write a new download to another file in the same directory, rename it over the old one, as MaxMind's `geoipupdate` does, and restart rlb-stats to use it. A file that does not open stops the start. When `--nginx-cloudflare` is set, the database's country takes precedence and Cloudflare's fills in where the database has none. Turning the option on adds no country or city to requests already stored, and countries already recorded from Cloudflare stay; RLB inserts keep the country they arrive with.

To get a city edition:

- DB-IP Lite: download the month's file, unpack it to a new name, and rename it over the one rlb-stats reads. DB-IP publishes a new file each month.

  ```sh
  install -d -m 0755 /srv/geoip
  curl -fL -o /srv/geoip/dbip-city-lite.mmdb.new.gz "https://download.db-ip.com/free/dbip-city-lite-$(date -u +%Y-%m).mmdb.gz"
  gunzip -f /srv/geoip/dbip-city-lite.mmdb.new.gz
  mv /srv/geoip/dbip-city-lite.mmdb.new /srv/geoip/dbip-city-lite.mmdb
  ```

- MaxMind GeoLite2: sign up for a free GeoLite account, create a licence key in the account portal, download the account's pre-filled `GeoIP.conf` from the portal, put the licence key in it, set `EditionIDs GeoLite2-City`, and run [`geoipupdate`](https://dev.maxmind.com/geoip/updating-databases/). It writes `GeoLite2-City.mmdb` to its database directory and replaces the file by renaming.

Then point `--geoip-db` at the file and restart rlb-stats after each update.

**Request records:** next to the minute counts, rlb-stats stores one record per request that passes the filters, counted or not: time, request time, file, host, status, bytes, range, app and device from the user agent, country, city and the city's coordinates, and whether it completed a download. The client is stored only as a keyed hash of its IP and user agent; the key is generated on first start and kept in the bolt file, and the IP itself is never stored. A record takes about 200 bytes of the database (a synthetic 42-day log of 104,000 requests added 19 MB). Records older than `--records-keep` (400 days by default, at least two days) are deleted at start and daily; the minute counts are kept. While nginx is tailed, the records of the two days before the newest one are kept even when they are older than that, since a restart rebuilds the last day's counting from them. The app names come from the [OPAWG user-agents list](https://github.com/opawg/user-agents-v2) (MIT licence), copied into `app/useragent/data`.

### Dashboard

Server-side rendered using htmx 4, Pico CSS 2 and ECharts 6. Loads JS/CSS from `cdn.jsdelivr.net`, pinned to exact versions with integrity hashes.

- Summary cards: total downloads for 1 hour, 24 hours, 1 week, 1 month and all time, with total bandwidth
- Downloads histogram (ECharts bar chart) with selectable periods (1h, 12h, 24h, 10d, 30d, 90d, 1y, all). Bars are whole clock or calendar periods in the `--time-zone` zone (for example 15 minutes for 24h, a day for 90d, a week starting on Monday for 1y), about 120 per chart. A bar cut by an end of the period, the oldest one when it starts before the period and the newest one while it is in progress, counts only the downloads inside the period; such bars are faded in the chart and marked partial in the table. Beside the chart a table lists the same bars with downloads and bandwidth, newest first; rows are labelled in the same zone as the chart. With `--feed-url`, a dashed line marks each episode released in the period at the start of the bar it falls in, labelled with its title while there are ten lines or fewer
- Episodes since release: cumulative downloads of the eight newest episodes by hour since each one's first download, over 24 hours, 48 hours or 7 days, and a table of each episode's downloads at 24 hours, 48 hours and 7 days. An episode is a file first downloaded at least a day after the stored history begins whose downloads reach a fifth of the best release's over the same first hours, up to a day; this leaves out back-catalogue files and shows a new release within minutes
- Live stream broadcasts: listeners connected over the latest broadcast, and peak, listeners and average listening time per broadcast (nginx tail mode with `--stream-host`)
- Top files with download count. Each file, like each episode in the chart above, links to its episode page
- Episode page (`/episode?file=rt_podcast931.mp3`): one file name under every path and host it was downloaded from, with its downloads by day and their running total. In nginx tail mode it adds what the request records say: unique and returning listeners, apps, devices, countries and cities. A listener is a client IP with a user agent, so returning listeners read low: someone on a new network or in a new app counts as new. Downloads from before the request records, or older than `--records-keep`, count in the totals but not in the listener figures, and the page says how many downloads the figures cover. With `--feed-url`, the page carries the episode's title and release time from the feed, and its chart marks the release day
- Every view counts all nodes (nginx vhosts, or RLB destinations) together. When the data has more than one node, a selector narrows the summary, histogram and peak hours to one node, and a per-node table with downloads and bandwidth appears at the bottom; with a single node neither is shown
- Top countries (nginx tail mode, with `--geoip-db` or behind Cloudflare with `--nginx-cloudflare`), with a world map shading every country of the period by downloads in bands of 1-9, 10-99 and so on. The map is [Natural Earth](https://www.naturalearthdata.com)'s 1:110m countries (public domain), served from `app/web/static/world.json`. With a city edition of the GeoIP database, the map also has a point for each of the period's 300 busiest cities, sized by downloads. Countries the map has no shape of their own for, such as Singapore, are named under it, unless one of their cities has a point
- Top cities (nginx tail mode, with a city edition of the GeoIP database): downloads per city, read from the request records of the period, with how many of the period's downloads have a city. The figures are reused for a minute, or for ten minutes with a period longer than a day, when the section says when they were read
- Top apps (nginx tail mode): downloads per podcast app, browser, library or bot, named from the User-Agent header by the OPAWG list, with each one's share; downloads whose agent the list does not know are shown as Unrecognised. Apps are counted with the minute counts from this version on, so a period reaching further back says how many of its downloads have an app
- Peak hours heatmap (24h x 7 days), coloured in bands of 1, 2 and 5 of each power of ten (200+, 500+, 1k+, 2k+ and so on), so the hours of a release day do not wash out the rest of the week

Every day, hour and time on the pages (histogram bars and their table, Peak Hours, episode dates, Live Stream broadcasts) is in one zone, `--time-zone`, UTC by default, and the dashboard names it under the period buttons, so a day is the same for everyone who looks.

Period switching uses HTMX without full page reloads. Dark mode is handled by Picocss.

The UI is compiled into the binary, so no files are needed on disk. To alter it without
rebuilding, put a copy of [app/web/templates](app/web/templates) and
[app/web/static](app/web/static) into a directory and point `--webapp` at it, for example
`docker run -v ./my-ui:/srv/webapp ...`, since the container's default is `/srv/webapp`.
Each subdirectory is optional, and both fall back to the embedded copy file by file: a
template the directory lacks, such as a page added after it was copied, comes from the
binary. Of the top-level templates, only the page names the binary has are read, so a saved
copy beside them is ignored. If the directory's templates do not parse, all of them come from
the binary.
Symlinks leading out of the directory are not followed.

### Episode titles

With `--feed-url` naming the podcast's RSS feed, rlb-stats reads it at start and every 30 minutes, and matches each item to the downloaded file named by the base name of its enclosure URL. The episode page then shows the item's title and release time, and the download history marks releases. The feed is kept in memory only and a feed that fails to load keeps its last good read, so pages never wait on it and work without it. Many feeds list only the latest episodes; if the podcast publishes an archive feed, give it as a second `--feed-url` for the older ones. Titles and release times are shown only and change no count: episodes since release still start at each one's first download.

## RLB mode (legacy)

If you still run RLB in front, point its `STATS` env var at `http://rlb-stats:8080/api/insert` as before. No code change on the RLB side is needed.

## API

### `GET /api/candle`

Parameters: `?from=<RFC3339_date>&to=<RFC3339_date>&aggregate=<duration>`

- `from` (required) is the beginning of the interval, format is RFC3339, for example `2026-01-02T15:04:05+07:00`
- `to` (optional) is the end of the interval
- `max_points` (optional, default `100`) unsigned integer, sets aggregate interval to return not more than specified amount of candles; ignored when `aggregate` is set
- `aggregate` (optional, overwrites `max_points`) is the aggregation interval (must be positive, truncated to minute), format examples are `5m`, `600s`, `1h`

### `GET /api/records`

Nginx tail mode only. Lists the stored request records, one per request that passed the filters, oldest first, a page at a time. The endpoint needs no login, like the rest of the API, and each record carries the listener's keyed hash and the city's coordinates; put the API behind access control if those should not be public.

Parameters: `?from=<RFC3339_date>&to=<RFC3339_date>&limit=<n>&next=<cursor>`

- `from` (required) is the beginning of the interval, format is RFC3339
- `to` (optional, default now) is the end of the interval, not included
- `limit` (optional, default `1000`, at most `10000`) is the number of records in a page
- `next` (optional) is the cursor of the next page, from the previous answer

The answer is `{"records": [...], "next": "<cursor>"}`, with `next` left out on the last page. Each record has `time` (when nginx finished the request), `duration_ms` (request time, when logged), `file`, `host`, `status`, `bytes`, `range`, `listener` (keyed hash of the client IP and user agent; the IP is not stored), `app`, `kind`, `device`, `country`, `city`, `lat`, `lon`, `counted` (it completed a counted download), `stream` (a live stream listening session) and `window_age_ms` (how long after its listener's 24-hour counting window for the file opened the request ended).

### `POST /api/insert`

Still supported for RLB. Expects:

```json
{
    "from_ip": "172.21.0.1",
    "ts": "2026-03-24T08:20:00Z",
    "file_name": "rtfiles/rt_podcast659.mp3",
    "dest": "n3.radio-t.com"
}
```

The multi-value `--nginx-*` and `--feed-url` flags take one value per occurrence on the command line (`--nginx-status=200 --nginx-status=206`); their matching environment variables accept comma-separated values (`NGINX_STATUS=200,206`).

## Parameters

| Command line     | Environment    | Default              | Description                                           |
|------------------|----------------|----------------------|-------------------------------------------------------|
| `--port`         | `PORT`         | `8080`               | Web server port                                       |
| `--bolt`         | `BOLT_FILE`    | `/tmp/rlb-stats.bd`  | boltdb file path                                      |
| `--webapp`       | `WEBAPP`       | `webapp`             | override embedded UI directory (used if present)      |
| `--feed-url`     | `FEED_URL`     | *(empty)*            | podcast RSS feed for episode titles and release times; repeatable, the first listed wins |
| `--nginx-log`    | `NGINX_LOG`    | *(empty)*            | nginx access log to tail; empty = feature disabled    |
| `--nginx-method` | `NGINX_METHOD` | `GET`                | allowed HTTP methods                                  |
| `--nginx-status` | `NGINX_STATUS` | `200,206`            | allowed status codes                                  |
| `--nginx-path`   | `NGINX_PATH`   | `*.mp3`              | path globs matched on basename                        |
| `--nginx-host`   | `NGINX_HOST`   | *(empty = all)*      | nginx `$http_host` allowlist                          |
| `--stream-host`  | `STREAM_HOST`  | *(empty)*            | nginx `$http_host` of the live stream; its requests are listening sessions, not downloads |
| `--stream-path`  | `STREAM_PATH`  | `/`                  | request path of the live stream on `--stream-host`     |
| `--geoip-db`     | `GEOIP_DB`     | *(empty)*            | MaxMind DB file, country or city edition, to locate nginx clients by; replace it by renaming, then restart |
| `--nginx-cloudflare` | `NGINX_CLOUDFLARE` | `false`      | take the client IP and country from Cloudflare's headers; only for nginx reachable through Cloudflare alone |
| `--nginx-from-start` | `NGINX_FROM_START` | `false`      | with no saved read position, read the log from its beginning instead of its end |
| `--nginx-min-bytes` | `NGINX_MIN_BYTES` | `1048576`     | bytes one listener must receive of a file within 24 hours for a download |
| `--records-keep` | `RECORDS_KEEP` | `9600h` (400 days)   | how long to keep per-request records, at least `48h`; `0` for ever |
| `--dbg`          | `DEBUG`        | `false`              | debug mode (adds parse-skip DEBUG logs)               |
| `--time-zone`    | `STATS_TIME_ZONE` | `UTC`             | zone of the days, hours and times the pages show, such as `Europe/Moscow` |
|                  | `TIME_ZONE`    | `America/Chicago`    | container timezone, used for the log's timestamps       |

## Running from source

```sh
go build -o rlb-stats ./app
./rlb-stats --nginx-log /var/log/nginx/access.log --port 8080
```

Or with docker-compose:

```sh
docker-compose up
```

Edit `docker-compose.yml` to uncomment the `NGINX_LOG` env var and the access-log volume mount.
