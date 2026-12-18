package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Scope tokens let MATCH intersect permitted projects/classes/authors in the index.
const searchInsert = `INSERT INTO note_search(rowid,title,body,scope)
 SELECT id,title,body,'p'||project_id||'c'||class||' p'||project_id||'c'||class||'u'||CASE WHEN imported=0 THEN author_id ELSE 0 END FROM notes`

func migrate12(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE VIRTUAL TABLE note_search USING fts5(title,body,scope, tokenize='unicode61'); ` + strings.Replace(searchInsert, "CASE WHEN imported=0 THEN author_id ELSE 0 END", "author_id", 1))
	return err
}

// Explicit writes work with trusted_schema=0; virtual-table triggers do not.
func syncSearch(tx *sql.Tx, id int64) error {
	// All note mutations pass here; a binding stays while its note still claims the key (a stale revision stays reserved; resolution checks revision and digest).
	if _, err := tx.Exec(`DELETE FROM kb_article_keys WHERE note_id=? AND NOT EXISTS
 (SELECT 1 FROM notes n WHERE n.id=note_id AND n.project_id=kb_article_keys.project_id
 AND n.class='structure'
 AND (n.article_key=kb_article_keys.article_key OR (n.article_key='' AND n.title=kb_article_keys.article_key)))`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE notes SET article_key='' WHERE id=? AND class<>'structure'`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM note_search WHERE rowid=?`, id); err != nil {
		return err
	}
	_, err := tx.Exec(searchInsert+` WHERE id=?`, id)
	return err
}

// ftsSecureDelete turns on FTS5's own secure-delete for the two full-text tables (SQLite 3.42 or newer: the driver embeds a
// newer one): without it a deleted note's words stay in the tables' shadow pages even with the database's secure_delete. It is a
// persistent option kept in the table's own _config row: data, not schema, so no migration is needed and the schema checks of
// a restore do not see it. Idempotent: it writes only while the option is not set (at every open, and after a rebuild).
func ftsSecureDelete(tx *sql.Tx) error {
	for _, t := range []string{"note_search", "upstream_mirror_search"} {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name=?`, t).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		var v int64
		if err := tx.QueryRow(`SELECT coalesce((SELECT v FROM ` + t + `_config WHERE k='secure-delete'),0)`).Scan(&v); err != nil {
			return err
		}
		if v == 1 {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO ` + t + `(` + t + `, rank) VALUES('secure-delete', 1)`); err != nil {
			return err
		}
	}
	return nil
}

// ftsBulk runs fn, which deletes the WHOLE content (or a whole link's rows) of an FTS5 table, with the table's secure-delete option
// off: with it on, a bulk delete is roughly quadratic (2000 notes of 400 words: 3 s instead of 0.1 s). A merge ('optimize') follows,
// which drops the deleted postings from the segments and frees their pages, and the database's own secure_delete zeroes freed pages,
// so the deleted text does not stay in the file. All in the caller's transaction: the option row changes back with it, a crash or an
// error leaves it as it was, and ftsSecureDelete at open sets it again in any case. Deletes of single rows keep the option on.
func ftsBulk(tx *sql.Tx, table string, fn func() error) error {
	set := func(v int) error {
		_, err := tx.Exec(`INSERT INTO `+table+`(`+table+`, rank) VALUES('secure-delete', ?)`, v)
		return err
	}
	if err := set(0); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO ` + table + `(` + table + `) VALUES('optimize')`); err != nil {
		return err
	}
	return set(1)
}

