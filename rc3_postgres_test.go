//go:build integration && release && rc2

package atomos

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Never consume a caller's DSN. The temporary cluster has no TCP listener and
// its Unix socket is inside a private directory owned by this test process.
type pgLedger struct {
	socket, database string
}

func (db pgLedger) command(ctx context.Context, tool string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, tool, args...)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "PG") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "PGHOST="+db.socket, "PGUSER=fixture", "PGDATABASE="+db.database, "PGCONNECT_TIMEOUT=4")
	return cmd
}

func (db pgLedger) must(t *testing.T, tool string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	if b, err := db.command(ctx, tool, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s failed: %v %s", tool, err, b)
	}
}

func (db pgLedger) apply(w ledgerWriter, op, value string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	role := "fixture"
	var query string
	switch op {
	case "create":
		query = "INSERT INTO public.ledger VALUES (1, :'g', :'i', :'b') RETURNING balance"
	case "claim":
		query = "UPDATE public.ledger SET generation=:'g', incarnation=:'i' WHERE id=1 AND balance=:'b' AND (generation<:'g' OR (generation=:'g' AND incarnation=:'i')) RETURNING balance"
	case "increment":
		role = "actor_writer"
		query = "SELECT * FROM public.increment_ledger(:'g', :'i', :'b')"
	default:
		return "", fmt.Errorf("unknown operation %s", op)
	}
	cmd := db.command(ctx, "psql", "-XAtq", "-U", role, "-v", "ON_ERROR_STOP=1",
		"-v", "g="+strconv.FormatUint(w.generation, 10), "-v", "i="+strconv.FormatUint(w.incarnation, 10), "-v", "b="+value)
	cmd.Stdin = strings.NewReader(query + ";\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("postgres %s: %w %s", op, err, out)
	}
	result := strings.TrimSpace(string(out))
	if result == "" {
		return "", errLedgerRefused
	}
	return result, nil
}

