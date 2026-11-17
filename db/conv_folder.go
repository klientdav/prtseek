package db

// Task folders (任务夹): a human-facing grouping of conversations.
//
// Deliberately NOT the `tasks` table. That table is the pentest engine's unit of
// work — it owns an exploration graph, worker intents and a lifecycle state
// machine. This is a folder: a name, a list of conversations, and a free-form
// clue page the operator writes while solving. Conflating the two would mean a
// challenge folder could be "paused" or "time out", which is meaningless here.
//
// Folder membership is flat (a conversation belongs to at most one folder).
// The delegation tree is a separate axis: a child conversation inherits its
// parent's folder, so a whole triage→command→solver tree shows up under the one
// folder the operator created. That inheritance is materialised at delegation
// time (see server/agent_workflows.go) rather than resolved by walking parents,
// so a folder query stays a single indexed join.

import (
	"database/sql"
	"strings"
	"time"
)

// ConvFolder is one task folder.
type ConvFolder struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	// ClueMarkdown is the operator's clue page: free-form Markdown, rendered in
	// the folder view. Images are referenced as /api/clue-assets/<id>/<file>.
	ClueMarkdown string     `json:"clue_markdown"`
	Pinned       bool       `json:"pinned"`
	PinnedAt     *time.Time `json:"pinned_at,omitempty"`
	ArchivedAt   *time.Time `json:"archived_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	// ConversationCount is derived, not stored (see ListConvFolders).
	ConversationCount int `json:"conversation_count"`
}

const convFolderCols = `id, name, description, clue_markdown, pinned_at, archived_at, created_at, updated_at`

func scanConvFolder(row interface{ Scan(...any) error }) (ConvFolder, error) {
	var f ConvFolder
	var pinned, archived sql.NullTime
	err := row.Scan(&f.ID, &f.Name, &f.Description, &f.ClueMarkdown, &pinned, &archived, &f.CreatedAt, &f.UpdatedAt)
	if pinned.Valid {
		f.Pinned = true
		f.PinnedAt = &pinned.Time
	}
	if archived.Valid {
		f.ArchivedAt = &archived.Time
	}
	return f, err
}

// EnsureConvFolders creates the tables (idempotent; called at startup).
func (d *DB) EnsureConvFolders() error {
	_, err := d.Exec(`CREATE TABLE IF NOT EXISTS conv_folders (
	 id INTEGER PRIMARY KEY AUTOINCREMENT,
	 name TEXT NOT NULL DEFAULT '',
	 description TEXT NOT NULL DEFAULT '',
	 clue_markdown TEXT NOT NULL DEFAULT '',
	 pinned_at DATETIME,
	 archived_at DATETIME,
	 created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f','now')),
	 updated_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f','now')))`)
	if err != nil {
		return err
	}
	if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS conv_folder_items (
	 folder_id BIGINT NOT NULL REFERENCES conv_folders(id) ON DELETE CASCADE,
	 conversation_id BIGINT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
	 created_at DATETIME NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f','now')),
	 PRIMARY KEY (folder_id, conversation_id))`); err != nil {
		return err
	}
	// A conversation may be in at most one folder; the unique index makes the
	// "move to another folder" path a plain delete+insert instead of a scan.
	if _, err := d.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_conv_folder_items_conv ON conv_folder_items(conversation_id)`); err != nil {
		return err
	}
	return nil
}

