package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"leigod-autopause/internal/asar"
	"leigod-autopause/internal/config"
	"leigod-autopause/internal/leigodapi"
	"leigod-autopause/internal/llog"
	"leigod-autopause/internal/locator"
	"leigod-autopause/internal/winplatform"
)

const (
	WatchInterval             = 800 * time.Millisecond
	MinStableVisibleTicks     = 4  // ~3.2s continuous visible window on same PID before arming × close-to-tray
	HiddenTrayConfirmTicks    = 3  // ~2.4s hidden on same PID without launcher running
	ProcessExitConfirmTicks   = 5  // ~4.0s with neither leigod.exe nor leigod_launcher.exe running
	StartupIdleMaxTicks       = 45 // ~36s grace on cold start when woken before leigod.exe appears
	PostCloseIdleMaxTicks     = 10 // ~8s grace after UI panel closes once Leigod already exited
	ActiveUIClientWindowSec   = 8
	RecentCleanPauseWindowSec = 10
)

type StatusSnapshot struct {
	DaemonRunning         bool                `json:"daemon_running"`
	DaemonPID             int                 `json:"daemon_pid"`
	Elevated              bool                `json:"elevated"`
	TaskInstalled         bool                `json:"task_installed"`
	ExeInstalled          bool                `json:"exe_installed"`
	InstalledExePath      string              `json:"installed_exe_path"`
	LeigodDir             string              `json:"leigod_dir"`
	AsarPath              string              `json:"asar_path"`
	AsarExists            bool                `json:"asar_exists"`
	ZeroInvasionActive    bool                `json:"zero_invasion_active"`
	LeigodRunning         bool                `json:"leigod_running"`
	MainWindowVisible     bool                `json:"main_window_visible"`
	HasToken              bool                `json:"has_token"`
	TokenMasked           string              `json:"token_masked"`
	TokenSource           string              `json:"token_source"`
	MonitorState          string              `json:"monitor_state"`
	CountdownRemainingSec int64               `json:"countdown_remaining_sec"`
	LastGuardAction       string              `json:"last_guard_action"`
	Config                config.Config       `json:"config"`
	Runtime               config.RuntimeState `json:"runtime"`
}

type Guardian struct {
	store          *config.Store
	apiClient      *leigodapi.Client
	shutdownClient *leigodapi.Client
	isDaemonMode   bool

	mu                        sync.Mutex
	wasLeigodRunning          bool
	hasGuardedSession         bool
	wasAccelerating           bool
	trackedMainPID            uint32
	billingCheckedPID         uint32
	cloudInitialBillingActive bool
	lastDurationEventCount    int
	visibleStableTicks        int
	hiddenWindowTicks         int
	exitConfirmTicks          int
	idleWithoutLeigodTicks    int
	lastUIPollUnix            int64
	monitorState              string
	graceDeadlineUnix         int64
	lastGuardAction           string
	shutdownRequest           chan struct{}
}

func NewGuardian(store *config.Store, isDaemonMode bool) *Guardian {
	return &Guardian{
		store:           store,
		apiClient:       leigodapi.NewClient(leigodapi.DefaultRequestTimeout),
		shutdownClient:  leigodapi.NewClient(leigodapi.ShutdownRequestTimeout),
		isDaemonMode:    isDaemonMode,
		monitorState:    "idle",
		shutdownRequest: make(chan struct{}),
	}
}

func (g *Guardian) Store() *config.Store            { return g.store }
func (g *Guardian) ShutdownChan() <-chan struct{}   { return g.shutdownRequest }
func (g *Guardian) RequestDaemonStop() {
	select {
	case <-g.shutdownRequest:
	default:
		close(g.shutdownRequest)
	}
}

func (g *Guardian) TouchUIClient() {
	g.mu.Lock()
	g.lastUIPollUnix = time.Now().Unix()
	g.mu.Unlock()
}

func (g *Guardian) hasRecentUIClientLocked() bool {
	if g.lastUIPollUnix == 0 {
		return false
	}
	return time.Now().Unix()-g.lastUIPollUnix <= ActiveUIClientWindowSec
}

