package llog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanLeigodLogs(t *testing.T) {
	root := t.TempDir()
	llogsDir := filepath.Join(root, "resources", "llogs")
	if err := os.MkdirAll(llogsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	tok := "DUMMY_LOG_TOK_" + strings.Repeat("X", 16)
	sample := "[21236][2026-12-05 01:55:15.808] [debug] notify [accelerating-status-change] {\"id\":\"1559\",\"status\":\"running\",\"option\":{\"game_id\":1559,\"game_name\":\"Valorant\",\"account_token\":\"" + tok + "\"}}\n"
	if err := os.WriteFile(filepath.Join(llogsDir, "main-2026-12-5.log"), []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}

	st := ScanLeigodLogs(root)
	if st.LatestToken != tok {
		t.Fatalf("got token %q, want %q", st.LatestToken, tok)
	}
	if !st.IsAccelerating || st.CurrentGameID != 1559 || st.CurrentGameName != "Valorant" {
		t.Fatalf("unexpected parsed state: %+v", st)
	}

	procs := ResolveProcessesForGame(st.CurrentGameID, nil)
	if len(procs) != 1 || procs[0] != "valorant-win64-shipping.exe" {
		t.Fatalf("unexpected resolved processes: %+v", procs)
	}

	// Simulate stop-acc + pause-user-time appended later
	sampleStopped := sample +
		"[21236][2026-12-05 02:00:16.763] [info]  ipc handle stop-acc with [{\"reason\":\"detail\"}]\n" +
		"[21236][2026-12-05 02:00:17.755] [info]  ipc handle pause-user-time with [{}]\n"
	_ = os.WriteFile(filepath.Join(llogsDir, "main-2026-12-5.log"), []byte(sampleStopped), 0o644)

	st2 := ScanLeigodLogs(root)
	if st2.IsAccelerating || !st2.LastManualPauseHit || st2.DurationState != DurationStatePaused {
		t.Fatalf("expected stopped & manual pause hit, got %+v", st2)
	}

	// Simulate clicking "开启时长" (recover-user-time) WITHOUT accelerating any game!
	sampleRecovered := sampleStopped +
		"[21236][2026-12-05 15:48:04.109] [info]  ipc handle recover-user-time with [{}]\n"
	_ = os.WriteFile(filepath.Join(llogsDir, "main-2026-12-5.log"), []byte(sampleRecovered), 0o644)

	st3 := ScanLeigodLogs(root)
	if st3.IsAccelerating || st3.DurationState != DurationStateActive || st3.LastManualPauseHit {
		t.Fatalf("expected DurationStateActive after recover-user-time, got %+v", st3)
	}

	// Test datacenter game_path_valid.json lookup
	dcDir := filepath.Join(root, "resources", "leishenSdk", "datacenter")
	_ = os.MkdirAll(dcDir, 0o755)
	_ = os.WriteFile(filepath.Join(dcDir, "game_path_valid.json"), []byte(`[{"parent_game_id":4847,"game_id":264,"info":{"reg_relativepath":"Binaries\\Win64\\bf3.exe"}}]`), 0o644)
	bfProcs := ResolveProcessesForGame(264, nil, root)
	if len(bfProcs) != 1 || bfProcs[0] != "bf3.exe" {
		t.Fatalf("expected bf3.exe from game_path_valid.json, got %+v", bfProcs)
	}
}
