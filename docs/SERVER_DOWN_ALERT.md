# Server-down alert and restart status

One alert when a game server has stopped running, edited in place when it is back, and the
server's restart times on the status board.

## Why log growth and not Nitrado's status

On 2026-10-10 the Champions server crashed while shutting down for a scheduled restart and was
not started again for more than nine hours. Nitrado's status answered `started` the whole time,
so the status cannot be trusted for this.

What did change is that the log files stopped. A running DayZ server writes to its engine report
(RPT) every minute or two even with nobody on it: production shows the RPT growing every 27 to
97 seconds on an empty server. Files that have stopped growing mean the game is not running.

## The rule

`ownerops.ServerDown` (internal/ownerops/serverdown.go). The server looks down when:

- Champion listed the server's files within the last 5 minutes and that listing worked, and
- none of its log files (RPT, script, crash, restart, ADM) has grown for 20 minutes, and
- the game does not answer (next section), and
- the files have been still for less than 24 hours.

When the first condition fails Champion cannot see the server, so the answer is "unknown" and an
alert stays as it is. The 24-hour limit keeps a server that was switched off for good from
alerting after every bot restart.

20 minutes outlasts a restart (a few minutes) and Nitrado's five-minute steps in showing new
bytes (docs/NITRADO_POLLING.md).

## Late logs: asking the game

Nitrado can show a running server's new bytes late. On 2026-12-27 VENDETTA's files stood still
five times for 21 to 33 minutes while the game ran, and each time the alert went out.

So once the files have been still for 10 minutes, Champion asks Nitrado for the live player count,
once a minute (`App.askGame`). Nitrado gets the count from the game itself. In three long outages
(2026-12-09, twice on 2026-12-17) the status went on saying `started`, but the count was gone within 5
minutes. A count, 0 included, therefore means the game is running:

- While a count was returned in the last 3 minutes there is no alert, and the status board and
  Autopilot do not call the server down or restarting.
- An answer from the first 10 minutes of stillness does not count, because a stopped game can
  still answer for a few minutes.
- After 60 minutes of stillness the alert goes out whatever the count says, so a count that is
  stuck cannot hide an outage.
- A failed read is not an answer. The rule then works as if the game had not been asked.

An alert that is held back is logged (`component=server_down`), once at each end and not every minute:

- `server_down_held`: the server would be reported down now, but the game answers. `silent_s` is
  how long the logs have been still, `answer_age_s` how old the last answer is.
- `server_down_hold_ended`: `outcome` is `logs_resumed` (the logs were late) or `alert_sent` (the
  game stopped answering, or 60 minutes passed); `silent_s` is the length of the whole gap.

After a bot restart during a hold, `server_down_held` is logged again.

## A restart that does not come back

Both outages of 2026-10-10 began at a scheduled restart: the server shut down and was never
started again. So the wait is shorter when the logs stopped at a restart that was due.

- The usual time from one start to the next is learned from the start times in the engine report
  file names (the median gap of the last dozen; three starts are needed).
- A restart is "due" when the logs stopped within 5 minutes of the end of the current run.
- Then the alert goes out after 15 minutes of stillness instead of 20.

It cannot be much faster. Nitrado shows the files of a new start about 10 minutes after the
shutdown was seen (production, 2026-10-09: 8.6 to 10.2 minutes), so a healthy restart looks the
same as a failed one for that long.

## What is posted

One message per outage in each place, never one per check:

- **Game server looks down** (critical) is posted once, to the server's staff alerts channel (the
  `ADMIN_ALERTS` route) and to the organization owner by DM.
- When a file grows again, **those same messages are edited** to **Game server is back**, with
  when it stopped, when it came back and how long it was out. Nothing new is posted.

The open alert and its message ids are stored in `server_down_alerts` (migration
`0162_server_down_alerts`, one row per server while an alert is open). A restarted bot or server
worker goes on with the open alert: it does not post it again, and it edits the same messages when
the server is back. If a message was deleted, the "back" notice is posted as a new message instead.
With no staff alerts channel only the DM is sent; with the owner's DMs closed only the channel
message (`owner_dm_failed`). If the stored alert cannot be read five times in a row, the watch goes
on without it (`alert_load_failed`) and may report the outage once more.

## On the status board

The server status message (the `SERVER_STATUS` route, one message edited in place) shows the game
server for each server:

- **Game server:** Online, Restarting (the logs have been still for 3 minutes at a due restart)
  or Not running since a time (while an alert is open).
- **Last restart:** when the current run started.
- **Next restart:** about when the next start is due, while online and the schedule is known.

The times are Discord timestamps, so each reader sees their own time zone and the message is
edited only when something changes: about three edits per restart, no new messages.

## Setting

`SERVER_DOWN_ALERT_MINUTES`: minutes of stillness before the alert. Default 20, never under 10.
`0` or `off` switches the alert off for every server.

The watch runs beside each server's live sync supervisor (internal/app/server_down_watch.go) and
checks once a minute. It needs live sync watchers to be on (`LIVE_SYNC_WATCHERS`).
