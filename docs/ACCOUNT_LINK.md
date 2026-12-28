# Account Link 2.0 and the Identity Passport

How a Discord member becomes the owner of a DayZ player. Progress and approval:
`CHAMPIONS_ACCOUNT_LINK_2.md`.

## 1. One identity

`player_links` stays the only answer to "whose player is this". Every other part of Champion joins
it with `status='VERIFIED'` and did not change. Around it, migration `0161_identity_network` adds:

| Table or column | What it holds |
|---|---|
| `player_links.verification_method` | `IN_GAME`, `STAFF`, `PASSPORT`; empty for a link by name and playtime |
| `player_links.link_platform` | The platform the member chose |
| `identity_challenges` | In-game checks: gestures, progress, expiry |
| `identity_reviews` | Requests that staff must answer |
| `identity_passports` | A proven identity, per organization that proved it |
| `identity_events` | History of every link change |
| `identity_sync_steps` | Nickname and role removal still owed to Discord |
| `game_servers.emote_log_seen_at` | When this server's log first showed a gesture |

Discord identity, platform identity, membership, gameplay, economy, faction and permissions stay in
their own tables. Nothing is copied into an identity table.

## 2. How a member is linked

They choose their platform, enter their name and confirm the player. They are linked at once if that
player has played at least 5 minutes on one of the community's servers (`MinimumObservedPlaytime`,
the same rule as the old panel). Otherwise they are told how much is missing and press again later.

**What this does not prove.** Playtime shows that the player is real, not that the member is that
player: anyone can read a name in the killfeed and claim it while it is free. The owner chose this
on 28 December 2026, because the in-game check was too much for players. What stays in place:

- A player who is linked to someone else is never taken; only staff can move it.
- A member can link 2 different players a day.
- Such a link never issues a passport, and the card doesn't call it proven.
- Staff can undo a wrong claim by unlinking the player.

### The in-game check, no longer offered

The rules below are still in the code. No screen starts a check any more; one that was already
running when this changed still finishes.

| Proof | How | Trust |
|---|---|---|
| In-game check | Four gestures, in an order only this member was shown, made by that player on a connected server | Links by itself; issues a passport |
| Staff | A staff member (Manage Server) approves a request | Links here only; never issues a passport |
| Passport | An in-game check from a trusted organization, less than a year old | Links without another check |

**Why gestures.** DayZ on console has no link codes, no chat log and no account API for a server
owner. The game server does write a line to its admin log when a player makes a gesture:

    12:04:31 | Player "NAME" (id=... pos=<...>) performed EmoteSalute

This comes from Bohemia's published scripts (`PluginAdminLog.OnEmote`, called by
`EmoteManager.PlayEmote`, build 1.30.164484). VENDETTA®'s PS4 log has such a line, in this format
(27 December 2026: `performed EmoteSuicide with KitchenKnife`). An ordinary
gesture followed the same day (`performed EmoteSalute`). The check ignores suicide.

**Not used:** Discord's Connections (PlayStation or Xbox linked in Discord). It needs the
`connections` permission from every member and an owner decision.

### Rules of the check

4 of 16 gestures in order (43,680 orders). 14 minutes. A wrong gesture starts the order again; five
fail the check. At most 5 minutes between gestures. Gestures made before the check started never
count. 6 checks an hour per member, 5 a day for one player, 2 different players a day, 10 name
searches in 10 minutes, 3 staff requests a day. One finished check is never used again.

### When the log is late

The host publishes the log in batches: usually every 5 minutes, but lines on VENDETTA®'s server
arrived up to 31 minutes late (27 December 2026). So Champion waits 60 minutes after the check for
lines of that time (`LogGrace`). This gives nobody more time: a gesture counts by when it was made.
The result comes by direct message. If a server's clock can't be converted to UTC, a line counts
from when it was read, so a late one does not count there.

### When the player belongs to someone else

The member can ask staff, who see both members. A passed check becomes such a request too, with the proof.
On approval the link moves; the player's stats, points, purchases and rank stay with the player.
Both members get a direct message. The former holder is not told who asked, and the claimant is not
told who held it. Staff can't approve their own request.

## 3. Passports between communities

A server owner controls their own server's log and could fake one. So a passport says "organization
X saw this", and another community accepts it without a new check only when X is the same
organization or belongs to the platform owner. Otherwise the name is filled in and the member makes
the check once. Balances, stats, ranks and factions never cross communities.

## 4. In Discord

The panel in `🔗・link-account` has **Link My Account**, **My Account** and **Need Help?**. All
answers are private. `/link`, `/link-status` and `/unlink` open the same screens. Buttons keep
working after a restart: they carry only a hint, and the member and server always come from Discord.

Requests to staff go to the channel routed as `ADMIN_ALERTS`, else `ADMIN_LOGS`, and only while it is
staff-only. Without one, the member is told and nothing is left waiting.

## 5. After linking

| Follows the link at once | Delivered to Discord, retried by itself |
|---|---|
| Killfeed, stats, rank, bank, shop, rewards, Player Hub, faction seat | Verified role, nickname, role removal on unlink |

Each delivery is retried alone, every 2 to 5 minutes, up to 8 times; **Sync and repair** starts it
again. Unlinking deletes nothing.

## 6. Switching it on, repair and rollback

The switch is the feature flag `account_link_v2` (Owner Hub, per installation, off by default). One
installation switches its whole Discord server. Within about a minute the panel is replaced in
place. No restart is needed.

Setup creates `🔗・link-account`; an existing `🔗・player-link` is used as it is. Repair puts a deleted
panel back. Neither touches links.

**Roll back:** turn the flag off. The old panel and the old linking return, and all links stay valid,
including those made here. The migration only adds, so older code runs on it unchanged.

## 7. Player Hub

`docs/PLAYER_API.md` section 12. The Hub shows the link, repairs it and opens the link channel. It
has no linking process of its own.

## 8. Code

`internal/linking/identity.go` (rules), `internal/repository/identity_repository.go` (every change is
one transaction under a per-community lock), `internal/killfeed/emotes.go` (log line),
`internal/app/identity*.go` (Discord and API), `internal/identitycard` (pictures).
