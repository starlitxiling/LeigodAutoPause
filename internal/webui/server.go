package webui

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"leigod-autopause/internal/config"
	"leigod-autopause/internal/daemon"
	"leigod-autopause/internal/locator"
	"leigod-autopause/internal/winplatform"
)

//go:embed index.html
var indexHTML []byte

type Server struct {
	guardian *daemon.Guardian
	secret   string
	listener net.Listener
	httpSrv  *http.Server
	port     int
}

func generateRandomSecret() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("sec_%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func NewServer(guardian *daemon.Guardian, fixedSecret string) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind localhost management port: %w", err)
	}
	sec := fixedSecret
	if sec == "" {
		sec = generateRandomSecret()
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, errors.New("unexpected listener address type")
	}

	s := &Server{
		guardian: guardian,
		secret:   sec,
		listener: ln,
		port:     tcpAddr.Port,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/ping", s.handlePing)
	mux.HandleFunc("/api/status", s.requireAuth(s.handleStatus))
	mux.HandleFunc("/api/config", s.requireAuth(s.handleSaveConfig))
	mux.HandleFunc("/api/install", s.requireAuth(s.handleInstall))
	mux.HandleFunc("/api/pause-now", s.requireAuth(s.handlePauseNow))
	mux.HandleFunc("/api/account-info", s.requireAuth(s.handleAccountInfo))
	mux.HandleFunc("/api/save-token", s.requireAuth(s.handleSaveToken))
	mux.HandleFunc("/api/logs", s.requireAuth(s.handleLogs))
	mux.HandleFunc("/api/uninstall", s.requireAuth(s.handleUninstall))
	mux.HandleFunc("/api/ui-close", s.requireAuth(s.handleUIClose))

	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s, nil
}

func (s *Server) Port() int      { return s.port }
func (s *Server) Secret() string { return s.secret }
func (s *Server) PanelURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/?t=%s", s.port, s.secret)
}

func (s *Server) Start() {
	go func() {
		_ = s.httpSrv.Serve(s.listener)
	}()
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Auth-Token")
		if tok == "" {
			tok = r.URL.Query().Get("t")
		}
		if tok != s.secret {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"ok":    false,
				"error": "未授权的本地会话请求，请重新双击程序打开控制面板",
			})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(indexHTML)
}

