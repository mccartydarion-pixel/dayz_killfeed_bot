# Member onboarding

New Discord members finish four steps before Champion gives them the community's member role:

1. Accept the rules.
2. Verify on Discord (one button).
3. Answer five questions (menus, no typing).
4. Link their account (the existing linking, unchanged).

What a member can see before that is decided by the Discord channel permissions, which Champion does
not change. The member role is what those permissions should open.

Code: `internal/onboarding` (questions, rules), `internal/app/onboarding.go` (Discord, worker),
`internal/repository/onboarding_repository.go`, migration `0164_member_onboarding`.

## Switching it on

1. Owner Hub: feature flag `member_onboarding` for the installation. Off by default, also for the
   platform owner's own installations. It only makes the feature available.
2. `/setup onboarding mode:Watch only member_role:@Member` reports who is finished and changes nothing.
3. `/setup onboarding mode:On` starts it. `/setup onboarding` alone shows the report again.

`mode:Off`, or the flag, stops everything at once. Nobody loses a role by that.

The report needs the Server Members intent. Without it, onboarding still works and the report says why
it is empty.

## In Discord

While it is on, the owner's own information panels get one button each: `welcome` ("Start here"),
`server_rules` ("I have read and accept the rules") and `verification` ("Verify me"). They open one
private message with the member's checklist. Without a rules panel, the rules button is in the checklist.

The Discord button stops only simple bots. The account link is the real check.

## The member role

It follows from what is stored, never from a press.

| Member | Champion |
| --- | --- |
| All four steps done, no role | Gives the role, and puts back the linked-account role if it is missing |
| Let in earlier, no longer linked | Takes the role |
| Has the role, never finished | Leaves it. This is how members from before onboarding keep their access |
| Left and came back | Gives both roles again: at once with the members intent, otherwise within about an hour |

- Champion looks for changes every 20 seconds and checks everyone who is in once an hour. So a member
  role that staff remove by hand comes back: use a Discord timeout, kick or ban instead.
- If the database or Discord does not answer, nothing is given and nothing is taken. The next pass
  catches up.
- A role with staff permissions, a role above Champion's, or a bot's role is refused, both in
  `/setup onboarding` and again before each time it is given.

`player_links` is the only answer to "is this player linked". Onboarding reads it and never writes it.

## Data

`onboarding_members` holds the steps' times, a fingerprint of the rules panel at acceptance, and the
answers. "Unlink my identity" on the website removes the answers everywhere. The rest of the row stays,
because Champion needs it to take back a role it gave.
