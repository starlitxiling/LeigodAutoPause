package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	AppFolderName        = "LeigodAutoPause"
	ConfigFileName       = "config.json"
	RuntimeStateFileName = "runtime_state.json"
	DaemonFileName       = "daemon.json"
	DaemonLogFileName    = "guardian.log"
	PluginLogFileName    = "plugin.log"

	CloseActionExitAndPause  = "exit_and_pause"
	CloseActionQuitOnlyPause = "quit_only_pause"

	RunModeOnDemand = "on_demand"
	RunModeAlwaysOn = "always_on"

	DefaultGraceSeconds = 600
	MinGraceSeconds     = 30
	MaxGraceSeconds     = 3600
	MaxLogSizeBytes     = 1024 * 1024
	MaxLevelDBScanBytes = 8 * 1024 * 1024
)

var DefaultExcludedGameIDs = []int{109, 437, 1544, 274, 1921, 1342, 860, 2529}

type Config struct {
	LeigodDir           string            `json:"leigod_dir"`
	RunMode             string            `json:"run_mode"`
	CloseAction         string            `json:"close_action"`
	GameMonitorEnabled  bool              `json:"game_monitor_enabled"`
	GracePeriodSeconds  int               `json:"grace_period_seconds"`
	AutoRepatchOnUpdate bool              `json:"auto_repatch_on_update"`
	CustomGameProcesses map[string]string `json:"custom_game_processes"`
	ExcludedGameIDs     []int             `json:"excluded_game_ids"`
}

type RuntimeState struct {
	PluginVersion    string `json:"plugin_version"`
	LeigodPID        int    `json:"leigod_pid"`
	AccountToken     string `json:"account_token"`
	TokenUpdatedAt   string `json:"token_updated_at"`
	TokenSource      string `json:"token_source"`
	IsAccelerating   bool   `json:"is_accelerating"`
	CurrentGameID    int    `json:"current_game_id"`
	CurrentGameName  string `json:"current_game_name"`
	WatchedProcesses string `json:"watched_processes"`
	MonitorState     string `json:"monitor_state"`
	LastPauseAt      string `json:"last_pause_at"`
	LastPauseReason  string `json:"last_pause_reason"`
	LastPauseUnix    int64  `json:"last_pause_unix"`
	UpdatedAtUnix    int64  `json:"updated_at_unix"`
}

type DaemonEndpoint struct {
	PID       int    `json:"pid"`
	Port      int    `json:"port"`
	Secret    string `json:"secret"`
	StartedAt string `json:"started_at"`
	Elevated  bool   `json:"elevated"`
}

func DefaultAppDir() string {
	if override := strings.TrimSpace(os.Getenv("LEIGOD_AUTOPAUSE_HOME")); override != "" {
		return override
	}
	if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
		return filepath.Join(localAppData, AppFolderName)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), AppFolderName)
	}
	return filepath.Join(home, ".leigod-autopause")
}

func DefaultConfig() Config {
	excluded := make([]int, len(DefaultExcludedGameIDs))
	copy(excluded, DefaultExcludedGameIDs)
	return Config{
		RunMode:             RunModeOnDemand,
		CloseAction:         CloseActionExitAndPause,
		GameMonitorEnabled:  true,
		GracePeriodSeconds:  DefaultGraceSeconds,
		AutoRepatchOnUpdate: true,
		CustomGameProcesses: map[string]string{},
		ExcludedGameIDs:     excluded,
	}
}

func NormalizeConfig(cfg Config) Config {
	if cfg.RunMode != RunModeOnDemand && cfg.RunMode != RunModeAlwaysOn {
		cfg.RunMode = RunModeOnDemand
	}
	if cfg.CloseAction != CloseActionExitAndPause && cfg.CloseAction != CloseActionQuitOnlyPause {
		cfg.CloseAction = CloseActionExitAndPause
	}
	if cfg.GracePeriodSeconds < MinGraceSeconds {
		cfg.GracePeriodSeconds = MinGraceSeconds
	}
	if cfg.GracePeriodSeconds > MaxGraceSeconds {
		cfg.GracePeriodSeconds = MaxGraceSeconds
	}
	if cfg.CustomGameProcesses == nil {
		cfg.CustomGameProcesses = map[string]string{}
	}
	if len(cfg.ExcludedGameIDs) == 0 {
		excluded := make([]int, len(DefaultExcludedGameIDs))
		copy(excluded, DefaultExcludedGameIDs)
		cfg.ExcludedGameIDs = excluded
	}
	cfg.LeigodDir = strings.TrimSpace(cfg.LeigodDir)
	return cfg
}

type Store struct {
	baseDir string
	mu      sync.Mutex
}

func NewStore(baseDir string) *Store {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = DefaultAppDir()
	}
	return &Store{baseDir: baseDir}
}

func (s *Store) BaseDir() string          { return s.baseDir }
func (s *Store) ConfigPath() string       { return filepath.Join(s.baseDir, ConfigFileName) }
func (s *Store) RuntimeStatePath() string { return filepath.Join(s.baseDir, RuntimeStateFileName) }
func (s *Store) DaemonFilePath() string   { return filepath.Join(s.baseDir, DaemonFileName) }
func (s *Store) DaemonLogPath() string    { return filepath.Join(s.baseDir, DaemonLogFileName) }
func (s *Store) PluginLogPath() string    { return filepath.Join(s.baseDir, PluginLogFileName) }
func (s *Store) InstalledExePath() string { return filepath.Join(s.baseDir, "LeigodAutoPause.exe") }