func (g *Guardian) maybeAutoExitOnDemand(cfg *config.Config, reason string) bool {
	if !g.isDaemonMode || cfg.RunMode != config.RunModeOnDemand {
		return false
	}
	g.mu.Lock()
	uiActive := g.hasRecentUIClientLocked()
	g.mu.Unlock()
	if uiActive {
		return false
	}
	g.store.AppendLog("雷神已关闭且暂停流程完成，按需守护自动退出 (" + reason + " · 恢复 0 后台驻留)")
	g.RequestDaemonStop()
	return true
}

// probeInitialBillingState queries /api/user/info once per Leigod launch PID so even if billing
// duration was already ticking before Leigod opened (without clicking recover-user-time in UI),
// our idle countdown protection still catches it.
func (g *Guardian) probeInitialBillingState(pid uint32) {
	time.Sleep(1500 * time.Millisecond)
	tok, _ := g.ResolveEffectiveToken()
	if tok == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	info, err := g.apiClient.GetUserInfo(ctx, tok)
	cancel()
	if err != nil || info == nil {
		return
	}
	g.mu.Lock()
	if g.trackedMainPID == pid {
		g.cloudInitialBillingActive = (info.PauseStatusID == 0)
	}
	g.mu.Unlock()
}

// EnsureCleanOfficialAsar guarantees resources/app.asar is 100% unmodified official version
// so Leigod's verify_app_asar=1 integrity check never triggers a crash.
func (g *Guardian) EnsureCleanOfficialAsar() error {
	cfg, _ := g.store.LoadConfig()
	_, asarPath, ok := g.ResolveLeigodDir(&cfg)
	if !ok {
		return nil
	}
	patched, _, err := asar.InspectStatus(asarPath)
	if err == nil && patched {
		if rErr := asar.Restore(asarPath); rErr != nil {
			return rErr
		}
		g.store.AppendLog("已自动将 app.asar 恢复为官方原版，启用零侵入无感监听模式")
	}
	return nil
}

// ResolveEffectiveToken checks Leigod's live llogs first, then runtime_state.json, then Chromium LevelDB.
func (g *Guardian) ResolveEffectiveToken() (token string, source string) {
	cfg, _ := g.store.LoadConfig()
	if leigodDir, _, ok := g.ResolveLeigodDir(&cfg); ok {
		parsed := llog.ScanLeigodLogs(leigodDir)
		if parsed.LatestToken != "" {
			rt, _ := g.store.LoadRuntimeState()
			if rt.AccountToken != parsed.LatestToken {
				rt.AccountToken = parsed.LatestToken
				rt.TokenSource = "leigod_llogs"
				rt.TokenUpdatedAt = time.Now().Format(time.RFC3339)
				_ = g.store.SaveRuntimeState(rt)
			}
			return parsed.LatestToken, "leigod_llogs"
		}
	}

	rt, err := g.store.LoadRuntimeState()
	if err == nil && strings.TrimSpace(rt.AccountToken) != "" {
		return strings.TrimSpace(rt.AccountToken), firstNonEmpty(rt.TokenSource, "runtime_state")
	}
	if ldbTok := config.ScanLevelDBForToken(); ldbTok != "" {
		rt.AccountToken = ldbTok
		rt.TokenSource = "leveldb_scan"
		rt.TokenUpdatedAt = time.Now().Format(time.RFC3339)
		_ = g.store.SaveRuntimeState(rt)
		return ldbTok, "leveldb_scan"
	}
	return "", ""
}