// rebuildSearch replaces every posting with one built from the notes.
func rebuildSearch(tx *sql.Tx) error {
	if err := ftsSecureDelete(tx); err != nil {
		return err
	}
	if err := ftsBulk(tx, "note_search", func() error {
		_, err := tx.Exec(`DELETE FROM note_search; ` + searchInsert)
		return err
	}); err != nil {
		return err
	}
	var mirror int // the index of the upstream mirror has its own copy of the text: rebuilt from the mirror rows too (a backup of schema 24 or later)
	if err := tx.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='upstream_mirror_search'`).Scan(&mirror); err != nil || mirror == 0 {
		return err
	}
	return ftsBulk(tx, "upstream_mirror_search", func() error {
		_, err := tx.Exec(`DELETE FROM upstream_mirror_search; INSERT INTO upstream_mirror_search(rowid,title,body) SELECT id,title,body FROM upstream_mirror`)
		return err
	})
}
func (s *Store) RebuildSearch(ctx context.Context) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := rebuildSearch(tx); err != nil {
			return err
		}
		return Audit(tx, adminActor, "kb.search.rebuild", "", nil)
	})
}

type SearchHit struct {
	ID      int64     `json:"id"`
	Title   string    `json:"title"`
	Project int64     `json:"project"`
	Class   Class     `json:"class"`
	Snippet string    `json:"snippet"`
	Updated time.Time `json:"updated"`
	// EntryKind is finding or faq.
	EntryKind string `json:"entryKind"`
	// From names where a hit comes from when it is not the project asked: "team:<name>" for the team's notes,
	// "project:<slug>" for a project the asked one depends on.
	From string `json:"from,omitempty"`
	// Team names the team of a hit that lives in a team's own notes (Project is then a hidden id to be shown as the team).
	Team string `json:"team,omitempty"`
	// Upstream and AsOf: a hit from the mirror of another gateway (From is then "hub:<upstream> <source>"), and the time of the last
	// complete pull of that mirror.
	Upstream string     `json:"upstream,omitempty"`
	Source   string     `json:"source,omitempty"` // the source as the upstream named it (project:<slug> or team:<name> THERE)
	AsOf     *time.Time `json:"asOf,omitempty"`
}
type SearchPage struct {
	Hits []SearchHit `json:"hits"`
	// Note: the hub's hits were left out (MirrorLeftOut): they took longer than their part of the deadline.
	Note string `json:"note,omitempty"`
}

// Only literal words, combined with AND. Operators never reach FTS. exact: the words as written; broad: each word longer
// than slStemMin letters as the prefix of its conservative Slovenian stem (pravica, pravico -> "pravic"*), so case forms
// match; short words stay exact (no flood of hits on "do", "rok"). broad finds every exact hit too (a stem is a prefix).
func searchQuery(text string) (exact, broad string, err error) {
	if len(text) > 512 || !utf8.ValidString(text) {
		return "", "", ErrInvalid{"query: at most 512 UTF-8 bytes"}
	}
	words := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) })
	if len(words) == 0 || len(words) > 16 {
		return "", "", ErrInvalid{"query: 1 to 16 words"}
	}
	ex, br := make([]string, len(words)), make([]string, len(words))
	for i, w := range words {
		if len(w) > 64 {
			return "", "", ErrInvalid{"query: word too long"}
		}
		ex[i], br[i] = `"`+w+`"`, `"`+w+`"`
		if st := slStem(w); st != "" {
			br[i] = `"` + st + `"*`
		}
	}
	return strings.Join(ex, " AND "), strings.Join(br, " AND "), nil
}

// slStemMin: the shortest stem kept (and words up to this length stay exact).
const slStemMin = 4

// slEndings: common Slovenian noun and adjective case endings, longest first.
var slEndings = []string{"ega", "emu", "ima", "imi", "ami", "ema", "ih", "im", "ah", "om", "em", "ov", "ev", "mi", "a", "e", "i", "o", "u"}

// slStem: the word lowercased without its longest case ending, when at least slStemMin letters remain; "" = keep the word exact.
func slStem(w string) string {
	w = strings.ToLower(w)
	if utf8.RuneCountInString(w) <= slStemMin {
		return ""
	}
	for _, e := range slEndings {
		if st, ok := strings.CutSuffix(w, e); ok && utf8.RuneCountInString(st) >= slStemMin {
			return st
		}
	}
	return w // no ending: the word itself as a prefix
}

func searchScope(user int64, rs []readable) string {
	var terms []string
	for _, r := range rs {
		prefix := "p" + strconv.FormatInt(r.project, 10) + "c"
		for _, c := range r.all {
			terms = append(terms, `"`+prefix+string(c)+`"`)
		}
		for _, c := range r.own {
			terms = append(terms, `"`+prefix+string(c)+"u"+strconv.FormatInt(user, 10)+`"`)
		}
	}
	return "scope : (" + strings.Join(terms, " OR ") + ")"
}

// Both MATCH and SQL constrain visibility. No corpus-dependent rank or counts;
// bodies are loaded only for visible hits.
// The home project's hits come first, then the others, each by recency (there is no corpus rank).
func searchSQL(filter string) string {
	// Two bounded top-20 selections (the home project's, then the rest) instead of one ORDER BY on an expression:
	// the expression made SQLite sort every match of a large corpus and blew the 250 ms deadline.
	return `WITH visible AS MATERIALIZED (
 SELECT n.id,n.project_id,n.class,n.title,n.updated FROM notes n WHERE ` + filter + `),
 own AS (SELECT v.* FROM visible v JOIN note_search ON note_search.rowid=v.id WHERE note_search MATCH ? AND v.project_id=? ORDER BY v.updated DESC,v.id LIMIT 20),
 other AS (SELECT v.* FROM visible v JOIN note_search ON note_search.rowid=v.id WHERE note_search MATCH ? AND v.project_id<>? ORDER BY v.updated DESC,v.id LIMIT 20),
 hits AS MATERIALIZED (SELECT * FROM (SELECT *,0 g FROM own UNION ALL SELECT *,1 g FROM other) ORDER BY g,updated DESC,id LIMIT 20)
 SELECT h.id,h.project_id,h.class,h.title,substr(n.body,1,160),h.updated,n.entry_kind
 FROM hits h JOIN notes n ON n.id=h.id ORDER BY h.g,h.updated DESC,h.id`
}
func searchNotes(ctx context.Context, tx *sql.Tx, now time.Time, user, home int64, rs []readable, text string) (SearchPage, error) {
	out := SearchPage{Hits: []SearchHit{}}
	exact, broad, err := searchQuery(text)
	if err != nil {
		return out, err
	}
	filter, args := where(user, rs)
	if filter == "0" {
		return out, nil
	}
	// The exact words first (their hits rank first), then the stems' extra hits in the free places.
	var found []SearchHit
	seen := map[int64]bool{}
	for i, query := range []string{exact, broad} {
		if i == 1 && (len(found) >= 20 || broad == exact) {
			break
		}
		match := searchScope(user, rs) + " AND {title body} : (" + query + ")"
		rows, err := tx.QueryContext(ctx, searchSQL(filter), append(args[:len(args):len(args)], match, home, match, home)...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var h SearchHit
			var updated int64
			if err = rows.Scan(&h.ID, &h.Project, &h.Class, &h.Title, &h.Snippet, &updated, &h.EntryKind); err != nil {
				rows.Close()
				return SearchPage{}, err
			}
			h.Updated = fromMs(updated)
			if !seen[h.ID] && len(found) < 20 {
				seen[h.ID] = true
				found = append(found, h)
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return out, err
		}
		rows.Close()
	}
	labels := map[int64]string{} // at most one lookup per source
	for i := range found {
		p := found[i].Project
		if p == home && !isSegment(p) {
			continue
		}
		if isSegment(p) {
			if _, ok := labels[p]; !ok {
				var name string
				if err = tx.QueryRow(`SELECT name FROM teams WHERE id=?`, p-segmentBase).Scan(&name); err != nil {
					return SearchPage{}, err
				}
				labels[p] = name
			}
			found[i].Team = labels[p]
			if p != home { // from names a source other than the one asked
				found[i].From = "team:" + labels[p]
			}
			continue
		}
		if _, ok := labels[p]; !ok && !isSegment(p) { // a project that the home project depends on: its slug, else no label
			var slug string
			switch err = tx.QueryRow(`SELECT p.slug FROM project_depends d JOIN projects p ON p.id=d.depends_on WHERE d.project_id=? AND d.depends_on=?`, home, p).Scan(&slug); err {
			case nil:
				labels[p] = "project:" + slug
			case sql.ErrNoRows:
				labels[p] = ""
			default:
				return SearchPage{}, err
			}
		}
		if !isSegment(p) {
			found[i].From = labels[p]
			continue
		}
	}
	// The hub's hits (D6): their own slots after the local ones (15 local + 5 hub, a side's unused slots go to the other), so hub text
	// never displaces or comes before a local note.
	scope, err := mirrorScope(tx, user, home, rs)
	if err != nil {
		return SearchPage{}, err
	}
	// The hub's part has a budget of its own: over it the hub's hits are left out and said so, the local hits are never delayed or lost.
	mctx, cancel := context.WithTimeout(ctx, mirrorBudget)
	hub, err := mirrorSearch(mctx, tx, now, scope, broad, 20)
	cancel()
	if err != nil && ctx.Err() == nil && (mctx.Err() != nil || errors.Is(err, context.DeadlineExceeded)) {
		hub, err, out.Note = nil, nil, MirrorLeftOut
	}
	if err != nil {
		return SearchPage{}, err
	}
	keep := min(len(found), max(mirrorLocalSlots, 20-len(hub)))
	found = append(found[:keep], hub[:min(len(hub), 20-keep)]...)
	for _, h := range found {
		candidate := append(out.Hits, h)
		b, _ := json.Marshal(SearchPage{Hits: candidate})
		if len(b) > 8191 { // Reserve the CLI's trailing newline.
			break
		}
		out.Hits = candidate
	}
	return out, nil
}
func (s *Store) SearchNotes(ctx context.Context, p Principal, project int64, text string) (out SearchPage, err error) {
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	lim := s.rate(p.UserID, false)
	err = s.read(ctx, func(tx *sql.Tx) error {
		a, e := memberAccess(tx, p, project)
		if e != nil {
			return e
		}
		if lim != nil {
			return lim
		}
		rs, e := noteSources(tx, p.UserID, project, a)
		if e != nil {
			return e
		}
		out, e = searchNotes(ctx, tx, s.now(), p.UserID, project, rs, text)
		return e
	})
	if err != nil {
		return SearchPage{}, err
	}
	return
}
func (s *Store) RunSearchNotes(ctx context.Context, c RunCap, approved bool, text string) (out SearchPage, err error) {
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	lim := s.rate(c.UserID, false)
	err = s.read(ctx, func(tx *sql.Tx) error {
		rs, e := s.runScope(tx, c, approved, true)
		if e != nil {
			return e
		}
		if lim != nil {
			return lim
		}
		out, e = searchNotes(ctx, tx, s.now(), c.UserID, c.ProjectID, rs, text)
		return e
	})
	if err != nil {
		return SearchPage{}, err
	}
	return
}
