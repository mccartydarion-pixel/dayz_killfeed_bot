# Unified server experience: master checklist and roadmap

Last updated 2026-12-27. Statuses: Not started, In progress, Blocked, Implemented, Tested, Approved.
"Implemented" on an older feature means it was live before this programme and is not re-tested here.
No row is Approved: that is the owner's to give. Each phase is built and approved on its own.

"Existing" comes from reading the code on 2026-12-27; confirm a row again before building on it.

## Channels

| Category | Channel | Existing | Missing | Status |
| --- | --- | --- | --- | --- |
| Welcome | welcome | none | panel, first steps | Not started |
| Welcome | verification | gamertag link check | rules step, one clear panel | Not started |
| Welcome | link-account | PLAYER_LINK panel | name mapping only | In progress |
| Welcome | how-to-join | none | panel from server settings | Not started |
| Welcome | server-status | SERVER_STATUS panel | name mapping only | In progress |
| Welcome | server-boosters | none | recognition, role | Not started |
| Information | server-rules, faction-rules, raid-rules, building-rules | none | owner-written panels | Not started |
| Information | server-map | website map | panel | Not started |
| Information | server-details | server panel | panel for players | Not started |
| Information | restart-schedule | restart planner | panel | Not started |
| Information | bot-commands | help | panel of real commands | Not started |
| Announcements | announcements, server-updates | none | managed introduction | Not started |
| Announcements | wipe-schedule | planner | panel | Not started |
| Announcements | raid-weekend | planner events | panel | Not started |
| Announcements | giveaways | none | whole feature | Not started |
| Announcements | community-polls | none | whole feature | Not started |
| Killfeed | combat-feed, pve-feed, hitfeed | live | none; look stays as it is | Implemented |
| Killfeed | heatmaps | live | none | Implemented |
| Killfeed | bounty-feed | bounty feed | route naming | In progress |
| Leaderboards | player-statistics, player-rankings | leaderboard panels | split by purpose | In progress |
| Leaderboards | killstreaks | data exists | panel | Not started |
| Leaderboards | rank-promotions | rank posts | capped at 10 per pass | In progress |
| Leaderboards | hall-of-fame | none | needs season results | Not started |
| Factions | faction-registration | reused services | real Discord check | Tested (local) |
| Factions | faction-rosters | reused services | real Discord check | Tested (local) |
| Factions | reigning-faction | reused services | real Discord check | Tested (local) |
| Factions | faction-rankings | reused services | real Discord check | Tested (local) |
| Factions | war-declarations | reused services | real Discord check | Tested (local) |
| Factions | territory-control (manual) | reused services | real Discord check | Tested (local) |
| Factions | raid-reports (manual) | reused services | real Discord check | Tested (local) |
| Factions | faction-history | reused services | real Discord check | Tested (local) |
| Recruitment | faction-recruitment | reused services | real Discord check | Tested (local) |
| Recruitment | looking-for-faction | reused services | real Discord check | Tested (local) |
| Recruitment | free-agents | reused services | real Discord check | Tested (local) |
| Economy | economy-guide | reused ledger | real Discord check | Tested (local) |
| Economy | bank | reused ledger | real Discord check | Tested (local) |
| Economy | daily-rewards | reused ledger | real Discord check | Tested (local) |
| Economy | money-transfers | reused ledger | real Discord check | Tested (local) |
| Economy | bounties | reused ledger | real Discord check | Tested (local) |
| Economy | rich-list | reused ledger | real Discord check | Tested (local) |
| Economy | economy-commands | reused ledger | real Discord check | Tested (local) |
| Field manual | kit-directory, weapon-tiers, supply-locations, fast-travel, survival-guide | none | owner-written, switchable | Not started |
| Community | general-chat, media, pvp-clips, trash-talk | none | introduction and permissions | Not started |
| Community | suggestions | none | submit, vote, staff review | Not started |
| Support | create-ticket | shop orders only | whole ticket system | Not started |
| Support | report-player | none | goes with tickets | Not started |
| Support | frequently-asked | none | panel | Not started |
| Voice | Lobby, squads, AFK | online counter only | temporary squads | Not started |
| Staff | admin-logs | live | none | Implemented |
| Staff | staff-chat, moderation-logs, player-reports, bot-management | none | goes with moderation and tickets | Not started |

