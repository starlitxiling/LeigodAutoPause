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
	if st2.IsAccelerating || !st2.LastManualPauseHit {
		t.Fatalf("expected stopped & manual pause hit, got %+v", st2)
	}
}
