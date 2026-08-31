// Command dbping measures the round-trip latency to the configured database.
//
// It opens the DB with the SAME pool/pragma setup the app uses (internal/db.Open),
// then times N sequential `SELECT 1` round-trips and reports min/median/p95/max
// plus the implied per-operation query budget for a 200ms target. This is the
// number that decides the SQL-optimization strategy: with a low latency you are
// already under 200ms; with a high one, Turso embedded replicas are the fix.
//
// Usage (with your real credentials in the environment):
//
//	DATABASE_URL='libsql://<db>.turso.io?authToken=...' go run ./cmd/dbping
//	# or
//	TURSO_DATABASE_URL='libsql://<db>.turso.io' TURSO_AUTH_TOKEN='...' go run ./cmd/dbping -n 50
//
// Run it FROM WHERE THE APP RUNS (e.g. the Render shell) to measure the real
// server→DB path; running from your laptop measures your laptop→DB path instead.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"taxi-mvp/internal/db"
)

// databaseURL mirrors internal/config.getDatabaseURL so this tool needs only the
// DB env vars (not the bot tokens that config.Load requires).
func databaseURL() string {
	if u := os.Getenv("DATABASE_URL"); u != "" {
		return u
	}
	url := os.Getenv("TURSO_DATABASE_URL")
	token := os.Getenv("TURSO_AUTH_TOKEN")
	if url != "" && token != "" {
		sep := "?"
		if strings.HasSuffix(url, "?") {
			sep = ""
		} else if strings.Contains(url, "?") {
			sep = "&"
		}
		return url + sep + "authToken=" + token
	}
	return ""
}

func main() {
	n := flag.Int("n", 30, "number of sequential SELECT 1 pings to time")
	flag.Parse()

	url := databaseURL()
	if url == "" {
		fmt.Fprintln(os.Stderr, "dbping: set DATABASE_URL, or TURSO_DATABASE_URL + TURSO_AUTH_TOKEN")
		os.Exit(2)
	}

	database, err := db.Open(url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dbping: open: %v\n", err)
		os.Exit(1)
	}
	defer db.Close(database)

	// Warm up: establish and reuse a pooled connection so the timed pings measure
	// steady-state round-trips, not the first-connection TLS handshake.
	var one int
	if err := database.QueryRow(`SELECT 1`).Scan(&one); err != nil {
		fmt.Fprintf(os.Stderr, "dbping: warmup: %v\n", err)
		os.Exit(1)
	}

	durs := make([]time.Duration, 0, *n)
	for i := 0; i < *n; i++ {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := database.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "dbping: ping %d: %v\n", i+1, err)
			os.Exit(1)
		}
		durs = append(durs, time.Since(start))
	}

	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	at := func(q float64) time.Duration { return durs[int(float64(len(durs)-1)*q+0.5)] }
	median := at(0.5)

	var total time.Duration
	for _, d := range durs {
		total += d
	}
	mean := total / time.Duration(len(durs))

	fmt.Printf("pings=%d  min=%v  median=%v  mean=%v  p95=%v  max=%v\n",
		*n, durs[0].Round(time.Microsecond), median.Round(time.Microsecond),
		mean.Round(time.Microsecond), at(0.95).Round(time.Microsecond), durs[len(durs)-1].Round(time.Microsecond))

	budget := 0
	if median > 0 {
		budget = int(200 * time.Millisecond / median)
	}
	fmt.Printf("→ ~%v per query. To stay under 200ms an operation can make ~%d queries.\n", median.Round(time.Millisecond), budget)

	switch {
	case median <= 15*time.Millisecond:
		fmt.Println("→ Latency is low (DB is close). The hot paths (~4 queries) are already well under 200ms — no further SQL work needed for the target.")
	case median <= 40*time.Millisecond:
		fmt.Println("→ Moderate latency. The folded hot paths (~4 queries) are around/under 200ms; embedded replicas would add comfortable headroom.")
	default:
		fmt.Println("→ High latency (DB is far / cross-region). Even ~4 queries exceed 200ms — use Turso embedded replicas (local reads) or move the DB closer to the app.")
	}
}
