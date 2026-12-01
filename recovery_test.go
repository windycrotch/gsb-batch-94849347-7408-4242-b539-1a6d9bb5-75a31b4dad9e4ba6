package gopher

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hewiefreeman/GopherGameServer/core"
)

// writeSnapshot is a test helper that writes a recovery snapshot file directly, with an explicit
// modification time so "newest" selection can be exercised deterministically.
func writeSnapshot(t *testing.T, dir, name string, state serverRestore, modTime time.Time) {
	t.Helper()
	data, err := json.MarshalIndent(state, "", "    ")
	if err != nil {
		t.Fatalf("failed to marshal test snapshot: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("failed to write test snapshot: %v", err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatalf("failed to set snapshot mod time: %v", err)
	}
}

// TestRecoveryNormalShutdownRestoresRooms verifies the headline acceptance scenario: rooms created
// in one run, including their invite lists and variables, come back identically after a normal
// shut-down and restart, and an invited user can actually join the restored private room.
func TestRecoveryNormalShutdownRestoresRooms(t *testing.T) {
	recoveryDir := t.TempDir()
	ensureRoomType()

	// ---- Run 1: create rooms, invite a friend, set variables, then shut down cleanly. ----
	s1 := testSettings(t, 0, recoveryDir)
	startTestServer(t, s1)
	conn := waitForListener(t, s1)
	loginAs(t, conn, "owner")

	// Private room owned by "owner", capacity 4, with an invite for "friend".
	room, roomErr := core.NewRoom("privateRoom", testRoomType, true, 4, "owner")
	if roomErr != nil {
		t.Fatalf("NewRoom failed: %v", roomErr)
	}
	if err := room.AddInvite("friend"); err != nil {
		t.Fatalf("AddInvite failed: %v", err)
	}
	room.SetVariables(map[string]interface{}{
		"level":  7,
		"map":    "dungeon",
		"nested": map[string]interface{}{"a": 1.0},
	})

	// A public room too, to make sure both flavors survive.
	pub, pubErr := core.NewRoom("publicRoom", testRoomType, false, 0, "")
	if pubErr != nil {
		t.Fatalf("public NewRoom failed: %v", pubErr)
	}
	pub.SetVariable("mode", "deathmatch")

	if err := ShutDown(); err != nil {
		t.Fatalf("ShutDown failed: %v", err)
	}
	conn.Close()

	finalized, tmp := snapshotFileCount(t, recoveryDir)
	if finalized != 1 {
		t.Fatalf("expected exactly 1 finalized snapshot, got %d", finalized)
	}
	if tmp != 0 {
		t.Fatalf("expected no leftover .tmp files, got %d", tmp)
	}

	// ---- Run 2: restart and verify the rooms came back with invites and variables intact. ----
	ensureRoomType()
	s2 := testSettings(t, 0, recoveryDir)
	s2.RecoveryLocation = recoveryDir
	startTestServer(t, s2)
	defer func() {
		_ = ShutDown()
	}()

	if core.RoomCount() != 2 {
		t.Fatalf("expected 2 recovered rooms, got %d", core.RoomCount())
	}

	restored, err := core.GetRoom("privateRoom")
	if err != nil {
		t.Fatalf("privateRoom was not recovered: %v", err)
	}
	if restored.Type() != testRoomType || !restored.IsPrivate() || restored.Owner() != "owner" || restored.MaxUsers() != 4 {
		t.Fatalf("recovered room attributes mismatch: type=%q private=%v owner=%q max=%d",
			restored.Type(), restored.IsPrivate(), restored.Owner(), restored.MaxUsers())
	}
	invites, err := restored.InviteList()
	if err != nil || len(invites) != 1 || invites[0] != "friend" {
		t.Fatalf("invite list not restored correctly: %v (err=%v)", invites, err)
	}
	vars, err := restored.GetVariables(nil)
	if err != nil {
		t.Fatalf("GetVariables failed: %v", err)
	}
	// JSON round-trip turns all numbers into float64.
	if vars["level"].(float64) != 7.0 || vars["map"] != "dungeon" {
		t.Fatalf("room variables not restored correctly: %v", vars)
	}
	nested, ok := vars["nested"].(map[string]interface{})
	if !ok || nested["a"].(float64) != 1.0 {
		t.Fatalf("nested room variable not restored: %v", vars["nested"])
	}

	// The invited user must be able to join the restored private room over a real connection.
	// The join is driven through the websocket protocol so all socket writes stay in the server's
	// session goroutine.
	friendConn := waitForListener(t, s2)
	defer friendConn.Close()
	loginAs(t, friendConn, "friend")
	if _, err := core.GetUser("friend"); err != nil {
		t.Fatalf("friend login did not register a user: %v", err)
	}
	friendResp := joinRoomOverSocket(t, friendConn, "privateRoom")
	if _, hasErr := friendResp["e"]; hasErr {
		t.Fatalf("invited friend could not join recovered room: %v", friendResp["e"])
	}
	if restored.NumUsers() != 1 {
		t.Fatalf("expected 1 user in recovered room, got %d", restored.NumUsers())
	}

	// A non-invited user must still be rejected by the restored private room.
	strangerConn := waitForListener(t, s2)
	defer strangerConn.Close()
	loginAs(t, strangerConn, "stranger")
	if _, err := core.GetUser("stranger"); err != nil {
		t.Fatalf("stranger login failed: %v", err)
	}
	strangerResp := joinRoomOverSocket(t, strangerConn, "privateRoom")
	if _, hasErr := strangerResp["e"]; !hasErr {
		t.Fatal("non-invited user was allowed into the recovered private room")
	}

	// Public room variable check.
	pubRestored, err := core.GetRoom("publicRoom")
	if err != nil {
		t.Fatalf("publicRoom was not recovered: %v", err)
	}
	pubVars, _ := pubRestored.GetVariables(nil)
	if pubVars["mode"] != "deathmatch" {
		t.Fatalf("public room variable not restored: %v", pubVars)
	}
}

// TestRecoveryEmptyDirectoryDoesNotCrash verifies an empty recovery folder yields an explicit
// "no candidates" result, no rooms, and a running server.
func TestRecoveryEmptyDirectoryDoesNotCrash(t *testing.T) {
	recoveryDir := t.TempDir()
	ensureRoomType()
	s := testSettings(t, 0, recoveryDir)
	startTestServer(t, s)
	defer func() { _ = ShutDown() }()

	if core.RoomCount() != 0 {
		t.Fatalf("expected no rooms with empty recovery dir, got %d", core.RoomCount())
	}
	// Server must still be functional: a connection establishes and logs in.
	conn := waitForListener(t, s)
	defer conn.Close()
	loginAs(t, conn, "alice")
	if _, err := core.GetUser("alice"); err != nil {
		t.Fatalf("login after empty-dir recovery failed: %v", err)
	}
}

// TestRecoveryCorruptedAndEmptySnapshots verifies corrupt files are skipped (falling through to
// an older valid snapshot), all-corrupt and empty-snapshot cases never restore bogus rooms.
func TestRecoveryCorruptedAndEmptySnapshots(t *testing.T) {
	ensureRoomType()

	t.Run("newest corrupted falls back to older valid snapshot", func(t *testing.T) {
		dir := t.TempDir()
		base := time.Now().Add(-2 * time.Hour)

		good := serverRestore{R: map[string]core.RoomRecoveryState{
			"goodRoom": {
				T: testRoomType, P: false, O: "!server!", M: 0,
				I: []string{},
				V: map[string]interface{}{"k": "v"},
			},
		}}
		writeSnapshot(t, dir, recoveryFilePrefix+" - old.grf", good, base)
		// Newer but corrupt file.
		corruptPath := filepath.Join(dir, recoveryFilePrefix+" - new.grf")
		if err := os.WriteFile(corruptPath, []byte("{this is not valid json"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(corruptPath, base.Add(time.Hour), base.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}

		s := testSettings(t, 0, dir)
		startTestServer(t, s)
		defer func() { _ = ShutDown() }()

		if core.RoomCount() != 1 {
			t.Fatalf("expected fallback recovery of 1 room, got %d", core.RoomCount())
		}
		room, err := core.GetRoom("goodRoom")
		if err != nil {
			t.Fatalf("goodRoom not recovered: %v", err)
		}
		vars, _ := room.GetVariables(nil)
		if vars["k"] != "v" {
			t.Fatalf("recovered variable mismatch: %v", vars)
		}
	})

	t.Run("all snapshots corrupted restores nothing", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, recoveryFilePrefix+" - broken.grf")
		if err := os.WriteFile(p, []byte("not json at all"), 0644); err != nil {
			t.Fatal(err)
		}

		s := testSettings(t, 0, dir)
		startTestServer(t, s)
		defer func() { _ = ShutDown() }()

		if core.RoomCount() != 0 {
			t.Fatalf("expected zero rooms from corrupt snapshots, got %d", core.RoomCount())
		}
		// Server stays alive and usable.
		conn := waitForListener(t, s)
		defer conn.Close()
		loginAs(t, conn, "bob")
		if _, err := core.GetUser("bob"); err != nil {
			t.Fatalf("server unusable after corrupt recovery: %v", err)
		}
	})

	t.Run("valid but empty snapshot restores nothing", func(t *testing.T) {
		dir := t.TempDir()
		writeSnapshot(t, dir, recoveryFilePrefix+" - empty.grf",
			serverRestore{R: map[string]core.RoomRecoveryState{}}, time.Now())

		s := testSettings(t, 0, dir)
		startTestServer(t, s)
		defer func() { _ = ShutDown() }()

		if core.RoomCount() != 0 {
			t.Fatalf("expected zero rooms from empty snapshot, got %d", core.RoomCount())
		}
	})

	t.Run("unrelated files are ignored", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hi"), 0644); err != nil {
			t.Fatal(err)
		}
		s := testSettings(t, 0, dir)
		startTestServer(t, s)
		defer func() { _ = ShutDown() }()
		if core.RoomCount() != 0 {
			t.Fatalf("expected zero rooms, got %d", core.RoomCount())
		}
	})
}

