# CHAMPIONS® Account Link 2.0

Last updated 2026-12-27. Branches `feature/account-link-2` (bot) and `feature/account-link-2-hub`
(website, on top of the Player Hub redesign). Both are committed locally; nothing is pushed, merged or deployed.
How it works: [docs/ACCOUNT_LINK.md](docs/ACCOUNT_LINK.md). Pictures:
[docs/account-link-preview](docs/account-link-preview).

**Changed 2026-12-28 (owner):** the in-game gesture check is no longer offered. Members enter their
name and are linked after 5 minutes of play on the server. Pictures and results below that show the
check are from before this. See section 2 of docs/ACCOUNT_LINK.md.

A box is ticked only for something that was run or read. "Local" means a throwaway PostgreSQL and a
stand-in for Discord on the development PC.

- [x] Existing identity architecture audit
- [x] Verification capability research (Bohemia's scripts and Discord's documentation were read)
- [x] Official embed redesign (local)
- [x] Guided linking (local)
- [x] Ownership verification (local, with log lines written from Bohemia's script)
- [x] Gesture lines exist in VENDETTA®'s real PS4 log, in the expected format (one, the suicide gesture)
- [ ] **Ordinary gestures in a real console log: not seen yet.** See "Before the switch"
- [x] Identity card (local)
- [x] Account management (local)
- [x] Identity Passport (local)
- [x] Service synchronization (local)
- [x] Self-service recovery (local)
- [x] Player Hub integration (local, made-up data)
- [x] Setup integration (local)
- [x] Repair integration (local)
- [x] Security testing (automated, local; no outside penetration test)
- [x] Performance testing (local; not under production load)
- [ ] Existing account migration validation: tested locally; the read-only check on production data
      ([docs/account-link-check.sql](docs/account-link-check.sql)) has not been run
- [ ] VENDETTA® validation: needs the owner, on the real Discord and DayZ server
- [ ] Production approval

## What can prove ownership

| Way | Available | Decision |
|---|---|---|
| Matching gamertag | yes, but anyone can read it | proves nothing |
| Gestures in the game, read from the server's log | in Bohemia's scripts; one line seen in VENDETTA®'s log, **ordinary gestures not yet** | main way |
| Staff approval | yes | fallback, and required to take over a linked player |
| Discord's own PlayStation/Xbox connection | needs an extra permission from each member | not built; owner decision |
| Console sign-in, codes in chat | not offered to DayZ console servers | not claimed |

## Results

| Check | Result |
|---|---|
| Impersonation, replay, expiry, limits, two members at once, recovery, stale approval, passports, failed sync, wrong platform, late log | 13 database tests pass |
| Every Discord screen, missing staff channel, Player Hub API | 4 tests pass |
| Bot unit tests and `go vet` | pass |
| Website tests (1,365), lint, types, production build | pass |
| Bot database suites, all packages | every test passes, but not in one clean run: see below |

The suites ran three at a time on a busy PC, and six tests failed in that run. One was caused by this
work: a migration test that lists later columns by name now also lists the three new ones. The other
five are older tests that hit time or connection limits; each passes when run without that load (three
of them three times in a row). `TestB08BurstStagesPostgres` is skipped, as in CI.

Speed, 50,000 players in one community, 300 runs each, on the development PC with another suite
running. Discord's own delay comes on top.

| Read | Median | 95% under | Slowest |
|---|---|---|---|
| Find a name | 0.5 ms | 1.4 ms | 86 ms |
| Where a member stands | 0.6 ms | 1.8 ms | 72 ms |
| Services on the card | 0.6 ms | 2.2 ms | 130 ms |
| A gesture nobody waits for | under 0.5 ms | 1.0 ms | 2.5 ms |

An earlier run, with three suites running, had one lookup of 1.59 s. The identity card picture takes
about 90 ms to draw. The bot adds no log reading of its own: gestures arrive with the log lines it
already reads, so how soon a gesture counts depends on how soon the log arrives.

## Before the switch

1. Make a few ordinary gestures (salute, wave) on VENDETTA®'s DayZ server and look for
   `performed Emote...` in its admin log. Without those lines the in-game check cannot work there, and linking depends on staff.
2. Run the read-only check on production data and keep the output.
3. Deploy the bot, then the website, with the flag off. Nothing changes for players.
4. Turn on `account_link_v2` for VENDETTA® only. Link, unlink, recover and sync with test members.

## Rollback

Turn `account_link_v2` off. Within about a minute the old panel and old linking are back; no restart,
and every link stays valid. The database change only adds tables and empty columns, so it can stay
when older code is put back.

## Limits

- The log can be late: up to 31 minutes on 27 December 2026. Champion waits 60 minutes after the
  check; a line later than that does not count.
- Only the in-game check issues a passport. Another organization's passport fills in the name, but
  the member makes the check once there. A server owner could otherwise fake one for everybody.
- Staff can't approve their own request, so a community with one administrator depends on the check.
- The older faction system keeps membership with the player, so changing to another player does not
  move that membership. The Faction Hub seat does follow.
- An existing `player-link` channel is used as it is and not renamed.
- Support escalation is a request to the community's staff. General support tickets are being built
  separately and are not connected here.
- Discord Connections, and Discord Activity sign-in, are untouched.
