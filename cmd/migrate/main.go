package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/pressly/goose/v3"
	_ "github.com/tursodatabase/libsql-client-go/libsql"

	_ "taxi-mvp/db/migrations"
	"taxi-mvp/internal/db/driverapprepair"
	"taxi-mvp/internal/db/ledgerrepair"
	"taxi-mvp/internal/db/legalfingerrepair"
	"taxi-mvp/internal/db/legalrepair"
)

func main() {
	_ = godotenv.Load()

	up := flag.Bool("up", false, "run migrations up")
	down := flag.Bool("down", false, "run last migration down")
	flag.Parse()

	if *up == *down {
		log.Fatal("set exactly one of -up or -down")
	}

	_ = os.Chdir(findProjectRoot())
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		url := os.Getenv("TURSO_DATABASE_URL")
		token := os.Getenv("TURSO_AUTH_TOKEN")
		if url != "" && token != "" {
			sep := "?"
			if strings.Contains(url, "?") {
				sep = "&"
			}
			dbURL = url + sep + "authToken=" + token
		}
	}
	if dbURL == "" {
		log.Fatal("DATABASE_URL or TURSO_DATABASE_URL + TURSO_AUTH_TOKEN required")
	}

	db, err := sql.Open("libsql", dbURL)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		log.Fatalf("ping db: %v", err)
	}
	if err := goose.SetDialect("sqlite3"); err != nil {
		log.Fatalf("set dialect: %v", err)
	}

	ctx := context.Background()
	// Two replicas starting at once would both run `migrate -up` against the same database; goose
	// v3.22 has no SQLite session locker, so serialise with a lease row of our own.
	release, err := acquireMigrationLock(ctx, db)
	if err != nil {
		log.Fatalf("migration lock: %v", err)
	}
	runErr := run(ctx, db, *up)
	release()
	if runErr != nil {
		log.Fatal(runErr)
	}
}

func run(ctx context.Context, db *sql.DB, up bool) error {
	dir := "db/migrations"
	if !up {
		if err := goose.RunContext(ctx, "down", db, dir); err != nil {
			return fmt.Errorf("migrate down: %w", err)
		}
		log.Println("migration down: ok")
		return nil
	}
	if err := goose.RunContext(ctx, "up", db, dir); err != nil {
		return fmt.Errorf("migrate up: %w", err)
	}
	if err := legalrepair.Ensure(ctx, db); err != nil {
		return fmt.Errorf("legal schema repair: %w", err)
	}
	if err := ledgerrepair.Ensure(ctx, db); err != nil {
		return fmt.Errorf("driver_ledger schema repair: %w", err)
	}
	if err := legalfingerrepair.Ensure(ctx, db); err != nil {
		return fmt.Errorf("drivers legal fingerprint column repair: %w", err)
	}
	if err := driverapprepair.Ensure(ctx, db); err != nil {
		return fmt.Errorf("drivers app location columns repair: %w", err)
	}
	log.Println("migrations up: ok")
	return nil
}

const (
	// migrationLockTTL is how long a lease is valid without renewal; a crashed holder's lock expires
	// after this and the next migrator takes over.
	migrationLockTTL = 2 * time.Minute
	// migrationLockWait bounds how long a second migrator waits for the first to finish.
	migrationLockWait = 15 * time.Minute
	migrationLockPoll = 2 * time.Second
)

// acquireMigrationLock takes a lease in the single-row goose_migration_lock table. The take is one
// atomic statement: insert the row, or overwrite it only when the current lease has expired. While
// held, the lease is renewed in the background; the returned release stops renewal and deletes the
// row (only if still ours).
func acquireMigrationLock(ctx context.Context, db *sql.DB) (release func(), err error) {
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS goose_migration_lock (
			id          INTEGER PRIMARY KEY CHECK (id = 1),
			owner       TEXT NOT NULL,
			acquired_at INTEGER NOT NULL,
			expires_at  INTEGER NOT NULL
		)`); err != nil {
		return nil, fmt.Errorf("create lock table: %w", err)
	}
	host, _ := os.Hostname()
	owner := fmt.Sprintf("%s:%d:%d", host, os.Getpid(), time.Now().UnixNano())
	ttl := int64(migrationLockTTL / time.Second)

	deadline := time.Now().Add(migrationLockWait)
	for {
		now := time.Now().Unix()
		res, err := db.ExecContext(ctx, `
			INSERT INTO goose_migration_lock (id, owner, acquired_at, expires_at) VALUES (1, ?1, ?2, ?3)
			ON CONFLICT(id) DO UPDATE SET owner = excluded.owner, acquired_at = excluded.acquired_at, expires_at = excluded.expires_at
			WHERE goose_migration_lock.expires_at < excluded.acquired_at`, owner, now, now+ttl)
		if err != nil {
			return nil, fmt.Errorf("take lock: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			break
		}
		if time.Now().After(deadline) {
			var holder string
			_ = db.QueryRowContext(ctx, `SELECT owner FROM goose_migration_lock WHERE id = 1`).Scan(&holder)
			return nil, fmt.Errorf("timed out after %s waiting for migration lock held by %q", migrationLockWait, holder)
		}
		log.Printf("migration lock held by another migrator; waiting")
		time.Sleep(migrationLockPoll)
	}
	log.Printf("migration lock acquired (%s)", owner)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(migrationLockTTL / 3)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if _, err := db.ExecContext(ctx, `UPDATE goose_migration_lock SET expires_at = ?1 WHERE id = 1 AND owner = ?2`,
					time.Now().Unix()+ttl, owner); err != nil {
					log.Printf("migration lock: renew: %v", err)
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		if _, err := db.ExecContext(context.Background(), `DELETE FROM goose_migration_lock WHERE id = 1 AND owner = ?1`, owner); err != nil {
			log.Printf("migration lock: release: %v (lease expires on its own)", err)
		}
	}, nil
}

// findProjectRoot walks up to find dir containing db/migrations.
func findProjectRoot() string {
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "db", "migrations")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		dir = parent
	}
}
