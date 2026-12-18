package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type graphChunk struct {
	hash [32]byte
	size int
}

type graphUpload struct {
	inputHash     string
	machine       string
	done          chan struct{}
	cancel        context.CancelFunc
	result        GraphRevision
	err           error
	sealed        bool
	project       int64
	label         string
	size, written int64
	chunks        []graphChunk
	index         int
	expires       time.Time
	file          *os.File
}

// BeginGraphUpload is owner-only through coreapi. IDs are server filenames, never destinations supplied by a producer.
func (s *Store) BeginGraphUpload(ctx context.Context, project int64, label string, size int64) (string, error) {
	return s.beginGraphUpload(ctx, project, label, size, "", "")
}

func (s *Store) beginGraphUpload(ctx context.Context, project int64, label string, size int64, machine, inputHash string) (string, error) {
	if !graphLabel.MatchString(label) || size < 1 || size > GraphMaxInput {
		return "", graphInvalid("upload label or size")
	}
	if e := s.graphProject(ctx, project); e != nil {
		return "", e
	}
	s.graphUploadMu.Lock()
	defer s.graphUploadMu.Unlock()
	if s.graphUploads == nil {
		s.graphUploads = map[string]*graphUpload{}
	}
	for id, u := range s.graphUploads {
		finished := false
		if u.done != nil {
			select {
			case <-u.done:
				finished = true
			default:
			}
		}
		if finished && u.project == project || (!u.sealed || finished) && s.now().After(u.expires) {
			u.file.Close()
			os.Remove(u.file.Name())
			delete(s.graphUploads, id)
		}
	}
	// Completed status responses use no staging reservation and remain briefly retryable.
	completed := 0
	for id, u := range s.graphUploads {
		if graphUploadDone(u) {
			completed++
			if completed > 32 {
				delete(s.graphUploads, id)
			}
		}
	}
	active := s.graphActiveUploadsLocked()
	if active >= 4 {
		return "", graphInvalid("four uploads already active")
	}
	for _, u := range s.graphUploads {
		if u.project == project {
			return "", graphInvalid("project upload already active")
		}
	}
	if e := s.graphAdmission(ctx, project, active); e != nil {
		return "", e
	}
	id := randID()
	f, e := os.OpenFile(filepath.Join(s.dir, "graph-upload-"+id+".partial"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return "", e
	}
	s.graphUploads[id] = &graphUpload{project: project, label: label, size: size, expires: s.now().Add(time.Hour), file: f, machine: machine, inputHash: inputHash}
	return id, nil
}
func (s *Store) GraphUploadChunk(ctx context.Context, project int64, id string, index int, b []byte) error {
	if len(b) == 0 || len(b) > GraphChunkSize {
		return ErrTooLarge
	}
	s.graphUploadMu.Lock()
	defer s.graphUploadMu.Unlock()
	u := s.graphUploads[id]
	if u == nil || u.project != project || u.sealed || s.now().After(u.expires) {
		return ErrNotFound
	}
	if e := s.graphProject(ctx, project); e != nil {
		return e
	}
	digest := sha256.Sum256(b)
	if index >= 0 && index < u.index {
		previous := u.chunks[index]
		if previous.hash == digest && previous.size == len(b) {
			return nil
		}
		return ErrIdempotency
	}
	if index != u.index || int64(len(b)) > u.size-u.written {
		return graphInvalid("chunk order or size")
	}
	n, e := u.file.WriteAt(b, u.written)
	if e == nil && n != len(b) {
		e = io.ErrShortWrite
	}
	if e != nil {
		u.file.Close()
		os.Remove(u.file.Name())
		delete(s.graphUploads, id)
		return e
	}
	u.written += int64(n)
	u.index++
	u.chunks = append(u.chunks, graphChunk{digest, len(b)})
	return nil
}
func (s *Store) CommitGraphUpload(ctx context.Context, project int64, id string) (GraphRevision, error) {
	s.graphUploadMu.Lock()
	u := s.graphUploads[id]
	if u == nil || u.project != project || u.sealed || s.now().After(u.expires) {
		s.graphUploadMu.Unlock()
		return GraphRevision{}, ErrNotFound
	}
	if u.written != u.size {
		s.graphUploadMu.Unlock()
		return GraphRevision{}, graphInvalid("upload incomplete")
	}
	u.sealed = true
	s.graphUploadMu.Unlock()
	defer func() { s.graphUploadMu.Lock(); delete(s.graphUploads, id); s.graphUploadMu.Unlock() }()
	defer func() { u.file.Close(); os.Remove(u.file.Name()) }()
	if e := u.file.Sync(); e != nil {
		return GraphRevision{}, e
	}
	if _, e := u.file.Seek(0, io.SeekStart); e != nil {
		return GraphRevision{}, e
	}
	return s.ImportGraph(ctx, project, u.label, u.file)
}
func (s *Store) AbortGraphUpload(project int64, id string) error {
	s.graphUploadMu.Lock()
	defer s.graphUploadMu.Unlock()
	u := s.graphUploads[id]
	if u == nil || u.project != project {
		return ErrNotFound
	}
	if u.sealed {
		if u.cancel != nil {
			u.cancel()
			return nil
		}
		return graphInvalid("import sealed")
	}
	u.file.Close()
	e := os.Remove(u.file.Name())
	delete(s.graphUploads, id)
	return e
}
func (s *Store) graphAdmission(ctx context.Context, project int64, active int) error {
	var size int64
	if e := s.rdb.QueryRowContext(ctx, `SELECT COALESCE(sum(size),0) FROM graph_revisions WHERE project_id=?`, project).Scan(&size); e != nil {
		return e
	}
	if size+3*GraphMaxInput > 2<<30 {
		return ErrTooLarge
	}
	// Reserve a full input, output and journal per active build, in addition to the core's free-space floor.
	free, e := graphFree(s.dir)
	if e != nil {
		return e
	}
	if free < (uint64(1<<30) + uint64(active+1)*uint64(3*GraphMaxInput)) {
		return fmt.Errorf("graph: insufficient free space")
	}
	return nil
}

// StartGraphCommit keeps helper requests short; validation continues in the shared core, not in an adapter.
func (s *Store) StartGraphCommit(project int64, id string) error {
	s.graphUploadMu.Lock()
	defer s.graphUploadMu.Unlock()
	u := s.graphUploads[id]
	if u == nil || u.project != project || s.now().After(u.expires) {
		return ErrNotFound
	}
	if u.sealed {
		if u.done != nil {
			return nil
		}
		return graphInvalid("import already sealed")
	}
	if u.written != u.size {
		return graphInvalid("upload incomplete")
	}
	u.sealed = true
	u.done = make(chan struct{})
	work, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	u.cancel = cancel
	s.graphJobs.Add(1)
	go func() {
		defer s.graphJobs.Done()
		defer cancel()
		result, e := s.finishGraphUpload(work, u)
		s.graphUploadMu.Lock()
		u.result = result
		u.err = e
		close(u.done)
		s.graphUploadMu.Unlock()
	}()
	return nil
}
func (s *Store) GraphCommitResult(project int64, id string) (GraphRevision, bool, error) {
	s.graphUploadMu.Lock()
	defer s.graphUploadMu.Unlock()
	u := s.graphUploads[id]
	if u == nil || u.project != project || u.done == nil {
		return GraphRevision{}, false, ErrNotFound
	}
	select {
	case <-u.done:
		return u.result, true, u.err
	default:
		return GraphRevision{}, false, nil
	}
}
func (s *Store) finishGraphUpload(ctx context.Context, u *graphUpload) (GraphRevision, error) {
	defer func() { u.file.Close(); os.Remove(u.file.Name()) }()
	if e := u.file.Sync(); e != nil {
		return GraphRevision{}, e
	}
	if _, e := u.file.Seek(0, io.SeekStart); e != nil {
		return GraphRevision{}, e
	}
	if u.machine != "" {
		h := sha256.New()
		if _, e := io.Copy(h, u.file); e != nil {
			return GraphRevision{}, e
		}
		if hex.EncodeToString(h.Sum(nil)) != u.inputHash {
			return GraphRevision{}, ErrInvalid{What: "input hash mismatch"}
		}
		if _, e := u.file.Seek(0, io.SeekStart); e != nil {
			return GraphRevision{}, e
		}
		ctx = context.WithValue(ctx, machineContextKey{}, machineCall{u.machine, u.project})
	}
	return s.ImportGraph(ctx, u.project, u.label, u.file)
}

func graphUploadDone(u *graphUpload) bool {
	if u.done == nil {
		return false
	}
	select {
	case <-u.done:
		return true
	default:
		return false
	}
}

// Caller holds graphUploadMu.
func (s *Store) graphActiveUploadsLocked() int {
	active := 0
	for _, u := range s.graphUploads {
		if !graphUploadDone(u) {
			active++
		}
	}
	return active
}
