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
	// Default RunMode is on_demand -> daemon ShutdownChan must be closed after X-close!
	select {
	case <-guard.ShutdownChan():
	default:
		t.Fatalf("expected on_demand daemon to request auto-exit after window-x-close")
	}
}

func TestOnDemandWaitsForUpdaterAndAlwaysOnStaysAlive(t *testing.T) {
	store := config.NewStore(t.TempDir())
	cfg := config.DefaultConfig()
	guard := NewGuardian(store, true)
	emptyLog := &llog.ParsedLogState{}

	// 1. Cold start while official updater.exe is running must NOT count toward idle exit
	for i := 0; i < StartupIdleMaxTicks+10; i++ {
		res := guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
			Running:          false,
			RunningProcesses: map[string]bool{"updater.exe": true},
		}, emptyLog)
		if res != "idle-waiting-launcher" {
			t.Fatalf("updater wait tick %d got %s", i, res)
		}
	}

	// 2. If nothing ever starts for StartupIdleMaxTicks, on_demand exits cleanly
	for i := 1; i < StartupIdleMaxTicks; i++ {
		res := guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{}, emptyLog)
		if res != "idle" {
			t.Fatalf("idle tick %d got %s", i, res)
		}
	}
	res := guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{}, emptyLog)
	if res != "on-demand-idle-exit" {
		t.Fatalf("expected on-demand-idle-exit, got %s", res)
	}

	// 3. In always_on mode, closing Leigod keeps daemon alive
	alwaysGuard := NewGuardian(store, true)
	cfg.RunMode = config.RunModeAlwaysOn
	for i := 0; i < MinStableVisibleTicks+1; i++ {
		alwaysGuard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
			Running:              true,
			MainPID:              9001,
			HasVisibleMainWindow: true,
		}, emptyLog)
	}
	for i := 0; i < HiddenTrayConfirmTicks; i++ {
		res = alwaysGuard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
			Running:              true,
			MainPID:              9001,
			HasVisibleMainWindow: false,
		}, emptyLog)
	}
	if res != "window-x-close-triggered" {
		t.Fatalf("always_on expected window-x-close-triggered, got %s", res)
	}
	select {
	case <-alwaysGuard.ShutdownChan():
		t.Fatalf("always_on mode should NOT auto-exit on Leigod close")
	default:
	}
}

func TestIdleDurationWithoutGameAccelerationAutoPausesAndCloses(t *testing.T) {
	store := config.NewStore(t.TempDir())
	cfg := config.DefaultConfig()
	cfg.GracePeriodSeconds = 30
	guard := NewGuardian(store, true)

	// 1. User opens Leigod with duration paused -> stays running-idle
	res := guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
		Running:              true,
		MainPID:              30300,
		HasVisibleMainWindow: true,
	}, &llog.ParsedLogState{
		LatestPID:     30300,
		DurationState: llog.DurationStatePaused,
	})
	if res != "running-idle" {
		t.Fatalf("expected running-idle when paused, got %s", res)
	}

	// 2. User clicks "开启时长" (recover-user-time) WITHOUT accelerating any game!
	res = guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
		Running:              true,
		MainPID:              30300,
		HasVisibleMainWindow: true,
	}, &llog.ParsedLogState{
		LatestPID:          30300,
		IsAccelerating:     false,
		DurationState:      llog.DurationStateActive,
		DurationEventCount: 1,
	})
	if res != "idle-duration-countdown-started" {
		t.Fatalf("expected idle-duration-countdown-started, got %s", res)
	}

	// 3. Fast-forward grace deadline -> must trigger idle-duration-expired-paused AND auto-exit in on_demand mode!
	guard.mu.Lock()
	guard.graceDeadlineUnix = 1
	guard.mu.Unlock()

	res = guard.processSnapshotTick(&cfg, winplatform.LeigodProcessSnapshot{
		Running:              true,
		MainPID:              30300,
		HasVisibleMainWindow: true,
	}, &llog.ParsedLogState{
		LatestPID:          30300,
		IsAccelerating:     false,
		DurationState:      llog.DurationStateActive,
		DurationEventCount: 1,
	})
	if res != "idle-duration-expired-paused" {
		t.Fatalf("expected idle-duration-expired-paused, got %s", res)
	}
	select {
	case <-guard.ShutdownChan():
	default:
		t.Fatalf("expected on_demand daemon to request auto-exit after idle-duration-expired-paused")
	}
}
