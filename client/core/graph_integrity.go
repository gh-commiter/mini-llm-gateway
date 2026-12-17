package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

var ErrGraphUnavailable = errors.New("graph revision unavailable: SHA256 integrity check failed")

type graphVerification struct {
	info os.FileInfo
	hash string
	err  error
}

// Keep one verification per revision, invalidated by file identity or modification.
func (s *Store) verifyGraph(ctx context.Context, r GraphRevision) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for !s.graphVerifyMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	defer s.graphVerifyMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	path := graphPath(s.dir, r.ID)
	unavailable := func() error { return fmt.Errorf("%w (revision %s)", ErrGraphUnavailable, r.ID) }
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != r.Size {
		return unavailable()
	}
	if v, ok := s.graphVerified[r.ID]; ok && v.hash == r.SHA256 && os.SameFile(info, v.info) && info.ModTime().Equal(v.info.ModTime()) && info.Size() == v.info.Size() {
		return v.err
	}
	f, err := os.Open(path)
	if err != nil {
		return unavailable()
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !os.SameFile(info, before) {
		return unavailable()
	}
	h := sha256.New()
	n, err := io.Copy(h, graphContextReader{ctx, f})
	if err := ctx.Err(); err != nil {
		return err
	}
	after, statErr := f.Stat()
	if err != nil || statErr != nil || n != r.Size || !before.ModTime().Equal(after.ModTime()) || before.Size() != after.Size() {
		return unavailable()
	}
	var result error
	if hex.EncodeToString(h.Sum(nil)) != r.SHA256 {
		result = unavailable()
	}
	if s.graphVerified == nil {
		s.graphVerified = make(map[string]graphVerification)
	}
	s.graphVerified[r.ID] = graphVerification{after, r.SHA256, result}
	return result
}

type graphContextReader struct {
	ctx context.Context
	io.Reader
}

func (r graphContextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(b)
}
