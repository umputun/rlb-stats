# rlb-stats [![Build Status](https://github.com/umputun/rlb-stats/workflows/CI%20Build/badge.svg)](https://github.com/umputun/rlb-stats/actions?query=workflow%3A%22CI+Build%22) [![Coverage Status](https://coveralls.io/repos/github/umputun/rlb-stats/badge.svg?branch=master)](https://coveralls.io/github/umputun/rlb-stats?branch=master) [![Go Report Card](https://goreportcard.com/badge/github.com/umputun/rlb-stats)](https://goreportcard.com/report/github.com/umputun/rlb-stats)

Download stats collector with REST interface and WEB UI. Two ingest modes:

- **Nginx tail mode**: tails an nginx access log, parses each line, counts downloads and bandwidth per vhost, file and country.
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

- `$http_cf_connecting_ip` is Cloudflare's real-client-IP header. Behind CF this field is essential — otherwise every "client IP" is a Cloudflare edge IP and per-IP dedup breaks. The header is **client-controlled**: a request that reaches nginx without going through Cloudflare can set it to anything, and nginx will log that value. For deployments that are not fronted by CF — or where origin is also reachable directly — restrict the origin to CF IP ranges, or hard-code `"-"` in that field position instead of logging the variable (`'"-"'` in `log_format`), otherwise clients can spoof per-request client IPs and inflate counts.
- `$http_cf_ipcountry` is Cloudflare's two-letter country code. Requires CF "IP Geolocation" to be enabled (default on all plans). Same client-controlled caveat as above: a forged value will land in the Countries map on a non-CF-only origin.
- `$http_range` is logged but not yet used; it is included so the format does not need another change when probe-vs-play analysis is added later.
- `$request_time` is how long nginx served the request. A live stream is logged once, when the listener disconnects, so the duration is what turns that line into a listening interval. It is not yet used by the dashboard; it is in the format now because a field that is not logged cannot be recovered later. A log in the earlier format, which ends at `"$http_range"`, is still accepted; its lines count as before, with no duration. Upgrade rlb-stats before switching nginx to this format: an older binary rejects lines with the extra field, logging them only at debug level, and the tailer starts at the end of the log, so those downloads are never counted. To roll rlb-stats back, switch nginx to the earlier format first.

**Read position and restarts:** with every save rlb-stats records in its bolt file how far it has counted the log, keyed by the log's absolute path, so after a restart the lines nginx wrote while rlb-stats was stopped are counted, and nothing is counted twice. If the log was rotated in the meantime, by renaming or by `copytruncate`, rlb-stats finds the rest of what it was reading by the file's first line among the rotated files next to the log whose names start with the log's (`access.log.1`, `access.log.2`), reads it, then every rotated file written after it, oldest first, then the current log from its beginning. Compressed rotated files are not read, so keep the newest rotation uncompressed (logrotate's `delaycompress`) if rlb-stats can be down across a rotation. On its first start rlb-stats reads from the end of the log, or from its beginning with `--nginx-from-start`; a log that does not exist yet is read from its beginning once it appears. A backlog is saved in batches, so weeks of log take seconds to import.

**What counts as a download:** in nginx tail mode, one listener (client IP and user agent) downloads a file at most once in a rolling 24-hour window that starts with their first request for it, and only once their requests in that window have transferred at least `--nginx-min-bytes` (1 MiB by default, about one minute of 128 kbit/s MP3). Range requests add up, and probes for the first two bytes (`bytes=0-1`) neither count nor start a window. This follows the IAB Podcast Measurement Technical Guidelines v2.2, sections 5.4.1 to 5.4.4. Bandwidth still sums every request. A restart picks up the open windows from the stored requests, so it does not count a listener twice. Minutes stored before this rule keep the counts they had, and RLB mode keeps its own rule (one download per file and IP per minute), so numbers from before the change and from RLB are not comparable with today's.

**Request records:** next to the minute counts, rlb-stats stores one record per request that passes the filters, counted or not: time, request time, file, host, status, bytes, range, app and device from the user agent, country, and whether it completed a download. The client is stored only as a keyed hash of its IP and user agent; the key is generated on first start and kept in the bolt file, and the IP itself is never stored. A record takes about 200 bytes of the database (a synthetic 42-day log of 104,000 requests added 19 MB). Records older than `--records-keep` (400 days by default, at least two days) are deleted at start and daily; the minute counts are kept. While nginx is tailed, the records of the two days before the newest one are kept even when they are older than that, since a restart rebuilds the last day's counting from them. The app names come from the [OPAWG user-agents list](https://github.com/opawg/user-agents-v2) (MIT licence), copied into `app/useragent/data`.

### Dashboard

Server-side rendered using htmx 4, Pico CSS 2 and ECharts 6. Loads JS/CSS from `cdn.jsdelivr.net`, pinned to exact versions with integrity hashes.