func maskToken(tok string) string {
	tok = strings.TrimSpace(tok)
	if len(tok) <= 10 {
		if tok == "" {
			return ""
		}
		return tok[:2] + "***"
	}
	return tok[:6] + "..." + tok[len(tok)-4:]
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func (g *Guardian) ResolveLeigodDir(cfg *config.Config) (string, string, bool) {
	if cfg.LeigodDir != "" {
		if root, asarPath, ok := locator.ValidateLeigodDir(cfg.LeigodDir); ok {
			if root != cfg.LeigodDir {
				cfg.LeigodDir = root
				_, _ = g.store.SaveConfig(*cfg)
			}
			return root, asarPath, true
		}
	}
	detected := winplatform.FindLeigodInstallDir()
	if detected != "" {
		if root, asarPath, ok := locator.ValidateLeigodDir(detected); ok {
			cfg.LeigodDir = root
			_, _ = g.store.SaveConfig(*cfg)
			g.store.AppendLog("自动定位到雷神加速器目录: " + root)
			return root, asarPath, true
		}
	}
	return cfg.LeigodDir, "", false
}

func (g *Guardian) Snapshot() StatusSnapshot {
	cfg, _ := g.store.LoadConfig()
	leigodDir, asarPath, asarValid := g.ResolveLeigodDir(&cfg)
	procSnap := winplatform.InspectLeigodState()
	if procSnap.ExeDir != "" && !asarValid {
		if root, ap, ok := locator.ValidateLeigodDir(procSnap.ExeDir); ok {
			leigodDir, asarPath, asarValid = root, ap, true
			cfg.LeigodDir = root
			_, _ = g.store.SaveConfig(cfg)
		}
	}

	tok, tokSrc := g.ResolveEffectiveToken()
	rt, _ := g.store.LoadRuntimeState()
	if asarValid {
		logParsed := llog.ScanLeigodLogs(leigodDir)
		rt.IsAccelerating = procSnap.Running && logParsed.IsAccelerating
		if logParsed.CurrentGameID > 0 {
			rt.CurrentGameID = logParsed.CurrentGameID
			rt.CurrentGameName = logParsed.CurrentGameName
		}
	}

	_, exeStatErr := os.Stat(g.store.InstalledExePath())

	g.mu.Lock()
	monState := g.monitorState
	deadline := g.graceDeadlineUnix
	lastAction := g.lastGuardAction
	g.mu.Unlock()

	var remainSec int64
	if monState == "counting" && deadline > 0 {
		if diff := deadline - time.Now().Unix(); diff > 0 {
			remainSec = diff
		}
	}

	return StatusSnapshot{
		DaemonRunning:         g.isDaemonMode,
		DaemonPID:             os.Getpid(),
		Elevated:              winplatform.IsProcessElevated(),
		TaskInstalled:         winplatform.IsScheduledTaskInstalled(),
		ExeInstalled:          exeStatErr == nil,
		InstalledExePath:      g.store.InstalledExePath(),
		LeigodDir:             leigodDir,
		AsarPath:              asarPath,
		AsarExists:            asarValid,
		ZeroInvasionActive:    asarValid,
		LeigodRunning:         procSnap.Running,
		MainWindowVisible:     procSnap.HasVisibleMainWindow,
		HasToken:              tok != "",
		TokenMasked:           maskToken(tok),
		TokenSource:           tokSrc,
		MonitorState:          monState,
		CountdownRemainingSec: remainSec,
		LastGuardAction:       lastAction,
		Config:                cfg,
		Runtime:               rt,
	}
}

func (g *Guardian) setGuardAction(msg string) {
	g.mu.Lock()
	g.lastGuardAction = fmt.Sprintf("%s (%s)", msg, time.Now().Format("15:04:05"))
	g.mu.Unlock()
	g.store.AppendLog(msg)
}

// HandleSystemShutdown is invoked synchronously from Win32 WM_QUERYENDSESSION (priority 0x3FF)
// while ShutdownBlockReasonCreate holds Windows shutdown briefly.
func (g *Guardian) HandleSystemShutdown(reason string) {
	g.store.AppendLog("捕获系统关机/注销事件 (" + reason + ")，开始执行停止加速与暂停时长...")

	tok, src := g.ResolveEffectiveToken()
	_ = winplatform.TerminateLeigodProcesses()

	if tok != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3800*time.Millisecond)
		res, err := g.shutdownClient.PauseWithRetry(ctx, tok, 2)
		cancel()
		if err != nil {
			g.store.AppendLog(fmt.Sprintf("关机云端暂停请求异常 (token_src=%s): %v", src, err))
		} else {
			g.store.AppendLog(fmt.Sprintf("关机云端暂停完成: %s (host=%s)", res.Message, res.HostUsed))
			rt, _ := g.store.LoadRuntimeState()
			rt.IsAccelerating = false
			rt.LastPauseAt = time.Now().Format(time.RFC3339)
			rt.LastPauseReason = reason
			rt.LastPauseUnix = time.Now().Unix()
			_ = g.store.SaveRuntimeState(rt)
		}
	} else {
		g.store.AppendLog("关机暂停提示: 本地尚无缓存 account_token，已关闭雷神进程")
	}
}

