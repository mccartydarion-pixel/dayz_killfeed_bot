# Official channel expansion: checklist

Last updated 2026-12-27. Branch `feature/channel-expansion` in both repositories; nothing is pushed,
merged or deployed. How it works: [docs/CHANNEL_MODULES.md](docs/CHANNEL_MODULES.md). Results and
limits: [docs/CHANNEL_EXPANSION_REPORT.md](docs/CHANNEL_EXPANSION_REPORT.md).

A box is ticked only for something that was run or read. "Local" means a disposable PostgreSQL and a
stand-in for Discord on the development PC.

- [x] Existing architecture audited
- [x] Canonical registry expanded (`internal/channelmodules`, 18 types)
- [x] All eight faction channels implemented (local)
- [x] All three recruitment channels implemented (local)
- [x] All seven economy channels implemented (local)
- [x] Setup integration completed (local)
- [x] Repair integration completed (local)
- [x] Existing channel adoption completed (local)
- [x] Managed panels completed (local)
- [x] Persistent interactions verified: buttons answer after a simulated restart (local)
- [x] Dashboard integration completed (local, made-up data)
- [x] Permissions verified (local; not against real Discord roles)
- [x] Database compatibility verified: 0153-0156 change no existing table
- [x] Performance reviewed (by reading and by test; not measured under production load)
- [x] Automated tests passed (see the report for the first-run failures and their causes)
- [ ] Staging validation completed: **no hosted staging environment exists**; local validation only
- [ ] VENDETTA test configuration verified: needs the owner, on the real Discord server
- [x] Production readiness report completed
- [ ] Owner production approval received

## Each channel

"Works" is what a test pressed or read, end to end, against the local database.

| Channel | Setup, repair, panel | Works (local) | Real Discord |
| --- | --- | --- | --- |
| Faction registration | yes | register, staff approval, invitations | not yet |
| Faction rosters | yes | roster, officers, online players | not yet |
| Reigning faction | yes | first place and since when | not yet |
| Faction rankings | yes | top 10, all metrics, movement, profiles | not yet |
| War declarations | yes | declare, accept, decline, end, history | not yet |
| Territory control | yes | claim, staff approval, staff set holder (manual) | not yet |
| Raid reports | yes | report, staff confirmation, outcome (manual) | not yet |
| Faction history | yes | events from factions, wars, territory, raids | not yet |
| Faction recruitment | yes | apply, leader review | not yet |
| Looking for faction | yes | post, edit, remove, invite | not yet |
| Free agents | yes | opt in and out, invite | not yet |
| Economy guide | yes | real settings of the server | not yet |
| Bank | yes | private bank: card, deposit, withdraw, transfer, rewards, history | not yet |
| Daily rewards | yes | claim once per day | not yet |
| Money transfers | yes | send, limits, double presses, both at once | not yet |
| Bounties | yes | place, claim once, pay back when expired | not yet |
| Rich list | yes | top list, own place, hide me | not yet |
| Economy commands | yes | only commands this server has | not yet |