func (s *Server) handlePing(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":  true,
		"pid": s.guardian.Snapshot().DaemonPID,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	s.guardian.TouchUIClient()
	snap := s.guardian.Snapshot()
	// Check if a background daemon is alive when UI is running in temporary standalone mode
	if !snap.DaemonRunning {
		if ep, err := s.guardian.Store().LoadDaemonEndpoint(); err == nil {
			if CheckDaemonAlive(ep) {
				snap.DaemonRunning = true
				snap.DaemonPID = ep.PID
				snap.Elevated = ep.Elevated
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"data": snap,
	})
}

func (s *Server) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		LeigodDir           string `json:"leigod_dir"`
		RunMode             string `json:"run_mode"`
		CloseAction         string `json:"close_action"`
		GameMonitorEnabled  bool   `json:"game_monitor_enabled"`
		GracePeriodSeconds  int    `json:"grace_period_seconds"`
		AutoRepatchOnUpdate bool   `json:"auto_repatch_on_update"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式无效: " + err.Error()})
		return
	}

	cur, _ := s.guardian.Store().LoadConfig()
	prevRunMode := cur.RunMode
	prevDir := cur.LeigodDir
	if strings.TrimSpace(req.LeigodDir) != "" {
		root, _, ok := locator.ValidateLeigodDir(req.LeigodDir)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": "该路径下未找到 resources\\app.asar，请填写雷神加速器根目录（例如 C:\\Program Files (x86)\\LeiGod_Acc）",
			})
			return
		}
		cur.LeigodDir = root
	}
	if req.RunMode != "" {
		cur.RunMode = req.RunMode
	}
	cur.CloseAction = req.CloseAction
	cur.GameMonitorEnabled = req.GameMonitorEnabled
	cur.GracePeriodSeconds = req.GracePeriodSeconds
	cur.AutoRepatchOnUpdate = req.AutoRepatchOnUpdate

	saved, err := s.guardian.Store().SaveConfig(cur)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "保存配置失败: " + err.Error()})
		return
	}

	if winplatform.IsScheduledTaskInstalled() && (prevRunMode != saved.RunMode || !strings.EqualFold(prevDir, saved.LeigodDir)) {
		if winplatform.IsProcessElevated() {
			if iErr := daemon.PerformElevatedInstall(s.guardian.Store(), saved.LeigodDir); iErr != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "更新系统触发任务失败: " + iErr.Error()})
				return
			}
		} else {
			args := []string{"--elevated-install"}
			if saved.LeigodDir != "" {
				args = append(args, "--leigod-dir", saved.LeigodDir)
			}
			if iErr := winplatform.RunElevatedSelf(args); iErr != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "更新系统触发任务失败: " + iErr.Error()})
				return
			}
		}
	}

	s.guardian.Store().AppendLog("已在管理面板更新守护配置")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": saved})
}

func (s *Server) handleInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		LeigodDir string `json:"leigod_dir"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	if winplatform.IsProcessElevated() {
		if err := daemon.PerformElevatedInstall(s.guardian.Store(), req.LeigodDir); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	} else {
		args := []string{"--elevated-install"}
		if strings.TrimSpace(req.LeigodDir) != "" {
			args = append(args, "--leigod-dir", strings.TrimSpace(req.LeigodDir))
		}
		if err := winplatform.RunElevatedSelf(args); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}

	time.Sleep(600 * time.Millisecond)
	cfg, _ := s.guardian.Store().LoadConfig()
	msg := "已成功启用随雷神按需启停守护（平时 0 后台进程，打开雷神自动启动，关闭雷神自动退出）"
	if cfg.RunMode == config.RunModeAlwaysOn {
		msg = "已成功启用零侵入开机常驻守护服务（兼容官方完整性校验，零闪退风险）"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": msg,
	})
}

func (s *Server) handlePauseNow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		KillLeigod bool `json:"kill_leigod"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()

	res, err := s.guardian.StopLeigodAndPauseNow(ctx, "webui-manual-pause", req.KillLeigod)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleAccountInfo(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()

	info, err := s.guardian.QueryAccountInfo(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "info": info})
}

func (s *Server) handleSaveToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效请求: " + err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()

	info, err := s.guardian.SaveManualToken(ctx, req.Token)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "info": info})
}

func (s *Server) handleLogs(w http.ResponseWriter, _ *http.Request) {
	store := s.guardian.Store()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"guardian_logs": store.TailLogs(store.DaemonLogPath(), 120),
	})
}

func (s *Server) handleUninstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if winplatform.IsProcessElevated() {
		if err := daemon.PerformElevatedUninstall(s.guardian.Store()); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	} else {
		if err := winplatform.RunElevatedSelf([]string{"--elevated-uninstall"}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "已取消开机自启并将雷神 app.asar 还原为原版",
	})
	go func() {
		time.Sleep(500 * time.Millisecond)
		s.guardian.RequestDaemonStop()
	}()
}

func (s *Server) handleUIClose(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	// Only stop temporary standalone panel servers; an active --daemon manages its own lifecycle!
	if !s.guardian.Snapshot().DaemonRunning {
		go func() {
			time.Sleep(250 * time.Millisecond)
			s.guardian.RequestDaemonStop()
		}()
	}
}

// CheckDaemonAlive pings an existing daemon endpoint over localhost.
func CheckDaemonAlive(ep *config.DaemonEndpoint) bool {
	if ep == nil || ep.Port <= 0 {
		return false
	}
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping", ep.Port))
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
