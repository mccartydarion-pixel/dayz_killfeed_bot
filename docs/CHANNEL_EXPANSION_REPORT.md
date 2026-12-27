# Official channel expansion: implementation report

2026-12-27. Local branches `feature/channel-expansion` (bot and website). Not pushed, merged or
deployed.

## What existed already and is reused

Channel routes and their resolver, the one-click layout with its lock, the panel poster that stores
message IDs and skips unchanged content, the Faction Hub (factions, members, applications), faction
statistics and wars, territory tables, the points ledger, daily rewards, bounties, plan gates, and
the website's Discord > Channels page. There is still one points balance and one ranking engine.

## What is new

- 18 channel types in one registry; setup, repair, dashboard and panels all read it.
- Setup and repair that keep stored channels, adopt one clear match, ask when several match, create
  what is missing, and report each channel separately.
- Panels and buttons for all 18.
- Registration with optional staff approval; manual territory claims; raid reports with staff review;
  faction history; looking-for-faction and free-agent posts; invitations.
- Player transfers with limits; player-paid bounties that are paid back when they expire; a rich list
  players can leave.
- Website: Factions, Recruitment and Economy sections under Discord > Channels, with status, setup,
  repair, channel choice, panel refresh, preview and settings.

## Files

Bot: `internal/channelmodules/`, `internal/app/channel_modules_*.go`,
`internal/app/saas_api_channel_modules.go`, three new repositories
(`channel_modules`, `faction_channels`, `economy_channels`), two migration files, and small edits to
the layout, route, faction, bounty, economy, plan and panel code.
Website: `lib/saas/officialChannels*.ts`, `components/client/server/OfficialChannels.*`,
`components/saas/DiscordMarkdown.tsx` (moved out of the embed studio, unchanged), and the page,
navigation and message edits.

## Database

Migrations 0153-0156 add tables only: which channels are on, faction settings, registration requests,
milestones, daily rank snapshots, territory claims, raid reports, seeker posts, invitations, transfer
and bounty limits, transfers, bounty funding and rich-list opt-outs. A test upgrades a database from
before them and confirms every existing table keeps its columns, indexes, constraints and storage.

## Defects found by the new tests, and fixed

- Repair did not post a deleted panel again when its content had not changed.
- The recruitment panel left out invite-only factions.
- Players without a linked gamertag were not told to link it.
- A database failure would have told a linked player to link their gamertag.

## Test results

Run on 2026-12-27 on the development PC (PostgreSQL 18; CI uses 16).

| Suite | Result |
| --- | --- |
| Bot, app with database | 1,118 passed: 1,109 at first, 9 on a rerun (see below) |
| Bot, all other packages with database | passed after one test was corrected (see below) |
| Bot, app unit tests | passed |
| Website tests | 1,298 passed |
| Website types, lint, build | clean |
| Website accessibility | 126 page views, no new serious problem |
| Website sections clicked through on made-up data | setup, repair, choose, preview, settings, turn off: worked, no console errors |

- **Nine tests failed first, then passed when run alone.** They ran while a website build and two other
  suites used the same PC, and the ones read reported timeouts or internal errors under that load. They
  are shop, history and event tests; none is about the new channels. CI should confirm them.
- **One migration test had to be corrected.** It compared the whole schema and so failed on any new
  table. It now compares every table that existed before the upgrade, which is the thing it is for.
- **Five tests were skipped**: they need the website and the bot running together.

The 18 channels have 15 tests with a database: setup, repair, adoption, choice, two runs at once,
restart, plan limits, two servers sharing one Discord server, preview, settings, and every flow
listed in the checklist.

Not run, by the owner's earlier decision: the burst, 100-server and rollback-rehearsal items. They
stay deferred and are not reported as passed.

## Limits

- **Nothing has run against real Discord.** Permissions, category order and the look of the panels
  there are unconfirmed.
- **There is no hosted staging environment.** Staging validation is therefore not done.
- Territory and raids are manual: the game log does not show who holds a place or that a raid
  happened.
- Rankings are all-time. (The bank got deposits and withdrawals afterwards: `docs/BANKING.md`.)
- Anyone who links another person's gamertag could spend that player's points. This risk comes with
  transfers. A daily transfer limit reduces it; bounties are not counted in that limit. Transfers and
  bounties start with no upper limit until the owner sets one.
- The economy channels are not in the Survivor plan while plan limits are enforced.
- A faction war changed outside these panels shows up within 5 minutes, not at once.

## Performance

One worker, not one per channel. It rebuilds panels every 5 minutes and shortly after a change, and
edits Discord only when content differs. Nothing runs in the kill path. A channel Discord refuses
waits 10 minutes and does not hold up others. One small query was added to an existing 45-second
job. Production load was not measured.

## Rolling back

Redeploy the previous version; the new tables can stay. The new panels then stop updating and their
buttons stop answering. An older bot does not pay back an expired player-paid bounty until the new
version runs again. An older bot's own layout repair may drop the new channels' mappings and could
list those channels for cleanup; cleanup still needs a person to confirm it, and running setup on the
new version finds them again by name. The website can go back on its own.

## Production readiness

Ready for the owner's review, not yet proven in real use. Existing customers see no change until an
owner switches a channel on. One exception by design: the one-click setup of a **new** server creates
every one of these channels its plan includes.

Suggested order after approval: bot first, then website; switch on one channel on VENDETTA, look at
it, then the rest of that section. Set the transfer and bounty limits before switching on
Money transfers or Bounties.
