package sshtunnel_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xavidop/tobira/driver"
	"github.com/xavidop/tobira/internal/sshtunnel"
	"github.com/xavidop/tobira/internal/sshtunnel/sshtest"
)

// fileDriver stands in for the sqlite driver: it records how it was opened
// and reads the file its DSN names.
type fileDriver struct {
	cfg  driver.ConnConfig
	path string
	body string
	wal  string // "" when the file has no -wal next to it
}

func (d *fileDriver) Info() driver.Info {
	return driver.Info{Name: "sqlite", Schemes: []string{"sqlite", "sqlite3", "file"}}
}

func (d *fileDriver) Open(_ context.Context, cfg driver.ConnConfig) (driver.Conn, error) {
	d.cfg = cfg
	escaped, _, _ := strings.Cut(strings.TrimPrefix(cfg.DSN, "file:"), "?")
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d.path, d.body, d.wal = path, string(body), ""
	if wal, err := os.ReadFile(path + "-wal"); err == nil {
		d.wal = string(wal)
	}
	return nopConn{}, nil
}

// fileFixture is an SSH server whose SFTP home is a directory of its own,
// and a registry with the stand-in file driver.
type fileFixture struct {
	fixture
	home string
	d    *fileDriver
	reg  *driver.Registry
}

func newFileFixture(t *testing.T, opts sshtest.Options) fileFixture {
	t.Helper()
	dir := t.TempDir()
	pub, keyPath, err := sshtest.ClientKey(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	opts.Authorized, opts.Home = pub, filepath.Join(dir, "home")
	if err := os.Mkdir(opts.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	srv, err := sshtest.Start(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	kh := filepath.Join(dir, "known_hosts")
	if err := srv.WriteKnownHosts(kh); err != nil {
		t.Fatal(err)
	}
	// Snapshots land under the temporary directory: give the test its own,
	// so what a failed open leaves behind can be counted.
	tmp := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	d := &fileDriver{}
	reg := driver.NewRegistry()
	if err := reg.Add(d); err != nil {
		t.Fatal(err)
	}
	return fileFixture{fixture: fixture{srv: srv, keyPath: keyPath, knownHosts: kh}, home: opts.Home, d: d, reg: reg}
}

// leftovers lists what is in the temporary directory.
func leftovers(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestOpenConnCopiesARemoteDatabaseFile(t *testing.T) {
	f := newFileFixture(t, sshtest.Options{})
	remote := filepath.Join(f.home, "app.db")
	writeFile(t, remote, "database bytes")
	cfg := driver.ConnConfig{Name: "c", DSN: "sqlite:" + remote}
	tc := f.config()
	conn, tun, err := sshtunnel.OpenConn(context.Background(), f.reg, cfg, &tc)
	if err != nil {
		t.Fatal(err)
	}
	if f.d.body != "database bytes" {
		t.Errorf("driver read %q, want the remote file's bytes", f.d.body)
	}
	if f.d.path == remote || !strings.HasPrefix(f.d.path, os.TempDir()) {
		t.Errorf("driver opened %q, want a copy under the temporary directory", f.d.path)
	}
	if !f.d.cfg.ReadOnly {
		t.Error("the copy must be opened read-only: nothing writes a change back")
	}
	if f.d.wal != "" {
		t.Errorf("a database without a write-ahead log got one: %q", f.d.wal)
	}
	if cfg.DSN != "sqlite:"+remote || cfg.ReadOnly {
		t.Error("OpenConn changed the caller's config")
	}
	if tun.Addr() != "" {
		t.Errorf("a snapshot forwards no port, Addr = %q", tun.Addr())
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{f.d.path, filepath.Dir(f.d.path)} {
			st, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm()&0o077 != 0 {
				t.Errorf("%s is readable by others: %v", p, st.Mode().Perm())
			}
		}
	}
	_ = conn.Close()
	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}
	if left := leftovers(t); len(left) != 0 {
		t.Errorf("closing left %v behind", left)
	}
	if err := tun.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestOpenConnResolvesARemotePathAgainstTheLoginHome(t *testing.T) {
	f := newFileFixture(t, sshtest.Options{})
	if err := os.Mkdir(filepath.Join(f.home, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.home, "data", "app.db"), "from home")
	tc := f.config()
	for _, dsn := range []string{"sqlite:data/app.db", "sqlite:~/data/app.db", "sqlite3://data/app.db", "file:data/app.db", "data/app.db"} {
		f.d.body = ""
		cfg := driver.ConnConfig{Driver: "sqlite", DSN: dsn}
		conn, tun, err := sshtunnel.OpenConn(context.Background(), f.reg, cfg, &tc)
		if err != nil {
			t.Errorf("%s: %v", dsn, err)
			continue
		}
		if f.d.body != "from home" {
			t.Errorf("%s: driver read %q", dsn, f.d.body)
		}
		_ = conn.Close()
		_ = tun.Close()
	}
}

func TestOpenConnCopiesTheWriteAheadLogAndKeepsTheQuery(t *testing.T) {
	f := newFileFixture(t, sshtest.Options{})
	remote := filepath.Join(f.home, "app.db")
	writeFile(t, remote, "main file")
	writeFile(t, remote+"-wal", strings.Repeat("w", 64))
	tc := f.config()
	conn, tun, err := sshtunnel.OpenConn(context.Background(), f.reg, driver.ConnConfig{DSN: "sqlite:" + remote + "?mode=ro"}, &tc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tun.Close() }()
	defer func() { _ = conn.Close() }()
	if f.d.wal != strings.Repeat("w", 64) {
		t.Errorf("write-ahead log not copied next to the database: %q", f.d.wal)
	}
	if !strings.HasSuffix(f.d.cfg.DSN, "?mode=ro") {
		t.Errorf("driver saw %q, want the DSN's parameters kept", f.d.cfg.DSN)
	}
}

func TestOpenConnRemoteFileFailures(t *testing.T) {
	f := newFileFixture(t, sshtest.Options{})
	tc := f.config()
	missing := filepath.Join(f.home, "nope.db")
	_, _, err := sshtunnel.OpenConn(context.Background(), f.reg, driver.ConnConfig{DSN: "sqlite:" + missing}, &tc)
	if !errors.Is(err, driver.ErrNotFound) || !strings.Contains(err.Error(), "not found on the SSH server") {
		t.Errorf("missing file: err = %v", err)
	}
	_, _, err = sshtunnel.OpenConn(context.Background(), f.reg, driver.ConnConfig{DSN: "sqlite:" + f.home}, &tc)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: err = %v", err)
	}
	for _, dsn := range []string{"sqlite:", "sqlite::memory:", "sqlite:~"} {
		if _, _, err := sshtunnel.OpenConn(context.Background(), f.reg, driver.ConnConfig{DSN: dsn}, &tc); err == nil {
			t.Errorf("%s: want an error", dsn)
		}
	}
	if len(f.srv.Users()) != 2 {
		t.Errorf("a DSN without a file must fail before any SSH session: logins = %v", f.srv.Users())
	}
	if left := leftovers(t); len(left) != 0 {
		t.Errorf("failed opens left %v behind", left)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	writeFile(t, filepath.Join(f.home, "app.db"), "x")
	if _, _, err := sshtunnel.OpenConn(ctx, f.reg, driver.ConnConfig{DSN: "sqlite:" + filepath.Join(f.home, "app.db")}, &tc); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: err = %v", err)
	}
}

func TestOpenConnRemoteFileNeedsSFTP(t *testing.T) {
	f := newFileFixture(t, sshtest.Options{NoSFTP: true})
	writeFile(t, filepath.Join(f.home, "app.db"), "x")
	tc := f.config()
	_, _, err := sshtunnel.OpenConn(context.Background(), f.reg, driver.ConnConfig{DSN: "sqlite:app.db"}, &tc)
	if err == nil || !strings.Contains(err.Error(), "does not offer SFTP") {
		t.Errorf("err = %v", err)
	}
	if left := leftovers(t); len(left) != 0 {
		t.Errorf("a failed open left %v behind", left)
	}
}

func TestRemoteFile(t *testing.T) {
	tests := []struct {
		driver, dsn string
		want        bool
	}{
		{"", "sqlite:./app.db", true},
		{"", "SQLite3:/var/app.db", true},
		{"", "file:app.db", true},
		{"sqlite", "/var/app.db", true},
		{"", "/var/app.db", false},
		{"", "postgres://db:5432/app", false},
		{"postgres", "file:app.db", false},
		{"", "libsql://db.example.com", false},
	}
	for _, tt := range tests {
		if got := sshtunnel.RemoteFile(tt.driver, tt.dsn); got != tt.want {
			t.Errorf("RemoteFile(%q, %q) = %v, want %v", tt.driver, tt.dsn, got, tt.want)
		}
	}
}

func TestRemotePath(t *testing.T) {
	tests := []struct{ dsn, path, query string }{
		{"sqlite:/var/data/app.db", "/var/data/app.db", ""},
		{"sqlite:///var/data/app.db", "/var/data/app.db", ""},
		{"sqlite3:data/app.db?mode=ro", "data/app.db", "mode=ro"},
		{"file:my%20app.db", "my app.db", ""},
		{"sqlite:~/app.db", "app.db", ""},
		{"app.db", "app.db", ""},
	}
	for _, tt := range tests {
		path, query, err := sshtunnel.RemotePath(tt.dsn)
		if err != nil || path != tt.path || query != tt.query {
			t.Errorf("RemotePath(%q) = %q, %q, %v; want %q, %q", tt.dsn, path, query, err, tt.path, tt.query)
		}
	}
	for _, dsn := range []string{"sqlite:", "sqlite:?mode=ro", "sqlite::memory:", "sqlite:~", "postgres://db/app"} {
		if _, _, err := sshtunnel.RemotePath(dsn); err == nil {
			t.Errorf("RemotePath(%q): want an error", dsn)
		}
	}
}
