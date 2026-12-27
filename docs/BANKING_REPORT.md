# Banking 2.0: report

State: built and tested on one PC, committed locally. Not pushed, not deployed, not tried in a real
Discord server. How it works: [BANKING.md](BANKING.md).

## What was there

One spendable balance per player and Discord server with a full ledger; `/economy` and balance
commands; transfers, daily rewards, bounties and the rich list, each in its own channel; a bank panel
with two buttons (balance, history); the website wallet and staff panel. There was no deposit, no
withdrawal and no card. All of it is still there and still works.

## What is new

- Public terminal with a black-and-gold sign, Open my bank, Banking guide and Link account.
- A private bank in one message: home, deposit, withdraw, transfer, daily reward, transactions with
  filters and pages, rich list, bounties, guide.
- A personal card: name, bank balance, wallet, rich list place and existing Ranked tier.
- A bank next to the wallet, on the same ledger.
- Typed amounts and quick amounts, a summary before every move, a receipt with new balances.
- Self-service answers for every refusal, and a status button when an outcome is unknown.
- Website: bank name, deposits, limit, quick amounts, transfers; bank balance for players and staff.

## Database

Migration `0157_player_bank`: two new tables (`bank_accounts`, `bank_movements`) and five new columns
on `guild_economy_settings`. No existing balance or row is changed.

## Security

- One press of confirm is one request. Repeats return the first result.
- The balance row is locked before it is checked. In a test, 20 deposits of the whole wallet at once
  gave one success; 60 mixed moves between two players lost and created nothing.
- The database refuses negative balances and refuses changing the bank's record.
- Who is asking comes from Discord, never from the button. A recipient must be a player of the same
  Discord server; this is checked at every step.
- Staff can still remove points that were put in the bank.

## Measured times

Local PC, PostgreSQL 18, 5,000 players, 200,000 transactions, 100 runs each. This is Champion's own
time, including the card. **It leaves out Discord and the internet**, which add their own delay.

| | p50 | p95 | Target |
|---|---|---|---|
| Balance from the database | 4.5 ms | 7.5 ms | 500 ms |
| Open my bank, new card | 53 ms | 68 ms | 1 s |
| Home again, same card | 7.6 ms | 11 ms | 500 ms |
| Deposit screen | 6.2 ms | 9.9 ms | 500 ms |
| Summary | 6.5 ms | 9.0 ms | 500 ms |
| Transactions page | 1.2 ms | 4.9 ms | 1 s |
| Daily reward | 1.4 ms | 4.5 ms | 500 ms |
| Rich list | 12 ms | 16 ms | 500 ms |
| Confirm deposit, receipt and new card | 56 ms | 66 ms | 1 s |
| Confirm withdrawal, receipt and new card | 52 ms | 61 ms | 1 s |
| Confirm transfer, receipt and new card | 53 ms | 63 ms | 1 s |

Repeat with `BANK_TIMINGS=1` and `TestBankTimingsPostgres`.

## Tests

- Bot, app tests on PostgreSQL: 1,125 passed, 0 failed. Six skipped: the timing test above, which was
  run separately, and five that need the website running next to the bot.
- Bot, all other packages: passed. In the first run six tests failed: four on database timeouts and one
  timing probe while three suites shared the PC, and one that needs an empty database. Each passed
  when run again on its own.
- The burst test the owner deferred was not run.
- Website: 1,301 tests, type check, lint and build passed.

Covered: opening, unlinked player, deposit, withdraw, transfer, daily reward, history, rich list,
bounties, rapid presses, simultaneous moves, too few points, bad input, expired and made-up buttons,
a database failure half-way, a refused picture, repair of an old terminal, two Discord servers kept
apart.

Desktop and phone: the real messages were drawn in a Discord-like page at both widths. That is a
drawing, not Discord. The website settings were used and saved in a browser at both widths, with no
sideways scrolling and no serious accessibility problems.

## Limits

- **Not tested in Discord.** There is no staging server. Picture replacement, the member picker and
  phone layout need a look in a test server.
- A transfer needs a player Champion has seen. Picking a Discord member works once they linked.
- Players choose what to bank. Shop, transfers and bounties are paid from the wallet only.
- No fees, interest or loans; none existed.
- The rich list now ranks wallet and bank together.
- A gamertag link is only as strong as today's link check.

## Release and going back

Release the bot first, then the website. An older website keeps working with the new bot.

To go back, put the previous bot version back; the database needs no change. Points in the bank stay
stored but can't be seen or spent until the new version returns, so have players withdraw first. See
"Going back" in [BANKING.md](BANKING.md).

## Ready?

Ready for a test server. Not yet for production: the real Discord check is missing.