// StopLeigodAndPauseNow terminates Leigod/SDK processes (stopping acceleration) and pauses cloud billing time.
func (g *Guardian) StopLeigodAndPauseNow(ctx context.Context, reason string, killLeigod bool) (*leigodapi.PauseResult, error) {
	tok, _ := g.ResolveEffectiveToken()
	if killLeigod {
		_ = winplatform.TerminateLeigodProcesses()
	}
	if tok == "" {
		return nil, errors.New("当前尚未获取到雷神登录凭证（请先打开一次已登录的雷神客户端，或在面板底部粘贴验证）")
	}
	res, err := g.apiClient.PauseWithRetry(ctx, tok, 2)
	if err != nil {
		return nil, err
	}
	rt, _ := g.store.LoadRuntimeState()
	rt.IsAccelerating = false
	rt.LastPauseAt = time.Now().Format(time.RFC3339)
	rt.LastPauseReason = reason
	rt.LastPauseUnix = time.Now().Unix()
	_ = g.store.SaveRuntimeState(rt)
	g.setGuardAction(fmt.Sprintf("已完成停止与暂停 (%s): %s", reason, res.Message))
	return res, nil
}

func (g *Guardian) PauseNow(ctx context.Context, reason string) (*leigodapi.PauseResult, error) {
	return g.StopLeigodAndPauseNow(ctx, reason, false)
}

func (g *Guardian) QueryAccountInfo(ctx context.Context) (*leigodapi.UserInfo, error) {
	tok, _ := g.ResolveEffectiveToken()
	if tok == "" {
		return nil, errors.New("当前尚未获取到雷神登录 Token")
	}
	return g.apiClient.GetUserInfo(ctx, tok)
}

func (g *Guardian) SaveManualToken(ctx context.Context, rawToken string) (*leigodapi.UserInfo, error) {
	tok := strings.TrimSpace(strings.Trim(rawToken, `"'`))
	if len(tok) < 16 {
		return nil, errors.New("Token 格式无效，长度过短")
	}
	info, err := g.apiClient.GetUserInfo(ctx, tok)
	if err != nil {
		return nil, fmt.Errorf("Token 验证未通过: %w", err)
	}
	rt, _ := g.store.LoadRuntimeState()
	rt.AccountToken = tok
	rt.TokenSource = "manual_verified"
	rt.TokenUpdatedAt = time.Now().Format(time.RFC3339)
	if sErr := g.store.SaveRuntimeState(rt); sErr != nil {
		return nil, sErr
	}
	g.setGuardAction("手动验证并保存雷神 Token 成功")
	return info, nil
}

// RunWatchLoop runs inside --daemon mode: zero-invasion Win32 window close interception,
// process exit fallback, and real-time game exit countdown auto-pause.
func (g *Guardian) RunWatchLoop(ctx context.Context) {
	_ = g.EnsureCleanOfficialAsar()
	_, _ = g.ResolveEffectiveToken()
	cfg, _ := g.store.LoadConfig()
	if cfg.RunMode == config.RunModeOnDemand {
		g.store.AppendLog("随雷神按需守护已唤醒 (关闭雷神暂停后将自动退出，平时 0 后台进程)")
	} else {
		g.store.AppendLog("零侵入无感后台常驻守护已启动 (兼容 verify_app_asar=1 官方校验)")
	}
	g.watchTick()
	select {
	case <-g.shutdownRequest:
		return
	default:
	}

	ticker := time.NewTicker(WatchInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-g.shutdownRequest:
			return
		case <-ticker.C:
			g.watchTick()
			select {
			case <-g.shutdownRequest:
				return
			default:
			}
		}
	}
}

