# Banking

One public terminal in the bank channel. Its button opens a private bank that only the player sees.
Every button after that replaces the same private message, so it works like an app. No slash command
is needed; the older `/economy` and balance commands still work.

## Money

| | Where | Used for |
|---|---|---|
| Wallet | `player_points.balance`, unchanged | Everything that spends or earns: shop, transfers, bounties, rewards |
| Bank | `bank_accounts.balance` | Saving. It can only be withdrawn to the wallet |
| Net worth | wallet + bank | The rich list |

There is still one currency, one account per player and Discord server, and one ledger.

- A deposit or withdrawal is one ledger row (`BANK_DEPOSIT`, `BANK_WITHDRAWAL`) plus one
  `bank_movements` row and the new bank balance, in one transaction. So the wallet is still the sum
  of the ledger, and the bank is the sum of its movements. `ReconcileBank` checks the second,
  `Reconcile` the first.
- `bank_movements` is append-only. The database refuses changing or deleting a row (removing a whole
  guild or player still removes theirs).
- Moving points is never "earned": lifetime points, seasons and `/earned` ignore it.
- When staff remove more than the wallet holds, the rest is taken back out of the bank first, in the
  same transaction. The bank is not a place to hide from a fine.
- Existing balances were not touched. Everybody starts with 0 in the bank.
- There are no fees. Every screen says "Fee: None".

## Screens

Home (card, wallet, bank, net worth, place, daily reward, last three transactions), deposit,
withdraw, transfer, daily reward, transactions (seven filters, five per page), rich list, bounties,
guide. The code is `internal/app/bank.go`, `bank_flow.go` and `bank_pages.go`; they are ordinary
channel module actions (`docs/CHANNEL_MODULES.md`), so linking, plan, "is it switched on" and the
Discord server are checked on every press.

Nothing about a visit is kept in memory. A button carries the screen, recipient and amount; who
presses always comes from Discord; balances, limits and eligibility are read for every screen. A
restart or an old message therefore changes nothing.

## Moving points safely

Choose, see a summary, confirm, receipt. Only confirm changes anything.

- The confirm button carries Discord's id of the press that opened the summary. That is the request
  key: the same key moves points once, however often or wherever it is pressed.
- A confirmation counts for 15 minutes. An older one only looks up what happened.
- The row of the player is locked first, then the balance is checked. Transfers lock both players in
  a fixed order.
- If the database fails half-way, the bank reads the books before it says anything. It answers with
  the receipt, or "did not go through" with a retry of the same key, or "can't say yet" with a
  status button. It never says "try again" while the outcome is unknown.
- A bounty whose first answer was lost is announced when the bank finds it, once.
- The reference on a receipt is the ledger number, the same one the history and staff see. A bounty
  shows its bounty number.

## The card

`internal/bankcard` draws it in Go (960 × 540). The answer waits at most 120 ms for it. If it isn't
ready, the figures go out first and the picture is added, unless the player has gone on. If Discord
refuses the picture, the same answer is sent without it. The rank on the card is the player's
existing Ranked tier; there is no banking rank.

## Settings

Website: Discord, Channels, Economy. Stored in `guild_economy_settings`, next to the limits that were
already there: bank name, deposits on or off, largest deposit or withdrawal, up to four quick
amounts, transfers on or off. Withdrawing always works. `PUT .../channels/modules/settings` changes
only the fields it is sent.

## Setup and repair

The terminal is the bank module's panel (`PanelVersion` 2). A terminal of the first version is
edited in place. Repair writes the message again even when nothing changed, posts it anew if it was
deleted, and never makes a second one.

## Going back

Migration 0157 only adds. An older bot runs on the new database, but it doesn't know the bank: points
in it are kept and can't be seen or spent until the new version is back. Players who should have
them at once need a withdrawal **before** going back. This shows how much is involved:

```sql
SELECT guild_id, COUNT(*), SUM(balance) FROM bank_accounts WHERE balance > 0 GROUP BY guild_id;
```

Turning deposits off a while before a planned step back keeps that number small.
