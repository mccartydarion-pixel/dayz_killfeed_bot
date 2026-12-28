# Rank roles

A linked player holds the Discord role of their Ranked tier: Rookie, Bronze, Silver, Gold, Platinum,
Diamond or Master. Unranked has no role. The ranked engine (`internal/ranked`, `ranked_awards`,
`ranked_seasons`) decides the tier; this feature reads it and never writes it.

Off by default twice: the feature flag `rank_roles` per installation, and the switch in the dashboard
(Seasons & events › Events › Rank roles) per Discord server.

## How a change reaches Discord

1. RP is awarded, a season starts or is reset, a link is completed or ended, the onboarding member role
   is given or taken, or a member rejoins. After the commit, the code that did it wakes the worker.
2. The worker (`rank_roles`, one leader process, `internal/app/rank_roles.go`) waits 2 seconds so that
   several kills become one pass, reads every linked member's tier in one query, and compares it with
   what was last put right (`rank_role_members`).
3. Only for members that differ it reads the member from Discord, adds the new role, then removes the
   earlier one. No other role is ever part of a request.
4. When a tier changed, the server ranks panel and the leaderboard are refreshed, at most once a minute.

Events only make it fast. Once a minute the same comparison runs in the database, so a restart, a missed
event or a kill recorded by another process is caught. Once an hour Discord's member list is compared, to
find roles changed by hand. If that list can't be read (no Server Members intent), each member is looked
at once a day instead.

## Rules

- One rank role per member. A Discord server with several DayZ servers uses the ranks of one of them; the
  dashboard refuses a second one while the first is on.
- RP never falls within a season, so a demotion happens when a season is reset or its thresholds change.
- While member onboarding is on, nobody gets a rank role before they hold its member role, and it is taken
  again when that role is.
- The member role, the linked role, roles with staff permissions, managed roles (boosters, bots), Champion
  staff roles, faction roles and supporter tier roles can't be rank roles.
- Unlinking removes the rank role. Members who never linked and hold one by hand are counted, not touched.
- Switching off, by the dashboard or the flag, removes nobody's role.

## When something fails

| What | What happens |
| --- | --- |
| Discord is down | The tier stays right in the database; retry after 1, 3, then every 10 minutes. Three failures in a row end the pass. |
| Role deleted, above Champion's role, or with staff permissions | The reason is shown in the dashboard. Checked again every 10 minutes from the role list, or at once after Save or Resync. |
| Adding worked, removing didn't | The player holds both until the retry removes the earlier one. |
| Not in the Discord server | Looked at every 6 hours, and at once when they rejoin. |

## Roles, colours and icons

*Create missing roles* makes them without any permission, not mentionable and not shown separately, at the
bottom of the role list. A role that already has the rank's name is reported, not duplicated. *Apply colours
and icons* changes only those two things.

Default icons are the rank emblems in `internal/playercard/assets/ranks`, with the soft outer glow taken away, at
128 × 128 px and 12 to 17 KB (Discord's limit is 256 KB). Default colours are the emblems' glow colours.
Discord accepts role icons only from boost level 2 (`ROLE_ICONS`); below it the colours still apply.
Discord shows the colour and icon of a member's highest role that has one.

## Storage

Migration `0166_rank_roles`: `rank_role_settings`, `rank_role_tiers`, `rank_role_members`. New tables only.
To roll back, switch the flag off; the tables can stay.

## API

Under the admin base of an installation. Reading needs `EVENTS_VIEW`, the rest `EVENTS_MANAGE`.

| Route | |
| --- | --- |
| `GET /ranked/roles` | Settings, roles to choose from, counts and errors |
| `PUT /ranked/roles` | Switch, and role, colour and icon of each rank |
| `GET /ranked/roles/preview` | What would change for whom; changes nothing |
| `POST /ranked/roles/publish` | `create` missing roles, `look` for colours and icons |
| `PUT /ranked/roles/icon` | Upload an icon (PNG or JPEG, 64 to 2048 px) |
| `POST /ranked/roles/resync` | Look at everybody again now |

Changes are in the audit log as `RANK_ROLES_SAVE`, `_PUBLISH`, `_ICON` and `_RESYNC`.

## Trying it

`internal/app/rank_roles_integration_test.go` runs the whole path against PostgreSQL and a fake Discord.
On a real server: turn the flag on, create the roles, apply colours and icons, press *Preview changes*, then
switch on.
