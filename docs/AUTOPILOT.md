# CHAMPIONS® Autopilot

Autopilot runs a server's routine jobs: a private daily briefing, a private control panel in
Discord, recurring zero-prize events, and raid-window reminders. It is **off for every
installation by default**, including the platform owner's. Nothing in this document is live: the
code exists on the local branch `feature/autopilot` in both repositories and has only run against
a disposable local database with fake Discord and Nitrado.

## What it does, and what it never does

| Action | Who performs it | Unattended possible? |
| --- | --- | --- |
| Daily briefing (private channel) | Autopilot | Yes, if the owner ticks it |
| Control panel message (private channel), edited in place | Autopilot | Yes |
| Re-post the control panel after it was deleted | Autopilot, only with "restore" on | Yes |
| Recurring event from an existing template | Created once through the existing event service (`Events.CreateOwnerEvent`); the event scheduler and publisher own everything after | Only zero-prize templates on the unattended list, and only when the Discord server has one DayZ server |
| Raid-window reminder (events channel, no mentions) | Autopilot | Yes |
| Raid-window settings (base and container damage) | **Staff.** Autopilot shows a checklist and reads the two switches on request | Never |
| Restart after a failure | **Staff**, through the existing Power page. Autopilot shows advice only | Never |

Never unattended, and not implemented as Autopilot actions at all: game power, config or file
writes, raid damage toggles, bans, wipes, money, points, punishments. C.A.S.E. is not touched: no
collection, detector, alert, evidence or enforcement code is called or changed.

## Modes and stops

- **Off** (default): the worker does not load the installation. No reads, no rows, no calls.
- **Observe**: evaluates and shows "what would happen". Each evaluation writes only
  `last_evaluated_at` (and `last_error`). The owner's own changes write more, once each: saving
  the settings or switching the mode writes the settings row, one timeline line and one audit
  line; with a panel posted earlier, the panel row too. If a control panel was posted earlier,
  it is edited once to show Observe and then left alone; the privacy of its channel is asked
  directly before that edit, and a channel that is not confirmed private defers the edit.
  Observe does not look for, retry or re-send anything an earlier acting mode left unfinished.
- **Assisted**: every action becomes a proposal that an admin approves or rejects.
- **Autopilot**: actions the owner marked "run by itself" run; everything else still proposes.
- **Paused** (per installation): blocks new execution at once, including work already claimed
  but not yet sent. Pausing (and switching to Off or Observe) cancels open proposals, queued
  retries and approvals that have not been used yet; after a resume they are offered again and
  need a new approval. Resuming does not replay what was missed. A posted control panel is
  edited once to show Paused and then left alone.
- **Emergency stop** (all installations): env `CHAMPION_AUTOPILOT_STOP=true` or the database row
  set by `PUT /api/admin/autopilot/stop`. It wins over every mode, switch and approval. If the
  row cannot be read the answer is "unknown", which denies.

Deny by default: flag off, missing or invalid policy, invalid timezone, unknown mode, installation
not READY or DEGRADED, service paused for billing (or the billing state unreadable), stop unknown,
privacy unknown, stale policy version — each denies. A billing pause is reported as its own
condition (`SERVICE_PAUSED`), not as a CHAMPIONS fault: the worker is stopped on purpose.

Switching to Assisted or Autopilot requires the mode name as a confirmation word. Switching off is
always allowed.

## How one action runs

`plan → gate → (proposal → approval) → gate → claim → last look → send → outcome`

1. **Plan** from the saved policy and the server's local clock.
2. **Gate** (`autopilot.Authorize`): flag, stop, mode, pause, per-action switch, policy version,
   installation state, and for any post a live privacy check of the channel.
3. **Proposal** (Assisted, or anything not allowed unattended): stored with a fingerprint of the
   exact content, the policy version and an expiry. An approval must name that fingerprint, is
   checked against the approver's current permission, and is consumed once.
4. **Claim**: `INSERT … ON CONFLICT DO NOTHING` on `(installation, business key)`. Two replicas
   cannot both win. Leadership is only an optimisation; the claim is the guarantee.
5. **Last look**: mode, pause, stop and policy version are read again after the claim. An event
   also reads the guild's events again here, so two rules due in the same minute start one
   event and the other is recorded as skipped.
