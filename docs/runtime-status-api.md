# Runtime status API

`GET /api/runtime/status` exposes live, in-memory runtime state for the
website's server-side (Next.js) code. It is additive to the website's
existing direct PostgreSQL reads - it does not replace them, and it never
polls Nitrado from the request path.

## Auth

```
Authorization: Bearer <WEBSITE_API_SECRET>
```

Missing or wrong token returns `401`. Set `WEBSITE_API_SECRET` in both the
bot's Railway service and the website's environment
(`CHAMPION_RUNTIME_API_URL`, `CHAMPION_RUNTIME_API_SECRET`). Leaving
`WEBSITE_API_SECRET` unset on the bot disables the endpoint entirely (every
request gets `401`).

## Request

```
GET /api/runtime/status?discord_guild_id=<snowflake>&server_id=<optional>
```

- `discord_guild_id` - optional; defaults to the Discord guild this process
  is configured for (`DISCORD_GUILD_ID`). Each Champion process/Railway
  service owns exactly one guild, so any other guild ID returns `404`.
- `server_id` - optional; overrides the guild's currently selected public
  server (`SelectedPublicServerID`). Omit it to get that selected server.

## Response

```json
{
  "ok": true,
  "guildId": "111222333444",
  "serverId": 456,
  "serverName": "Champions",
  "playersOnline": 3,
  "trackerCount": 3,
  "workerRunning": true,
  "logSource": "DayZServer_PS4_x64_2026-09-16_08-00-00.ADM",
  "sourceStatus": "ACTIVE",
  "pipelineClassification": "HEALTHY",
  "lastLogReadAt": "2026-09-16T08:00:00Z",
  "lastParsedEventAt": "2026-09-16T08:00:01Z",
  "lastPersistedEventAt": "2026-09-16T08:00:01Z"
}
```

Field | Source | Notes
--- | --- | ---
`playersOnline` | online counter loop reading (`online_counter.go`) | the same authoritative count the voice counter shows (Nitrado live query, else complete ADM evidence); `null` while unknown (never a false `0`)
`trackerCount` | `Engine.PresenceSnapshot().TrackedEntries` | total entries the tracker currently holds (may exceed `playersOnline`)
`workerRunning` | `RuntimeDiagnosticSnapshot.WorkerRunning` | `false` when no worker/engine is registered for the server
`logSource` | `RuntimeDiagnosticSnapshot.SelectedADM` | `null` if no ADM log has been selected yet
`sourceStatus` | derived | `"NO_SOURCE_SELECTED"`, `"ACTIVE"` (selected and worker running), or `"STOPPED"`
`pipelineClassification` | `RuntimeDiagnosticSnapshot.Classification()` | same classification the `/admin` diagnostics command reports (e.g. `HEALTHY`, `LIVE_SOURCE_STALE`, `PARSER_FAILURE`)
`lastLogReadAt` | `RuntimeDiagnosticSnapshot.LastDownloadSuccess` | last successful ADM download
`lastParsedEventAt` | `RuntimeDiagnosticSnapshot.LastParsedEventAt` |
`lastPersistedEventAt` | `RuntimeDiagnosticSnapshot.LastPersistenceAt` | only set when the last persistence attempt succeeded
`observedAt` | the handler's clock | when this answer was made. Three different times: `observedAt` (the refresh), `lastLogReadAt` (the last successful provider read) and `lastParsedEventAt` / `lastPersistedEventAt` (the newest event). Absent on older builds: unknown

Any field above is `null` when the underlying value has never been observed -
never a fabricated timestamp or zero value standing in for "unknown".

### `health` (per-installation diagnostics)

Every per-server response carries a `health` object. Its `state` is derived
only from evidence the running worker holds - a successful deployment alone
never makes it `HEALTHY`.

State | Meaning
--- | ---
`HEALTHY` | server bound, worker reading a selected ADM, presence known, no delivery fault
`DEGRADED` | working, but with a listed fault (presence unknown, counter/route config fault, failing deliveries, stuck persistence queue, stale/wrong ADM source)
`UNAVAILABLE` | server not bound/active, worker stopped, or no ADM source selected
`UNKNOWN` | no live evidence yet (no worker registered, or no source check completed)

