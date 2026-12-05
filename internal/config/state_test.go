package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreConfigAndLevelDBFallback(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)

	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig default: %v", err)
	}
	if cfg.RunMode != RunModeOnDemand || cfg.CloseAction != CloseActionExitAndPause || !cfg.GameMonitorEnabled || cfg.GracePeriodSeconds != DefaultGraceSeconds {
		t.Fatalf("unexpected default config: %+v", cfg)
	}

	cfg.GracePeriodSeconds = 10 // below MinGraceSeconds -> should clamp to 30
	saved, err := store.SaveConfig(cfg)
	if err != nil || saved.GracePeriodSeconds != MinGraceSeconds {
		t.Fatalf("SaveConfig clamp failed: saved=%+v err=%v", saved, err)
	}

	// Test LevelDB UTF-16LE / binary log fallback token extraction
	ldbDir := filepath.Join(dir, "leveldb")
	_ = os.MkdirAll(ldbDir, 0o755)
	oldFile := filepath.Join(ldbDir, "000001.ldb")
	newFile := filepath.Join(ldbDir, "000002.log")
	oldTok := "DUMMY_OLD_" + strings.Repeat("1", 16)
	firstTok := "DUMMY_FIRST_" + strings.Repeat("2", 16)
	latestTok := "DUMMY_LATEST_" + strings.Repeat("3", 16)
	_ = os.WriteFile(oldFile, []byte(`junk{"account_token":"`+oldTok+`"}`), 0o644)
	_ = os.Chtimes(oldFile, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))

	// Simulate UTF-16LE NUL-interleaved LevelDB entry with 2 tokens in append-only log:
	utf16Sim := []byte("x\x00{\"account_token\":\"" + firstTok + "\"}\x00later{\"account_token\":\"" + latestTok + "\"}")
	_ = os.WriteFile(newFile, utf16Sim, 0o644)

	gotTok := ScanLevelDBForToken(ldbDir)
	if gotTok != latestTok {
		t.Fatalf("ScanLevelDBForToken got %q, want %s", gotTok, latestTok)
	}
}
