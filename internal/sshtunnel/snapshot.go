package sshtunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/sftp"

	"github.com/xavidop/tobira/driver"
)

// fileDriver is the registry name of the driver whose databases are files.
const fileDriver = "sqlite"

// RemoteFile reports whether a connection's database is a file instead of
// a server, going by its explicit driver name or, without one, its DSN
// scheme. Through an ssh: block such a file is on the SSH server: there is
// no port to forward, so OpenConn copies it and opens the copy read-only.
func RemoteFile(driverName, dsn string) bool {
	if driverName != "" {
		return driverName == fileDriver
	}
	switch driver.Scheme(dsn) {
	case "sqlite", "sqlite3", "file":
		return true
	}
	return false
}

// RemotePath is the path a database-file DSN names on the SSH server and
// the DSN's query string. A relative path, or one that starts with "~/",
// is relative to the SSH login's home directory.
func RemotePath(dsn string) (path, query string, err error) {
	rest, isFile := dsn, false
	switch sc := driver.Scheme(dsn); sc {
	case "sqlite", "sqlite3":
		rest = dsn[len(sc)+1:]
	case "file":
		rest, isFile = dsn[len("file:"):], true
	case "":
	default:
		return "", "", fmt.Errorf("ssh: the DSN scheme %q does not name a database file", sc)
	}
	rest = strings.TrimPrefix(rest, "//")
	path, query, _ = strings.Cut(rest, "?")
	if isFile {
		if p, err := url.PathUnescape(path); err == nil {
			path = p
		}
	}
	if strings.HasPrefix(path, "~/") {
		path = strings.TrimLeft(path[2:], "/")
	}
	switch {
	case path == "" || path == "~":
		return "", "", errors.New("ssh: the DSN names no database file")
	case strings.HasPrefix(path, ":memory:"):
		return "", "", errors.New("ssh: an in-memory database cannot be on the SSH server")
	}
	return path, query, nil
}

// snapshotName is the copy's file name inside its own temporary directory.
const snapshotName = "snapshot.db"

// openSnapshot copies cfg's database file from the SSH server into a
// private temporary directory and opens the copy read-only. The returned
// tunnel holds no SSH session: closing it removes the copy.
func openSnapshot(ctx context.Context, reg *driver.Registry, cfg driver.ConnConfig, t Config) (driver.Conn, *Tunnel, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	remote, query, err := RemotePath(cfg.DSN)
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp("", "tobira-remote-*")
	if err != nil {
		return nil, nil, fmt.Errorf("ssh: no directory for the copy of the database file: %w", err)
	}
	tun := &Tunnel{dir: dir, log: log, closed: make(chan struct{})}
	local := filepath.Join(dir, snapshotName)
	start := time.Now()
	if err := fetch(ctx, t, remote, local, log); err != nil {
		_ = tun.Close()
		return nil, nil, err
	}
	log.Debug("ssh database file copied", "server", t.Addr(), "elapsed", time.Since(start).Round(time.Millisecond).String())

	// file: is the one DSN form that escapes its path, so a temporary
	// directory with "?" or "#" in its name still reaches the driver whole.
	cfg.DSN = "file:" + url.PathEscape(local)
	if query != "" {
		cfg.DSN += "?" + query
	}
	// Nothing copies a change back to the server, so no write may reach
	// the copy.
	cfg.ReadOnly = true
	conn, err := reg.Open(ctx, cfg)
	if err != nil {
		_ = tun.Close()
		return nil, nil, err
	}
	return conn, tun, nil
}

// fetch copies the database file at remote on t's SSH server to local.
// Ending ctx closes the SSH session, which stops a copy in progress.
func fetch(ctx context.Context, t Config, remote, local string, log *slog.Logger) error {
	client, err := dial(ctx, t, log)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	sc, err := sftp.NewClient(client)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("ssh: %s: %w", t.Addr(), ctx.Err())
		}
		return fmt.Errorf("ssh: %s: the server does not offer SFTP, which reading a database file needs: %w", t.Addr(), err)
	}
	defer func() { _ = sc.Close() }()
	err = snapshot(ctx, sftpFS{sc}, remote, local)
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("ssh: copying %s from %s: %w", strconv.Quote(remote), t.Addr(), ctx.Err())
	}
	return err
}

// remoteFS is the part of an SFTP session a snapshot needs.
type remoteFS interface {
	Stat(name string) (os.FileInfo, error)
	Open(name string) (io.ReadCloser, error)
}

type sftpFS struct{ c *sftp.Client }

