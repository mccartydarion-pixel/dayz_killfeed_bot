# Player support tickets

A player opens a ticket about something other than an order, on the website, with `/ticket`
in Discord or with the button in the Discord server's support channel.
The player and staff then answer each other from the website or from a private Discord channel. Both read and write the same
records.

The owner approved this design on 2026-12-27, without evidence images, and added `/ticket` and the support channel the same day. It is **off for every server**
until its `supportTickets` switch is turned on (`PUT .../admin/upgrades`, `docs/FEATURE_UPGRADES.md`).
Turning it off stops new tickets; open conversations can still be finished.

## One ticket store

General tickets are rows of the Shop's `shop_order_tickets` table. Order tickets keep their routes,
channels and rules (`docs/SHOP_ORDER_CONFIRMATION.md`); the Shop's functions read `kind = 'ORDER'` only.

Migration `0159_support_tickets` is additive and forward-only. `0158` is used on the unmerged branch
`case/evidence-coverage-readers`. Migration `0160_support_panels` adds one table.

| Object | Change |
| --- | --- |
| `shop_order_tickets` | `kind` (`ORDER` by default, or `GENERAL`), `category`, `subject`, `client_key`, `last_message_at`, `last_staff_message_at`, and the channel's retry and removal times. `purchase_id` is empty for `GENERAL` and still required for `ORDER`. `reason` holds the first message |
| `support_ticket_messages` | New: every reply, who wrote it, and whether it was posted in Discord. Messages are never edited |
| `shop_ticket_discord_setup` | `support_category_id` |
| `support_panels` | New: the support channel and message of each Discord server, and when to look at them next |

General tickets use the statuses `WAITING_STAFF`, `WAITING_PLAYER` and `CLOSED`. Order tickets keep
`OPEN` and `RESOLVED`.

### Rolling the bot back

The migrations stay. The previous bot keeps creating, answering and resolving order tickets, because it
looks for `OPEN` and `RESOLVED`. One thing breaks: on a server that already has general tickets, its
`GET .../shop/admin/tickets` **without a `status` filter** fails. With a filter it works. A support channel stays in Discord, and its button does nothing.

## Routes

Errors are `{"error": {"code", "message"}}`, as everywhere in `/api/saas`. Times are RFC 3339.

### Player

Base: `/api/saas/player/servers/{installationID}/support/tickets`. Each route needs service
authentication, the acting user, a verified link in that Discord server, and activity on that game
server.

| Method and path | Body or query | Result |
| --- | --- | --- |
| `GET /` (the base) | `before`, `limit` (25, at most 100) | `200 {enabled, items: [ticket], nextBefore}`, newest first, both kinds |
| `POST /` (the base) | `{category, subject, message, clientKey}` | `201 {ticket}`; `200` with the same ticket for a repeated `clientKey` |
| `GET /{ticketID}` | `after`, `limit` (50, at most 100) | `200 {ticket, messages: [message], nextAfter}`, oldest first |
| `POST /{ticketID}/messages` | `{message, clientKey}` | `201 {ticket, message}`; `200` for a repeated `clientKey` |
| `POST /{ticketID}/close` | none | `200 {ticket}` |

The base has no trailing slash. `clientKey` is made by the website for each submit: 8 to 64 letters,
digits, or `. _ : -`.

`category` is `ACCOUNT`, `POINTS`, `GAMEPLAY`, `REPORT_PLAYER`, `BUG` or `OTHER`. `subject` is 4 to 100
characters, the first `message` 1 to 1000, a reply 1 to 1500.

```json
{
  "ticket": {
    "id": 12, "kind": "GENERAL", "purchaseId": null, "category": "BUG", "subject": "Door stuck",
    "status": "WAITING_PLAYER", "openingMessage": "It will not open", "resolution": null,
    "openedAt": "2026-12-27T10:00:00Z", "lastMessageAt": "2026-12-27T10:05:00Z",
    "lastStaffMessageAt": "2026-12-27T10:05:00Z", "closedAt": null, "canReply": true, "canClose": true
  },
  "messages": [
    {"id": 40, "author": "STAFF", "via": "DISCORD", "message": "Which door?", "createdAt": "2026-12-27T10:05:00Z"}
  ],
  "nextAfter": null
}
```

