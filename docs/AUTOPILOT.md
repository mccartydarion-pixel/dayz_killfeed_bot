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
5. **Last look** (`autopilotRecheck`), after the claim and immediately before the one outside
   call. Read again at that moment: the installation's own row (status, Discord server, DayZ
   server), mode, pause, emergency stop, feature flag, settings version, billing pause,
   maintenance (public actions), the approval row, the destination (it must still be the chosen
   private channel, and Discord is asked again whether it is private) and, for an approved
   action, whether the approver may still approve. Anything that cannot be read denies.
   - A stop cancels: pause, emergency stop, flag, mode, a settings change, a changed
     destination or installation, a withdrawn approval → `CANCELLED`, never replayed.
   - A condition that only holds work back puts the effect back to waiting, exactly as if it
     had been seen before the claim: maintenance on or unreadable, billing pause on or
     unreadable, installation not active, channel not private or unverifiable, approver not
     allowed or unverifiable. The first claim is released (no row is left), one `BLOCKED` line
     says why, an approval is not consumed, and the effect runs once if the condition ends
     inside the effect's own time.
   - An event is started under a per-Discord-server lock (`WithEventLock`, an advisory
     transaction lock with a 10 s wait). Under it the guild's events are read again, the
     switches are read again from the database, and the claim is confirmed. Two rules due at
     the same instant on two bot processes start one event; the other is `SKIPPED`. Only
     database work happens under the lock; no Discord call is made inside any transaction.
   **Fencing.** A claim carries its attempt number. The destination write that directly
   precedes a send, and every outcome write, name that number. A process that stalled past its
   lease and was replaced matches nothing, sends nothing and records nothing.
   **A request in flight.** A request is bound to its evaluation's deadline (60 s), well inside
   the claim's lease (3 min), and a claim is timed from the moment it is made, not from the
   start of the tick. When a lease has run out, no request made under it is still on its way.
   A request cut off without an answer is `REVIEW` (unknown), never "cancelled"; a stop that
   lands while a request is in flight does not change that. An effect under review is not
   declared "not sent" until the sender's evaluation time has passed.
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

### PH16 phase 2 (concurrency gaps, fakes only)

`-run TestAP2 ./internal/app` with the integration settings above, and `go test ./internal/app
-run TestAP2AnnouncerAsks` (source guard). With `AP_DECISIONS_CSV=<file>` the run appends one row
per decision (installation, time, mode, gate state, claim, expected, actual, writes, effects,
denial reason, uncertainty); with `AP_EVIDENCE_DIR=<folder>` it writes the permitted-writes list.

Covered: every condition changing after the claim on four paths (briefing and reminder, by
itself and approved; event) and immediately before the request; a stop during a request in
flight; approvals given ahead when the approver loses the permission; the real approver check
against the approval endpoint; the announcer's question; two workers on one database (two rules
in one window with the second worker placed between the first one's read and write, six workers
at once, a crashed worker and its replacement, a stalled worker waking after it was replaced, a
request cut off at the end of its evaluation, the claim's own time); no transaction open during
any Discord call; a decision matrix (stale approvals and content, route changes, lost
permissions, proposals across mode changes, schedule boundaries, UTC against local days, unknown
and stale readings); a stale private panel in every mode; Off and seven Observe days followed by
the wall clock set back and forward, with every table watched; the one panel edit revalidated.

### Phase 2.1 (two workers together, downstream cards; fakes only)

`-run TestS9 ./internal/app` with the integration settings above, and `go test ./internal/app -run
TestS9ResultsCardAsks` (source guard). The decision log and the evidence folder work as for `TestAP2`.

Covered: the start card and the results card of an event Autopilot created, through the real
announcer and the real completion publisher over an in-process Discord, on two workers, under
every stop (held, then posted once); Off and seven Observe days with two workers ticking in the
same instant, the announcer and the completion recovery running, one worker down and replaced,
both replaced, and the wall clock set back and forward, with every table watched; the one panel
edit after a switch to Observe with two workers (after the switch's own edit: none; when the
switch's edit never happened and both reach the edit in the same instant: one each at most, the
same content into the same message); a panel edit with no answer (not recorded as made, made
again once); a worker frozen past its lease on the event path; an event write with no answer
(unknown, then looked for); the owner's mode change, pause or settings save served by the other
worker between a claim and its request.

Authority one bot process keeps in memory while another changes it
(`TestS9ReminderGoesWhereTheEventsRoutePointsNow`, `TestS9FlagSwitchedOffThroughTheOtherWorkerIsSeenAtTheLastLook`):
each worker has its own route cache and its own feature-flag snapshot over one store. Autopilot reads
the Events route from the store, and the last look, the panel edit and the event-card gate reload the
flag snapshot first; flags that cannot be read stop the effect.

## Known limits

- The control panel's edit in place is not claimed. Two bot processes that reach the same edit in
  the same instant may each make it: the same content into the same private message, never a new
  message. An edit that got no answer is not recorded as made and is made again.

- Health for "next restart" is recomputed without the restart history, so it is often unknown.
- No existing raid-window announcer was found, so there is nothing for reminders to defer to.
- When the private channel is changed, the old control-panel message is left where it is and is
  never edited again. The overview lists it under "Needs you" (`PANEL_STALE`) until a new panel
  is posted; the timeline then keeps one line saying where the old one was left.
- The approver re-check reads the same sources as the two approval paths (organization owner,
  mapped Discord roles, Discord administrator through a role). A Discord server owner who is
  not the organization's owner and holds no administrator role reads as "not allowed". Roles
  are cached for 15 s. While the approver cannot be verified the approval is kept, not consumed,
  and nothing is sent.
- The control panel's one edit in Observe or Paused is held while the installation is not
  active, the service is paused for billing, or the emergency stop is on.
- Clocks: the lease margin (3 min lease, 60 s evaluation) assumes bot processes whose clocks
  differ by less than about two minutes.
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
- The event-start lock is taken by Autopilot only. An event a staff member creates by hand in
  the same instant is not serialized against it (the conflict read still sees it a moment later).
- The event announcer asks Autopilot before it posts the card of an event Autopilot created
  (`autopilotAnnouncementAllowed`): emergency stop, flag, mode, pause, installation status,
  billing pause and maintenance are read at that moment. A held card stays queued and is posted
  when Autopilot may act again; it is not dropped. Cards of events staff created are never held
  here. A change of the rule's own "announce" switch after the event exists is not re-read.
- The results card of an event Autopilot created asks the same question
  (`autopilotResultsCardAllowed`, attached to the completion publisher with `SetEventGate`), on
  the scheduler's direct path and on its recovery path, directly before the send. A held results
  card stays pending and is posted once when Autopilot may act again; while the installation
  stays Off or in Observe it is not posted. The event itself, its scoring and its finalization
  belong to the event scheduler and are not held. Results of events staff created are never held.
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