func (f sftpFS) Stat(name string) (os.FileInfo, error) { return f.c.Stat(name) }

func (f sftpFS) Open(name string) (io.ReadCloser, error) { return f.c.Open(name) }

const (
	// snapshotAttempts is how many times a copy is tried before a database
	// that keeps changing is given up on.
	snapshotAttempts = 4
	// walHeaderSize is the size of a write-ahead log's header. Its salts
	// change whenever SQLite starts the log over.
	walHeaderSize = 32
)

// snapshotBackoff is the wait before the second attempt; each later one
// waits that much longer.
var snapshotBackoff = 250 * time.Millisecond

// journalMagic starts a rollback journal that still has to be applied:
// SQLite zeroes or removes it when the transaction ends.
var journalMagic = []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}

// stamp is what tells whether a database file changed while it was copied.
type stamp struct {
	size    int64
	mtime   time.Time
	journal bool // a rollback journal is live: a write is in flight, or one crashed
	walSize int64
	walHdr  [walHeaderSize]byte
}

// snapshot copies the database at remote, and its write-ahead log when it
// has one, to local so that the copy is a state the database was really
// in. A copy made across a write would be torn, so the files are stamped
// before and after and the copy is retried when they moved.
func snapshot(ctx context.Context, fs remoteFS, remote, local string) error {
	quoted := strconv.Quote(remote)
	for i := range snapshotAttempts {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(i) * snapshotBackoff):
			}
		}
		ok, err := attempt(fs, remote, local)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return driver.Wrap(driver.ErrNotFound, fileDriver, "open", errors.New("database file "+quoted+" not found on the SSH server"))
		case errors.Is(err, os.ErrPermission):
			return driver.Wrap(driver.ErrPermission, fileDriver, "open", errors.New("no permission to read database file "+quoted+" on the SSH server"))
		case err != nil:
			return fmt.Errorf("ssh: copying %s: %w", quoted, err)
		case ok:
			return nil
		}
	}
	return driver.Wrap(driver.ErrConnection, fileDriver, "open",
		errors.New("database file "+quoted+" on the SSH server is being written to, so it could not be copied whole; try again"))
}

// attempt makes one copy and reports whether it is consistent.
func attempt(fs remoteFS, remote, local string) (bool, error) {
	before, err := takeStamp(fs, remote)
	if err != nil || before.journal {
		return false, err
	}
	if err := copyFile(fs, remote, local); err != nil {
		return false, err
	}
	localWAL := local + "-wal"
	if before.walSize > 0 {
		if err := copyFile(fs, remote+"-wal", localWAL); errors.Is(err, os.ErrNotExist) {
			return false, nil // checkpointed away in the meantime
		} else if err != nil {
			return false, err
		}
	} else if err := os.Remove(localWAL); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	after, err := takeStamp(fs, remote)
	if err != nil || after.journal {
		return false, err
	}
	if before.walSize > 0 {
		// Write-ahead mode. The log is copied after the main file and only
		// ever grows until SQLite starts it over, which changes its header.
		// With the header unchanged, every page a checkpoint moved into the
		// main file during the copy is also in the copied log, and SQLite
		// reads it from there.
		return after.walHdr == before.walHdr && after.walSize >= before.walSize, nil
	}
	return after.walSize == 0 && after.size == before.size && after.mtime.Equal(before.mtime), nil
}

func takeStamp(fs remoteFS, remote string) (stamp, error) {
	st, err := fs.Stat(remote)
	if err != nil {
		return stamp{}, err
	}
	if !st.Mode().IsRegular() {
		return stamp{}, errors.New("not a regular file")
	}
	s := stamp{size: st.Size(), mtime: st.ModTime()}
	j, _, err := head(fs, remote+"-journal", len(journalMagic))
	if err != nil {
		return stamp{}, err
	}
	s.journal = bytes.Equal(j, journalMagic)
	w, size, err := head(fs, remote+"-wal", walHeaderSize)
	if err != nil {
		return stamp{}, err
	}
	s.walSize = size
	copy(s.walHdr[:], w)
	return s, nil
}

// head reads up to n leading bytes of name and its size. A file that does
// not exist is empty.
func head(fs remoteFS, name string, n int) ([]byte, int64, error) {
	st, err := fs.Stat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	f, err := fs.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, n)
	got, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, 0, err
	}
	return buf[:got], st.Size(), nil
}

// copyFile copies name to the local file dst, replacing it. Only the user
// can read the copy.
func copyFile(fs remoteFS, name, dst string) error {
	src, err := fs.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