6. **Outcome**, stored separately from the decision: `DONE`; `FAILED` (proven not sent and
   permanent, e.g. 403); `RETRY` (proven not sent and transient, e.g. 429; at most 3 attempts);
   `REVIEW` (no answer). A `REVIEW` effect is looked for at the destination (message footer
   marker, or the event's creator marker) before anything is sent again. The destination is
   the channel written on the effect before the send, not the one the settings name now, and
   the search pages back to the time of the claim (5 pages of 50); a channel too busy to
   search that far leaves the effect under review instead of sending again.
   A retry of an approved action is sent only if the approval still matches the content and
   the settings version; otherwise the retry is cancelled.

Business keys: `briefing:<local date>`, `event:<rule>:<local date>`,
`reminder:<window>:<local date>:<minutes>`, `panel:post:<generation>`.

## Time

All schedules are in the installation's own timezone (`installation_settings.timezone`). A local
time that does not exist (spring forward) runs at the first instant after the gap; a local time that
happens twice (fall back) uses the first one, and the business key (a local date) prevents the
second. Missed windows are not backfilled: a briefing has a 6-hour grace, a reminder 10 minutes,
an event its own start window.

## Privacy

The briefing and the control panel go only to the channel the owner picked, and only when the
strict staff-channel check (`VerifyCaseStaffChannel`) says it is private **at that moment**. A
"no" or "could not check" posts nothing and is shown under "Needs you". There is no fallback
channel. Every send and edit uses empty `AllowedMentions`. Reminders go to the existing Events
route only and never mention anyone.

## Reuse

| Need | Existing piece reused |
| --- | --- |
| Feature switch | `featureflags` (env default + per-installation override) |
| Permissions | `requireCapability` with existing capabilities (`FEATURE_SETTINGS_VIEW/MANAGE`, `EVENTS_MANAGE`, `SERVER_STATUS_VIEW`); no new capability or plan entitlement |
| Health | `buildServerStatus`, feed watch, online counter status, owner-ops down input, delivery snapshot |
| Maintenance | `ServerPanels.Maintenance` (fail-closed) |
| Events | `competitiveevents` templates and validation, `Events.CreateOwnerEvent` |
| Channels | `ChannelRoutes.Resolve` (Events route), `VerifyCaseStaffChannel` |
| Discord errors | `discord.ClassifyDeliveryError` |
| Audit | `admin_audit_log` via the existing recorder |
| Existing automations (`PUT /upgrades`) | Listed read-only with a link; stored separately and never written by Autopilot |

## Storage

Migration `0145_autopilot` (additive, idempotent, pinned in the golden registry):
`autopilot_global`, `autopilot_policies`, `autopilot_proposals`, `autopilot_effects`,
`autopilot_activity`, `autopilot_panels`. Migration `0146_autopilot_effect_destination` adds
`autopilot_effects.destination`. The tables are in the organization-erase list. No
existing table or column is changed. The one cross-reference is that an event created by
Autopilot carries `created_by_discord_user_id = "autopilot:<installation>:<key>"`.

## API

Under `/api/saas/organizations/{org}/installations/{inst}/admin`:

| Route | Capability |
| --- | --- |
| `GET /autopilot` | view (health detail needs `SERVER_STATUS_VIEW`) |
| `PUT /autopilot/policy` `{version, policy}` | manage (+ events manage for event rules and reminders) |
| `POST /autopilot/mode` `{mode, confirm}` | manage |
| `POST /autopilot/pause` | view |
| `POST /autopilot/resume` | manage |
| `POST /autopilot/proposals/{id}/approve` and `/reject` `{fingerprint}` | manage, plus the action's own capability |
| `POST /autopilot/simulate` | view; sends and stores nothing |
| `GET /autopilot/checklist?window=ID&check=1` | view; reads two Nitrado switches, writes nothing |

Platform owner: `GET /api/admin/autopilot`, `PUT /api/admin/autopilot/stop` `{reason, enabled}`.

Discord: one component prefix `autopilot:`. No slash command is added or registered.

A website talking to a bot without these routes gets 404 and shows "not available"; a bot with
the routes and an older website is simply never asked.

## Configuration

```
CHAMPION_AUTOPILOT_ENABLED=false   # availability default; per-installation override in the flags UI
CHAMPION_AUTOPILOT_STOP=false      # emergency stop for every installation
```

## Tests

Unit: `go test ./internal/autopilot` (rules, schedule and DST, gate, evidence, simulation).

Integration (disposable PostgreSQL only):

```
TEST_DATABASE_URL=postgres://…/champion_test ALLOW_INTEGRATION_DB_TESTS=true \
  go test -tags integration -p 1 -count=1 -run TestAutopilot ./internal/app
```

Covered: off by default with zero calls; Observe sends nothing; mode confirmation and
permissions; propose → approve once (wrong fingerprint, double approval, lost permission, changed
settings); two replicas → one send; timeout → review → found, never re-sent; 403 → failed, no
retry; 429 → bounded retries; public or unverifiable channel → nothing posted; pause between claim
and send → cancelled, no replay on resume; emergency stop (database and env); policy versioning;
`PUT /upgrades` and the policy do not affect each other; migration re-run; recurring event once
with zero prizes, conflict and maintenance holds, repeated local hour; shared Discord server
forces approval and cross-installation approval is refused; panel posted once, edited in place,
restored only when deleted and enabled; reminders once, no mentions, no backfill, quiet hours;
advisory checklist; simulation; overview states; a full local day; cost when unused.

Recorded results of the full local day (one server in Autopilot mode, two replicas ticking every
minute for 24 hours, a second customer untouched): 4 send attempts (control panel and briefing in
the private channel, two reminders in the events channel), 8 panel edits, 1 event created, 0
Autopilot rows for the second customer. A tick with every installation off is one indexed query
(about 0.12 ms locally) and reads no health evidence.

### PH16 verification (production hardening)

`go test ./internal/autopilot -run TestPH16`, `go test ./internal/app -run TestPH16` (the source
guard) and, with the integration settings above, `-run TestPH16 ./internal/app`.

Covered in addition: the catalog as the whole action list (restart, game files, raid damage,
bans, wipes, spending and awarding points are not Autopilot actions in any mode) and a guard that
fails on any new call from Autopilot's files to another component, to Nitrado or to Discord; a
fresh installation Off then Observe for seven simulated days across a clock change, stale and
missing readings and a bot restart, with every table written listed; "Next" against what the same
week then does in Autopilot mode; clock jumps; the one panel edit after Observe, Pause, Off and
Resume; proposals, approvals, retries, reviews and claims across mode changes; every stop landing
after the claim on the unattended and the approved path; destinations and privacy; repeated rate
limits; eight simultaneous workers; competing rules across two processes; maintenance
transitions; the announcer's queue; server-local and UTC day labels; unknown restart and economy
readings.

## Known limits

- Health for "next restart" is recomputed without the restart history, so it is often unknown.
- No existing raid-window announcer was found, so there is nothing for reminders to defer to.
- When the private channel is changed, the old control-panel message is left where it is and is
  never edited again. The overview lists it under "Needs you" (`PANEL_STALE`) until a new panel
  is posted; the timeline then keeps one line saying where the old one was left.
- Maintenance, the billing pause and the installation status are read once, at the start of an
  evaluation. One that changes after a claim, inside the same evaluation, does not stop that one
  send; the mode, the pause, the emergency stop, the flag and the settings version are re-read.
- A reminder approved ahead of time names the Events route, not a channel. If the route is
  pointed at another channel before the reminder is due, it follows the route.
- An approval sends at once when the work is due. If the content changed since the proposal was
  shown, the request is accepted and the approval is then cancelled without sending.
- After a switch from Assisted to Autopilot, a proposal nobody answered stays listed until it
  expires, although the work ran by itself. Answering it sends nothing.
- In Observe and Off, an effect left under review is not listed under "Needs you"; it is settled
  (found, or closed) after the next switch to an acting mode.
- `last_evaluated_at` is the evaluation's own clock reading; it moves back if the clock does.
- The briefing's active and new players are stored per UTC day. For a server whose day is not a
  UTC day the two lines say which UTC days they cover; kills, peak and events use the local day.
- An event rule that yields to another event at the last look is skipped for that day (it is not
  tried again later in the same start window).
- Two bot processes creating events for two different rules in the same instant are not
  serialized against each other; within one process they are.
- The existing event announcer does not look at maintenance; Autopilot only decides whether to
  create the event.
- Suggestions (low population, peak-hour event, dominant faction, economy) are opt-in text with a
  threshold, sample size and cooldown. They never act. The economy input is not wired yet, so
  that one reports "not available".
- Real Discord delivery, the real privacy check against a live guild, and the Nitrado switch read
  have only run against fakes.

## Release plan (needs separate approval; nothing here has been done)

Each step is reversible and has a stop condition.

1. **Review and merge the bot branch.** Flag off, stop off. *Stop if* CI differs from the local
   results. *Undo:* revert the merge; the migration is additive and can stay.
2. **Deploy the bot** to the existing main bot. Migrations `0145_autopilot` and
   `0146_autopilot_effect_destination` run on start.
   Expected effect on customers: none (every mode is Off; the worker loads no installation).
   *Check:* `GET /api/admin/autopilot` shows zero active installations. *Stop if* any existing
   feed, counter or panel changes. *Undo:* redeploy the previous build.
3. **Merge and deploy the website.** The Autopilot page shows "not available" for everyone.
   *Undo:* redeploy the previous build.
4. **Pilot on one explicitly chosen installation:** enable the per-installation flag for it only;
   set mode **Observe** for a few days and compare "Next" with reality.
5. **Assisted** on that installation with only the briefing switched on; approve by hand.
6. **Autopilot** mode on that installation for the briefing and panel only; then reminders; then
   one recurring event.
   *Stop at any point:* Pause on the page or panel, mode Off, the per-installation flag, or the
   emergency stop.

### Live actions that each need explicit approval

- Pushing either `feature/autopilot` branch, opening or merging a pull request.
- Deploying the bot (this runs migrations `0145_autopilot` and
  `0146_autopilot_effect_destination` on the shared database).
- Deploying the website.
- Setting `CHAMPION_AUTOPILOT_ENABLED` or any per-installation Autopilot flag in production.
- Changing an installation's mode away from Off (the first real Discord message follows from
  this).
- Using or clearing the production emergency stop.
