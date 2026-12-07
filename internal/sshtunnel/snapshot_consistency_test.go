package sshtunnel

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xavidop/tobira/driver"
)

// hookFS serves local files and calls onCopy each time the database's main
// file is about to be opened to be copied, so a test can change the files
// mid-copy. onJournal is the same for the reads of its rollback journal.
type hookFS struct {
	main      string
	copies    int
	onCopy    func(n int)
	journals  int
	onJournal func(n int)
}

func (h *hookFS) Stat(name string) (os.FileInfo, error) { return os.Stat(name) }

func (h *hookFS) Open(name string) (io.ReadCloser, error) {
	switch name {
	case h.main:
		h.copies++
		if h.onCopy != nil {
			h.onCopy(h.copies)
		}
	case h.main + "-journal":
		h.journals++
		if h.onJournal != nil {
			h.onJournal(h.journals)
		}
	}
	return os.Open(name)
}

type snapshotCase struct {
	t             *testing.T
	remote, local string
	fs            *hookFS
	clock         time.Time
}

func newSnapshotCase(t *testing.T) *snapshotCase {
	t.Helper()
	old := snapshotBackoff
	snapshotBackoff = time.Millisecond
	t.Cleanup(func() { snapshotBackoff = old })
	dir := t.TempDir()
	c := &snapshotCase{t: t, remote: filepath.Join(dir, "app.db"), local: filepath.Join(dir, "copy", "snapshot.db"),
		clock: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	if err := os.Mkdir(filepath.Dir(c.local), 0o700); err != nil {
		t.Fatal(err)
	}
	c.fs = &hookFS{main: c.remote}
	c.write("", "version 1")
	return c
}

// write replaces the remote file with the given suffix ("" is the main
// file) and moves its modification time on, as a later write would.
func (c *snapshotCase) write(suffix, body string) {
	c.t.Helper()
	if err := os.WriteFile(c.remote+suffix, []byte(body), 0o600); err != nil {
		c.t.Fatal(err)
	}
	c.clock = c.clock.Add(time.Second)
	if err := os.Chtimes(c.remote+suffix, c.clock, c.clock); err != nil {
		c.t.Fatal(err)
	}
}

func (c *snapshotCase) read(suffix string) string {
	b, err := os.ReadFile(c.local + suffix)
	if errors.Is(err, os.ErrNotExist) {
		return "<none>"
	}
	if err != nil {
		c.t.Fatal(err)
	}
	return string(b)
}

func (c *snapshotCase) run() error {
	return snapshot(context.Background(), c.fs, c.remote, c.local)
}

// walFile is a write-ahead log: a header carrying salt, then frames.
func walFile(salt byte, frames string) string {
	return strings.Repeat(string(rune(salt)), walHeaderSize) + frames
}

func TestSnapshotOfAQuietDatabaseTakesOneCopy(t *testing.T) {
	c := newSnapshotCase(t)
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	if c.fs.copies != 1 || c.read("") != "version 1" || c.read("-wal") != "<none>" {
		t.Errorf("copies=%d main=%q wal=%q", c.fs.copies, c.read(""), c.read("-wal"))
	}
}

func TestSnapshotRetriesWhenTheDatabaseChangesDuringTheCopy(t *testing.T) {
	c := newSnapshotCase(t)
	c.fs.onCopy = func(n int) {
		if n == 1 {
			c.write("", "version 2")
		}
	}
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	if c.fs.copies != 2 || c.read("") != "version 2" {
		t.Errorf("copies=%d main=%q, want a second copy holding the settled file", c.fs.copies, c.read(""))
	}
}

func TestSnapshotGivesUpOnADatabaseThatKeepsChanging(t *testing.T) {
	c := newSnapshotCase(t)
	c.fs.onCopy = func(n int) { c.write("", "version "+strings.Repeat("x", n)) }
	err := c.run()
	if !errors.Is(err, driver.ErrConnection) || !strings.Contains(err.Error(), "is being written to") {
		t.Fatalf("err = %v", err)
	}
	if c.fs.copies != snapshotAttempts {
		t.Errorf("copies = %d, want %d", c.fs.copies, snapshotAttempts)
	}
}

func TestSnapshotWaitsOutALiveRollbackJournal(t *testing.T) {
	c := newSnapshotCase(t)
	c.write("-journal", string(journalMagic)+"pages to restore")
	if err := c.run(); !errors.Is(err, driver.ErrConnection) {
		t.Fatalf("live journal: err = %v", err)
	}
	if c.fs.copies != 0 {
		t.Errorf("copied %d times across a write in flight", c.fs.copies)
	}

	// A journal that appears while the main file is copied spoils that copy.
	if err := os.Remove(c.remote + "-journal"); err != nil {
		t.Fatal(err)
	}
	c.fs.onCopy = func(n int) {
		if n == 1 {
			c.write("-journal", string(journalMagic))
		}
	}
	// The write ends between the first attempt and the second.
	c.fs.journals = 0
	c.fs.onJournal = func(n int) {
		if n == 2 {
			if err := os.Remove(c.remote + "-journal"); err != nil {
				t.Error(err)
			}
		}
	}
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	if c.fs.copies != 2 {
		t.Errorf("copies = %d, want a retry once the journal is gone", c.fs.copies)
	}

	// journal_mode=PERSIST leaves the file with a zeroed header: no write
	// is in flight.
	c.fs.copies, c.fs.onCopy, c.fs.onJournal = 0, nil, nil
	c.write("-journal", strings.Repeat("\x00", 28)+"old pages")
	if err := c.run(); err != nil || c.fs.copies != 1 {
		t.Errorf("finished journal: copies=%d err=%v", c.fs.copies, err)
	}
}

func TestSnapshotInWriteAheadModeToleratesACheckpoint(t *testing.T) {
	c := newSnapshotCase(t)
	c.write("-wal", walFile(1, "frame1"))
	// A checkpoint rewrites the main file while it is copied, and a writer
	// appends to the log: every page it moved is still in the log.
	c.fs.onCopy = func(int) {
		c.write("", "version 1 with checkpointed pages")
		c.write("-wal", walFile(1, "frame1frame2"))
	}
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	if c.fs.copies != 1 || c.read("-wal") != walFile(1, "frame1frame2") {
		t.Errorf("copies=%d wal=%q, want one copy with the log", c.fs.copies, c.read("-wal"))
	}
}

func TestSnapshotRetriesWhenTheWriteAheadLogStartsOver(t *testing.T) {
	c := newSnapshotCase(t)
	c.write("-wal", walFile(1, "frame1frame2"))
	c.fs.onCopy = func(n int) {
		if n == 1 {
			c.write("", "version 2")
			c.write("-wal", walFile(2, "frame1"))
		}
	}
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	if c.fs.copies != 2 || c.read("") != "version 2" || c.read("-wal") != walFile(2, "frame1") {
		t.Errorf("copies=%d main=%q wal=%q", c.fs.copies, c.read(""), c.read("-wal"))
	}
}

func TestSnapshotDropsAStaleLogCopyWhenTheLogIsGone(t *testing.T) {
	c := newSnapshotCase(t)
	c.write("-wal", walFile(1, "frame1"))
	// The log is checkpointed and truncated mid-copy: the first copy is
	// discarded, and the second must not keep the first one's log.
	c.fs.onCopy = func(n int) {
		if n == 1 {
			c.write("", "version 2")
			c.write("-wal", "")
		}
	}
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	if c.read("") != "version 2" || c.read("-wal") != "<none>" {
		t.Errorf("main=%q wal=%q, want the settled file and no log", c.read(""), c.read("-wal"))
	}
}

func TestSnapshotStopsWhenCancelledBetweenAttempts(t *testing.T) {
	c := newSnapshotCase(t)
	ctx, cancel := context.WithCancel(context.Background())
	c.fs.onCopy = func(n int) {
		c.write("", "changed")
		cancel()
	}
	if err := snapshot(ctx, c.fs, c.remote, c.local); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if c.fs.copies != 1 {
		t.Errorf("copies = %d, want no attempt after the cancel", c.fs.copies)
	}
}