// TestRecoveryResultExplicit verifies the RecoveryResult contract directly without a server.
func TestRecoveryResultExplicit(t *testing.T) {
	ensureRoomType()
	prev := settings
	defer func() { settings = prev }()

	t.Run("no candidates", func(t *testing.T) {
		dir := t.TempDir()
		settings = &ServerSettings{RecoveryLocation: dir}
		res := recoverState()
		if res.Reason != RecoveryReasonNoCandidates || res.Recovered != 0 || res.Candidate != "" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("all invalid", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, recoveryFilePrefix+" - x.grf"), []byte("{"), 0644); err != nil {
			t.Fatal(err)
		}
		settings = &ServerSettings{RecoveryLocation: dir}
		res := recoverState()
		if res.Reason != RecoveryReasonAllInvalid {
			t.Fatalf("expected AllInvalid, got %+v", res)
		}
		if len(res.Errors) == 0 {
			t.Fatal("expected parse errors to be recorded")
		}
	})

	t.Run("successful recovery counts rooms", func(t *testing.T) {
		dir := t.TempDir()
		state := serverRestore{R: map[string]core.RoomRecoveryState{
			"r1": {T: testRoomType, P: true, O: "owner1", M: 3, I: []string{"u1", "u2"}, V: map[string]interface{}{"x": 1.0}},
		}}
		writeSnapshot(t, dir, recoveryFilePrefix+" - s.grf", state, time.Now())
		settings = &ServerSettings{RecoveryLocation: dir}
		res := recoverState()
		if res.Reason != RecoveryReasonOK || res.Recovered != 1 || res.Candidate == "" {
			t.Fatalf("unexpected result: %+v", res)
		}
		room, err := core.GetRoom("r1")
		if err != nil {
			t.Fatal(err)
		}
		invites, _ := room.InviteList()
		if len(invites) != 2 {
			t.Fatalf("invites not restored: %v", invites)
		}
	})
}

