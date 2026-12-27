# Official channels (channel modules)

18 channel types in three Discord categories, each with a panel that works. They are switched on
per installation, from the website (Discord › Channels › Factions, Recruitment, Economy). Nothing is
switched on for an existing customer by an update; the one-click setup of a new server switches on
every type its plan includes.

Code: `internal/channelmodules` (the registry), `internal/app/channel_modules_*.go` (setup, panels,
buttons), `internal/app/saas_api_channel_modules.go` (dashboard API).

## The registry

`internal/channelmodules/registry.go` is the only list of types, categories, official names, name
aliases, scopes and panel versions. Setup, repair, the dashboard and the panel worker all read it.
A channel's destination is an ordinary row of `installation_channel_routes`. Two types reuse a route
that existed before: `faction_recruitment` is `FACTION_RECRUITMENT` and `bounties` is `BOUNTY`.

Matching is by stored channel ID first. A name is only used to find a channel nothing is stored for:
decoration, case and separators are ignored. One match is adopted. More than one is never guessed:
the result is `NEEDS_CHOICE` with the candidates, and the owner picks one.

| Type | What works there | Where the data comes from |
| --- | --- | --- |
| faction_registration | Register (name, tag, description, recruiting), invite players, my faction, staff review | Faction Hub; new `faction_registration_requests` when staff approve first |
| faction_rosters | Leader, officers, members, who is online; one faction in full | Faction Hub, player connections seen in the last 15 minutes |
| reigning_faction | First place in the ranking, since when, active wars, territories | Faction statistics engine |
| faction_rankings | Top 10, change since yesterday, every metric, faction profiles | Faction statistics engine, new `faction_rank_days` |
| war_declarations | Declare, accept, decline, end; staff can cancel; history | Faction wars |
| territory_control | Holders; a leader's claim that staff approve; staff can set a holder; history | Territory tables, new `territory_claims` |
| raid_reports | A player's report that staff confirm; outcome; proof link for staff only | New `raid_reports` |
| faction_history | Founded, joined, left, leader changes, wars, territory, raids, disbanded, new first place | Existing events, new `faction_milestones` |
| faction_recruitment | Factions that take members, applying, leader review | Faction Hub applications |
| looking_for_faction | A player's own post (30 days), edit, remove; leaders can invite | New `faction_seekers`, `hub_faction_invites` |
| free_agents | The same, opt-in only | As above |
| economy_guide | How points are earned and spent, from the settings in force | Settings |
| bank | Private bank: card, wallet, bank, transfers, rewards, history (`docs/BANKING.md`) | Points ledger, new `bank_accounts`, `bank_movements` |
| daily_rewards | Claim, streak, history | The existing daily reward |
| money_transfers | Send points, confirm, history | Points ledger, new `point_transfers` |
| bounties | Active bounties, place one, my bounties | Bounties, new `bounty_funding` |
| rich_list | Top net worth (wallet and bank), my place, hide me | Points ledger, new `rich_list_optouts` |
| economy_commands | The points commands this server really has | Command list and settings |

Limits worth knowing:

- **Territory and raids are manual.** The game log does not say who holds a place or that a raid
  happened. Panels say so. (Territory by PvP is the older, separate setting; while it is on,
  leaders cannot claim.) A map without a territory list (Nasdara) says so and shows no claim or
  holder button. A report with something that looks like coordinates is refused.
- **There is one account per player**, shared by every DayZ server of a Discord server: a wallet to
  spend from and a bank to save in.
- **Requests stay answerable.** Registrations and claims already waiting keep their review button when
  the owner turns approval off, until staff have answered them.
- **Invitations run out after 14 days.** After that they no longer count towards the 25 open ones and
  the player can be invited again.
- **Daily rewards are also paid automatically.** The button pays the same reward at once under the
  same ledger reference, so a day is paid once whichever comes first.
- **Rankings are all-time**, as on the website.
- **A faction logo** is uploaded on the website; the panel links there.
- A verified gamertag is only as strong as the link check. Someone who linked another person's
  gamertag could spend that player's points. The daily transfer limit bounds it; bounties have
  their own limits and are not counted in it.

