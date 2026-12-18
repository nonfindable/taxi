-- +goose Up
-- 1) Per-participant trip lookups. Almost every hot path asks "does this
--    driver / rider have a trip in status X" (dispatch NOT EXISTS, accept
--    re-check, POST /driver/location, rider active-trip lookups). Only
--    idx_trips_status(status) existed, so each of those scanned every trip in
--    that status.
CREATE INDEX IF NOT EXISTS idx_trips_driver_status ON trips(driver_user_id, status);
CREATE INDEX IF NOT EXISTS idx_trips_rider_status ON trips(rider_user_id, status);

-- 2) History for trips freed by a reassignment. trips.request_id is UNIQUE, so
--    when a driver cancels and the requeued request is accepted by another
--    driver, the old (terminal) trip row must leave `trips`. AssignmentService
--    now copies it and its GPS trace here, in the same transaction, instead of
--    deleting them outright. Rebuilding `trips` to replace the UNIQUE constraint
--    was rejected as too risky on Turso (foreign keys cannot be toggled inside
--    goose's transaction, and trip_locations references trips).
CREATE TABLE IF NOT EXISTS trips_archive (
  id TEXT PRIMARY KEY,
  request_id TEXT NOT NULL,
  driver_user_id INTEGER NOT NULL,
  rider_user_id INTEGER NOT NULL,
  status TEXT NOT NULL,
  started_at TEXT,
  finished_at TEXT,
  distance_m INTEGER NOT NULL DEFAULT 0,
  fare_amount INTEGER NOT NULL DEFAULT 0,
  cancelled_at TEXT,
  cancelled_by VARCHAR(20),
  cancel_reason TEXT,
  rider_bonus_used INTEGER NOT NULL DEFAULT 0,
  arrived_at TEXT,
  arrived_rider_notified_at TEXT,
  archived_at TEXT NOT NULL DEFAULT (datetime('now')),
  archive_reason TEXT
);
CREATE INDEX IF NOT EXISTS idx_trips_archive_request ON trips_archive(request_id);
CREATE INDEX IF NOT EXISTS idx_trips_archive_driver ON trips_archive(driver_user_id);

CREATE TABLE IF NOT EXISTS trip_locations_archive (
  id INTEGER PRIMARY KEY,
  trip_id TEXT NOT NULL,
  lat REAL NOT NULL,
  lng REAL NOT NULL,
  ts TEXT NOT NULL,
  archived_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_trip_locations_archive_trip_ts ON trip_locations_archive(trip_id, ts);

-- +goose Down
DROP INDEX IF EXISTS idx_trip_locations_archive_trip_ts;
DROP TABLE IF EXISTS trip_locations_archive;
DROP INDEX IF EXISTS idx_trips_archive_driver;
DROP INDEX IF EXISTS idx_trips_archive_request;
DROP TABLE IF EXISTS trips_archive;
DROP INDEX IF EXISTS idx_trips_rider_status;
DROP INDEX IF EXISTS idx_trips_driver_status;
