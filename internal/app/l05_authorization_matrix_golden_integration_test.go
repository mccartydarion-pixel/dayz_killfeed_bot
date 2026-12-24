//go:build integration

package app

// l05MatrixGolden is the recorded access matrix (see l05_authorization_matrix_integration_test.go).
// Columns: group | endpoint | case | actor | status | error code | response | audit rows | rows written.
const l05MatrixGolden = `
zones | create SAFEZONE | a1 | owner | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by owner (success) | zones:1
zones | create SAFEZONE | a1 | administrator | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by administrator (success) | zones:1
zones | create SAFEZONE | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create SAFEZONE | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create SAFEZONE | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create SAFEZONE | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create SAFEZONE | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create SAFEZONE | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | create UAV | a1 | owner | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by owner (success) | zones:1
zones | create UAV | a1 | administrator | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by administrator (success) | zones:1
zones | create UAV | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create UAV | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create UAV | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create UAV | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create UAV | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create UAV | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | create BASE_RADAR | a1 | owner | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by owner (success) | zones:1
zones | create BASE_RADAR | a1 | administrator | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by administrator (success) | zones:1
zones | create BASE_RADAR | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create BASE_RADAR | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create BASE_RADAR | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create BASE_RADAR | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create BASE_RADAR | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create BASE_RADAR | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | update SAFEZONE | a1 | owner | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a1 by owner (success) | zones:1
zones | update SAFEZONE | a1 | administrator | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a1 by administrator (success) | zones:1
zones | update SAFEZONE | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | update UAV | a1 | owner | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a1 by owner (success) | zones:1
zones | update UAV | a1 | administrator | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a1 by administrator (success) | zones:1
zones | update UAV | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update UAV | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update UAV | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update UAV | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update UAV | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update UAV | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | update BASE_RADAR | a1 | owner | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a1 by owner (success) | zones:1
zones | update BASE_RADAR | a1 | administrator | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a1 by administrator (success) | zones:1
zones | update BASE_RADAR | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update BASE_RADAR | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update BASE_RADAR | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update BASE_RADAR | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update BASE_RADAR | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update BASE_RADAR | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | delete SAFEZONE | a1 | owner | 200 | - | {deleted} | ZONE_DELETE@a1 by owner (success) | zones:1
zones | delete SAFEZONE | a1 | administrator | 200 | - | {deleted} | ZONE_DELETE@a1 by administrator (success) | zones:1
zones | delete SAFEZONE | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete SAFEZONE | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete SAFEZONE | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete SAFEZONE | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete SAFEZONE | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete SAFEZONE | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | delete UAV | a1 | owner | 200 | - | {deleted} | ZONE_DELETE@a1 by owner (success) | zones:1
zones | delete UAV | a1 | administrator | 200 | - | {deleted} | ZONE_DELETE@a1 by administrator (success) | zones:1
zones | delete UAV | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete UAV | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete UAV | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete UAV | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete UAV | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete UAV | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | delete BASE_RADAR | a1 | owner | 200 | - | {deleted} | ZONE_DELETE@a1 by owner (success) | zones:1
zones | delete BASE_RADAR | a1 | administrator | 200 | - | {deleted} | ZONE_DELETE@a1 by administrator (success) | zones:1
zones | delete BASE_RADAR | a1 | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete BASE_RADAR | a1 | gatekeeper | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete BASE_RADAR | a1 | player | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete BASE_RADAR | a1 | ownerC | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete BASE_RADAR | a1 | adminA2 | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete BASE_RADAR | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
zones | create SAFEZONE | a2 (same Discord server) | owner | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a2 by owner (success) | zones:1
zones | update SAFEZONE | a2 (same Discord server) | owner | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a2 by owner (success) | zones:1
zones | delete UAV | a2 (same Discord server) | owner | 200 | - | {deleted} | ZONE_DELETE@a2 by owner (success) | zones:1
zones | create SAFEZONE | a2 (same Discord server) | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | a2 (same Discord server) | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete UAV | a2 (same Discord server) | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create SAFEZONE | a2 (same Discord server) | adminA2 | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a2 by adminA2 (success) | zones:1
zones | update SAFEZONE | a2 (same Discord server) | adminA2 | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a2 by adminA2 (success) | zones:1
zones | delete UAV | a2 (same Discord server) | adminA2 | 200 | - | {deleted} | ZONE_DELETE@a2 by adminA2 (success) | zones:1
zones | create SAFEZONE | a2 (same Discord server) | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | a2 (same Discord server) | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete UAV | a2 (same Discord server) | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | zone of a1, path of a2 | owner | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | delete SAFEZONE | zone of a1, path of a2 | owner | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | update SAFEZONE | zone of a1, path of a2 | adminA2 | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | delete SAFEZONE | zone of a1, path of a2 | adminA2 | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | update SAFEZONE | zone of a2, path of a1 | administrator | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | delete SAFEZONE | zone of the other Discord server, path of a1 | owner | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | create SAFEZONE | path: organization A + installation c | owner | 404 | NOT_FOUND | error: installation not found | 0 | 0
zones | create SAFEZONE | path: organization C + installation a1 | ownerC | 404 | NOT_FOUND | error: installation not found | 0 | 0
zones | create UAV | c (own installation) | ownerC | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@c by ownerC (success) | zones:1
zones | create UAV | c | owner | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create UAV | c | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | zone already deleted | owner | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | delete SAFEZONE | zone already deleted | owner | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | update SAFEZONE | zone already deleted | moderator | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | delete SAFEZONE | zone already deleted | moderator | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | update SAFEZONE | zone already deleted | player | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | delete SAFEZONE | zone already deleted | player | 404 | NOT_FOUND | error: zone not found | 0 | 0
zones | update UAV | body asks for zoneType SAFEZONE | owner | 200 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a1 by owner (success) | zones:1
zones | create SAFEZONE | invalid body (radius 0) | moderator | 400 | INVALID_REQUEST | error: radius must be greater than 0 | 0 | 0
zones | create SAFEZONE | invalid body (radius 0) | player | 400 | INVALID_REQUEST | error: radius must be greater than 0 | 0 | 0
zones | create SAFEZONE | alert channel of the own Discord server | administrator | 201 | - | {alertChannelId,centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by administrator (success) | zones:1
zones | create SAFEZONE | alert channel of the other Discord server | administrator | 400 | VALIDATION_ERROR | error: pick a text channel in this Discord server | 0 | 0
zones | create SAFEZONE | alert channel that no longer exists | administrator | 400 | VALIDATION_ERROR | error: pick a text channel in this Discord server | 0 | 0
zones | create SAFEZONE | alert channel of the other Discord server | moderator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | update SAFEZONE | alert channel of the other Discord server | owner | 400 | VALIDATION_ERROR | error: pick a text channel in this Discord server | 0 | 0
zones | update SAFEZONE | alert channel of the own Discord server | owner | 200 | - | {alertChannelId,centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_UPDATE@a1 by owner (success) | zones:1
zones | create UAV | role mapping lowered to MODERATOR | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete SAFEZONE | role mapping lowered to MODERATOR | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create SAFEZONE | role mapping deleted | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | create SAFEZONE | role mapping restored | administrator | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by administrator (success) | zones:1
zones | create SAFEZONE | Discord role removed, roles read less than 15 s ago | administrator | 201 | - | {centerX,centerZ,cooldownSeconds,createdAt,enabled,id,name,radius,updatedAt,zoneType} | ZONE_CREATE@a1 by administrator (success) | zones:1
zones | create SAFEZONE | Discord role removed, roles read again | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
zones | delete UAV | Discord role removed, roles read again | administrator | 403 | ADMIN_FORBIDDEN | error: missing required permission | 0 | 0
player | stats | a1 | seen | 200 | - | {bountiesClaimed,bountyValue,deaths,faction,headshots,installationId,kd,kills,lastKill,lastSeenAt,longestKillMeters,longshots,playtimeSeconds,pveDeaths,pvpDeaths,pvpKd,tournamentTitle} | 0 | 0
player | stats | a1 | linkedOnly | 404 | NOT_FOUND | error: installation not found | 0 | 0
player | stats | a1 | player | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | stats | a1 | owner | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | stats | a1 | administrator | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | stats | a1 | seenC | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | stats | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
player | stats | a2 (same Discord server, never seen there) | seen | 404 | NOT_FOUND | error: installation not found | 0 | 0
player | stats | c (other Discord server) | seen | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | stats | c (own link and activity) | seenC | 200 | - | {bountiesClaimed,bountyValue,deaths,faction,headshots,installationId,kd,kills,lastKill,lastSeenAt,longestKillMeters,longshots,playtimeSeconds,pveDeaths,pvpDeaths,pvpKd,tournamentTitle} | 0 | 0
player | stats | unknown installation | seen | 404 | NOT_FOUND | error: installation not found | 0 | 0
player | ranked | a1 | seen | 200 | - | {boost,installationId,status} | 0 | 0
player | ranked | a1 | linkedOnly | 404 | NOT_FOUND | error: installation not found | 0 | 0
player | ranked | a1 | player | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | ranked | a1 | owner | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | ranked | a1 | administrator | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | ranked | a1 | seenC | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | ranked | a1 | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
player | ranked | a2 (same Discord server, never seen there) | seen | 404 | NOT_FOUND | error: installation not found | 0 | 0
player | ranked | c (other Discord server) | seen | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | ranked | c (own link and activity) | seenC | 200 | - | {boost,installationId,status} | 0 | 0
player | ranked | unknown installation | seen | 404 | NOT_FOUND | error: installation not found | 0 | 0
player | stats | a1 after its game server was removed | seen | 404 | NOT_FOUND | error: installation not found | 0 | 0
player | ranked | a1 after its game server was removed | seen | 404 | NOT_FOUND | error: installation not found | 0 | 0
player | stats | a2 after a kill there | seen | 200 | - | {bountiesClaimed,bountyValue,deaths,faction,headshots,installationId,kd,kills,lastKill,lastSeenAt,longestKillMeters,longshots,playtimeSeconds,pveDeaths,pvpDeaths,pvpKd,tournamentTitle} | 0 | 0
player | ranked | a2 after a kill there | seen | 200 | - | {boost,installationId,status} | 0 | 0
player | stats | a1 after the link stopped being verified | seen | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
player | ranked | a1 after the link stopped being verified | seen | 409 | PLAYER_IDENTITY_REQUIRED | error: a verified DayZ link is required | 0 | 0
channels | setup (PUT channels) | a1, own channels | owner | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1 installations:1
channels | setup (PUT channels) | a1, own channels | orgAdmin | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1
channels | setup (PUT channels) | a1, own channels | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a1, own channels | administrator | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1
channels | setup (PUT channels) | a1, own channels | moderator | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a1, own channels | gatekeeper | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a1, own channels | player | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a1, own channels | adminA2 | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a1, own channels | ownerC | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a1, own channels | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
channels | setup (PUT channels) | a2 (same Discord server), the channels a1 uses | owner | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1
channels | setup (PUT channels) | a2 (same Discord server), the channels a1 uses | orgAdmin | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1
channels | setup (PUT channels) | a2 (same Discord server), the channels a1 uses | administrator | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a2 (same Discord server), the channels a1 uses | adminA2 | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1
channels | setup (PUT channels) | a2 (same Discord server), the channels a1 uses | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a1, killfeed channel of the other Discord server | owner | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | setup (PUT channels) | a1, admin channel of the other Discord server | administrator | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | setup (PUT channels) | a1, channel that does not exist | owner | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | setup (PUT channels) | a1, killfeed channel of the other Discord server | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | c (own installation, own channel) | ownerC | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1 installations:1
channels | setup (PUT channels) | c, channel of the first Discord server | ownerC | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | setup (PUT channels) | path: organization A + installation c | owner | 404 | NOT_FOUND | error: installation not found | 0 | 0
channels | setup (PUT channels) | path: organization C + installation a1 | ownerC | 404 | NOT_FOUND | error: installation not found | 0 | 0
channels | setup (PUT channels) | a1, channel deleted after the page loaded | owner | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | setup (PUT channels) | a1, killfeed left empty | owner | 400 | INVALID_REQUEST | error: killfeedChannelId is required | 0 | 0
channels | setup (PUT channels) | a2 READY, killfeed moved to another own channel | owner | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1 installations:1
channels | setup (PUT channels) | a2, killfeed moved back | owner | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1
channels | route save (PUT channel-routes) | a1, own channels | owner | 200 | - | {routes} | 0 | routes:2 progress:1
channels | route save (PUT channel-routes) | a1, own channels | orgAdmin | 200 | - | {routes} | 0 | routes:2 progress:1
channels | route save (PUT channel-routes) | a1, own channels | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, own channels | administrator | 200 | - | {routes} | 0 | routes:2 progress:1
channels | route save (PUT channel-routes) | a1, own channels | moderator | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, own channels | gatekeeper | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, own channels | player | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, own channels | adminA2 | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, own channels | ownerC | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, own channels | anonymous | 401 | UNAUTHORIZED | error: missing acting user | 0 | 0
channels | route save (PUT channel-routes) | a2 (same Discord server), the channels a1 uses | owner | 200 | - | {routes} | 0 | routes:2 progress:1
channels | route save (PUT channel-routes) | a2 (same Discord server), the channels a1 uses | orgAdmin | 200 | - | {routes} | 0 | routes:2 progress:1
channels | route save (PUT channel-routes) | a2 (same Discord server), the channels a1 uses | administrator | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a2 (same Discord server), the channels a1 uses | adminA2 | 200 | - | {routes} | 0 | routes:2 progress:1
channels | route save (PUT channel-routes) | a2 (same Discord server), the channels a1 uses | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, killfeed channel of the other Discord server | owner | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | route save (PUT channel-routes) | a1, admin channel of the other Discord server | administrator | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | route save (PUT channel-routes) | a1, channel that does not exist | owner | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | route save (PUT channel-routes) | a1, killfeed channel of the other Discord server | orgMember | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | c (own installation, own channel) | ownerC | 200 | - | {routes} | 0 | routes:1 progress:1
channels | route save (PUT channel-routes) | c, channel of the first Discord server | ownerC | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | route save (PUT channel-routes) | path: organization A + installation c | owner | 404 | NOT_FOUND | error: installation not found | 0 | 0
channels | route save (PUT channel-routes) | path: organization C + installation a1 | ownerC | 404 | NOT_FOUND | error: installation not found | 0 | 0
channels | route save (PUT channel-routes) | a1, channel deleted after the page loaded | owner | 400 | INVALID_REQUEST | error: one or more selected channels do not belong to this Discord server | 0 | 0
channels | route save (PUT channel-routes) | a1, killfeed left empty | owner | 400 | INVALID_REQUEST | error: a killfeed channel is required | 0 | 0
channels | route save (PUT channel-routes) | a2 READY, killfeed moved to another own channel | owner | 200 | - | {routes} | 0 | routes:1 progress:1 installations:1
channels | route save (PUT channel-routes) | a2, killfeed moved back | owner | 200 | - | {routes} | 0 | routes:1 progress:1
channels | route save (PUT channel-routes) | a1, unknown route key | owner | 400 | INVALID_REQUEST | error: unknown route key: NOT_A_ROUTE | 0 | 0
channels | route save (PUT channel-routes) | a1, unknown route key | player | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, remove ADMIN_LOGS | owner | 200 | - | {routes} | 0 | routes:1 progress:1
channels | route save (PUT channel-routes) | a1, remove ADMIN_LOGS again (already gone) | owner | 200 | - | {routes} | 0 | progress:1
channels | route save (PUT channel-routes) | a1, no routes in the body | owner | 400 | INVALID_REQUEST | error: routes is required | 0 | 0
channels | route save (PUT channel-routes) | a1, staff with the ADMINISTRATOR role (reads and caches the Discord roles) | administrator | 200 | - | {routes} | 0 | routes:1 progress:1
channels | setup (PUT channels) | a1, organization membership removed | orgAdmin | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | setup (PUT channels) | a1, Discord role removed, roles read less than 15 s ago | administrator | 200 | - | {adminLogChannelId,killfeedChannelId,leaderboardChannelId,playerStatusChannelId} | 0 | settings:1 progress:1
channels | route save (PUT channel-routes) | a1, organization membership removed | orgAdmin | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, Discord role removed, roles read less than 15 s ago | administrator | 200 | - | {routes} | 0 | routes:2 progress:1
channels | setup (PUT channels) | a1, Discord role removed, roles read again | administrator | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
channels | route save (PUT channel-routes) | a1, Discord role removed, roles read again | administrator | 403 | FORBIDDEN | error: OWNER or ADMIN role required | 0 | 0
`