func (g *Guardian) watchTick() {
	cfg, err := g.store.LoadConfig()
	if err != nil {
		return
	}
	procSnap := winplatform.InspectLeigodState()
	g.processSnapshotTick(&cfg, procSnap, nil)
}

// processSnapshotTick advances the guardian state machine given a process/window snapshot.
// Extracted so unit tests can deterministically replay launcher handoffs and close-to-tray transitions.
func (g *Guardian) processSnapshotTick(
	cfg *config.Config,
	procSnap winplatform.LeigodProcessSnapshot,
	overrideLog *llog.ParsedLogState,
) string {
	if procSnap.ExeDir != "" && cfg.LeigodDir != procSnap.ExeDir {
		if root, _, ok := locator.ValidateLeigodDir(procSnap.ExeDir); ok {
			cfg.LeigodDir = root
			_, _ = g.store.SaveConfig(*cfg)
		}
	}
	leigodDir, _, hasDir := g.ResolveLeigodDir(cfg)

	var logState llog.ParsedLogState
	if overrideLog != nil {
		logState = *overrideLog
	} else if hasDir {
		logState = llog.ScanLeigodLogs(leigodDir)
		if logState.LatestToken != "" {
			rt, _ := g.store.LoadRuntimeState()
			if rt.AccountToken != logState.LatestToken {
				rt.AccountToken = logState.LatestToken
				rt.TokenSource = "leigod_llogs"
				rt.TokenUpdatedAt = time.Now().Format(time.RFC3339)
				_ = g.store.SaveRuntimeState(rt)
			}
		}
	}

	g.mu.Lock()

	// Case 1: leigod.exe is NOT currently running.
	// IMPORTANT: Never kill anything immediately! During Leigod startup/hot-update,
	// bootstrapper leigod.exe exits while leigod_launcher.exe or updater.exe spawns the real leigod.exe + leishenSdk.exe.
	if !procSnap.Running {
		updaterRunning := procSnap.RunningProcesses != nil && procSnap.RunningProcesses["updater.exe"]
		g.trackedMainPID = 0
		g.visibleStableTicks = 0
		g.hiddenWindowTicks = 0
		g.monitorState = "idle"
		g.graceDeadlineUnix = 0

		if !g.wasLeigodRunning {
			g.exitConfirmTicks = 0
			if procSnap.LauncherRunning || updaterRunning {
				g.idleWithoutLeigodTicks = 0
				g.mu.Unlock()
				return "idle-waiting-launcher"
			}
			g.idleWithoutLeigodTicks++
			maxIdle := StartupIdleMaxTicks
			if g.hasGuardedSession {
				maxIdle = PostCloseIdleMaxTicks
			}
			uiActive := g.hasRecentUIClientLocked()
			if g.isDaemonMode && cfg.RunMode == config.RunModeOnDemand && !uiActive && g.idleWithoutLeigodTicks >= maxIdle {
				g.mu.Unlock()
				g.store.AppendLog("当前雷神客户端未在运行，按需守护自动退出 (恢复 0 后台驻留)")
				g.RequestDaemonStop()
				return "on-demand-idle-exit"
			}
			g.mu.Unlock()
			return "idle"
		}

		if procSnap.LauncherRunning || updaterRunning {
			// Launcher or official updater handoff in progress — wait patiently!
			g.exitConfirmTicks = 0
			g.mu.Unlock()
			return "launcher-handoff"
		}

		g.exitConfirmTicks++
		if g.exitConfirmTicks < ProcessExitConfirmTicks {
			g.mu.Unlock()
			return "waiting-exit-confirm"
		}

		// Confirmed: leigod.exe, leigod_launcher.exe, and updater.exe have stayed gone for ~4s.
		g.wasLeigodRunning = false
		g.exitConfirmTicks = 0
		g.idleWithoutLeigodTicks = 0
		g.mu.Unlock()

		_ = winplatform.TerminateSdkOnly()
		rt, rErr := g.store.LoadRuntimeState()
		nowUnix := time.Now().Unix()
		if rErr == nil && (nowUnix-rt.LastPauseUnix > RecentCleanPauseWindowSec) && !logState.LastManualPauseHit {
			pCtx, cancel := context.WithTimeout(context.Background(), 4500*time.Millisecond)
			_, _ = g.StopLeigodAndPauseNow(pCtx, "leigod-exit", false)
			cancel()
		}
		_ = g.maybeAutoExitOnDemand(cfg, "leigod-exit")
		return "confirmed-exit-paused"
	}

	// leigod.exe IS running -> cancel any pending exit confirmation!
	g.wasLeigodRunning = true
	g.hasGuardedSession = true
	g.idleWithoutLeigodTicks = 0
	g.exitConfirmTicks = 0

	// Reset window & session tracking whenever MainPID changes (e.g. bootstrapper PID -> real client PID).
	if procSnap.MainPID != 0 && procSnap.MainPID != g.trackedMainPID {
		g.trackedMainPID = procSnap.MainPID
		g.visibleStableTicks = 0
		g.hiddenWindowTicks = 0
		g.wasAccelerating = false
		g.cloudInitialBillingActive = false
		g.lastDurationEventCount = 0
		g.graceDeadlineUnix = 0
		if g.isDaemonMode && g.billingCheckedPID != procSnap.MainPID {
			g.billingCheckedPID = procSnap.MainPID
			go g.probeInitialBillingState(procSnap.MainPID)
		}
	}

	// Ignore log state from an older closed Leigod PID during the first ~0.5s before the new PID writes to main-*.log.
	if overrideLog == nil && procSnap.MainPID != 0 && logState.LatestPID != 0 && uint32(logState.LatestPID) != procSnap.MainPID {
		logState.IsAccelerating = false
		logState.DurationState = llog.DurationStateUnknown
		logState.DurationEventCount = 0
		logState.LastManualPauseHit = false
	}

	// Case 2: Track Leigod main window visibility on the SAME stable PID -> intercept clicking × (hide-to-tray)!
	if procSnap.HasVisibleMainWindow {
		g.visibleStableTicks++
		g.hiddenWindowTicks = 0
	} else if g.visibleStableTicks >= MinStableVisibleTicks &&
		!procSnap.LauncherRunning &&
		cfg.CloseAction == config.CloseActionExitAndPause {
		g.hiddenWindowTicks++
		if g.hiddenWindowTicks >= HiddenTrayConfirmTicks {
			g.wasLeigodRunning = false
			g.trackedMainPID = 0
			g.visibleStableTicks = 0
			g.hiddenWindowTicks = 0
			g.monitorState = "idle"
			g.graceDeadlineUnix = 0
			g.mu.Unlock()

			g.store.AppendLog("检测到点击 × 关闭雷神主窗口（拦截最小化到托盘），立即停止加速、暂停时长并彻底退出")
			pCtx, cancel := context.WithTimeout(context.Background(), 4500*time.Millisecond)
			_, _ = g.StopLeigodAndPauseNow(pCtx, "window-x-close", true)
			cancel()
			_ = g.maybeAutoExitOnDemand(cfg, "window-x-close")
			return "window-x-close-triggered"
		}
	}

	// Case 3: Idle billing duration OR game process exit countdown auto-pause!
	// Determine whether account billing time is currently ticking down:
	isBillingActive := logState.IsAccelerating
	if !isBillingActive {
		switch logState.DurationState {
		case llog.DurationStateActive:
			isBillingActive = true
		case llog.DurationStatePaused:
			isBillingActive = false
		default:
			isBillingActive = g.cloudInitialBillingActive
		}
	}

	if logState.DurationEventCount != g.lastDurationEventCount {
		g.lastDurationEventCount = logState.DurationEventCount
		// Reset countdown whenever the user explicitly toggles recover/pause/accelerate!
		g.graceDeadlineUnix = 0
	}
	if logState.IsAccelerating != g.wasAccelerating {
		g.wasAccelerating = logState.IsAccelerating
		g.graceDeadlineUnix = 0
	}

	if !cfg.GameMonitorEnabled || (!logState.IsAccelerating && !isBillingActive) {
		g.monitorState = "idle"
		g.graceDeadlineUnix = 0
		g.mu.Unlock()
		return "running-idle"
	}

	nowUnix := time.Now().Unix()

	// Branch 3A: Billing duration IS ticking (e.g. user clicked "开启时长" or stopped acceleration without pausing),
	// AND no game is being accelerated right now -> start/advance idle anti-drain countdown!
	if !logState.IsAccelerating && isBillingActive {
		if g.graceDeadlineUnix == 0 {
			g.monitorState = "counting"
			g.graceDeadlineUnix = nowUnix + int64(cfg.GracePeriodSeconds)
			g.mu.Unlock()
			g.store.AppendLog(fmt.Sprintf("检测到时长正在计费消耗但未加速任何游戏，进入 %d 秒防忘关自动暂停倒计时", cfg.GracePeriodSeconds))
			return "idle-duration-countdown-started"
		}
		if nowUnix >= g.graceDeadlineUnix {
			g.wasLeigodRunning = false
			g.trackedMainPID = 0
			g.visibleStableTicks = 0
			g.hiddenWindowTicks = 0
			g.cloudInitialBillingActive = false
			g.monitorState = "idle"
			g.graceDeadlineUnix = 0
			g.mu.Unlock()

			killClient := cfg.CloseAction == config.CloseActionExitAndPause
			g.store.AppendLog("时长空挂未加速已达宽限时间，自动暂停账号时长并关闭雷神客户端")
			pCtx, cancel := context.WithTimeout(context.Background(), 4500*time.Millisecond)
			_, _ = g.StopLeigodAndPauseNow(pCtx, "idle-duration-countdown", killClient)
			cancel()
			if killClient {
				_ = g.maybeAutoExitOnDemand(cfg, "idle-duration-countdown")
			}
			return "idle-duration-expired-paused"
		}
		g.mu.Unlock()
		return "counting"
	}

	// Branch 3B: A specific game IS being accelerated -> monitor its game process!
	for _, exID := range cfg.ExcludedGameIDs {
		if logState.CurrentGameID == exID {
			g.monitorState = "idle"
			g.graceDeadlineUnix = 0
			g.mu.Unlock()
			return "excluded-platform"
		}
	}

	targetExes := llog.ResolveProcessesForGame(logState.CurrentGameID, cfg.CustomGameProcesses, leigodDir)
	gameRunning := procSnap.HasSteamGameRunning
	if !gameRunning {
		for _, exe := range targetExes {
			if procSnap.RunningProcesses[exe] {
				gameRunning = true
				break
			}
		}
	}
	if len(targetExes) == 0 && !procSnap.HasSteamGameRunning && g.monitorState != "counting" {
		g.monitorState = "unmapped"
		g.mu.Unlock()
		return "unmapped-game"
	}

	if gameRunning {
		g.monitorState = "active"
		g.graceDeadlineUnix = 0
		g.mu.Unlock()
		return "monitoring-active"
	}

	if g.graceDeadlineUnix == 0 {
		g.monitorState = "counting"
		g.graceDeadlineUnix = nowUnix + int64(cfg.GracePeriodSeconds)
		g.mu.Unlock()
		g.store.AppendLog(fmt.Sprintf("未检测到目标游戏运行 (%s)，进入 %d 秒自动停加速+暂停倒计时",
			firstNonEmpty(logState.CurrentGameName, fmt.Sprintf("game_id=%d", logState.CurrentGameID)),
			cfg.GracePeriodSeconds))
		return "countdown-started"
	}

	if nowUnix >= g.graceDeadlineUnix {
		g.wasLeigodRunning = false
		g.trackedMainPID = 0
		g.visibleStableTicks = 0
		g.hiddenWindowTicks = 0
		g.cloudInitialBillingActive = false
		g.monitorState = "idle"
		g.graceDeadlineUnix = 0
		g.mu.Unlock()

		killClient := cfg.CloseAction == config.CloseActionExitAndPause
		g.store.AppendLog("游戏退出宽限倒计时结束，自动停止雷神加速并暂停账号时长")
		pCtx, cancel := context.WithTimeout(context.Background(), 4500*time.Millisecond)
		_, _ = g.StopLeigodAndPauseNow(pCtx, "game-exit-countdown", killClient)
		cancel()
		if killClient {
			_ = g.maybeAutoExitOnDemand(cfg, "game-exit-countdown")
		}
		return "countdown-expired-paused"
	}

	g.mu.Unlock()
	return "counting"
}