Field | Notes
--- | ---
`state`, `reasons` | the verdict and every reason behind it
`installationBinding` | `BOUND`, `INACTIVE`, `NOT_FOUND`
`selectedAdm`, `pipelineStatus` | selected ADM and its classification (`SOURCE_QUIET` = no new bytes yet, `WRONG_OR_INACTIVE_ADM_SOURCE` only after `staleGiveUpAfter`)
`lastSourceReadAt` / `lastSourceGrowthAt` | last successful ADM read / last read that consumed new bytes
`lastPersistedEventAt`, `lastDiscordDeliveryAt` | last durable event write / last successful Discord delivery of this server on any of its routes (the voice counter's rename counts only for the server that drives the counter)
`playersOnline`, `playersSource` | the counter's authoritative reading and its source (`NITRADO_QUERY`, `NITRADO_SERVER_STOPPED`, `ADM_PLAYER_LIST`, `ADM_BOOT_RESET`, `UNKNOWN`); `null` while unknown. Policy: docs/ONLINE_COUNTER_AND_LINK_CHECK.md
`presenceState`, `presenceEvidenceAt` | ADM evidence state: `UNKNOWN`, `SNAPSHOT_CONFIRMED` or `BOOT_RESET`
`presenceDisagreementSince` | set while Nitrado and a proven ADM player list disagree (Nitrado is shown); DEGRADED after 11 minutes
`verifiedRoles` | VERIFIED links by Verified-role delivery state (`PENDING`, `ASSIGNED`, `FAILED`, `MEMBER_GONE`; `""` = verified before tracking); any `FAILED` is DEGRADED
`pendingEvents`, `oldestPendingAgeSeconds`, `droppedEvents` | persistence queue backlog
`failedDeliveries`, `deliveries[]` | per-route Discord delivery ledger (feeds that queue cards also report `avg_queue_wait_ms`, `max_queue_wait_ms`, `last_detect_to_deliver_ms`) (`KILLFEED`, `DEATH_FEED`, `HITFEED`, `CONNECTIONS`, `PVE_FEED`, `BUILD_FEED`, `BOUNTY_TRACKING`, `ECONOMY_FEED`, `VERIFIED_ROLE`, `VERIFICATION_DM`) with last success/failure and error class
`onlineCounter` | channel, `state` (`OK`, `PENDING`, `RETRYING`, `RATE_LIMITED`, `CONFIG_FAULT`, `UNBOUND`), fault class/channel, last success. `last_name` is the name last known to be on the channel; optional `requested_name` / `requested_at` are the name most recently asked for and since when. They differ while a rename waits, is retried or cannot be made
`episodes[]` | optional. Recorded stretches, since this process started, of one of this server's own background checks (`adm_source`, `persistence_queue`, and `adm_stall` for the public counter server) being `DEGRADED` or `UNHEALTHY`: `component`, `state`, `worst`, `reason`, `observedAt`, `recoveredAt` (`null` while it lasts). Newest first. Times are when the 15-second health refresh saw the change. They explain a past change of the bot's Discord status; `state` and `reasons` remain the current evaluation. Absent on older builds and while there are none
`feedDelay` | optional. On which side a delay between the game and Discord is right now. `where`: `PROVIDER`, `BOT`, `BOTH`, `NONE` or `UNKNOWN`. `providerState`: `CURRENT`, `QUIET`, `LAGGING`, `UNREACHABLE` or `UNKNOWN`, with `providerReason`, `providerLastChangeAt` (when this bot last saw the log advance; `null` if never) and `providerLastCheckedAt` (last completed poll); `providerFailingSince` and `providerFailures` while a source fault lasts. `botState`: `CLEAR`, `BACKLOG`, `STALLED` or `UNKNOWN`, with `botReason`, `botPendingEvents` and `botOldestPendingAgeSeconds` (`null` without queue evidence). Times are this process's observations, not game timestamps. It adds no rule to `state` and `reasons`. Absent on older builds and until a worker of this process has completed a poll for the server: unknown, not "no delay"

A `server_id` belonging to a different guild returns `404 unknown_server`.

### `feedLatency` (kill-to-Discord latency)

A per-server response carries `feedLatency[]` once this process has delivered a kill or death card
for the server: one entry per feed (`KILLFEED`, `DEATH_FEED`) with the card count and, per stage
from the game's log line to Discord accepting the post, `samples`, `p50Ms`, `p90Ms`, `p99Ms` and
`maxMs` over the last hour and the last 24 hours. Numbers only. The field is absent before the
first card and the statistics start again from zero at a restart. Every field is explained in
docs/PERFORMANCE.md section 19.

### `build` (deployment identity)

Every successful response carries `build`, so a deployment can be checked
against its pinned commit and configuration without shell access:

Field | Notes
--- | ---
`commit` | `RAILWAY_GIT_COMMIT_SHA`, else the Go VCS stamp, else `unknown`
`appEnv` | `APP_ENV`
`killfeedDeliveryMode` | `rotating` (default, `KILLFEED_DELIVERY_MODE` unset) or `immediate`. In `immediate` mode cards that are waiting together are posted in one Discord message (up to 10 per message; a lone card posts at once) - docs/PERFORMANCE.md section 23
`nitradoSource` | `nitrado`, or `fixture` when `NITRADO_API_BASE_URL` points at the staging Nitrado fixture (accepted only with `APP_ENV=staging`)

### `leadership` (which process runs the singleton workers)

Every successful response carries `leadership` for the process that answered
(docs/MULTI_PROCESS.md):

Field | Notes
--- | ---
`enabled` | `false` when there is no election (no database, or `SINGLETON_LEADER_LOCK=off`); the process then always runs the singleton workers
`leader` | `true` when this process holds the leader lock and runs the singleton workers
`since` | when this process became leader (`leader: true`), or stopped being / started without being leader (`leader: false`); `null` when there is no election
`acquisitions` | how often this process became leader since it started (more than 1 means it lost the lock and took it back)
`lastError` | the latest failure to take or keep the lock; omitted when there is none. Another process holding the lock is not an error

With two processes behind one address the answer describes whichever process
served the request.

### `deploy` (the start-up self-check)

Every successful response carries `deploy` for the process that answered
(docs/DEPLOY.md, "The deploy self-check"). The verdict is recorded once; the
other fields are read at request time.

Field | Notes
--- | ---
`state` | the self-check's verdict: `PENDING` until it has decided, then `HEALTHY` or `UNHEALTHY` (not healthy 5 minutes after the process started). `UNHEALTHY` becomes `HEALTHY` if the process recovers within the following hour
`checkedAt` | when the verdict was recorded; `null` while `PENDING`
`processStartedAt` | when this process started
`readyAt`, `readyMs` | when start-up finished (just before the HTTP server began listening), and the milliseconds from process start to that moment
`migrationsApplied` | rows in `schema_migrations`, counted after migrating; `null` without a database
`leadership` | `LEADER`, `STANDBY` (another process holds the lock), `ERROR` (the lock cannot be reached) or `NO_LOCK` (no election; this process runs every singleton worker)
`discordGateway` | whether the Discord gateway session is ready right now
`workersExpected` | active game servers found when this process started its workers
`workersStarted` | server workers running right now
`workersReading` | of those, the ones whose last poll of the server log completed without a Nitrado failure streak
`problems` | what is wrong right now, as short sentences; `[]` when nothing is

```json
"deploy": {
  "state": "HEALTHY", "checkedAt": "2026-10-05T11:12:16Z",
  "processStartedAt": "2026-10-05T11:11:55Z", "readyAt": "2026-10-05T11:11:57Z", "readyMs": 1700,
  "migrationsApplied": 126, "leadership": "LEADER", "discordGateway": true,
  "workersExpected": 1, "workersStarted": 1, "workersReading": 1, "problems": []
}
```

Delivery ledger fields for journaled feeds: `replayed` (cards restored after a
restart), `dropped` (backlog overflow, or too old to replay after a restart),
`journal_failures` (feed-journal writes that failed; delivery continued).

### `eventIdentity` (how refused event inserts were classified)

Every successful response carries `eventIdentity` for the process that
answered. It is optional for a consumer: no other field changed when it was
added, and a process from before it simply omits it.

Field | Notes
--- | ---
`scope` | always `PROCESS`: the counts are for the whole process since it started, not per server, and start again at zero at a restart
`outcomes` | one count per outcome, every name always present (zero included)

Outcome | Meaning
--- | ---
`replay_same_record` | the stored row is this very record (a log line read again). Expected after every restart
`repeat_record_same_identity` | the same identity at another position of the same boot's log: kept as one event
`stored_row_without_origin` | the stored row has no origin recorded and nothing shows it to be another event
`occurrence_observed_not_enforced` | the same key in two different restart epochs, seen and counted, stored as one event (enforcement is off)
`occurrence_stored` | the same, with enforcement on: stored as a second event
`repeat_record_epoch_unknown` | the same key at another position, and one side has no epoch

Counts only: no player, guild, server or event is in the block.

```json
"eventIdentity": {
  "scope": "PROCESS",
  "outcomes": {
    "replay_same_record": 412, "repeat_record_same_identity": 0, "stored_row_without_origin": 0,
    "occurrence_observed_not_enforced": 0, "occurrence_stored": 0, "repeat_record_epoch_unknown": 0
  }
}
```

### No server selected

If the guild has no single selected public server and no `server_id` was
given, the response omits the per-server fields and instead returns:

```json
{ "ok": true, "guildId": "111222333444", "servers": [
  { "serverId": 456, "serverName": "Champions", "active": true }
] }
```

## Status codes

Code | Meaning
--- | ---
`200` | success (including the "no server selected" shape above)
`401` | missing/invalid bearer token, or `WEBSITE_API_SECRET` is unset
`404` | unknown/unowned `discord_guild_id`, or no guild row for it yet
`500` | database unavailable, or an unexpected internal error

## CORS

None enabled. This endpoint is meant to be called server-side (Next.js API
route / server component), not directly from the browser.