func TestRC3Postgres(t *testing.T) {
	if os.Getenv("ATOMOS_POSTGRES_FIXTURE") != "1" {
		t.Skip("run make test-postgres")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	db := pgLedger{root, "live"}
	db.must(t, "initdb", "-D", dir, "-U", "fixture", "--auth-local=trust", "--auth-host=reject", "--no-locale", "--encoding=UTF8")
	config := []byte("listen_addresses = ''\nunix_socket_directories = '" + strings.ReplaceAll(root, "'", "''") + "'\nunix_socket_permissions = 0700\n")
	if err := os.WriteFile(filepath.Join(dir, "postgresql.auto.conf"), config, 0600); err != nil {
		t.Fatal(err)
	}
	db.must(t, "pg_ctl", "-D", dir, "-l", filepath.Join(root, "server.log"), "-w", "start")
	t.Cleanup(func() { db.must(t, "pg_ctl", "-D", dir, "-m", "fast", "-w", "stop") })
	db.must(t, "createdb", "live")
	db.must(t, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-c", "CREATE ROLE actor_writer LOGIN", "-f", "testdata/release/ledger.sql")
	backup := filepath.Join(root, "ledger.dump")
	testLedgerRecovery(t, db, func(t *testing.T) {
		db.must(t, "pg_dump", "-Fc", "-f", backup, db.database)
	}, func(t *testing.T) ledgerDatabase {
		next := pgLedger{root, "restored"}
		db.must(t, "createdb", next.database)
		next.must(t, "pg_restore", "--exit-on-error", "--single-transaction", "-d", next.database, backup)
		// An ordinary actor must have no direct table privileges, including
		// after restoring the function and grants from the backup.
		cmd := next.command(t.Context(), "psql", "-XAtq", "-U", "actor_writer", "-v", "ON_ERROR_STOP=1", "-c", "SELECT has_table_privilege('public.ledger','UPDATE')")
		if b, e := cmd.Output(); e != nil || strings.TrimSpace(string(b)) != "f" {
			t.Fatalf("writer privilege: %s %v", b, e)
		}
		return next
	})
	t.Run("older_backup", func(t *testing.T) {
		testPostgresRollback(t, pgLedger{root, "restored"}, backup, dir)
	})
	// Race two updates against the same prior balance on the original copy.
	// Its actor has shut down. Use the two largest uint64 values to check unsigned token handling.
	db.must(t, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-c", "UPDATE public.ledger SET generation=18446744073709551614, incarnation=18446744073709551615 WHERE id=1")
	writer := ledgerWriter{^uint64(0) - 1, ^uint64(0)}
	replies := make(chan error, 2)
	for range 2 {
		go func() {
			v, err := db.apply(writer, "increment", "42")
			if err == nil && v != "43" {
				err = fmt.Errorf("balance %s", v)
			}
			replies <- err
		}()
	}
	a, b := <-replies, <-replies
	if !(a == nil && errors.Is(b, errLedgerRefused) || b == nil && errors.Is(a, errLedgerRefused)) {
		t.Fatalf("expected one committed update, one refusal: %v %v", a, b)
	}
}

// Test a restore whose backup predates an acknowledged write. The separate
// restored database models an application journal outside this rollback.
func testPostgresRollback(t *testing.T, journal pgLedger, backup, dir string) {
	scalar := func(db pgLedger, sql string) string {
		t.Helper()
		cmd := db.command(t.Context(), "psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-c", sql)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("query: %v %s", err, b)
		}
		return strings.TrimSpace(string(b))
	}
	state := func(db pgLedger, want string) ledgerWriter {
		t.Helper()
		row := scalar(db, "SELECT generation, incarnation, balance FROM public.ledger WHERE id=1")
		var w ledgerWriter
		var balance string
		if n, err := fmt.Sscanf(row, "%d|%d|%s", &w.generation, &w.incarnation, &balance); n != 3 || err != nil || balance != want {
			t.Fatalf("unexpected restored ledger %q (want %s): %v", row, want, err)
		}
		return w
	}
	latest := state(journal, "43")
	target := pgLedger{journal.socket, "older_backup"}
	journal.must(t, "createdb", target.database)
	// Close ingress before loading the old grant and the now-obsolete token.
	scalar(journal, "REVOKE CONNECT ON DATABASE older_backup FROM PUBLIC")
	target.must(t, "pg_restore", "--exit-on-error", "--single-transaction", "-d", target.database, backup)
	stale := state(target, "42")
	if stale.generation >= latest.generation || latest.generation == ^uint64(0) {
		t.Fatal("expected an older snapshot and a usable high-water mark")
	}
	if scalar(target, "SELECT has_database_privilege('actor_writer',current_database(),'CONNECT')") != "f" {
		t.Fatal("writer could enter an unreconciled database")
	}
	// Verify rollback of a failed conversion does not partially mutate the row.
	scalar(target, "BEGIN; ALTER TABLE public.ledger ADD COLUMN schema_version int NOT NULL DEFAULT 2; UPDATE public.ledger SET balance=0; ROLLBACK")
	if state(target, "42") != stale {
		t.Fatal("rolled back migration changed writer")
	}
	// Reconcile the acknowledged +1 exactly once under a new storage token.
	// The coordinator in this fixture has already shut down. No old actor
	// or production service is contacted.
	next := ledgerWriter{latest.generation + 1, latest.incarnation}
	apply := func(generation uint64) string {
		return scalar(target, fmt.Sprintf(
			"UPDATE public.ledger SET generation=%d, incarnation=%d, balance=43 WHERE id=1 AND balance=42 AND generation=%d AND incarnation=%d AND %d > %d RETURNING balance",
			generation, next.incarnation, stale.generation, stale.incarnation, generation, latest.generation))
	}
	scalar(target, "ALTER TABLE public.ledger ADD COLUMN schema_version int NOT NULL DEFAULT 2 CHECK (schema_version = 2)")
	if apply(latest.generation) != "" || apply(next.generation) != "43" || apply(next.generation) != "" {
		t.Fatal("reconciliation accepted a reused generation or duplicate effect")
	}
	// Stop only this private fixture and force recovery from its WAL.
	target.must(t, "pg_ctl", "-D", dir, "-l", filepath.Join(target.socket, "server.log"), "-m", "immediate", "-w", "restart")
	if state(target, "43") != next || scalar(target, "SELECT count(*) FROM public.ledger WHERE schema_version=2") != "1" {
		t.Fatal("WAL recovery lost the acknowledged row")
	}
	if scalar(target, "SELECT has_table_privilege('actor_writer','public.ledger','INSERT,UPDATE,DELETE,TRUNCATE') OR has_schema_privilege('actor_writer','public','CREATE')") != "f" {
		t.Fatal("actor has direct write or DDL privileges")
	}
	scalar(target, "GRANT CONNECT ON DATABASE older_backup TO actor_writer")
	stale.assert(t, target, "increment", "43", "refused")
	latest.assert(t, target, "increment", "43", "refused")
	next.assert(t, target, "increment", "43", "44")
	next.assert(t, target, "increment", "43", "refused")
	// Roll back only the schema, never the acknowledged data or fencing token.
	scalar(target, "ALTER TABLE public.ledger DROP COLUMN schema_version")
	if state(target, "44") != next {
		t.Fatal("schema rollback lost a write or fence")
	}
	latest.assert(t, target, "increment", "44", "refused")
	t.Logf("older backup reconciled 42 to 43, generation %d > %d, WAL and schema rollback preserved 44", next.generation, latest.generation)
}
