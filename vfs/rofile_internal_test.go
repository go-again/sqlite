package vfs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"testing"
	"time"
)

// TestROFileSequentialReadFailureSticks pins that a sequential-only file
// whose buffering read fails keeps failing. The failed read has already
// consumed the start of the file, so a second attempt would buffer only the
// rest and serve it as if it began at offset 0.
func TestROFileSequentialReadFailureSticks(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 256)
	f := &roFile{f: &flakyFile{data: data}}
	p := make([]byte, 16)
	if _, err := f.ReadAt(p, 0); err == nil {
		t.Fatal("first read succeeded, want the transient failure")
	}
	for i := range 3 {
		n, err := f.ReadAt(p, 0)
		if err == nil {
			t.Fatalf("read %d after a failed buffering read: %q, want an error", i, p[:n])
		}
	}
}

// flakyFile is an fs.File with only Read, which fails once after the first
// chunk and then recovers.
type flakyFile struct {
	data   []byte
	pos    int
	failed bool
}

func (f *flakyFile) Read(p []byte) (int, error) {
	if f.pos >= len(f.data) {
		return 0, io.EOF
	}
	if f.pos > 0 && !f.failed {
		f.failed = true
		return 0, errors.New("transient read failure")
	}
	n := copy(p[:min(len(p), 512)], f.data[f.pos:])
	f.pos += n
	return n, nil
}

func (f *flakyFile) Stat() (fs.FileInfo, error) { return flakyInfo{int64(len(f.data))}, nil }
func (f *flakyFile) Close() error               { return nil }

type flakyInfo struct{ size int64 }

func (i flakyInfo) Name() string       { return "seed.db" }
func (i flakyInfo) Size() int64        { return i.size }
func (i flakyInfo) Mode() fs.FileMode  { return 0o444 }
func (i flakyInfo) ModTime() time.Time { return time.Time{} }
func (i flakyInfo) IsDir() bool        { return false }
func (i flakyInfo) Sys() any           { return nil }
