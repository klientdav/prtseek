package db

// Shared evidence board (架构层): every agent in one delegation tree reads and
// writes the SAME objective-observation log, but nothing writes conclusions
// into it.
//
// Why the split matters: a parent that hands a child its conclusion ("this is
// an Android UE pak, flag is in the UMG widget") makes the child a rubber stamp
// — it will rationalize the parent's guess instead of checking it. A parent
// that hands the child the raw observations ("p.bin starts with 0x4F 0x5E …,
// strings hits 3 UE names, listed at path X") lets the child reach an
// independent conclusion, and disagreement between them is real information.
//
// So the board stores observations (things measured, read, decoded, hashed,
// captured) and never verdicts. The tool descriptions enforce that framing, and
// the schema has no "conclusion" field on purpose.

import (
	"database/sql"
	"strings"
	"time"
)

// SharedEvidence is one objective observation recorded by one agent in a tree.
type SharedEvidence struct {
	ID        int64     `json:"id"`
	RootID    int64     `json:"root_id"`
	AuthorID  int64     `json:"author_conversation_id"`
	AuthorKey string    `json:"author_agent_key"`
	Kind      string    `json:"kind"` // file|bytes|network|crypto|tool|other
	Claim     string    `json:"claim"`
	Refs      string    `json:"refs"` // absolute paths / commands / values to re-check
	CreatedAt time.Time `json:"created_at"`
}

// EnsureSharedEvidence creates the table (idempotent; called at startup).
func (d *DB) EnsureSharedEvidence() error {
	if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS shared_evidence (
	 id INTEGER PRIMARY KEY AUTOINCREMENT,
	 root_id BIGINT NOT NULL,
	 author_id BIGINT NOT NULL,
	 author_key TEXT NOT NULL DEFAULT '',
	 kind TEXT NOT NULL DEFAULT '',
	 claim TEXT NOT NULL,
	 refs TEXT NOT NULL DEFAULT '',
	 created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f','now')))`); err != nil {
		return err
	}
	_, err := d.Exec(`CREATE INDEX IF NOT EXISTS idx_shared_evidence_root ON shared_evidence(root_id, id)`)
	return err
}

// ConversationRoot walks conversation_delegations upward to the top ancestor of
// convID. A conversation with no parent is its own root.
func (d *DB) ConversationRoot(convID int64) int64 {
	var root int64
	err := d.QueryRow(`WITH RECURSIVE lineage(id) AS (
	 SELECT $1
	 UNION
	 SELECT dv.parent_id FROM conversation_delegations dv JOIN lineage l ON dv.child_id=l.id
	) SELECT id FROM lineage WHERE id NOT IN (SELECT child_id FROM conversation_delegations) LIMIT 1`, convID).Scan(&root)
	if err != nil || root == 0 {
		return convID
	}
	return root
}

// AppendSharedEvidence records one observation. Identical (root, claim) rows are
// not duplicated — two agents observing the same fact is confirmation, not two
// entries. Returns the stored row and whether it was newly inserted.
func (d *DB) AppendSharedEvidence(e SharedEvidence) (*SharedEvidence, bool, error) {
	e.Claim = strings.TrimSpace(e.Claim)
	if e.Claim == "" {
		return nil, false, sql.ErrNoRows
	}
	if e.RootID == 0 {
		e.RootID = e.AuthorID
	}
	var existingID int64
	err := d.QueryRow(`SELECT id FROM shared_evidence WHERE root_id=$1 AND claim=$2 LIMIT 1`, e.RootID, e.Claim).Scan(&existingID)
	if err == nil {
		// Already recorded: return the row, but bump its author trail is unnecessary.
		row := e
		row.ID = existingID
		return &row, false, nil
	}
	if err != sql.ErrNoRows {
		return nil, false, err
	}
	row := d.QueryRow(`INSERT INTO shared_evidence(root_id,author_id,author_key,kind,claim,refs)
	 VALUES($1,$2,$3,$4,$5,$6) RETURNING id, created_at`,
		e.RootID, e.AuthorID, e.AuthorKey, e.Kind, e.Claim, e.Refs)
	if err := row.Scan(&e.ID, &e.CreatedAt); err != nil {
		return nil, false, err
	}
	return &e, true, nil
}

// ListSharedEvidence returns a tree's observations, oldest first, capped.
func (d *DB) ListSharedEvidence(rootID int64, limit int) ([]SharedEvidence, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := d.Query(`SELECT id, root_id, author_id, COALESCE(author_key,''), COALESCE(kind,''),
	 claim, COALESCE(refs,''), created_at FROM shared_evidence WHERE root_id=$1 ORDER BY id LIMIT $2`, rootID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SharedEvidence{}
	for rows.Next() {
		var e SharedEvidence
		if err := rows.Scan(&e.ID, &e.RootID, &e.AuthorID, &e.AuthorKey, &e.Kind, &e.Claim, &e.Refs, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
