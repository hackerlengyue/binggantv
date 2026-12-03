package store

import (
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestReview15CanonicalIncomingConflictsWithBlockedRetainedLegacy(t *testing.T) {
	rawURL := "https://example.com/review15-canonical-vs-retained.m3u8"
	routeX := model.Channel{model.KeyName: "Route X", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token="}
	legacyA, canonicalB := networkProgressIDFixtures(t, routeX)

	t.Run("dest_retained_blocked_incoming_canonical_aborts_atomically", func(t *testing.T) {
		dest := review14Open(t)
		defer dest.Close()

		v1Raw := review14Backup(t, 1, "cfg-x", rawURL, []model.Channel{routeX}, []model.PlaybackProgress{
			{ID: legacyA, Kind: "network", PositionSec: 25, DurationSec: 600, UpdatedAt: time.Unix(100, 0).UTC()},
			{ID: canonicalB, Kind: "local", PositionSec: 5, DurationSec: 600, UpdatedAt: time.Unix(100, 0).UTC()},
		}, nil)
		if _, err := dest.ImportBackup(v1Raw, BackupRestoreReplace); err != nil {
			t.Fatalf("v1 replace: %v", err)
		}

		// Export a v2 backup holding a newer canonical checkpoint at A (headerless route).
		src := review14Open(t)
		defer src.Close()
		review14Insert(t, src, legacyA, "network", 90, 200)
		v2Raw, err := src.ExportBackup()
		if err != nil {
			t.Fatalf("v2 export: %v", err)
		}

		if _, err := dest.ImportBackup(v2Raw, BackupRestoreMerge); err == nil {
			t.Fatal("expected merge conflict when incoming canonical row collides with blocked retained legacy row")
		}
		var pos float64
		if err := dest.db.QueryRow(`SELECT position_sec FROM playback_progress WHERE id = ?`, legacyA).Scan(&pos); err != nil {
			t.Fatalf("read retained row after rollback: %v", err)
		}
		if pos != 25 {
			t.Fatalf("retained position = %v, want 25", pos)
		}
		owners := review14LoadOwners(t, dest)
		if owners[legacyA] != canonicalB {
			t.Fatalf("retained owner[%q] = %q, want %q", legacyA, owners[legacyA], canonicalB)
		}
	})

	t.Run("dest_canonical_incoming_retained_blocked_aborts_atomically", func(t *testing.T) {
		dest := review14Open(t)
		defer dest.Close()
		review14Insert(t, dest, legacyA, "network", 30, 100)
		review14Insert(t, dest, canonicalB, "local", 5, 100)

		src := review14Open(t)
		defer src.Close()
		review14Insert(t, src, legacyA, "network", 90, 200)
		review14SaveOwners(t, src, map[string]string{legacyA: canonicalB})
		v2Raw, err := src.ExportBackup()
		if err != nil {
			t.Fatalf("v2 export: %v", err)
		}

		if _, err := dest.ImportBackup(v2Raw, BackupRestoreMerge); err == nil {
			t.Fatal("expected merge conflict when incoming blocked retained row collides with destination canonical row")
		}
		var pos float64
		if err := dest.db.QueryRow(`SELECT position_sec FROM playback_progress WHERE id = ?`, legacyA).Scan(&pos); err != nil {
			t.Fatalf("read canonical row after rollback: %v", err)
		}
		if pos != 30 {
			t.Fatalf("canonical position = %v, want 30", pos)
		}
		if owners := review14LoadOwners(t, dest); len(owners) != 0 {
			t.Fatalf("unexpected owners after rollback: %v", owners)
		}
	})
}

func TestReview15V1MergeRejectsCycleWithExistingV2Ownership(t *testing.T) {
	rawURL := "https://example.com/review15-v1-cycle.m3u8"
	route := model.Channel{model.KeyName: "Route X", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token="}
	legacyA, canonicalB := networkProgressIDFixtures(t, route)

	dest := review14Open(t)
	defer dest.Close()

	// Restore a valid v2 backup carrying retained ownership B -> A.
	v2Raw := review14Backup(t, 2, "", "", nil, []model.PlaybackProgress{
		{ID: canonicalB, Kind: "network", PositionSec: 50, DurationSec: 600, UpdatedAt: time.Unix(200, 0).UTC()},
	}, map[string]string{canonicalB: legacyA})
	if _, err := dest.ImportBackup(v2Raw, BackupRestoreReplace); err != nil {
		t.Fatalf("v2 replace: %v", err)
	}

	// Merge a v1 backup with network A -> B and an older local row at B.
	v1Raw := review14Backup(t, 1, "cfg-v1", rawURL, []model.Channel{route}, []model.PlaybackProgress{
		{ID: legacyA, Kind: "network", PositionSec: 20, DurationSec: 600, UpdatedAt: time.Unix(150, 0).UTC()},
		{ID: canonicalB, Kind: "local", PositionSec: 10, DurationSec: 600, UpdatedAt: time.Unix(100, 0).UTC()},
	}, nil)

	if _, err := dest.ImportBackup(v1Raw, BackupRestoreMerge); err == nil {
		t.Fatal("expected v1 merge creating cycle A->B / B->A to fail atomically")
	}
	owners := review14LoadOwners(t, dest)
	if len(owners) != 1 || owners[canonicalB] != legacyA {
		t.Fatalf("owners after cycle rollback = %v, want only %q->%q", owners, canonicalB, legacyA)
	}
}

func TestReview15V1EqualTimestampLocalDoesNotBlockNetworkMove(t *testing.T) {
	rawURL := "https://example.com/review15-v1-tie.m3u8"
	route := model.Channel{model.KeyName: "Route Tie", model.KeyURL: rawURL, model.KeyHTTPHeader: "X-Token="}
	legacyA, canonicalB := networkProgressIDFixtures(t, route)

	dest := review14Open(t)
	defer dest.Close()
	review14Insert(t, dest, canonicalB, "network", 20, 200)

	v1Raw := review14Backup(t, 1, "cfg-tie", rawURL, []model.Channel{route}, []model.PlaybackProgress{
		{ID: legacyA, Kind: "network", PositionSec: 40, DurationSec: 600, UpdatedAt: time.Unix(400, 0).UTC()},
		{ID: canonicalB, Kind: "local", PositionSec: 10, DurationSec: 600, UpdatedAt: time.Unix(200, 0).UTC()},
	}, nil)
	if _, err := dest.ImportBackup(v1Raw, BackupRestoreMerge); err != nil {
		t.Fatalf("v1 merge: %v", err)
	}

	var kind string
	var pos float64
	var updated int64
	if err := dest.db.QueryRow(`SELECT kind, position_sec, updated_at FROM playback_progress WHERE id = ?`, canonicalB).Scan(&kind, &pos, &updated); err != nil {
		t.Fatalf("read canonical B: %v", err)
	}
	if kind != "network" || pos != 40 || updated != 400 {
		t.Fatalf("canonical B = (%q, %v, %d), want (network, 40, 400)", kind, pos, updated)
	}
	review14RequireAbsent(t, dest, legacyA)
}
