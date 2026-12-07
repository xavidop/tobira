package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xavidop/tobira/internal/sshtunnel/sshtest"
)

// TestQueryRemoteSQLiteOverSSH reads a real SQLite database that lives on
// an SSH server through the binary. The database is in write-ahead mode
// with a writer still attached, so its rows are only in the log: the copy
// must carry them, refuse writes, and leave nothing behind.
func TestQueryRemoteSQLiteOverSSH(t *testing.T) {
	bin := buildBinary(t)
	env := isolatedEnv(t)
	dir := t.TempDir()
	home, tmp := filepath.Join(dir, "home"), filepath.Join(dir, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	pub, key, err := sshtest.ClientKey(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := sshtest.Start(sshtest.Options{Authorized: pub, Home: home})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	kh := filepath.Join(dir, "known_hosts")
	if err := srv.WriteKnownHosts(kh); err != nil {
		t.Fatal(err)
	}

	remote := filepath.Join(home, "app.db")
	db, err := sql.Open("sqlite", "file:"+remote)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		"pragma journal_mode = wal",
		"pragma wal_autocheckpoint = 0",
		"create table t (id integer primary key, name text)",
		"insert into t values (1, 'a'), (2, 'b')",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if st, err := os.Stat(remote + "-wal"); err != nil || st.Size() == 0 {
		t.Fatalf("the fixture has no write-ahead log to copy: %v", err)
	}

	cfg := filepath.Join(dir, "config.yaml")
	body := "connections:\n  - name: box\n    dsn: sqlite:app.db\n" +
		"    ssh:\n      host: " + srv.Addr + "\n      user: deploy\n      key: " + key + "\n      known_hosts: " + kh + "\n"
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	env = append(env, "TOBIRA_CONFIG="+cfg, "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)

	out, errOut, code := runBoth(t, bin, env, "query", "box", "select name from t order by id", "--format", "csv")
	if code != 0 || out != "name\na\nb\n" {
		t.Fatalf("read: code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	_, errOut, code = runBoth(t, bin, env, "query", "box", "insert into t values (3, 'c')")
	if code == 0 || !strings.Contains(errOut, "read-only") {
		t.Errorf("a write to the copy must be refused: code=%d stderr=%q", code, errOut)
	}
	var n int
	if err := db.QueryRow("select count(*) from t").Scan(&n); err != nil || n != 2 {
		t.Errorf("the database on the server has %d rows (err %v), want it untouched", n, err)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("copies left behind: %v (err %v)", left, err)
	}
}
