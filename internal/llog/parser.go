package llog

import (
	"bytes"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxLogTailBytes = 4 * 1024 * 1024

var (
	logScanCacheMu    sync.Mutex
	cachedMainPath    string
	cachedMainSize    int64
	cachedMainMtime   int64
	cachedParsedState ParsedLogState
)

var (
	urlTokenRe  = regexp.MustCompile(`account_token=([A-Za-z0-9_\-]{18,96})`)
	jsonTokenRe = regexp.MustCompile(`"account_token"\s*:\s*"([A-Za-z0-9_\-]{18,96})"`)
	linePidRe   = regexp.MustCompile(`^\[(\d+)\]\[`)
)

// CommunityGameProcesses maps Leigod game_id to known game executable names.
var CommunityGameProcesses = map[int][]string{
	1559: {"VALORANT-Win64-Shipping.exe"},
	137:  {"vermintide2_dx12.exe", "vermintide2.exe"},
	254:  {"EscapeFromTarkov.exe"},
	5226: {"PioneerGame.exe"},
	7288: {"Aion2.exe"},
	2661: {"Discovery.exe", "Discovery-d.exe", "Discovery-e.exe"},
	6338: {"F1_25.exe"},
	188:  {"Titanfall2.exe"},
	5406: {"EpicSeven.exe"},
	3043: {"StarRail.exe"},
	232:  {"HuntGame.exe"},
	6985: {"NBA2K26.exe"},
	1693: {"EternalReturn.exe"},
	6546: {"BlueArchive.exe"},
	8538: {"Nioh3.exe"},
	230:  {"hl2.exe", "tf_win64.exe", "tf.exe"},
	5345: {"FlightSimulator2024.exe"},
	4684: {"deadlock.exe"},
	8688: {"John Carpenter's Toxic Commando.exe"},
	3219: {"Photoshop.exe", "Lightroom.exe"},
	6536: {"PEAK.exe"},
	6129: {"Marathon.exe"},
	3424: {"forza_steamworks_release_final.exe"},
	192:  {"Adjust.exe", "javaw.exe", "java.exe"},
	2639: {"Adjust.exe", "javaw.exe", "java.exe"},
}

type DurationEventState int

const (
	DurationStateUnknown DurationEventState = iota
	DurationStateActive
	DurationStatePaused
)

type ParsedLogState struct {
	LatestToken        string
	LatestPID          int
	IsAccelerating     bool
	DurationState      DurationEventState
	DurationEventCount int
	CurrentGameID      int
	CurrentGameName    string
	LastManualPauseHit bool
}

// ScanLeigodLogs inspects the newest main-*.log and http-*.log inside <leigodDir>/resources/llogs
// to extract the freshest account_token and real-time acceleration state without touching app.asar.
func ScanLeigodLogs(leigodDir string) ParsedLogState {
	var out ParsedLogState
	if strings.TrimSpace(leigodDir) == "" {
		return out
	}
	llogsDir := filepath.Join(leigodDir, "resources", "llogs")
	entries, err := os.ReadDir(llogsDir)
	if err != nil {
		return out
	}

	type logFile struct {
		name  string
		path  string
		mtime time.Time
	}
	var mainLogs []logFile
	var httpLogs []logFile

	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		lower := strings.ToLower(ent.Name())
		info, iErr := ent.Info()
		if iErr != nil || info.Size() == 0 {
			continue
		}
		lf := logFile{
			name:  lower,
			path:  filepath.Join(llogsDir, ent.Name()),
			mtime: info.ModTime(),
		}
		if strings.HasPrefix(lower, "main-") && strings.HasSuffix(lower, ".log") {
			mainLogs = append(mainLogs, lf)
		} else if strings.HasPrefix(lower, "http-") && strings.HasSuffix(lower, ".log") {
			httpLogs = append(httpLogs, lf)
		}
	}

	sort.Slice(mainLogs, func(i, j int) bool { return mainLogs[i].mtime.After(mainLogs[j].mtime) })
	sort.Slice(httpLogs, func(i, j int) bool { return httpLogs[i].mtime.After(httpLogs[j].mtime) })

	if len(mainLogs) > 0 {
		mPath := mainLogs[0].path
		if st, sErr := os.Stat(mPath); sErr == nil {
			mSize := st.Size()
			mTime := st.ModTime().UnixNano()
			logScanCacheMu.Lock()
			if mPath == cachedMainPath && mSize == cachedMainSize && mTime == cachedMainMtime && cachedParsedState.LatestToken != "" {
				cached := cachedParsedState
				logScanCacheMu.Unlock()
				return cached
			}
			logScanCacheMu.Unlock()

			tail := readTail(mPath, maxLogTailBytes)
			parseMainLogTail(tail, &out)

			logScanCacheMu.Lock()
			cachedMainPath = mPath
			cachedMainSize = mSize
			cachedMainMtime = mTime
			cachedParsedState = out
			logScanCacheMu.Unlock()
		}
	}
	if out.LatestToken == "" && len(httpLogs) > 0 {
		tail := readTail(httpLogs[0].path, maxLogTailBytes)
		out.LatestToken = extractLastToken(tail)
	}
	return out
}