func (s *Store) EnsureDir() error {
	return os.MkdirAll(s.baseDir, 0o755)
}

func writeAtomicJSON(targetPath string, value any) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, targetPath); err != nil {
		// On Windows NTFS, if another reader momentarily holds a handle, fallback to direct write.
		_ = os.Remove(tmpName)
		return os.WriteFile(targetPath, data, 0o600)
	}
	return nil
}

func (s *Store) LoadConfig() (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.ConfigPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg := DefaultConfig()
			_ = writeAtomicJSON(s.ConfigPath(), cfg)
			return cfg, nil
		}
		return DefaultConfig(), err
	}

	// Strip optional UTF-8 BOM (e.g. written by Windows Notepad or PowerShell 5.1) before parsing.
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})

	// Merge onto DefaultConfig so newly added boolean fields keep sensible defaults.
	cfg := DefaultConfig()
	if uErr := json.Unmarshal(raw, &cfg); uErr != nil {
		return DefaultConfig(), fmt.Errorf("parse config.json: %w", uErr)
	}
	return NormalizeConfig(cfg), nil
}

func (s *Store) SaveConfig(cfg Config) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	normalized := NormalizeConfig(cfg)
	if err := writeAtomicJSON(s.ConfigPath(), normalized); err != nil {
		return normalized, err
	}
	return normalized, nil
}

func (s *Store) LoadRuntimeState() (RuntimeState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var st RuntimeState
	raw, err := os.ReadFile(s.RuntimeStatePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return st, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	if uErr := json.Unmarshal(raw, &st); uErr != nil {
		return st, uErr
	}
	return st, nil
}

func (s *Store) SaveRuntimeState(st RuntimeState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	st.UpdatedAtUnix = time.Now().Unix()
	return writeAtomicJSON(s.RuntimeStatePath(), st)
}

func (s *Store) SaveDaemonEndpoint(ep DaemonEndpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeAtomicJSON(s.DaemonFilePath(), ep)
}

func (s *Store) LoadDaemonEndpoint() (*DaemonEndpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.DaemonFilePath())
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var ep DaemonEndpoint
	if err := json.Unmarshal(raw, &ep); err != nil {
		return nil, err
	}
	if ep.Port <= 0 || ep.Secret == "" {
		return nil, errors.New("invalid daemon endpoint")
	}
	return &ep, nil
}

func (s *Store) RemoveDaemonEndpoint() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = os.Remove(s.DaemonFilePath())
}

func (s *Store) AppendLog(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	_ = os.MkdirAll(s.baseDir, 0o755)
	logPath := s.DaemonLogPath()
	if info, err := os.Stat(logPath); err == nil && info.Size() > MaxLogSizeBytes {
		_ = os.Rename(logPath, logPath+".old")
	}
	line := fmt.Sprintf("[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), strings.TrimSpace(message))
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func (s *Store) TailLogs(path string, maxLines int) []string {
	if maxLines <= 0 {
		maxLines = 80
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return nil
	}
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var filtered []string
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || strings.HasPrefix(trimmed, "---") {
			continue
		}
		filtered = append(filtered, trimmed)
	}
	if len(filtered) > maxLines {
		filtered = filtered[len(filtered)-maxLines:]
	}
	return filtered
}

var levelDBTokenRegex = regexp.MustCompile(`"account_token"\s*:\s*"([A-Za-z0-9_\-]{20,96})"`)

// ScanLevelDBForToken scans Leigod's Chromium LevelDB Local Storage files as an emergency fallback
// when runtime_state.json has not yet captured an account_token from the injected plugin.
func ScanLevelDBForToken(candidateDirs ...string) string {
	if len(candidateDirs) == 0 {
		if appData := os.Getenv("APPDATA"); appData != "" {
			candidateDirs = append(candidateDirs,
				filepath.Join(appData, "leigod", "Local Storage", "leveldb"),
				filepath.Join(appData, "leigod-electron-app", "Local Storage", "leveldb"),
			)
		}
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			candidateDirs = append(candidateDirs,
				filepath.Join(localAppData, "leigod", "Local Storage", "leveldb"),
			)
		}
	}

	type fileWithMtime struct {
		path  string
		mtime time.Time
	}
	var files []fileWithMtime

	for _, dir := range candidateDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(ent.Name()))
			if ext != ".log" && ext != ".ldb" {
				continue
			}
			info, sErr := ent.Info()
			if sErr != nil || info.Size() == 0 || info.Size() > MaxLevelDBScanBytes {
				continue
			}
			files = append(files, fileWithMtime{
				path:  filepath.Join(dir, ent.Name()),
				mtime: info.ModTime(),
			})
		}
	}

	// Newest LevelDB write log first so we pick the latest token!
	sort.Slice(files, func(i, j int) bool {
		return files[i].mtime.After(files[j].mtime)
	})

	for _, item := range files {
		raw, err := os.ReadFile(item.path)
		if err != nil {
			continue
		}
		// Strip NUL bytes in case Chromium encoded LocalStorage values as UTF-16LE.
		normalized := bytes.ReplaceAll(raw, []byte{0x00}, nil)
		matches := levelDBTokenRegex.FindAllSubmatch(normalized, -1)
		if len(matches) > 0 {
			// Return the last occurrence in the newest file (append-only LevelDB log).
			last := matches[len(matches)-1]
			if len(last) >= 2 {
				return string(last[1])
			}
		}
	}
	return ""
}