- `openingMessage` is the start of the conversation; `messages` holds only what came after it.
- `author` is `PLAYER`, `STAFF` or `SYSTEM` (the ticket was closed). The player never gets a staff
  member's name or id.
- An order ticket has `kind: "ORDER"`, a `purchaseId`, no category or subject, status `OPEN` or
  `RESOLVED`, a `resolution` once resolved, and `canReply` and `canClose` false. Its Discord
  conversation is not stored, so `messages` is empty.

### Staff

Base: `/api/saas/organizations/{organizationID}/installations/{installationID}/support/admin/tickets`,
with the same gate as the Shop's admin routes: an organization OWNER or ADMIN, or a staff Administrator
of the installation. General tickets only.

The routes and shapes are the player's, except:

- There is no route to open a ticket.
- The list takes `status=WAITING_STAFF|WAITING_PLAYER|CLOSED`.
- A ticket also has `playerId`, `playerName`, `openedByDiscordId` and `discordChannelId`; a message also
  has `authorDiscordId`.

### Error codes

| Code | HTTP | When |
| --- | --- | --- |
| `SUPPORT_TICKETS_OFF` | 409 | Opening while the switch is off |
| `SUPPORT_TICKET_NOT_FOUND` | 404 | No such ticket for this caller |
| `SUPPORT_TICKET_CLOSED` | 409 | Answering or closing a closed ticket |
| `SUPPORT_ORDER_TICKET` | 409 | Answering or closing an order ticket here |
| `SUPPORT_TOO_MANY_OPEN` | 409 | 2 tickets are already open |
| `SUPPORT_DAILY_LIMIT` | 429 | 3 tickets in 24 hours |
| `SUPPORT_MESSAGE_LIMIT` | 429 | More than 5 player messages in a minute or 60 in 24 hours |
| `SUPPORT_TICKET_FULL` | 409 | 200 messages on the ticket |
| `SUPPORT_SUSPENDED` | 409 | The installation is suspended |
| `SUPPORT_FORBIDDEN` | 403 | A staff route without staff rights |
| `INVALID_REQUEST` | 400 | A field is missing, too long or unknown |
| `PLAYER_IDENTITY_REQUIRED` | 409 | No verified link in this Discord server |
| `RATE_LIMITED` | 429 | More than 30 writes in a minute by one user |

## Who can see a ticket

- **A player** sees a ticket only when both their player and their Discord account are the ones that
  opened it. A gamertag linked to a new account does not open the old account's tickets.
- **Staff in Discord** are the Staff role, the Owner role and the Discord server owner.
- **Staff on the website** pass the gate above.
- A player without a verified link cannot open a ticket, because ownership cannot be proved.

The feature is not tied to a paid plan.

## Limits

2 open tickets and 3 new ones per 24 hours for each player and server; 5 player messages a minute and
60 per 24 hours; 200 messages per ticket. They are counted in the database under a lock per player, so
concurrent requests, a restart or a second bot instance do not get past them. Staff messages count only
towards the 200.

## Opening a ticket in Discord

`/ticket` has no options and every answer is private to the player. The **Open support** button of the
support channel starts the same steps with the same checks.

1. When more than one game server of that Discord takes tickets, a menu asks which one. It lists only
   servers the player has played on, most recent first, at most 25. With one server there is no menu.
2. Topic buttons: Account, Points, Gameplay, Report a player, Bug, Something else. For a Shop order the
   message points to **Issue with order** on that order's own message.
3. A form with the subject and the message.
4. The answer has the ticket's number and its website page (`/dashboard/player/support/{id}`). The
   private channel follows within about a minute and pings the player.

It has no rules of its own. The servers come from the website's own list
(`PlayerServerRepository.ListForDiscordUser`: verified link, seen on that server), and the form goes
through the same `support.Service.Open`, so the switch, the text lengths, the limits and suspension
apply as on the website, counted together with it. Everything is checked again when the form is
submitted. The interaction id is the client key, so a repeated submit is one ticket. `opened_via` is
`DISCORD`.

