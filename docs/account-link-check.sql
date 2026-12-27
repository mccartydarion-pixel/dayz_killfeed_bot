-- Account Link 2.0: read-only check of existing links. Run it before and after switching a
-- community on and compare: only new links may differ. It changes nothing.
BEGIN READ ONLY;

SELECT c.guild_name AS community, count(*) FILTER (WHERE l.status='VERIFIED') AS linked, count(*) FILTER (WHERE l.status<>'VERIFIED') AS other_rows
FROM player_links l LEFT JOIN discord_guild_connections c ON c.guild_id=l.guild_id GROUP BY 1 ORDER BY 2 DESC;

-- Expected: no rows. One player with two owners, or one member with two players.
SELECT 'player with two owners' AS problem, guild_id, player_id::text AS who FROM player_links WHERE status='VERIFIED' GROUP BY 2,3 HAVING count(*)>1
UNION ALL
SELECT 'member with two players', guild_id, discord_user_id FROM player_links WHERE status='VERIFIED' GROUP BY 2,3 HAVING count(*)>1;

-- Expected: no rows. A link whose player belongs to another community.
SELECT l.guild_id, l.player_id FROM player_links l JOIN players p ON p.id=l.player_id WHERE p.guild_id<>l.guild_id;

-- Faction seats that name another player than the member's link (left by the old linking).
SELECT m.faction_id, m.id AS member_row, m.player_id AS seat_player, l.player_id AS linked_player
FROM hub_faction_members m JOIN app_users u ON u.id=m.user_id JOIN installations i ON i.id=m.installation_id
JOIN discord_guild_connections c ON c.id=i.discord_guild_connection_id
LEFT JOIN player_links l ON l.guild_id=c.guild_id AND l.discord_user_id=u.discord_user_id AND l.status='VERIFIED'
WHERE m.player_id IS NOT NULL AND m.player_id IS DISTINCT FROM l.player_id;

-- Totals that linking must never move. Compare them only while nobody plays or buys.
SELECT (SELECT count(*) FROM players) AS players, (SELECT count(*) FROM kills) AS kills, (SELECT count(*) FROM player_points) AS wallets,
       (SELECT COALESCE(sum(balance),0) FROM player_points) AS points;

ROLLBACK;
