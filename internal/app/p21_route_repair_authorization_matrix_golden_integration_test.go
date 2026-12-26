//go:build integration

package app

// p21RouteRepairMatrixGolden is the recorded access matrix of routeFaults and route repair (see
// p21_route_repair_authorization_matrix_integration_test.go): 62 rows, recorded on the Phase 2.1
// candidate. The actors and installations are those of the L05 matrix: "administrator" holds
// the ADMINISTRATOR permission role on a1 only, "adminA2" on a2 only.
// Columns: group | endpoint | case | actor | status | error code | response | audit rows | rows written.
const p21RouteRepairMatrixGolden = `
route-repair | layout (GET channels/layout) | a1 | owner | 200 | - | {destinations,retirable,routeFaults,routes} | 0 | 0
route-repair | layout (GET channels/layout) | a1 | orgAdmin | 200 | - | {destinations,retirable,routeFaults,routes} | 0 | 0
route-repair | layout (GET channels/layout) | a1 | orgMember | 200 | - | {destinations,retirable,routes} | 0 | 0
route-repair | layout (GET channels/layout) | a1 | administrator | 200 | - | {destinations,retirable,routeFaults,routes} | 0 | 0
route-repair | layout (GET channels/layout) | a1 | moderator | 200 | - | {destinations,retirable,routes} | 0 | 0
route-repair | layout (GET channels/layout) | a1 | gatekeeper | 200 | - | {destinations,retirable,routes} | 0 | 0
route-repair | layout (GET channels/layout) | a1 | player | 403 | FORBIDDEN | error: not a member of this organization | 0 | 0
route-repair | layout (GET channels/layout) | a1 | adminA2 | 403 | FORBIDDEN | error: not a member of this organization | 0 | 0
route-repair | layout (GET channels/layout) | a1 | ownerC | 403 | FORBIDDEN | error: not a member of this organization | 0 | 0
route-repair | layout (GET channels/layout) | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | owner | 200 | - | {action,applied,confirmToken,currentChannelId,currentChannelName,expiresAt,newChannelId,newChannelName,routeKey} | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | orgAdmin | 200 | - | {action,applied,confirmToken,currentChannelId,currentChannelName,expiresAt,newChannelId,newChannelName,routeKey} | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | administrator | 200 | - | {action,applied,confirmToken,currentChannelId,currentChannelName,expiresAt,newChannelId,newChannelName,routeKey} | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | moderator | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | gatekeeper | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | player | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | adminA2 | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | ownerC | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, own channel | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
route-repair | layout (GET channels/layout) | a2 (same Discord server) | owner | 200 | - | {destinations,retirable,routeFaults,routes} | 0 | 0
route-repair | preview (POST channels/route-repair) | a2 (same Discord server) | owner | 200 | - | {action,applied,confirmToken,currentChannelId,currentChannelName,expiresAt,newChannelId,newChannelName,routeKey} | 0 | 0
route-repair | layout (GET channels/layout) | a2 (same Discord server) | orgAdmin | 200 | - | {destinations,retirable,routeFaults,routes} | 0 | 0
route-repair | preview (POST channels/route-repair) | a2 (same Discord server) | orgAdmin | 200 | - | {action,applied,confirmToken,currentChannelId,currentChannelName,expiresAt,newChannelId,newChannelName,routeKey} | 0 | 0
route-repair | layout (GET channels/layout) | a2 (same Discord server) | administrator | 403 | FORBIDDEN | error: not a member of this organization | 0 | 0
route-repair | preview (POST channels/route-repair) | a2 (same Discord server) | administrator | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | layout (GET channels/layout) | a2 (same Discord server) | adminA2 | 200 | - | {destinations,retirable,routeFaults,routes} | 0 | 0
route-repair | preview (POST channels/route-repair) | a2 (same Discord server) | adminA2 | 200 | - | {action,applied,confirmToken,currentChannelId,currentChannelName,expiresAt,newChannelId,newChannelName,routeKey} | 0 | 0
route-repair | layout (GET channels/layout) | a2 (same Discord server) | orgMember | 200 | - | {destinations,retirable,routes} | 0 | 0
route-repair | preview (POST channels/route-repair) | a2 (same Discord server) | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | layout (GET channels/layout) | c (own installation) | ownerC | 200 | - | {destinations,retirable,routeFaults,routes} | 0 | 0
route-repair | layout (GET channels/layout) | c | owner | 403 | FORBIDDEN | error: not a member of this organization | 0 | 0
route-repair | layout (GET channels/layout) | path: organization A + installation c | owner | 404 | NOT_FOUND | error: installation not found | 0 | 0
route-repair | layout (GET channels/layout) | path: organization C + installation a1 | ownerC | 404 | NOT_FOUND | error: installation not found | 0 | 0
route-repair | preview (POST channels/route-repair) | c, channel of the first Discord server | ownerC | 200 | - | {action,applied,blockers,currentChannelId,currentChannelName,newChannelId,routeKey} | 0 | 0
route-repair | preview (POST channels/route-repair) | c | owner | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | path: organization A + installation c | owner | 404 | NOT_FOUND | error: installation not found | 0 | 0
route-repair | preview (POST channels/route-repair) | path: organization C + installation a1 | ownerC | 404 | NOT_FOUND | error: installation not found | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, channel of the other Discord server | owner | 200 | - | {action,applied,blockers,currentChannelId,currentChannelName,newChannelId,routeKey} | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, channel of the other Discord server | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, a route this surface does not repair (KILLFEED) | owner | 400 | INVALID_REQUEST | error: this route cannot be repaired here | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, a route this surface does not repair (KILLFEED) | player | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, unknown route key | owner | 400 | INVALID_REQUEST | error: this route cannot be repaired here | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, a route that has no channel | owner | 400 | INVALID_REQUEST | error: this route has no channel yet; set it in channel settings | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, token previewed by owner | orgAdmin | 409 | CONFLICT | error: this confirmation is no longer valid; preview the repair again | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, token previewed by owner | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, token previewed by owner | administrator | 409 | CONFLICT | error: this confirmation is no longer valid; preview the repair again | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, token previewed by owner | player | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, token previewed by owner | ownerC | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, token previewed by owner | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | c, token previewed by owner for a1 | ownerC | 409 | CONFLICT | error: this confirmation is no longer valid; preview the repair again | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a2, token previewed by owner for a1 | owner | 409 | CONFLICT | error: this confirmation is no longer valid; preview the repair again | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, token previewed for another channel | owner | 409 | CONFLICT | error: this confirmation is no longer valid; preview the repair again | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, a token that was never issued | owner | 409 | CONFLICT | error: this confirmation is no longer valid; preview the repair again | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, own token, role lowered to MEMBER after the preview | orgAdmin | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, own token, organization membership removed after the preview | orgAdmin | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | layout (GET channels/layout) | a1, organization membership removed | orgAdmin | 403 | FORBIDDEN | error: not a member of this organization | 0 | 0
route-repair | preview (POST channels/route-repair) | a1, organization membership removed | orgAdmin | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, the bot lost Send Messages in the channel after the preview | owner | 409 | CONFLICT | error: the channel can no longer be used (MISSING_PERMISSIONS); preview the repair again | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, the refused confirmation again | owner | 409 | CONFLICT | error: this confirmation is no longer valid; preview the repair again | 0 | 0
route-repair | confirm (POST channels/route-repair + token) | a1, own token | owner | 200 | - | {action,applied,currentChannelId,currentChannelName,faultStanding,newChannelId,newChannelName,refresh,routeKey} | 0 | routes:1
route-repair | confirm (POST channels/route-repair + token) | a1, the same token again | owner | 409 | CONFLICT | error: this confirmation is no longer valid; preview the repair again | 0 | 0
`