### Validation of the 18 implemented channels

| Check | State |
| --- | --- |
| Setup, repair and dashboard | Tested (local) |
| Security: server isolation, permissions on every press, no trust in button data | Tested (local) |
| Performance | Reviewed; not measured under load |
| Production readiness | Waiting for a real-Discord check and the owner's approval |

Every other "Not started" row has no design, setup, repair, dashboard, security or performance work yet.

## Phases

| Phase | State | Next |
| --- | --- | --- |
| 00 Audit | Done by reading | Recheck a claim before relying on it |
| 01 Template | In progress: 3 of 13 categories | Owner decisions below |
| 02 Channel registry | In progress: new channels only | Bring the older standard channels in |
| 03 Embed experience | In progress: shared design rules exist | Receipts, help and paging as shared parts |
| 04 Live information | In progress: one shared worker | Move the panels that edit even when unchanged onto it |
| 05 Onboarding | Not started | Welcome, rules, link, role |
| 06 Tickets | Not started | Largest gap |
| 07 Banking 2.0 | In progress: bank panel and history | Card image. Wallet and bank as two balances: decide |
| 08 Factions and recruitment | Tested (local) | Private faction channels |
| 09 Progression | Not started here | One rank role per player; season results |
| 10 Community management | Not started | Moderation, giveaways, polls, suggestions, voice |
| 11 Dashboard | In progress: three sections | Keep the seven main sections |
| 12 Setup and repair | In progress: new channels | A preview before large changes |
| 13 Performance | In progress | Measure real response times |
| 14 Security | In progress | Raw error texts, bot permissions |
| 15 Acceptance | Not started | Per channel, on a real test server |

## Proposed order

1. **Prove the 18 channels** on VENDETTA or a separate test server.
2. **Safety first:** remove raw error texts from the older commands; ask Discord for only the needed
   permissions instead of Administrator.
3. **Onboarding and information panels** (05, part of 01): mostly owner-written text, low risk, seen
   by every player.
4. **Tickets** (06), with report-player.
5. **Rank roles and season results** (09), then hall of fame.
6. **Community tools** (10): suggestions, polls and giveaways first, then voice, then moderation with
   every automatic action off by default.
7. **Banking card** (07).
8. **Bring the older standard channels into the registry** (02), last, because it touches working
   customers.

## Risks

- **Kill feed.** Everything shares one Discord connection and its limits, so a flood of panel edits
  could delay kill cards. New features go through the shared worker, never the kill path.
- **Administrator permission.** The invite asks for it today. Tickets and moderation make that a
  bigger risk; asking for less needs a plan for servers already installed.
- **Private data.** Tickets and transcripts bring personal data Champion does not keep today:
  retention, deletion and access need a decision before any code.
- **Points.** Transfers make a wrongly linked gamertag costly. A stronger link check belongs in 05.
- **Discord approval.** Some moderation and welcome features need privileged access Discord reviews
  as a bot grows.
- **Older code paths.** Do not change the kill feed's delivery, ranked awards, existing button and
  channel identifiers, ledger types or C.A.S.E. gates as part of this programme.

## Decisions for the owner

1. The template has no place for connections, events, donation perks, online counter, the shop feed,
   the C.A.S.E. channels, the trader and the security store. Keep them where they are, or add places?
2. The template says ⚔️ combat-feed; today it is 🔫. Rename for new servers only?
3. The brief lists 18 dashboard areas; the website has seven main sections. The recommendation is to
   keep seven and place the areas inside them.
4. Wallet and bank as two balances, or the single balance there is now?
