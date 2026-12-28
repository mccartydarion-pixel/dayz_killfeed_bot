# Information panels

Panels an owner writes for their own Discord server: one message in one channel, edited in place.
Champion supplies no text for them, so it never states a rule, a schedule, a player limit or a
booster benefit the owner did not write. Nothing is posted until an owner writes a panel, chooses a
channel and switches it on.

Code: `internal/infopanels` (kinds, limits, message), `internal/app/info_panels.go` (API, worker),
`internal/repository/info_panels_repository.go`, migration `0163_info_panels`.

## Kinds

`welcome`, `verification`, `how_to_join`, `server_boosters`, `server_rules`, `faction_rules`,
`raid_rules`, `building_rules`, `server_map`, `server_details`, `restart_schedule`, `bot_commands`.

Linking and server status are not kinds: they have live panels of their own (the `LINK_GAMERTAG` and
`SERVER_STATUS` routes). `verification` only carries text; it does not verify anyone.

While [member onboarding](MEMBER_ONBOARDING.md) is on, `welcome`, `server_rules` and `verification` get one
extra button under the owner's own.

## Content

`title` (needed), `body`, `fields` (`name`, `value`, `inline`), `color`, `imageUrl` (https), `footer`,
`buttons`. The footer always ends with "Powered by CHAMPIONS®". Discord's limits are checked on save.

| Button `kind` | What it does |
| --- | --- |
| `url` | Opens an https address (`url`) |
| `channel` | Opens a channel of the same Discord server (`channelId`) |
| `link_account` | The existing account linking |
| `support` | The existing support ticket |
| `my_stats`, `search_player` | The existing stats replies |
| `my_balance` | The existing balance reply |

The action buttons reuse handlers the bot registers at start, so they work after a restart. Each
answers only the member who pressed it.

## The message

`discord.RoutePanels` keeps it, under the key `INFO:<kind>:<installation id>` in
`guild_route_panels`: one message per panel, no second one after a restart, put back when somebody
deletes it (within about ten minutes), and a channel Discord refuses is retried on a slower rhythm.
A save is posted at once. Switching a panel off removes its message and keeps its text. Changing the
channel posts in the new one and removes the old message.

## API

Under `/api/saas/organizations/{organizationID}/installations/{installationID}/channels/info-panels`.
Reading and previewing need membership of the organization, saving needs OWNER or ADMIN.

| Request | What it does |
| --- | --- |
| `GET` | Every kind: `key`, `label`, `enabled`, `channelId`, `content`, `status`, `messageId` |
| `PUT /{key}` | Changes what the body names: `enabled`, `channelId`, `content`. Answers like `GET` |
| `POST /{key}/preview` | The message the content in the body would make. Sends nothing |

`status` is `OFF`, `LIVE`, or `NOT_POSTED` (switched on, but the message is not up: usually a missing
permission).

A save is refused when the channel is not the server's own, is not a text channel, is used by another
Champion feed or panel, or lacks a permission Champion needs.

## Server status board

The `SERVER_STATUS` board also shows the player limit (once the host has reported it) and the map (when
the owner has set it). While the server is down it shows no player count: the last one is from before
it stopped. When a server counts as down is in [SERVER_DOWN_ALERT.md](SERVER_DOWN_ALERT.md).