// PerformElevatedInstall deploys LeigodAutoPause.exe to %LOCALAPPDATA%\LeigodAutoPause,
// ensures app.asar is clean official original, registers HighestAvailable Scheduled Task, and starts daemon.
func PerformElevatedInstall(store *config.Store, customLeigodDir string) error {
	if err := store.EnsureDir(); err != nil {
		return err
	}
	cfg, _ := store.LoadConfig()
	if strings.TrimSpace(customLeigodDir) != "" {
		if root, _, ok := locator.ValidateLeigodDir(customLeigodDir); ok {
			cfg.LeigodDir = root
		} else {
			return fmt.Errorf("指定目录未找到 resources\\app.asar: %s", customLeigodDir)
		}
	}
	_, _ = store.SaveConfig(cfg)

	// Terminate any prior running background daemon before replacing binary or switching run mode.
	if ep, epErr := store.LoadDaemonEndpoint(); epErr == nil && ep.PID > 0 && ep.PID != os.Getpid() {
		_ = winplatform.TerminateProcessByPID(ep.PID)
		store.RemoveDaemonEndpoint()
		time.Sleep(300 * time.Millisecond)
	}

	srcExe, err := os.Executable()
	if err != nil {
		return err
	}
	dstExe := store.InstalledExePath()
	if !strings.EqualFold(filepath.Clean(srcExe), filepath.Clean(dstExe)) {
		if copyErr := copyExecutableFile(srcExe, dstExe); copyErr != nil {
			return fmt.Errorf("复制守护程序到独立目录失败: %w", copyErr)
		}
	}

	guard := NewGuardian(store, false)
	leigodDir, _, _ := guard.ResolveLeigodDir(&cfg)
	_ = guard.EnsureCleanOfficialAsar()
	_, _ = guard.ResolveEffectiveToken()

	if err := winplatform.InstallScheduledTask(dstExe, leigodDir, cfg.RunMode); err != nil {
		return err
	}
	if cfg.RunMode == config.RunModeAlwaysOn {
		if err := winplatform.StartScheduledTask(); err != nil {
			return err
		}
		store.AppendLog("已完成零侵入常驻守护安装与开机无感自启注册")
		return nil
	}

	if leigodRunning, _ := winplatform.IsLeigodRunning(); leigodRunning {
		if err := winplatform.StartScheduledTask(); err != nil {
			return err
		}
		store.AppendLog("已完成随雷神按需启停守护安装（检测到雷神正在运行，已同步唤醒守护）")
	} else {
		store.AppendLog("已完成随雷神按需启停守护安装（平时 0 后台进程，打开雷神自动启动，关雷神自动退出）")
	}
	return nil
}

// PerformElevatedUninstall stops daemon, deletes Scheduled Task, and restores app.asar if ever modified.
func PerformElevatedUninstall(store *config.Store) error {
	if ep, epErr := store.LoadDaemonEndpoint(); epErr == nil && ep.PID > 0 && ep.PID != os.Getpid() {
		_ = winplatform.TerminateProcessByPID(ep.PID)
	}
	_ = winplatform.UninstallScheduledTask()
	guard := NewGuardian(store, false)
	_ = guard.EnsureCleanOfficialAsar()
	store.RemoveDaemonEndpoint()
	store.AppendLog("已卸载守护计划任务并停止后台进程")
	return nil
}

func copyExecutableFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmpDst := dst + ".new"
	out, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpDst)
		return err
	}
	_ = out.Sync()
	_ = out.Close()

	if err := os.Rename(tmpDst, dst); err != nil {
		oldTrash := dst + ".old"
		_ = os.Remove(oldTrash)
		_ = os.Rename(dst, oldTrash)
		if err2 := os.Rename(tmpDst, dst); err2 != nil {
			_ = os.Remove(tmpDst)
			return err2
		}
	}
	return nil
}
