package database

// CurrentProjectMembers is the one definition of "current member of a
// project": a membership that has not been removed and whose account is still
// active. It is a parenthesised sub-select with every project_members column;
// give it an alias and use it in place of the table:
//
//	`SELECT pm.id FROM ` + database.CurrentProjectMembers + ` pm WHERE …`
//
// Every query that grants access, picks a recipient or resolves a caller must
// read members through it. users.deleted_at is the only deactivation flag Paca
// has: an admin delete and an account disabled upstream (nexussync) both set
// it. Read project_members directly only to attribute history (who wrote an
// old comment) or to keep a foreign key intact.
const CurrentProjectMembers = `(
	SELECT m.*
	FROM project_members m
	LEFT JOIN users mu ON mu.id = m.user_id AND mu.deleted_at IS NULL
	LEFT JOIN agents ma ON ma.id = m.agent_id AND ma.deleted_at IS NULL
	WHERE m.deleted_at IS NULL AND (mu.id IS NOT NULL OR ma.id IS NOT NULL)
)`
