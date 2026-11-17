package db

// Lessons: cross-task experience (安全底座④). The writeup agent saves a few
// reusable lessons when a task closes; new tasks query them by scope tags so
// failure routes and effective techniques survive past the task that learned
// them. Deliberately minimal: LIKE matching on the free-text scope column
// instead of a strict taxonomy.

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Lesson is one reusable entry. Kind distinguishes what worked from what
// didn't: 'technique' = a method that produced evidence; 'failure_route' = an
// approach to avoid (with its applicable conditions); 'lesson' = anything else.
type Lesson struct {
	ID        int64     `json:"id"`
	TaskID    *int64    `json:"task_id,omitempty"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Scope     string    `json:"scope"` // comma/space tags: web, sqli, pwn, crypto, reverse, forensics…
	Kind      string    `json:"kind"`
	UseCount  int64     `json:"use_count"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SaveLesson inserts one lesson and returns its id. Same task + same title
// updates instead of duplicating (retries of a writeup run shouldn't pile up).
func (d *DB) SaveLesson(l Lesson) (int64, error) {
	l.Title = strings.TrimSpace(l.Title)
	l.Body = strings.TrimSpace(l.Body)
	if l.Title == "" || l.Body == "" {
		return 0, fmt.Errorf("lesson 需要非空 title/body")
	}
	if l.Kind == "" {
		l.Kind = "lesson"
	}
	res, err := d.Exec(`
INSERT INTO lessons(task_id, title, body, scope, kind)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (task_id, title) WHERE task_id IS NOT NULL DO NOTHING`,
		l.TaskID, l.Title, l.Body, l.Scope, l.Kind)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n == 1 {
		return res.LastInsertId()
	}
	// Duplicate (same task + title): return the existing row's id.
	var id int64
	err = d.QueryRow(`SELECT id FROM lessons WHERE task_id IS $1 AND title=$2`, l.TaskID, l.Title).Scan(&id)
	return id, err
}

// ListLessons returns the newest lessons first, bounded.
func (d *DB) ListLessons(limit int) ([]Lesson, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.Query(`SELECT id, task_id, title, body, scope, kind, use_count, created_at, updated_at
		FROM lessons ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanLessons(rows)
}

// RelevantLessons returns lessons whose scope/tags intersect any of the given
// keywords (tag match on the scope column), newest first, most-used first for
// ties. No keywords → newest N as a cold-start pool. Each returned row has its
// use_count incremented (recall is what keeps good lessons ranked).
func (d *DB) RelevantLessons(tags []string, limit int) ([]Lesson, error) {
	if limit <= 0 {
		limit = 8
	}
	var out []Lesson
	var err error
	if len(tags) == 0 {
		out, err = d.ListLessons(limit)
	} else {
		conds, args := buildLessonTagConds(tags)
		rows, e := d.Query(`SELECT id, task_id, title, body, scope, kind, use_count, created_at, updated_at
			FROM lessons WHERE `+conds+` ORDER BY use_count DESC, id DESC LIMIT $`+fmt.Sprint(len(args)+1),
			append(args, limit)...)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		out, err = scanLessons(rows)
	}
	if err != nil || len(out) == 0 {
		return out, err
	}
	ids := make([]int64, len(out))
	for i, l := range out {
		ids[i] = l.ID
	}
	_, _ = d.Exec(`UPDATE lessons SET use_count = use_count + 1 WHERE id IN (` + int64List(ids) + `)`)
	return out, nil
}

// buildLessonTagConds turns tag keywords into OR'd LIKE conditions on scope +
// title. Tags are normalized (lowercase, trimmed); a tag matching as a
// space-separated whole word in scope is the primary signal, title substring
// the fallback so unscooped lessons still surface on exact keyword hits.
func buildLessonTagConds(tags []string) (string, []any) {
	var conds []string
	var args []any
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		args = append(args, "%"+t+"%")
		conds = append(conds, fmt.Sprintf("(scope LIKE $%d ESCAPE '\\' OR title LIKE $%d ESCAPE '\\')",
			len(args), len(args)))
	}
	if len(conds) == 0 {
		return "1=1", nil
	}
	return strings.Join(conds, " OR "), args
}

func scanLessons(rows *sql.Rows) ([]Lesson, error) {
	var out []Lesson
	for rows.Next() {
		var l Lesson
		if err := rows.Scan(&l.ID, &l.TaskID, &l.Title, &l.Body, &l.Scope, &l.Kind, &l.UseCount, &l.CreatedAt, &l.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func int64List(ids []int64) string {
	parts := make([]string, len(ids))
	for i, v := range ids {
		parts[i] = fmt.Sprintf("%d", v)
	}
	return strings.Join(parts, ",")
}

// DeleteLesson removes one entry (UI row delete).
func (d *DB) DeleteLesson(id int64) (bool, error) {
	res, err := d.Exec(`DELETE FROM lessons WHERE id=$1`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