// TestWriteStateAtomicAndFailureObservable verifies the snapshot write is atomic (a complete .grf
// appears, no .tmp is left behind) and that an unwritable target returns an observable error
// instead of silently succeeding.
func TestWriteStateAtomicAndFailureObservable(t *testing.T) {
	ensureRoomType()

	t.Run("successful write leaves one complete file and no temp", func(t *testing.T) {
		dir := t.TempDir()
		state := serverRestore{R: map[string]core.RoomRecoveryState{
			"roomA": {T: testRoomType, P: false, O: "!server!", M: 0, I: []string{}, V: map[string]interface{}{"k": "v"}},
		}}
		if err := writeState(state, dir); err != nil {
			t.Fatalf("writeState returned an error: %v", err)
		}
		finalized, tmp := snapshotFileCount(t, dir)
		if finalized != 1 {
			t.Fatalf("expected 1 finalized snapshot, got %d", finalized)
		}
		if tmp != 0 {
			t.Fatalf("expected no leftover temp file, got %d", tmp)
		}
		// The written file must round-trip through the real recovery parser.
		prev := settings
		defer func() { settings = prev }()
		settings = &ServerSettings{RecoveryLocation: dir}
		res := recoverState()
		if res.Reason != RecoveryReasonOK || res.Recovered != 1 {
			t.Fatalf("written snapshot was not recoverable: %+v", res)
		}
	})

	t.Run("unwritable target returns an error and leaves no temp", func(t *testing.T) {
		// A path that is actually a file, not a directory, cannot host a new file.
		parent := t.TempDir()
		blocker := filepath.Join(parent, "not-a-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
		state := serverRestore{R: map[string]core.RoomRecoveryState{}}
		err := writeState(state, blocker)
		if err == nil {
			t.Fatal("expected writeState to fail when the target is not a directory")
		}
		// No half-written file should exist at the target.
		if entries, _ := os.ReadDir(blocker); entries != nil {
			t.Fatalf("expected no directory entries at a file target, got %d", len(entries))
		}
	})
}

// TestSaveStateFailureObservable verifies a failed snapshot is surfaced as an error rather than
// swallowed. saveState() is the exact function ShutDown() calls after freezing the server.
func TestSaveStateFailureObservable(t *testing.T) {
	ensureRoomType()
	dir := t.TempDir()
	// A path that exists but is a regular file cannot contain a new snapshot file.
	fileTarget := filepath.Join(dir, "a-file-not-a-dir")
	if err := os.WriteFile(fileTarget, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	prev := settings
	defer func() { settings = prev }()
	settings = &ServerSettings{RecoveryLocation: fileTarget}

	if err := saveState(); err == nil {
		t.Fatal("expected saveState to return the write error, got nil")
	}
	// And no half-written temp file is left behind.
	if entries, _ := os.ReadDir(fileTarget); entries != nil {
		t.Fatalf("expected no directory entries at a file target, got %d", len(entries))
	}
}
