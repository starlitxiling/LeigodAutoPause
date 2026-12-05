package daemon

import (
	"testing"

	"leigod-autopause/internal/config"
	"leigod-autopause/internal/llog"
	"leigod-autopause/internal/winplatform"
)

func TestLauncherHandoffNeverFalseKillsAndCloseToTrayTriggers(t *testing.T) {
	store := config.NewStore(t.TempDir())
	cfg := config.DefaultConfig()
	guard := NewGuardian(store, true)
	emptyLog := &llog.ParsedLogState{}

	// 1. Bootstrapper leigod.exe (PID 36096) starts briefly
	res := guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
		Running:              true,
		MainPID:              36096,
		HasVisibleMainWindow: true,
	}, emptyLog)
	if res != "running-idle" {
		t.Fatalf("step 1 got %s", res)
	}

	// 2. Bootstrapper exits while leigod_launcher.exe (LauncherRunning=true) runs QueryUpdate/relaunch!
	for i := 0; i < 6; i++ {
		res = guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
			Running:         false,
			LauncherRunning: true,
		}, emptyLog)
		if res != "launcher-handoff" {
			t.Fatalf("launcher handoff tick %d unexpectedly triggered %s", i, res)
		}
	}

	// 3. Even 2 ticks where neither process is visible yet during spawn must wait for ProcessExitConfirmTicks (5)!
	for i := 0; i < 3; i++ {
		res = guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
			Running:         false,
			LauncherRunning: false,
		}, emptyLog)
		if res != "waiting-exit-confirm" {
			t.Fatalf("handoff gap tick %d got %s", i, res)
		}
	}

	// 4. Real client leigod.exe (PID 36276) spawns and shows its main window across >= 4 ticks!
	for i := 0; i < MinStableVisibleTicks+1; i++ {
		res = guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
			Running:              true,
			MainPID:              36276,
			HasVisibleMainWindow: true,
		}, emptyLog)
		if res != "running-idle" {
			t.Fatalf("stable visible tick %d got %s", i, res)
		}
	}

	// 5. User clicks × (window hides to tray on SAME PID 36276, LauncherRunning=false)
	for i := 1; i < HiddenTrayConfirmTicks; i++ {
		res = guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
			Running:              true,
			MainPID:              36276,
			HasVisibleMainWindow: false,
		}, emptyLog)
		if res != "running-idle" {
			t.Fatalf("pre-confirm hidden tick %d got %s", i, res)
		}
	}
	res = guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
		Running:              true,
		MainPID:              36276,
		HasVisibleMainWindow: false,
	}, emptyLog)
	if res != "window-x-close-triggered" {
		t.Fatalf("expected window-x-close-triggered on tick %d, got %s", HiddenTrayConfirmTicks, res)
	}
}