func readTail(path string, maxBytes int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil || st.Size() <= 0 {
		return nil
	}
	size := st.Size()
	start := int64(0)
	if size > maxBytes {
		start = size - maxBytes
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if n <= 0 && err != nil {
		return nil
	}
	return buf[:n]
}

func extractLastToken(data []byte) string {
	var candidate string
	if m := urlTokenRe.FindAllSubmatch(data, -1); len(m) > 0 {
		candidate = string(m[len(m)-1][1])
	}
	if m := jsonTokenRe.FindAllSubmatch(data, -1); len(m) > 0 {
		// Prefer whichever appears later in the byte slice:
		idxURL := -1
		if loc := urlTokenRe.FindAllIndex(data, -1); len(loc) > 0 {
			idxURL = loc[len(loc)-1][0]
		}
		locJSON := jsonTokenRe.FindAllIndex(data, -1)
		if len(locJSON) > 0 && locJSON[len(locJSON)-1][0] >= idxURL {
			candidate = string(m[len(m)-1][1])
		}
	}
	return strings.TrimSpace(candidate)
}

type accStatusChangePayload struct {
	ID     any    `json:"id"`
	Status string `json:"status"`
	Option struct {
		GameID       int    `json:"game_id"`
		GameName     string `json:"game_name"`
		AccountToken string `json:"account_token"`
	} `json:"option"`
}

func parseMainLogTail(data []byte, out *ParsedLogState) {
	if len(data) == 0 {
		return
	}
	out.LatestToken = extractLastToken(data)

	lines := bytes.Split(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), []byte("\n"))
	// Identify the latest Leigod process PID in main-*.log so state from an earlier closed session
	// does not leak into the newly launched session.
	latestPID := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if m := linePidRe.FindSubmatch(lines[i]); len(m) >= 2 {
			latestPID = string(m[1])
			if n, err := strconv.Atoi(latestPID); err == nil {
				out.LatestPID = n
			}
			break
		}
	}

	for _, rawLine := range lines {
		line := string(rawLine)
		if latestPID != "" {
			if m := linePidRe.FindStringSubmatch(line); len(m) >= 2 && m[1] != latestPID {
				continue
			}
		}
		if idx := strings.Index(line, "notify [accelerating-status-change] "); idx >= 0 {
			jsonPart := strings.TrimSpace(line[idx+len("notify [accelerating-status-change] "):])
			var ev accStatusChangePayload
			if json.Unmarshal([]byte(jsonPart), &ev) == nil {
				st := strings.ToLower(strings.TrimSpace(ev.Status))
				switch st {
				case "running", "speeding":
					out.IsAccelerating = true
					out.DurationState = DurationStateActive
					out.DurationEventCount++
					out.LastManualPauseHit = false
					if ev.Option.GameID > 0 {
						out.CurrentGameID = ev.Option.GameID
					} else if sID, ok := ev.ID.(string); ok {
						if n, err := strconv.Atoi(sID); err == nil {
							out.CurrentGameID = n
						}
					}
					if ev.Option.GameName != "" {
						out.CurrentGameName = ev.Option.GameName
					}
				case "normal", "stopped", "idle":
					// Note: stopping game acceleration in Leigod does NOT pause billing duration!
					out.IsAccelerating = false
				}
			}
			continue
		}
		if strings.Contains(line, "ipc handle recover-user-time") {
			out.DurationState = DurationStateActive
			out.DurationEventCount++
			out.LastManualPauseHit = false
			continue
		}
		if strings.Contains(line, "ipc handle stop-acc") {
			out.IsAccelerating = false
			continue
		}
		if strings.Contains(line, "ipc handle pause-user-time") {
			out.IsAccelerating = false
			out.DurationState = DurationStatePaused
			out.DurationEventCount++
			out.LastManualPauseHit = true
			continue
		}
	}
}

