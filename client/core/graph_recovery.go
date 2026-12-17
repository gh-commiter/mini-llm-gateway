package core

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var graphOwnedFile = regexp.MustCompile(`^graph-([0-9a-f]{16})\.db(\.partial(-journal|-wal|-shm)?|\.delete)?$`)
var graphOwnedUpload = regexp.MustCompile(`^graph-upload-[0-9a-f]{16}\.partial$`)

// Only names generated here are eligible. No producer path is used by recovery.
func (s *Store) recoverGraphs(ctx context.Context) {
	s.pruneGraphs(ctx)
	rows, e := s.rdb.QueryContext(ctx, `SELECT id,sha256,size FROM graph_revisions`)
	if e != nil {
		return
	}
	retained := map[string]bool{}
	for rows.Next() {
		var r GraphRevision
		if rows.Scan(&r.ID, &r.SHA256, &r.Size) != nil {
			rows.Close()
			return
		}
		retained[r.ID] = true
		_ = s.verifyGraph(ctx, r) // Never select an older revision after corruption.
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return
	}
	entries, e := os.ReadDir(s.dir)
	if e != nil {
		return
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		m := graphOwnedFile.FindStringSubmatch(name)
		if graphOwnedUpload.MatchString(name) || m != nil && (!retained[m[1]] || strings.Contains(name, ".partial")) {
			os.Remove(filepath.Join(s.dir, name))
		}
	}
	syncDir(s.dir)
}
