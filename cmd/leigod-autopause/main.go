package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"leigod-autopause/internal/config"
	"leigod-autopause/internal/daemon"
	"leigod-autopause/internal/webui"
	"leigod-autopause/internal/winplatform"
)

func main() {
	var (
		flagDaemon            = flag.Bool("daemon", false, "以无感后台守护模式常驻运行")
		flagElevatedInstall   = flag.Bool("elevated-install", false, "内部提权安装并启动计划任务")
		flagElevatedRepatch   = flag.Bool("elevated-repatch", false, "内部提权重新注入 app.asar")
		flagElevatedUninstall = flag.Bool("elevated-uninstall", false, "内部提权卸载计划任务并还原原版 app.asar")
		flagRestartLeigod     = flag.Bool("restart-leigod", false, "重注入时若雷神运行中则自动重启雷神")
		flagLeigodDir         = flag.String("leigod-dir", "", "指定雷神加速器根目录")
		flagPauseNow          = flag.Bool("pause-now", false, "立即通过云端接口暂停账号时长并退出")
		flagStatus            = flag.Bool("status", false, "输出当前守护与补丁 JSON 状态")
		flagPreviewUI         = flag.Bool("preview-ui", false, "启动本地管理面板预览服务（供浏览器调试验收）")
	)
	flag.Parse()

	store := config.NewStore("")
	_ = store.EnsureDir()

	switch {
	case *flagElevatedInstall:
		if err := daemon.PerformElevatedInstall(store, *flagLeigodDir); err != nil {
			store.AppendLog("提权安装失败: " + err.Error())
			os.Exit(1)
		}
		os.Exit(0)

	case *flagElevatedRepatch:
		guard := daemon.NewGuardian(store, false)
		if err := guard.PatchNow(*flagRestartLeigod); err != nil {
			store.AppendLog("提权重注入失败: " + err.Error())
			os.Exit(1)
		}
		os.Exit(0)

	case *flagElevatedUninstall:
		if err := daemon.PerformElevatedUninstall(store); err != nil {
			store.AppendLog("提权卸载失败: " + err.Error())
			os.Exit(1)
		}
		os.Exit(0)

	case *flagPauseNow:
		guard := daemon.NewGuardian(store, false)
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		res, err := guard.PauseNow(ctx, "cli-pause-now")
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, "暂停失败:", err)
			os.Exit(1)
		}
		fmt.Println(res.Message)
		os.Exit(0)

	case *flagStatus:
		guard := daemon.NewGuardian(store, false)
		snap := guard.Snapshot()
		if ep, err := store.LoadDaemonEndpoint(); err == nil && webui.CheckDaemonAlive(ep) {
			snap.DaemonRunning = true
			snap.DaemonPID = ep.PID
			snap.Elevated = ep.Elevated
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(snap)
		os.Exit(0)

	case *flagDaemon:
		runSilentDaemon(store)

	case *flagPreviewUI:
		runPreviewUI(store)

	default:
		runInteractivePanelLauncher(store)
	}
}

func runSilentDaemon(store *config.Store) {
	release, alreadyRunning, err := winplatform.AcquireSingleInstance("LeigodAutoPauseDaemonMutex")
	if err != nil {
		store.AppendLog("创建单实例互斥体异常: " + err.Error())
	}
	if alreadyRunning {
		return
	}
	if release != nil {
		defer release()
	}

	guard := daemon.NewGuardian(store, true)
	if sErr := winplatform.InstallShutdownInterceptor(guard.HandleSystemShutdown); sErr != nil {
		store.AppendLog("注册系统关机拦截窗口警告: " + sErr.Error())
	} else {
		store.AppendLog("系统关机拦截窗口已就绪 (ShutdownPriority=0x3FF)")
	}

	srv, err := webui.NewServer(guard, "")
	if err != nil {
		store.AppendLog("绑定本地控制面板端口失败: " + err.Error())
		return
	}
	srv.Start()
	_ = store.SaveDaemonEndpoint(config.DaemonEndpoint{
		PID:       os.Getpid(),
		Port:      srv.Port(),
		Secret:    srv.Secret(),
		StartedAt: time.Now().Format(time.RFC3339),
		Elevated:  winplatform.IsProcessElevated(),
	})
	defer store.RemoveDaemonEndpoint()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	guard.RunWatchLoop(ctx)

	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = srv.Shutdown(shutCtx)
	cancel()
}

func runInteractivePanelLauncher(store *config.Store) {
	// 1. If the background daemon is already alive, open its Management Panel directly and exit!
	if ep, err := store.LoadDaemonEndpoint(); err == nil && webui.CheckDaemonAlive(ep) {
		url := fmt.Sprintf("http://127.0.0.1:%d/?t=%s", ep.Port, ep.Secret)
		if openErr := winplatform.OpenStandaloneAppWindow(url); openErr != nil {
			winplatform.ShowErrorBox("打开控制面板失败", openErr.Error()+"\n请手动在浏览器访问: "+url)
		}
		return
	}

	// 2. Otherwise (first-time launch before installing), host an interactive setup/management UI session.
	guard := daemon.NewGuardian(store, false)
	srv, err := webui.NewServer(guard, "")
	if err != nil {
		winplatform.ShowErrorBox("启动失败", "无法创建本地管理服务端口: "+err.Error())
		return
	}
	srv.Start()

	if openErr := winplatform.OpenStandaloneAppWindow(srv.PanelURL()); openErr != nil {
		winplatform.ShowErrorBox("打开引导面板失败", openErr.Error()+"\n请手动访问: "+srv.PanelURL())
	}

	// Keep setup server alive up to 20 minutes or until interrupted / uninstalled.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case <-ctx.Done():
	case <-guard.ShutdownChan():
	case <-time.After(20 * time.Minute):
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = srv.Shutdown(shutCtx)
	cancel()
}

func runPreviewUI(store *config.Store) {
	guard := daemon.NewGuardian(store, false)
	srv, err := webui.NewServer(guard, "preview")
	if err != nil {
		fmt.Fprintln(os.Stderr, "preview server error:", err)
		os.Exit(1)
	}
	srv.Start()
	fmt.Println("PREVIEW_URL=" + srv.PanelURL())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
}