// ListConvFolders returns folders newest-first, pinned first, with how many
// conversations each holds. Archived folders are excluded unless asked for.
func (d *DB) ListConvFolders(includeArchived bool) ([]ConvFolder, error) {
	where := `WHERE archived_at IS NULL`
	if includeArchived {
		where = ``
	}
	rows, err := d.Query(`SELECT ` + convFolderCols + `,
	 (SELECT count(*) FROM conv_folder_items i WHERE i.folder_id=conv_folders.id)
	 FROM conv_folders ` + where + `
	 ORDER BY (pinned_at IS NOT NULL) DESC, pinned_at DESC NULLS LAST, updated_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConvFolder{}
	for rows.Next() {
		var f ConvFolder
		var pinned, archived sql.NullTime
		if err := rows.Scan(&f.ID, &f.Name, &f.Description, &f.ClueMarkdown, &pinned, &archived,
			&f.CreatedAt, &f.UpdatedAt, &f.ConversationCount); err != nil {
			return nil, err
		}
		if pinned.Valid {
			f.Pinned = true
			f.PinnedAt = &pinned.Time
		}
		if archived.Valid {
			f.ArchivedAt = &archived.Time
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetConvFolder returns one folder (nil, nil when absent).
func (d *DB) GetConvFolder(id int64) (*ConvFolder, error) {
	f, err := scanConvFolder(d.QueryRow(`SELECT `+convFolderCols+` FROM conv_folders WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = d.QueryRow(`SELECT count(*) FROM conv_folder_items WHERE folder_id=$1`, id).Scan(&f.ConversationCount)
	return &f, nil
}

// CreateConvFolder opens a folder with a name.
func (d *DB) CreateConvFolder(name, description string) (*ConvFolder, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "新任务"
	}
	f, err := scanConvFolder(d.QueryRow(`INSERT INTO conv_folders(name, description) VALUES($1,$2)
	 RETURNING `+convFolderCols, name, description))
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// UpdateConvFolder applies a partial mutation. Nil fields are left alone.
func (d *DB) UpdateConvFolder(id int64, name, description, clue *string, pinned *bool) (*ConvFolder, error) {
	if name != nil {
		if _, err := d.Exec(`UPDATE conv_folders SET name=$2, updated_at=(strftime('%Y-%m-%d %H:%M:%f','now')) WHERE id=$1`, id, *name); err != nil {
			return nil, err
		}
	}
	if description != nil {
		if _, err := d.Exec(`UPDATE conv_folders SET description=$2, updated_at=(strftime('%Y-%m-%d %H:%M:%f','now')) WHERE id=$1`, id, *description); err != nil {
			return nil, err
		}
	}
	if clue != nil {
		// The clue page is a document, not a status field: editing it must NOT
		// bump updated_at, or the folder would jump to the top of the list every
		// time the operator jots a line.
		if _, err := d.Exec(`UPDATE conv_folders SET clue_markdown=$2 WHERE id=$1`, id, *clue); err != nil {
			return nil, err
		}
	}
	if pinned != nil {
		if *pinned {
			_, err := d.Exec(`UPDATE conv_folders SET pinned_at=(strftime('%Y-%m-%d %H:%M:%f','now')) WHERE id=$1`, id)
			if err != nil {
				return nil, err
			}
		} else {
			if _, err := d.Exec(`UPDATE conv_folders SET pinned_at=NULL WHERE id=$1`, id); err != nil {
				return nil, err
			}
		}
	}
	return d.GetConvFolder(id)
}

// AppendClueMarkdown appends a section to a folder's clue page.
//
// Append, never replace: the page is the run's accumulated record, and a model
// that could rewrite the whole document would be able to erase it in one
// confused turn. Deliberately does NOT bump updated_at — the clue page is a
// document, not a status field, and editing it must not reorder the task list.
func (d *DB) AppendClueMarkdown(folderID int64, entry string) error {
	if strings.TrimSpace(entry) == "" {
		return nil
	}
	_, err := d.Exec(`UPDATE conv_folders
	 SET clue_markdown = clue_markdown || $2
	 WHERE id=$1`, folderID, entry)
	return err
}

// DeleteConvFolder removes a folder. Its conversations are NOT deleted — they
// fall back to "unfiled", because a folder is a view over conversations, not
// their owner. Deleting someone's thread because they tidied a folder would be
// a data-loss bug.
func (d *DB) DeleteConvFolder(id int64) error {
	_, err := d.Exec(`DELETE FROM conv_folders WHERE id=$1`, id)
	return err
}

// SetConversationFolder puts a conversation in a folder (folderID 0 = unfile it).
// At most one folder per conversation, enforced by a unique index.
func (d *DB) SetConversationFolder(convID, folderID int64) error {
	if folderID <= 0 {
		_, err := d.Exec(`DELETE FROM conv_folder_items WHERE conversation_id=$1`, convID)
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM conv_folder_items WHERE conversation_id=$1`, convID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO conv_folder_items(folder_id, conversation_id) VALUES($1,$2)`, folderID, convID); err != nil {
		return err
	}
	return tx.Commit()
}

// SetConversationFolderIfUnfiled is the delegation-time helper: a child joins its
// parent's folder only when the parent is in one AND the child has no folder yet.
// A child that was already filed explicitly keeps that filing.
func (d *DB) SetConversationFolderIfUnfiled(convID, folderID int64) error {
	if folderID <= 0 {
		return nil
	}
	_, err := d.Exec(`INSERT INTO conv_folder_items(folder_id, conversation_id)
	 SELECT $1,$2 WHERE NOT EXISTS (SELECT 1 FROM conv_folder_items WHERE conversation_id=$2)
	 ON CONFLICT (conversation_id) DO NOTHING`, folderID, convID)
	return err
}

// ConversationFolderMap returns conversation_id → folder_id for every filed
// conversation, so the sidebar can build the folder → conversation tree without
// one query per folder.
func (d *DB) ConversationFolderMap() (map[int64]int64, error) {
	rows, err := d.Query(`SELECT conversation_id, folder_id FROM conv_folder_items`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var conv, folder int64
		if err := rows.Scan(&conv, &folder); err != nil {
			return nil, err
		}
		out[conv] = folder
	}
	return out, rows.Err()
}

// ConversationFolder returns the folder a conversation belongs to (0 = none).
func (d *DB) ConversationFolder(convID int64) int64 {
	var folder int64
	if err := d.QueryRow(`SELECT folder_id FROM conv_folder_items WHERE conversation_id=$1`, convID).Scan(&folder); err != nil {
		return 0
	}
	return folder
}