var (
	datacenterCacheMu    sync.Mutex
	datacenterCachePath  string
	datacenterCacheMtime int64
	datacenterGameExes   map[int][]string
)

type datacenterGameEntry struct {
	ParentGameID int `json:"parent_game_id"`
	GameID       int `json:"game_id"`
	Info         struct {
		RegRelativePath string `json:"reg_relativepath"`
	} `json:"info"`
}

func lookupDatacenterGameExes(leigodDir string, gameID int) []string {
	if strings.TrimSpace(leigodDir) == "" || gameID <= 0 {
		return nil
	}
	jsonPath := filepath.Join(leigodDir, "resources", "leishenSdk", "datacenter", "game_path_valid.json")
	st, err := os.Stat(jsonPath)
	if err != nil || st.Size() <= 2 || st.Size() > 16*1024*1024 {
		return nil
	}
	mtime := st.ModTime().UnixNano()

	datacenterCacheMu.Lock()
	defer datacenterCacheMu.Unlock()

	if datacenterGameExes == nil || datacenterCachePath != jsonPath || datacenterCacheMtime != mtime {
		raw, rErr := os.ReadFile(jsonPath)
		if rErr != nil {
			return nil
		}
		var entries []datacenterGameEntry
		if uErr := json.Unmarshal(raw, &entries); uErr != nil {
			return nil
		}
		parsed := make(map[int][]string, len(entries))
		addExe := func(id int, exe string) {
			if id <= 0 || exe == "" {
				return
			}
			for _, existing := range parsed[id] {
				if existing == exe {
					return
				}
			}
			parsed[id] = append(parsed[id], exe)
		}
		for _, item := range entries {
			rel := strings.TrimSpace(item.Info.RegRelativePath)
			if rel == "" {
				continue
			}
			for _, part := range strings.FieldsFunc(rel, func(r rune) bool {
				return r == ';' || r == '|' || r == ','
			}) {
				norm := strings.ReplaceAll(strings.TrimSpace(part), "\\", "/")
				base := strings.ToLower(strings.TrimSpace(path.Base(norm)))
				if !strings.HasSuffix(base, ".exe") || len(base) <= 4 {
					continue
				}
				if strings.HasPrefix(base, "unins") || base == "crashreportclient.exe" {
					continue
				}
				addExe(item.GameID, base)
				addExe(item.ParentGameID, base)
			}
		}
		datacenterCachePath = jsonPath
		datacenterCacheMtime = mtime
		datacenterGameExes = parsed
	}
	return datacenterGameExes[gameID]
}

// ResolveProcessesForGame returns target .exe process names (lowercase) for a given gameId,
// consulting user custom overrides, CommunityGameProcesses, and Leigod's local game_path_valid.json.
func ResolveProcessesForGame(gameID int, custom map[string]string, leigodDir ...string) []string {
	if gameID <= 0 {
		return nil
	}
	key := strconv.Itoa(gameID)
	if custom != nil {
		if raw, ok := custom[key]; ok && strings.TrimSpace(raw) != "" {
			return splitExeList(raw)
		}
	}
	if known, ok := CommunityGameProcesses[gameID]; ok {
		out := make([]string, 0, len(known))
		for _, p := range known {
			out = append(out, strings.ToLower(p))
		}
		return out
	}
	if len(leigodDir) > 0 && leigodDir[0] != "" {
		if dc := lookupDatacenterGameExes(leigodDir[0], gameID); len(dc) > 0 {
			out := make([]string, len(dc))
			copy(out, dc)
			return out
		}
	}
	return nil
}

func splitExeList(raw string) []string {
	parts := strings.Split(raw, ",")
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(strings.Trim(p, `"'`))
		if p == "" {
			continue
		}
		if !strings.HasSuffix(strings.ToLower(p), ".exe") {
			p += ".exe"
		}
		out = append(out, strings.ToLower(p))
	}
	return out
}