- Summary cards: total downloads for 1 hour, 24 hours, 1 week, 1 month and all time, with total bandwidth
- Downloads histogram (ECharts bar chart) with selectable periods (1h, 12h, 24h, 10d, 30d, 90d, 1y, all). Bars are whole clock or calendar periods in the server's time zone (for example 15 minutes for 24h, a day for 90d, a week starting on Monday for 1y), about 120 per chart. A bar cut by an end of the period, the oldest one when it starts before the period and the newest one while it is in progress, counts only the downloads inside the period; such bars are faded in the chart and marked partial in the table. Beside the chart a table lists the same bars with downloads and bandwidth, newest first; rows shorter than a day are labelled in the viewer's time zone like the chart
- Episodes since release: cumulative downloads of the eight newest episodes by hour since each one's first download, over 24 hours, 48 hours or 7 days, and a table of each episode's downloads at 24 hours, 48 hours and 7 days. An episode is a file first downloaded at least a day after the stored history begins whose downloads reach a fifth of the best release's over the same first hours, up to a day; this leaves out back-catalogue files and shows a new release within minutes
- Top files with download count
- Every view counts all nodes (nginx vhosts, or RLB destinations) together. When the data has more than one node, a selector narrows the summary, histogram and peak hours to one node, and a per-node table with downloads and bandwidth appears at the bottom; with a single node neither is shown
- Top countries (nginx tail mode only, requires Cloudflare)
- Peak hours heatmap (24h x 7 days)

Period switching uses HTMX without full page reloads. Dark mode is handled by Picocss.

The UI is compiled into the binary, so no files are needed on disk. To alter it without
rebuilding, put a copy of [app/web/templates](app/web/templates) and
[app/web/static](app/web/static) into a directory and point `--webapp` at it, for example
`docker run -v ./my-ui:/srv/webapp ...`, since the container's default is `/srv/webapp`.
Each subdirectory is optional: static files fall back to the embedded copy one by one,
and the templates are taken from the directory only if the whole set parses, since they
reference each other. Symlinks leading out of the directory are not followed.

## RLB mode (legacy)

If you still run RLB in front, point its `STATS` env var at `http://rlb-stats:8080/api/insert` as before. No code change on the RLB side is needed.

## API

### `GET /api/candle`

Parameters: `?from=<RFC3339_date>&to=<RFC3339_date>&aggregate=<duration>`

- `from` (required) is the beginning of the interval, format is RFC3339, for example `2026-01-02T15:04:05+07:00`
- `to` (optional) is the end of the interval
- `max_points` (optional, default `100`) unsigned integer, sets aggregate interval to return not more than specified amount of candles; ignored when `aggregate` is set
- `aggregate` (optional, overwrites `max_points`) is the aggregation interval (must be positive, truncated to minute), format examples are `5m`, `600s`, `1h`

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

The multi-value `--nginx-*` flags take one value per occurrence on the command line (`--nginx-status=200 --nginx-status=206`); their matching environment variables accept comma-separated values (`NGINX_STATUS=200,206`).

## Parameters

| Command line     | Environment    | Default              | Description                                           |
|------------------|----------------|----------------------|-------------------------------------------------------|
| `--port`         | `PORT`         | `8080`               | Web server port                                       |
| `--bolt`         | `BOLT_FILE`    | `/tmp/rlb-stats.bd`  | boltdb file path                                      |
| `--webapp`       | `WEBAPP`       | `webapp`             | override embedded UI directory (used if present)      |
| `--nginx-log`    | `NGINX_LOG`    | *(empty)*            | nginx access log to tail; empty = feature disabled    |
| `--nginx-method` | `NGINX_METHOD` | `GET`                | allowed HTTP methods                                  |
| `--nginx-status` | `NGINX_STATUS` | `200,206`            | allowed status codes                                  |
| `--nginx-path`   | `NGINX_PATH`   | `*.mp3`              | path globs matched on basename                        |
| `--nginx-host`   | `NGINX_HOST`   | *(empty = all)*      | nginx `$http_host` allowlist                          |
| `--nginx-from-start` | `NGINX_FROM_START` | `false`      | with no saved read position, read the log from its beginning instead of its end |
| `--nginx-min-bytes` | `NGINX_MIN_BYTES` | `1048576`     | bytes one listener must receive of a file within 24 hours for a download |
| `--records-keep` | `RECORDS_KEEP` | `9600h` (400 days)   | how long to keep per-request records, at least `48h`; `0` for ever |
| `--dbg`          | `DEBUG`        | `false`              | debug mode (adds parse-skip DEBUG logs)               |
|                  | `TIME_ZONE`    | `America/Chicago`    | container timezone                                    |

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
