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
	"leigod-autopause/internal/locator"
	"leigod-autopause/internal/payload"
	"leigod-autopause/internal/winplatform"
)

const (
	WatchInterval             = 3 * time.Second
	RecentCleanPauseWindowSec = 14
)

type StatusSnapshot struct {
	DaemonRunning      bool                `json:"daemon_running"`
	DaemonPID          int                 `json:"daemon_pid"`
	Elevated           bool                `json:"elevated"`
	TaskInstalled      bool                `json:"task_installed"`
	ExeInstalled       bool                `json:"exe_installed"`
	InstalledExePath   string              `json:"installed_exe_path"`
	LeigodDir          string              `json:"leigod_dir"`
	AsarPath           string              `json:"asar_path"`
	AsarExists         bool                `json:"asar_exists"`
	AsarPatched        bool                `json:"asar_patched"`
	PendingRepatch     bool                `json:"pending_repatch"`
	LeigodRunning      bool                `json:"leigod_running"`
	HasToken           bool                `json:"has_token"`
	TokenMasked        string              `json:"token_masked"`
	TokenSource        string              `json:"token_source"`
	LastRepatchAt      string              `json:"last_repatch_at"`
	LastGuardAction    string              `json:"last_guard_action"`
	Config             config.Config       `json:"config"`
	Runtime            config.RuntimeState `json:"runtime"`
}

type Guardian struct {
	store          *config.Store
	apiClient      *leigodapi.Client
	shutdownClient *leigodapi.Client
	isDaemonMode   bool

	mu               sync.Mutex
	lastAsarModNano  int64
	lastAsarSize     int64
	cachedPatched    bool
	pendingRepatch   bool
	wasLeigodRunning bool
	lastRepatchAt    string
	lastGuardAction  string
	shutdownRequest  chan struct{}
}

func NewGuardian(store *config.Store, isDaemonMode bool) *Guardian {
	return &Guardian{
		store:           store,
		apiClient:       leigodapi.NewClient(leigodapi.DefaultRequestTimeout),
		shutdownClient:  leigodapi.NewClient(leigodapi.ShutdownRequestTimeout),
		isDaemonMode:    isDaemonMode,
		shutdownRequest: make(chan struct{}),
	}
}

func (g *Guardian) Store() *config.Store {
	return g.store
}

func (g *Guardian) RequestDaemonStop() {
	select {
	case <-g.shutdownRequest:
	default:
		close(g.shutdownRequest)
	}
}

func (g *Guardian) ShutdownChan() <-chan struct{} {
	return g.shutdownRequest
}

// ResolveEffectiveToken checks runtime_state.json first, then falls back to Chromium LevelDB scan.
func (g *Guardian) ResolveEffectiveToken() (token string, source string) {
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
	running, runningDir := winplatform.IsLeigodRunning()
	if runningDir != "" && !asarValid {
		if root, ap, ok := locator.ValidateLeigodDir(runningDir); ok {
			leigodDir, asarPath, asarValid = root, ap, true
			cfg.LeigodDir = root
			_, _ = g.store.SaveConfig(cfg)
		}
	}

	patched := false
	if asarValid {
		p, _, err := asar.InspectStatus(asarPath)
		if err == nil {
			patched = p
		}
	}

	rt, _ := g.store.LoadRuntimeState()
	tok, tokSrc := g.ResolveEffectiveToken()
	_, exeStatErr := os.Stat(g.store.InstalledExePath())

	g.mu.Lock()
	pending := g.pendingRepatch
	lastRepatch := g.lastRepatchAt
	lastAction := g.lastGuardAction
	g.mu.Unlock()

	return StatusSnapshot{
		DaemonRunning:    g.isDaemonMode,
		DaemonPID:        os.Getpid(),
		Elevated:         winplatform.IsProcessElevated(),
		TaskInstalled:    winplatform.IsScheduledTaskInstalled(),
		ExeInstalled:     exeStatErr == nil,
		InstalledExePath: g.store.InstalledExePath(),
		LeigodDir:        leigodDir,
		AsarPath:         asarPath,
		AsarExists:       asarValid,
		AsarPatched:      patched,
		PendingRepatch:   pending,
		LeigodRunning:    running,
		HasToken:         tok != "",
		TokenMasked:      maskToken(tok),
		TokenSource:      tokSrc,
		LastRepatchAt:    lastRepatch,
		LastGuardAction:  lastAction,
		Config:           cfg,
		Runtime:          rt,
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
		g.store.AppendLog("关机暂停提示: 本地尚无缓存 account_token，直接关闭雷神进程")
	}

	_ = winplatform.TerminateLeigodProcesses()
	g.store.AppendLog("系统关机前已清理并关闭雷神相关进程")
}