## Setup and repair

The one-click setup makes the standard channels first, the killfeed among them, and the official ones
after that. Panels are written once the lock is free. Setup, repair and changes go on for up to 45
seconds even when the website has stopped waiting; the website waits 50.

Both run `runModuleLayout` under one lock per Discord server (`WithLayoutLock`, a PostgreSQL
advisory lock, also taken by the standard layout). A second run at the same time gets "busy".

For each switched-on type: keep the stored channel if it exists; else adopt a single clear match;
else create it under the category (existing category used when there is one). Missing bot access is
added for the bot only. Nothing is deleted, renamed or moved, no other overwrite is touched, and
no message by a person is touched. Repairing one type looks at that type only. Every type reports
its own outcome, so a partial failure is visible.

New channels are read-only for members: they read the panel and press its buttons. The category's
permissions are copied without anything that lets a role or a member write or open threads.

## Panels

One worker (`moduleBoards`, a singleton across processes) keeps every panel. It rebuilds them every
5 minutes and within about 3 seconds of a change made through Champion, and only sends a Discord
edit when the content differs. Message IDs are stored in `guild_route_panels`, so a restart posts
nothing new. Panels are written in turns, one at a time: a setup or a refresh from the dashboard is
next in line and never waits for every server's panels. A panel message someone deleted is posted again by a repair or a refresh at once, and
by the worker within its regular check. A channel Discord refuses is retried every 10 minutes and
does not hold up the others.

`PanelVersion` in the registry marks a panel's design. After raising it the dashboard shows older
panels as outdated until they are written again.

## Buttons

Custom IDs read `champion:mod:<o|p|u>:<action>:<serverID>[:argument…]` and are only a hint. For every
press `moduleGate` looks up the Discord server the press came from, checks that the named DayZ
server belongs to it, that the type is on and in the plan, and that the person is not suspended.
The action then checks its own permission against stored data. Buttons keep working after a restart:
no state is kept in memory. Confirmations expire after 15 minutes.

When the answer to a payment is lost, the same request is looked up before the player is told anything.
The player reads the receipt, or that nothing was moved, or that Champion can't tell yet. The last two
keep the same button, so pressing it again can't pay twice. A bounty found that way is announced once;
if the bot restarts between the lost answer and the look-up, it is active but not announced.

Money: a transfer is one transaction with both balances locked in ID order, a unique key per
confirmation, and limits re-read inside it. A bounty takes the points when it is placed, pays once
(row lock and status), cannot be collected by who paid for it, and is paid back once if it expires.

## API

All under `/api/saas/organizations/{org}/installations/{installation}/channels/modules`; reading
needs membership, changing needs OWNER or ADMIN.

`GET /` · `POST /setup {types}` · `POST /repair {types?}` · `PUT /settings {factions?, economy?}` ·
`PUT /{type} {enabled?, channelId?}` · `POST /{type}/refresh` · `GET /{type}/preview`

Statuses: `OPERATIONAL` (confirmed in Discord since the bot started), `CONNECTED` (there, not yet
confirmed), `MISSING_CHANNEL`, `MISSING_PERMISSIONS`, `PANEL_MISSING`, `FEATURE_DISABLED`,
`SUBSCRIPTION_RESTRICTED`, `CONFIGURATION_REQUIRED`, `UNKNOWN` (Discord did not answer).

## Rolling back

Migrations 0153–0156 only add tables; an older bot ignores them. Its panels then stand still and
their buttons answer nothing. Points already sent stay sent. Bounties players paid for stay active
and can still be collected, but an older bot does not pay an expired one back; the newer one does as
soon as it runs again. An older bot's own layout repair does not know the new route keys and may
unmap them; setup then finds the channels again by name.

## Adding a type

Add it to the registry, a panel builder in `modulePanelBuilders`, its actions, and (if it has a plan
gate) its route key in `entitlements.RouteFeature`. `TestModuleSetupCreatesEverythingOncePostgres`
and the preview test then cover it.
