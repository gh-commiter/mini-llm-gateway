package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
)

func migrate29(tx *sql.Tx) error {
	_, e := tx.Exec(`CREATE TABLE kb_article_keys(
 project_id INTEGER NOT NULL REFERENCES projects(id), article_key TEXT NOT NULL,
 note_id INTEGER NOT NULL REFERENCES notes(id) ON DELETE CASCADE,
 note_revision INTEGER NOT NULL, source_digest TEXT NOT NULL,
 PRIMARY KEY(project_id,article_key), UNIQUE(note_id));
 CREATE INDEX article_key_lookup ON kb_article_keys(article_key,project_id);`)
	return e
}

func migrate31(tx *sql.Tx) error {
	_, e := tx.Exec(`ALTER TABLE notes ADD COLUMN article_key TEXT NOT NULL DEFAULT '';
 ALTER TABLE kb_submissions ADD COLUMN article_key TEXT NOT NULL DEFAULT '';`)
	return e
}

func publishDirectArticleKey(tx *sql.Tx, project, note, revision int64, in NoteInput) error {
	title := in.Title
	if in.ArticleKeySet && in.ArticleKey == "" {
		title = "" // An explicit removal must not fall back to the title.
	}
	return publishArticleKey(tx, project, note, revision, in.Class, title, in.Body, in.ArticleKey)
}

// Direct writes and reviewed publication share the binding rules. Exact-key titles remain compatible.
func publishArticleKey(tx *sql.Tx, project, note, revision int64, class Class, title, body, key string) error {
	if _, e := tx.Exec(`DELETE FROM kb_article_keys WHERE note_id=?`, note); e != nil {
		return e
	}
	if key == "" {
		key = title
	}
	if class != Structure || !graphArticleKey.MatchString(key) || isSegment(project) {
		return nil
	}
	var existing int64
	e := tx.QueryRow(`SELECT note_id FROM kb_article_keys WHERE project_id=? AND article_key=?`, project, key).Scan(&existing)
	if e == nil {
		return ErrInvalid{"conflicting article key"}
	}
	if e != sql.ErrNoRows {
		return e
	}
	digest := sha256.Sum256([]byte(body))
	_, e = tx.Exec(`INSERT INTO kb_article_keys(project_id,article_key,note_id,note_revision,source_digest) VALUES(?,?,?,?,?)`, project, key, note, revision, hex.EncodeToString(digest[:]))
	return e
}

type GraphArticle struct {
	Status    string `json:"status"`
	Notes     []Note `json:"notes,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

func (s *Store) resolveGraphArticle(ctx context.Context, p Principal, key string) (out GraphArticle, err error) {
	out.Status = "not_found"
	if !graphArticleKey.MatchString(key) {
		return out, nil
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		if e := checkPrincipal(tx, p); e != nil {
			return e
		}
		// Membership is tested in the note's own project, before loading any note metadata.
		rows, e := tx.QueryContext(ctx, `SELECT k.note_id,k.source_digest FROM kb_article_keys k
   JOIN memberships m ON m.project_id=k.project_id AND m.user_id=?
   JOIN notes n ON n.id=k.note_id AND n.project_id=k.project_id AND n.revision=k.note_revision
   WHERE k.article_key=? AND k.project_id<? AND n.class='structure' AND (n.article_key=k.article_key OR (n.article_key='' AND n.title=k.article_key))
   ORDER BY k.project_id LIMIT 21`, p.UserID, key, segmentBase)
		if e != nil {
			return e
		}
		type binding struct {
			id     int64
			digest string
		}
		var bindings []binding
		for rows.Next() {
			var b binding
			if e = rows.Scan(&b.id, &b.digest); e != nil {
				rows.Close()
				return e
			}
			bindings = append(bindings, b)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if s.graphArticleBindingsLoaded != nil {
			s.graphArticleBindingsLoaded()
		}
		// No total or cross-project count. Only authorized current bindings can appear.
		budget := 0
		for _, b := range bindings {
			n, e := getNote(tx, b.id)
			if e != nil {
				return e
			}
			digest := sha256.Sum256([]byte(n.Body))
			if hex.EncodeToString(digest[:]) != b.digest {
				continue
			}
			if len(out.Notes) == 20 {
				out.Truncated = true
				break
			}
			raw, e := json.Marshal(n)
			if e != nil {
				return e
			}
			if budget+len(raw) > graphResultBytes/2 {
				out.Truncated = true
				break
			}
			budget += len(raw)
			out.Notes = append(out.Notes, n)
		}
		if len(out.Notes) > 0 {
			out.Status = "resolved"
		}
		return nil
	})
	if err != nil {
		return GraphArticle{}, err
	}
	// Fresh reads hide notes whose membership was removed while loading.
	for _, n := range out.Notes {
		if e := s.graphMember(ctx, p, n.ProjectID); e != nil {
			if e == ErrNoProjectAccess {
				return GraphArticle{Status: "not_found"}, nil
			}
			return GraphArticle{}, e
		}
	}
	return
}