// PauseNow triggers an immediate cloud pause using the stored or provided token.
func (g *Guardian) PauseNow(ctx context.Context, reason string) (*leigodapi.PauseResult, error) {
	tok, _ := g.ResolveEffectiveToken()
	if tok == "" {
		return nil, errors.New("当前尚未获取到雷神登录 Token（请先正常打开一次已登录的雷神，或在下方粘贴 Token）")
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
	g.setGuardAction("云端暂停执行成功: " + res.Message)
	return res, nil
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

// PatchNow injects plugin.js into resources/app.asar. If restartIfRunning is true and leigod.exe is running,
// it pauses time, closes leigod.exe, patches app.asar, and relaunches Leigod cleanly.
func (g *Guardian) PatchNow(restartIfRunning bool) error {
	cfg, err := g.store.LoadConfig()
	if err != nil {
		return err
	}
	leigodDir, asarPath, ok := g.ResolveLeigodDir(&cfg)
	if !ok {
		return errors.New("未找到雷神加速器安装目录（请在面板中确认包含 resources\\app.asar 的安装路径）")
	}

	running, _ := winplatform.IsLeigodRunning()
	if running {
		if !restartIfRunning {
			g.mu.Lock()
			g.pendingRepatch = true
			g.mu.Unlock()
			return errors.New("检测到雷神正在运行并占用 app.asar；请选择「重启雷神并立即注入」或关闭雷神后自动完成")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = g.PauseNow(ctx, "before-repatch-restart")
		cancel()
		_ = winplatform.TerminateLeigodProcesses()
		time.Sleep(1200 * time.Millisecond)
	}

	if err := asar.Patch(asarPath, payload.PluginJS); err != nil {
		return err
	}

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	if st, sErr := os.Stat(asarPath); sErr == nil {
		g.mu.Lock()
		g.lastAsarModNano = st.ModTime().UnixNano()
		g.lastAsarSize = st.Size()
		g.cachedPatched = true
		g.pendingRepatch = false
		g.lastRepatchAt = nowStr
		g.mu.Unlock()
	}
	g.setGuardAction("已成功向雷神 app.asar 注入自动停加速与暂停补丁")

	if running && restartIfRunning {
		_ = winplatform.LaunchLeigodClient(leigodDir)
	}
	return nil
}

// RunWatchLoop runs inside --daemon mode, monitoring Leigod updates and abnormal process exits.
func (g *Guardian) RunWatchLoop(ctx context.Context) {
	g.store.AppendLog("无感后台守护循环已启动 (轮询周期 3s)")
	g.watchTick()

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
		}
	}
}

func (g *Guardian) watchTick() {
	cfg, err := g.store.LoadConfig()
	if err != nil {
		return
	}
	running, runningDir := winplatform.IsLeigodRunning()
	if runningDir != "" && cfg.LeigodDir != runningDir {
		if root, _, ok := locator.ValidateLeigodDir(runningDir); ok {
			cfg.LeigodDir = root
			_, _ = g.store.SaveConfig(cfg)
		}
	}

	g.mu.Lock()
	wasRunning := g.wasLeigodRunning
	g.wasLeigodRunning = running
	g.mu.Unlock()

	// Fallback 1: If leigod.exe just exited without internal plugin recording a pause in the last 14s
	// (e.g. crashed, killed via Task Manager, or first run immediately after an in-app update),
	// call cloud /api/user/pause automatically!
	if wasRunning && !running {
		rt, rErr := g.store.LoadRuntimeState()
		nowUnix := time.Now().Unix()
		if rErr == nil && (nowUnix-rt.LastPauseUnix > RecentCleanPauseWindowSec) {
			if tok, _ := g.ResolveEffectiveToken(); tok != "" {
				pCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				res, pErr := g.apiClient.PauseWithRetry(pCtx, tok, 2)
				cancel()
				if pErr == nil {
					rt.IsAccelerating = false
					rt.LastPauseAt = time.Now().Format(time.RFC3339)
					rt.LastPauseReason = "guardian-process-exit-fallback"
					rt.LastPauseUnix = nowUnix
					_ = g.store.SaveRuntimeState(rt)
					g.setGuardAction("检测到雷神退出且未触发内部暂停，外部守护已自动兜底: " + res.Message)
				} else {
					g.store.AppendLog(fmt.Sprintf("雷神退出外部兜底暂停失败: %v", pErr))
				}
			}
		}
	}

	// Self-Healing 2: Watch resources/app.asar for official Leigod updates overwriting our patch!
	if !cfg.AutoRepatchOnUpdate {
		return
	}
	_, asarPath, ok := g.ResolveLeigodDir(&cfg)
	if !ok {
		return
	}
	st, err := os.Stat(asarPath)
	if err != nil {
		return
	}

	g.mu.Lock()
	unchanged := st.ModTime().UnixNano() == g.lastAsarModNano && st.Size() == g.lastAsarSize && !g.pendingRepatch
	g.mu.Unlock()
	if unchanged {
		return
	}

	patched, _, iErr := asar.InspectStatus(asarPath)
	if iErr != nil {
		return
	}
	if patched {
		g.mu.Lock()
		g.lastAsarModNano = st.ModTime().UnixNano()
		g.lastAsarSize = st.Size()
		g.cachedPatched = true
		g.pendingRepatch = false
		g.mu.Unlock()
		return
	}

	// app.asar is UNPATCHED (either fresh install or overwritten by Leigod auto-update!)
	if running {
		g.mu.Lock()
		alreadyPending := g.pendingRepatch
		g.pendingRepatch = true
		g.cachedPatched = false
		g.mu.Unlock()
		if !alreadyPending {
			g.setGuardAction("检测到雷神更新覆盖了 app.asar（当前运行中由外部守护兜底，关闭雷神后将自动重注入）")
		}
		return
	}

	// Leigod is not locking app.asar -> immediately self-heal!
	if pErr := asar.Patch(asarPath, payload.PluginJS); pErr != nil {
		g.store.AppendLog(fmt.Sprintf("自动重注入 app.asar 暂未成功 (稍后重试): %v", pErr))
		return
	}
	if newSt, sErr := os.Stat(asarPath); sErr == nil {
		g.mu.Lock()
		g.lastAsarModNano = newSt.ModTime().UnixNano()
		g.lastAsarSize = newSt.Size()
		g.cachedPatched = true
		g.pendingRepatch = false
		g.lastRepatchAt = time.Now().Format("2006-01-02 15:04:05")
		g.mu.Unlock()
	}
	g.setGuardAction("检测到雷神更新或未注入状态，已自动完成 app.asar 离线重注入")
}

// PerformElevatedInstall copies current executable to %LOCALAPPDATA%\LeigodAutoPause,
// patches app.asar, registers the HighestAvailable Logon Scheduled Task, and starts the daemon.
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
	if _, _, ok := guard.ResolveLeigodDir(&cfg); ok {
		if pErr := guard.PatchNow(true); pErr != nil {
			store.AppendLog(fmt.Sprintf("安装阶段注入提示: %v", pErr))
		}
	}

	if err := winplatform.InstallScheduledTask(dstExe); err != nil {
		return err
	}
	if err := winplatform.StartScheduledTask(); err != nil {
		return err
	}
	store.AppendLog("已完成永久守护安装、app.asar 注入与开机无感自启注册")
	return nil
}

// PerformElevatedUninstall stops any running daemon, deletes Scheduled Task, restores original app.asar,
// and cleans up daemon endpoint.
func PerformElevatedUninstall(store *config.Store) error {
	_ = winplatform.UninstallScheduledTask()

	cfg, _ := store.LoadConfig()
	guard := NewGuardian(store, false)
	if _, asarPath, ok := guard.ResolveLeigodDir(&cfg); ok {
		running, _ := winplatform.IsLeigodRunning()
		if running {
			_ = winplatform.TerminateLeigodProcesses()
			time.Sleep(1000 * time.Millisecond)
		}
		if rErr := asar.Restore(asarPath); rErr != nil {
			store.AppendLog(fmt.Sprintf("还原原版 app.asar 警告: %v", rErr))
		} else {
			store.AppendLog("已将雷神 app.asar 完整还原为官方原版")
		}
	}
	store.RemoveDaemonEndpoint()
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
		// If previous daemon exe is running, rename old exe aside on Windows NTFS (Windows allows renaming running .exe!)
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
