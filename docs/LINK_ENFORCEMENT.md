# Account-linking enforcement

A game server can require its players to link their account. A player who has not linked after a set
gameplay time gets a temporary ban. Linked players are never banned.

Off by default, twice: the feature flag `link_enforcement` (Owner Hub, per installation), and the
mode of each server, which starts at `OFF`.

| Mode | What happens |
| --- | --- |
| `OFF` | Nothing is counted. Open temporary bans are lifted. |
| `WATCH` | Time is counted and staff see who would have been banned. The server is not touched. |
| `ENFORCE` | Players are banned and released. Needs the ban check below. |

Defaults: 60 minutes of gameplay, a 30-minute ban, then another ban after 10 more minutes of
gameplay, for as long as the player has not linked. The total is never reset, except by staff.

## The ban check: not yet done on a real server

Nitrado has no timed ban, only a list of names, and nothing says when a console server reads it. If
it reads the list only at a restart, a 30-minute ban either does nothing or lasts until the next
restart. `ENFORCE` is therefore refused, by the API and by a database constraint, until the owner
confirms that on their own server a ban kept a player out **and** the player could rejoin after it
was removed, both without a restart.

To check: with a player's consent, put their name on the ban list in Nitrado, note when they are kept
out, take it off again, note when they can join. Do it well before the next restart.

## How time is counted

From the game log only, by the log's own clock (`killfeed/presence_observer.go`):

- a connect line starts a session; a complete player list (every 5 minutes) or a disconnect line adds
  the time since the sighting before it, if that is at most 12 minutes;
- a sighting that is not newer than the last one changes nothing, so repeated and late lines can't
  count twice;
- lines whose real time is unknown are not used, and time while linked is not counted.

Deaths, new characters, reconnects and restarts of the server or the bot reset nothing. Gaps are never
filled in, so the count can be too low but not too high. It needs "Log Playerlist" in Nitrado. This is
a separate count from `player_server_activity`, which measures partly by when the bot reads the log.

A ban comes up to 5 minutes after the 60th minute, plus however late Nitrado publishes the log.

## When a ban is held back

No ban while the last sighting is older than 15 minutes, while an in-game link check runs or may still
pass on a late line, while a link request waits for staff (staff are reminded after a day), when two
players on the server have the same name, or when the name is already on the list.

A player whose link ends gets a new grace period once; after that the 10 minutes apply.

## Placing and lifting

`app/link_enforcement.go`, every 30 seconds, on the leader only:

1. The decision is stored (`PENDING`) under the lock that link changes take.
2. The link is checked again, then the name is added and the list is read back. Only then is the ban
   `ACTIVE`, and its time starts.
3. At the end, or as soon as the player links, the name is removed and the list is read back.

Failures are retried after 30 s, 1, 2, 4, then every 5 minutes, and staff are told after three. A ban
not confirmed within an hour is given up and reported as failed. Lifting is retried for ever and does not
depend on the mode or the flag. After a restart the bot recognises a name it wrote but never recorded.

Staff bans: a name that was already on the list is never touched. If staff ban the same player through
Champion during a temporary ban, the name stays when that ends. A ban added **in Nitrado's own panel**
for a player who has a temporary ban at that moment can't be told apart, and ends with it.

## Limits

- Nitrado's list has no reason field: the player never sees the reason. The in-game messages must say it.
- Disconnecting Nitrado, or removing the server from Champion, during a temporary ban leaves the name on
  the list. Switch the feature off first and wait for the bans to end.
- If the game log still lists a player 6 minutes after their ban was confirmed, staff are told that the
  game server did not act on it.

## API

Under `/api/saas/organizations/{org}/installations/{inst}/admin`:

- `GET /link-enforcement?search=`: settings, players, history (`BANLIST_MANAGE`)
- `PUT /link-enforcement`: settings (`SERVER_SETTINGS_MANAGE`)
- `POST /link-enforcement/players/{playerID}/{ban|lift|exempt|unexempt|reset}` (`BANLIST_MANAGE`)

Changes are written to the admin audit log. Notices go to the server's existing `ADMIN_LOGS` channel,
or `ADMIN_ALERTS` when that is missing, and only if the channel is staff-only.

Tables (migration 0165): `link_enforcement_settings`, `link_enforcement_players`,
`link_enforcement_bans`. Rolling back the code leaves them unused; lift open bans first.