| Situation | Answer |
| --- | --- |
| Tickets are off on every server of that Discord | Support tickets are off on this Discord server |
| No verified link | How to link with `/link` |
| Linked, but not seen on a server that takes tickets | A ticket needs a server you have played on |
| A limit or a suspended server | The reason |

The command is global, so it is listed in every Discord server, also where tickets are off.

## The support channel

A Discord server where at least one game server takes tickets has one public channel, **#support**, in
the **Support tickets** category. Players can read it and not write in it. It holds one message that says
what tickets are for, that only the player and staff read them, that `/link` comes first and that an
order has its own button. Under it is **Open support**.

- **When it appears**: when an owner saves the switch, or within about a minute. Where tickets are off
  nothing is created, so a deploy adds no channels.
- **One per Discord server**, also with several game servers. What was created is stored at once. If the
  bot stops before that, it finds its own channel and message again. Two running bots take turns through
  a database lock.
- **Only the bot's own**: a category or channel with the same name that the bot did not create is not
  used or changed. The bot recognises its own by its member permission entry.
- **Deleted channel or message**: it comes back after the next save, or within 15 minutes.
- **Tickets off on every game server**: the channel stays, the message says support is closed and the
  button is disabled. If the channel is deleted while tickets are off, it stays deleted.
- **Discord refuses** (a missing permission, a full category): the owner's save still succeeds. The bot
  logs `panel_failed` and tries again after 1, 2, 4 minutes and so on, up to an hour apart, and once a
  day after 12 attempts. Saving the switches tries again at once.

## Discord sync

**Every message is stored first**, then a worker posts it in the ticket's channel, in order. It runs
when something is written and every minute. A failed post is retried after 1, 2, 4 minutes and so on, up
to an hour apart, 12 attempts in all. After that the message is only on the website. A crash between
posting and recording can post a message twice in Discord; the record stays single.

**Staff and players answer with the Reply button**, which opens a form. Typing in the channel is off,
because the bot does not ask Discord for message content and typed text could not reach the website. A
server administrator can still type; that text is not stored. Reading typed text would need the Message
Content permission in Discord's Developer Portal. Asking for it while it is off makes Discord refuse the
bot's connection, which stops the killfeed.

**Close ticket** asks for confirmation. A closed ticket cannot be reopened.

**Channels** are named `support-<ticket>`, in their own **Support tickets** category, visible to the
player, the Staff and Owner roles and the bot. Discord allows 50 channels in a category and order
channels are never removed, so general tickets do not share theirs. A Discord server has at most 40
ticket channels there, so #support always has room; further tickets wait for one and work on the website meanwhile. A closed ticket's
channel is deleted after 24 hours. If somebody deletes an open ticket's channel, the next reply gets a
new one.

The bot needs **Manage Roles** and **Manage Channels**, as for order tickets.

Ticket text has no automatic deletion.

## Not built

Evidence images (the owner put them off), typed Discord chat, staff-only notes, assigning a ticket to a
person, choosing where #support goes or what it says, merging appeals into tickets. The website needs its
pages and a control for the `supportTickets` switch.

## Tests

- `internal/support/support_test.go`: validation and text cleaning.
- `internal/database/migrations_support_tickets_integration_test.go` (PostgreSQL): existing order
  tickets keep every value, the previous bot's statements still work, the two kinds cannot mix.
- `internal/repository/support_ticket_integration_test.go` (PostgreSQL): tenant and player isolation,
  order tickets kept apart, limits, concurrency, the Discord queue, the channel cap.
- `internal/app/saas_api_support_integration_test.go` (PostgreSQL): the real routes, including every
  refused caller and what the player's view leaves out.
- `internal/app/ticket_command_integration_test.go` (PostgreSQL, Discord faked): `/ticket` with the
  switch off, without a link, the server choice, the limits and a repeated submit.
- `internal/app/support_panel_integration_test.go` (PostgreSQL, Discord faked, the real save route): the
  support channel created once, repeated saves, deleted parts, several game servers, four workers at
  once, tickets off, a missing permission, a full category, the owner's own channel of the same name.
- `internal/app/support_discord_test.go`: channel privacy, pings, retries, cleanup, who may press.
