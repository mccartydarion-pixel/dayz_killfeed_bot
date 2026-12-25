# Rolling 12-hour kill summary

How many kills one server recorded in each of the last 12 hours, for the Server Hub's
"kills in the last 12 hours" total and its 12-point line. It replaces counting kills out of a
12-item mixed activity list, which cannot show a total above 12 and loses kills behind newer
faction events.

Code: `internal/app/saas_api_kill_summary.go` (route and response),
`internal/repository/kill_summary_repository.go` (the one query).

**The JSON shape on this page is a contract.** Fields may be added; an existing field is never
renamed, retyped or removed.

## Route

```
GET /api/saas/organizations/{organizationId}/installations/{installationId}/admin/kill-summary
```

Read-only, no query parameters. One bounded aggregate over the `kills` table; no Nitrado or
Discord call and nothing from the worker's memory. It is not part of `/admin/server-status`
(that route is answered from memory and must stay free of per-request SQL).

### Who may call it

Exactly who may read the recent-kills list today (`GET .../admin/anti-cheat/overview`,
`recentEvents`): the usual installation admin chain ([CLIENT_ADMIN.md](CLIENT_ADMIN.md)) with the
capability **`PLAYER_DIRECTORY_VIEW`** (level Moderator, Administrator or Owner on that
installation). It grants nothing new: `TestKillSummaryHasTheAccessOfTheRecentKillsRead` calls
both routes as an owner, a moderator, a gatekeeper, a stranger and with no acting user and
requires the same status from both.

It is throttled with the other admin reads (120 a minute per acting user, shared budget). It
writes **no audit row**: the answer is thirteen integers and two timestamps and names no player.
The recent-kills list, which names players, keeps its own `CASE_TELEMETRY_VIEWED` audit row.

| Status | `error.code` | When | The website shows |
| --- | --- | --- | --- |
| 200 | | the summary (a real zero is `total: 0` with twelve `0` buckets) | the number and the line |
| 400 | `INVALID_REQUEST` | the installation has no DayZ server selected | unavailable |
| 401 | `UNAUTHORIZED` | missing or wrong service secret, or no acting user | unavailable |
| 403 | `ADMIN_FORBIDDEN` | no level on this installation, or a level below Moderator | unavailable (not permitted) |
| 404 | `NOT_FOUND` | no such installation in this organization | unavailable |
| 404 | (plain text, no JSON envelope) | **a bot older than this route** | unavailable |
| 429 | `RATE_LIMITED` | more than 120 admin reads a minute from one caller | unavailable (keep the last good answer if it is still fresh) |
| 503 | `ADMIN_DISCORD_UNAVAILABLE` | the user's Discord roles could not be checked | unavailable |
| 500 | `INTERNAL_ERROR` | the count could not be read | unavailable |

Errors use the usual envelope: `{"error": {"code": "...", "message": "..."}}`.

**Every answer other than 200 means "unavailable", never zero.** The route never answers 200
with made-up zeros: a failed read, or a result that is not exactly twelve non-negative counts, is
a 500 (`TestKillSummaryFailedReadIsAnErrorNeverZeros`).

## Response

```json
{
  "serverId": 42,
  "observedAt": "2026-12-24T18:30:15Z",
  "windowStart": "2026-12-24T06:30:15Z",
  "windowHours": 12,
  "total": 15,
  "buckets": [0, 1, 0, 0, 2, 0, 0, 0, 5, 0, 3, 4]
}
```

| Field | Meaning |
| --- | --- |
| `serverId` | The installation's DayZ server (Champion's id), the only server counted. |
| `observedAt` | The one server-side instant the whole answer is for: the bot's clock, UTC, cut to the whole second. Both the window and every bucket are measured back from it. |
| `windowStart` | `observedAt` minus `windowHours` hours. Informational. |
| `windowHours` | Always `12`. |
| `total` | Kills in the window. Always the sum of `buckets`. |
| `buckets` | Exactly `windowHours` integers, **oldest first**. |

### The window and the buckets

The window is rolling and ends at `observedAt`; it is not aligned to clock hours and uses no
timezone.

- Bucket `i` (0 to 11) covers `(observedAt - (12 - i) h, observedAt - (11 - i) h]`: **the start
  is exclusive, the end is inclusive.** Bucket 11 is the most recent hour and includes a kill at
  exactly `observedAt`; bucket 0 is the oldest hour.
- A kill exactly one hour old is in bucket 10 (the end of that bucket), not bucket 11.
- A kill exactly 12 hours old is **outside** the window. A kill timed after `observedAt` (a log
  clock ahead of the bot) is outside too.
- Buckets do not overlap and leave no gap, so each kill in the window is in exactly one bucket and
  `sum(buckets) == total`.

This is the bucketing the website already drew (`slot = 11 - floor(age / 1 h)`), now over every
kill instead of twelve list items. `TestKillSummaryExactWindowAndBucketBoundaries` pins each
boundary to the microsecond.

### Which kills are counted, and at which time

The same rows and the same time as the recent-kills list:

- **Rows:** every row of `kills` for the installation's guild **and** server. No further filter:
  like the list, it includes the rare row with no recorded killer or a self-kill. (The retention
  planner's `KillsByHour` is a different figure: weekday and hour of day, player-versus-player
  only.) Another server of the same Discord guild, a kill with no server, and another customer are
  never counted (`TestKillSummaryIsScopedToOneServerAndOneTenant`).
- **Time:** `COALESCE(event_time, created_at)`: the log line's own time when the row has one,
  otherwise the time Champion persisted it. That is the `timestamp` the list shows
  (`timestampSource` `ADM_EVENT_TIME` or `INGESTED_AT`). A line read late is counted in the hour it
  happened when it carries a log time; a row with no log time is counted in the hour it was
  persisted (`TestKillSummaryCountsAtTheLogTimeWhenThereIsOne`).
- **Replays:** a log line read twice is one row (`UNIQUE (guild_id, event_fingerprint)` refuses
  the second write), so it is counted once (`TestKillSummaryCountsAReplayedLineOnce`).

`TestKillSummaryCountsTheRowsTheRecentKillsReadLists` compares the total with the rows the list
returns for the same window.

## Cost

One statement, no join, served by the existing expression index
`idx_kills_server_event_window (guild_id, server_id, COALESCE(event_time, created_at))`. It reads
only the index entries of the 12-hour window. No migration and no new index.

Measured on the disposable PostgreSQL 18 with 240,000 synthetic kills (80,000 on each of three
servers, two of them in one guild; 262,732 rows in the table): an `Index Scan` on that index
returning the window's 445 rows, 25 buffers, 0.2 to 0.4 ms execution, with literal and with bind
parameters. The cost follows the kills in the window, not the size of the table.

## Compatibility

Additive. Nothing existing changed. A bot without this route answers `404` with Go's plain
`404 page not found` body; the website must treat that, like every other non-200, as
"unavailable" and must not show `0`. Rolling this bot change back therefore turns the total
into "unavailable"; it never turns it into a wrong number.
