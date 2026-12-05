//go:build windows

package winplatform

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"leigod-autopause/internal/locator"
)

const (
	ScheduledTaskName = "LeigodAutoPause"

	errorAlreadyExists       = syscall.Errno(183)
	createNoWindowFlag       = 0x08000000
	th32csSnapProcess        = 0x00000002
	processQueryLimitedInfo  = 0x1000
	maxPathLen               = 260
	tokenElevationClass      = 20
	shutdownHighestUserLevel = 0x000003FF

	wmDestroy         = 0x0002
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	gwOwner           = 4

	seeMaskNoCloseProcess = 0x00000040
	swHide                = 0
	infiniteTimeout       = 0xFFFFFFFF
	waitTimeoutCode       = 0x00000102
)

type LeigodProcessSnapshot struct {
	Running              bool
	LauncherRunning      bool
	MainPID              uint32
	ExeDir               string
	HasVisibleMainWindow bool
	RunningProcesses     map[string]bool
	HasSteamGameRunning  bool
}

type rectWin struct {
	Left, Top, Right, Bottom int32
}

type windowPlacement struct {
	Length           uint32
	Flags            uint32
	ShowCmd          uint32
	PtMinPosition    point
	PtMaxPosition    point
	RcNormalPosition rectWin
}

var (
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")

	procCreateMutexW                 = modKernel32.NewProc("CreateMutexW")
	procGetModuleHandleW             = modKernel32.NewProc("GetModuleHandleW")
	procSetProcessShutdownParameters = modKernel32.NewProc("SetProcessShutdownParameters")
	procCreateToolhelp32Snapshot     = modKernel32.NewProc("CreateToolhelp32Snapshot")
	procProcess32FirstW              = modKernel32.NewProc("Process32FirstW")
	procProcess32NextW               = modKernel32.NewProc("Process32NextW")
	procQueryFullProcessImageNameW   = modKernel32.NewProc("QueryFullProcessImageNameW")
	procGetFinalPathNameByHandleW    = modKernel32.NewProc("GetFinalPathNameByHandleW")

	procRegisterClassExW           = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW            = modUser32.NewProc("CreateWindowExW")
	procDefWindowProcW             = modUser32.NewProc("DefWindowProcW")
	procGetMessageW                = modUser32.NewProc("GetMessageW")
	procTranslateMessage           = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW           = modUser32.NewProc("DispatchMessageW")
	procPostQuitMessage            = modUser32.NewProc("PostQuitMessage")
	procMessageBoxW                = modUser32.NewProc("MessageBoxW")
	procShutdownBlockReasonCreate  = modUser32.NewProc("ShutdownBlockReasonCreate")
	procShutdownBlockReasonDestroy = modUser32.NewProc("ShutdownBlockReasonDestroy")
	procEnumWindows                = modUser32.NewProc("EnumWindows")
	procGetWindowThreadProcessId   = modUser32.NewProc("GetWindowThreadProcessId")
	procIsWindowVisible            = modUser32.NewProc("IsWindowVisible")
	procGetWindow                  = modUser32.NewProc("GetWindow")
	procGetWindowPlacement         = modUser32.NewProc("GetWindowPlacement")
	procGetWindowRect              = modUser32.NewProc("GetWindowRect")

	procGetTokenInformation = modAdvapi32.NewProc("GetTokenInformation")
	procRegOpenKeyExW       = modAdvapi32.NewProc("RegOpenKeyExW")
	procRegEnumKeyExW       = modAdvapi32.NewProc("RegEnumKeyExW")
	procRegQueryValueExW    = modAdvapi32.NewProc("RegQueryValueExW")
	procRegCloseKey         = modAdvapi32.NewProc("RegCloseKey")

	procShellExecuteExW = modShell32.NewProc("ShellExecuteExW")
)

type processEntry32W struct {
	Size            uint32
	Usage           uint32
	ProcessID       uint32
	DefaultHeapID   uintptr
	ModuleID        uint32
	Threads         uint32
	ParentProcessID uint32
	PriClassBase    int32
	Flags           uint32
	ExeFile         [maxPathLen]uint16
}

type wndClassExW struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   syscall.Handle
	Icon       syscall.Handle
	Cursor     syscall.Handle
	Background syscall.Handle
	MenuName   *uint16
	ClassName  *uint16
	IconSm     syscall.Handle
}

type point struct {
	X, Y int32
}

type winMsg struct {
	Hwnd    syscall.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
}

type shellExecuteInfoW struct {
	Size         uint32
	Mask         uint32
	Hwnd         uintptr
	Verb         *uint16
	File         *uint16
	Parameters   *uint16
	Directory    *uint16
	Show         int32
	InstApp      uintptr
	IDList       uintptr
	Class        *uint16
	KeyClass     uintptr
	HotKey       uint32
	IconOrMonitor uintptr
	Process      syscall.Handle
}

func AcquireSingleInstance(name string) (func(), bool, error) {
	ptr, err := syscall.UTF16PtrFromString(`Local\` + name)
	if err != nil {
		return nil, false, err
	}
	h, _, callErr := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(ptr)))
	if h == 0 {
		return nil, false, fmt.Errorf("CreateMutexW failed: %w", callErr)
	}
	handle := syscall.Handle(h)
	release := func() {
		_ = syscall.CloseHandle(handle)
	}
	if errors.Is(callErr, errorAlreadyExists) {
		return release, true, nil
	}
	return release, false, nil
}

func IsProcessElevated() bool {
	tok, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return false
	}
	defer tok.Close()

	var elevated uint32
	var retLen uint32
	r1, _, _ := procGetTokenInformation.Call(
		uintptr(tok),
		uintptr(tokenElevationClass),
		uintptr(unsafe.Pointer(&elevated)),
		unsafe.Sizeof(elevated),
		uintptr(unsafe.Pointer(&retLen)),
	)
	return r1 != 0 && elevated != 0
}

func quoteWinArg(arg string) string {
	if arg == "" {
		return `""`
	}
	if !strings.ContainsAny(arg, " \t\"") {
		return arg
	}
	return `"` + strings.ReplaceAll(arg, `"`, `\"`) + `"`
}

func RunElevatedSelf(args []string) error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	quoted := make([]string, 0, len(args))
	for _, a := range args {
		quoted = append(quoted, quoteWinArg(a))
	}
	params := strings.Join(quoted, " ")

	verbPtr, _ := syscall.UTF16PtrFromString("runas")
	filePtr, _ := syscall.UTF16PtrFromString(exePath)
	paramPtr, _ := syscall.UTF16PtrFromString(params)
	dirPtr, _ := syscall.UTF16PtrFromString(filepath.Dir(exePath))

	sei := shellExecuteInfoW{
		Mask:       seeMaskNoCloseProcess,
		Verb:       verbPtr,
		File:       filePtr,
		Parameters: paramPtr,
		Directory:  dirPtr,
		Show:       swHide,
	}
	sei.Size = uint32(unsafe.Sizeof(sei))

	r1, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r1 == 0 {
		return fmt.Errorf("UAC 提权已取消或失败: %w", callErr)
	}
	if sei.Process != 0 {
		defer syscall.CloseHandle(sei.Process)
		ev, _ := syscall.WaitForSingleObject(sei.Process, 45000)
		if ev == waitTimeoutCode {
			return errors.New("提权子进程执行超时")
		}
		var exitCode uint32
		if gErr := syscall.GetExitCodeProcess(sei.Process, &exitCode); gErr == nil && exitCode != 0 {
			return fmt.Errorf("提权操作退出码异常 (code=%d)", exitCode)
		}
	}
	return nil
}

var (
	shutdownOnce     sync.Once
	shutdownCallback func(reason string)
)

func shutdownWndProc(hwnd uintptr, msg uint32, wparam, lparam uintptr) uintptr {
	switch msg {
	case wmQueryEndSession:
		reasonPtr, _ := syscall.UTF16PtrFromString("正在停止雷神加速并暂停账号时长...")
		_, _, _ = procShutdownBlockReasonCreate.Call(hwnd, uintptr(unsafe.Pointer(reasonPtr)))
		shutdownOnce.Do(func() {
			if shutdownCallback != nil {
				shutdownCallback("windows-shutdown-query")
			}
		})
		_, _, _ = procShutdownBlockReasonDestroy.Call(hwnd)
		return 1 // Allow Windows shutdown to proceed cleanly
	case wmEndSession:
		if wparam != 0 {
			shutdownOnce.Do(func() {
				if shutdownCallback != nil {
					shutdownCallback("windows-shutdown-endsession")
				}
			})
			procPostQuitMessage.Call(0)
		}
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	default:
		ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wparam, lparam)
		return ret
	}
}

// InstallShutdownInterceptor starts a dedicated hidden top-level Win32 message window
// (NOT HWND_MESSAGE, because Windows only broadcasts WM_QUERYENDSESSION to top-level windows)
// at maximum user-mode shutdown priority 0x3FF so we pause Leigod BEFORE Windows kills processes.
func InstallShutdownInterceptor(onShutdown func(reason string)) error {
	shutdownCallback = onShutdown
	readyCh := make(chan error, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		// Set highest shutdown priority (0x3FF) so we run before normal GUI apps (0x280).
		_, _, _ = procSetProcessShutdownParameters.Call(shutdownHighestUserLevel, 0)

		hMod, _, _ := procGetModuleHandleW.Call(0)
		className, _ := syscall.UTF16PtrFromString("LeigodAutoPauseShutdownTopWnd")
		wndTitle, _ := syscall.UTF16PtrFromString("LeigodAutoPauseShutdownGuard")

		wcx := wndClassExW{
			WndProc:   syscall.NewCallback(shutdownWndProc),
			Instance:  syscall.Handle(hMod),
			ClassName: className,
		}
		wcx.Size = uint32(unsafe.Sizeof(wcx))

		atom, _, regErr := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wcx)))
		if atom == 0 {
			readyCh <- fmt.Errorf("RegisterClassExW failed: %w", regErr)
			return
		}

		// Top-level invisible window (parent = 0, ShowWindow never called -> hidden, no taskbar entry, receives broadcasts).
		hwnd, _, createErr := procCreateWindowExW.Call(
			0,
			uintptr(unsafe.Pointer(className)),
			uintptr(unsafe.Pointer(wndTitle)),
			0,
			0, 0, 0, 0,
			0,
			0,
			hMod,
			0,
		)
		if hwnd == 0 {
			readyCh <- fmt.Errorf("CreateWindowExW failed: %w", createErr)
			return
		}
		readyCh <- nil

		var m winMsg
		for {
			ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(ret) <= 0 {
				break
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()

	return <-readyCh
}

func queryProcessImagePath(pid uint32) string {
	hProc, err := syscall.OpenProcess(processQueryLimitedInfo, false, pid)
	if err != nil {
		return ""
	}
	defer syscall.CloseHandle(hProc)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	r1, _, _ := procQueryFullProcessImageNameW.Call(
		uintptr(hProc),
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if r1 == 0 || size == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:size])
}

var (
	enumMu             sync.Mutex
	enumTargetPIDs     map[uint32]bool
	enumFoundMainShown bool
	enumWindowsCb      uintptr
	enumCbOnce         sync.Once
)

func enumWindowsProc(hwnd uintptr, _ uintptr) uintptr {
	vis, _, _ := procIsWindowVisible.Call(hwnd)
	if vis == 0 {
		return 1 // continue
	}
	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if !enumTargetPIDs[pid] {
		return 1
	}
	// Must be top-level unowned window (excludes tooltips/popups owned by main window)
	owner, _, _ := procGetWindow.Call(hwnd, gwOwner)
	if owner != 0 {
		return 1
	}

	// Check normal (restored) window size via GetWindowPlacement so even minimized-to-taskbar
	// windows (-32000,-32000) report their true 854x533 main window dimensions!
	var wp windowPlacement
	wp.Length = uint32(unsafe.Sizeof(wp))
	w := int32(0)
	h := int32(0)
	if ok, _, _ := procGetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&wp))); ok != 0 {
		w = wp.RcNormalPosition.Right - wp.RcNormalPosition.Left
		h = wp.RcNormalPosition.Bottom - wp.RcNormalPosition.Top
	}
	var curRect rectWin
	if ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&curRect))); ok != 0 {
		cw := curRect.Right - curRect.Left
		ch := curRect.Bottom - curRect.Top
		if cw > w {
			w = cw
		}
		if ch > h {
			h = ch
		}
	}

	// Leigod main/login window is ~854x533 (>= 520x360), while ad/notice popups are much smaller.
	if w >= 520 && h >= 360 {
		enumFoundMainShown = true
		return 0 // stop enumeration early
	}
	return 1
}

var steamIgnoredExes = map[string]bool{
	"steam.exe":            true,
	"steamwebhelper.exe":   true,
	"steamservice.exe":     true,
	"steamerrorreporter.exe": true,
	"gameoverlayui.exe":    true,
	"wallpaper32.exe":      true,
	"wallpaper64.exe":      true,
	"ui32.exe":             true,
	"crashpad_handler.exe": true,
}

func InspectLeigodState() LeigodProcessSnapshot {
	out := LeigodProcessSnapshot{
		RunningProcesses: make(map[string]bool, 128),
	}
	snap, _, _ := procCreateToolhelp32Snapshot.Call(th32csSnapProcess, 0)
	if snap == 0 || snap == ^uintptr(0) {
		return out
	}
	defer syscall.CloseHandle(syscall.Handle(snap))

	var entry processEntry32W
	entry.Size = uint32(unsafe.Sizeof(entry))
	r1, _, _ := procProcess32FirstW.Call(snap, uintptr(unsafe.Pointer(&entry)))
	if r1 == 0 {
		return out
	}

	leigodPIDs := make(map[uint32]bool, 8)
	leigodParentByPID := make(map[uint32]uint32, 8)
	var leigodOrder []uint32
	for {
		exeName := strings.ToLower(syscall.UTF16ToString(entry.ExeFile[:]))
		if exeName != "" {
			out.RunningProcesses[exeName] = true
		}
		switch exeName {
		case "leigod.exe":
			out.Running = true
			leigodPIDs[entry.ProcessID] = true
			leigodParentByPID[entry.ProcessID] = entry.ParentProcessID
			leigodOrder = append(leigodOrder, entry.ProcessID)
			if out.ExeDir == "" {
				if img := queryProcessImagePath(entry.ProcessID); img != "" {
					if root, _, ok := locator.ValidateLeigodDir(img); ok {
						out.ExeDir = root
					}
				}
			}
		case "leigod_launcher.exe":
			out.LauncherRunning = true
			if out.ExeDir == "" {
				if img := queryProcessImagePath(entry.ProcessID); img != "" {
					if root, _, ok := locator.ValidateLeigodDir(img); ok {
						out.ExeDir = root
					}
				}
			}
		default:
			if !out.HasSteamGameRunning && !steamIgnoredExes[exeName] && strings.HasSuffix(exeName, ".exe") {
				if img := strings.ToLower(queryProcessImagePath(entry.ProcessID)); strings.Contains(img, `\steamapps\common\`) {
					out.HasSteamGameRunning = true
				}
			}
		}

		rNext, _, _ := procProcess32NextW.Call(snap, uintptr(unsafe.Pointer(&entry)))
		if rNext == 0 {
			break
		}
	}

	if len(leigodPIDs) > 0 {
		// Pick the Electron root browser process (parent PID is NOT another leigod.exe),
		// so MainPID stays constant even if child GPU/utility processes restart.
		for _, pid := range leigodOrder {
			if !leigodPIDs[leigodParentByPID[pid]] {
				out.MainPID = pid
				break
			}
		}
		if out.MainPID == 0 && len(leigodOrder) > 0 {
			out.MainPID = leigodOrder[0]
		}

		enumCbOnce.Do(func() {
			enumWindowsCb = syscall.NewCallback(enumWindowsProc)
		})
		enumMu.Lock()
		enumTargetPIDs = leigodPIDs
		enumFoundMainShown = false
		procEnumWindows.Call(enumWindowsCb, 0)
		out.HasVisibleMainWindow = enumFoundMainShown
		enumMu.Unlock()
	}

	return out
}

func IsLeigodRunning() (bool, string) {
	st := InspectLeigodState()
	return st.Running, st.ExeDir
}

func TerminateLeigodProcesses() error {
	for _, img := range []string{"leigod.exe", "leigod_launcher.exe", "leishenSdk.exe"} {
		cmd := exec.Command("taskkill", "/IM", img, "/F")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			HideWindow:    true,
			CreationFlags: createNoWindowFlag,
		}
		_ = cmd.Run()
	}
	return nil
}

func TerminateSdkOnly() error {
	cmd := exec.Command("taskkill", "/IM", "leishenSdk.exe", "/F")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindowFlag,
	}
	_ = cmd.Run()
	return nil
}

func TerminateProcessByPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	_, _ = runHiddenCmd("taskkill", "/PID", fmt.Sprintf("%d", pid), "/F")
	return nil
}

func LaunchLeigodClient(leigodDir string) error {
	launcher := filepath.Join(leigodDir, "leigod_launcher.exe")
	if _, err := os.Stat(launcher); err != nil {
		launcher = filepath.Join(leigodDir, "leigod.exe")
	}
	cmd := exec.Command("cmd.exe", "/C", "start", "", launcher)
	cmd.Dir = leigodDir
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindowFlag,
	}
	return cmd.Start()
}

func readRegistryString(root uintptr, subKey string, valueName string) string {
	subPtr, err := syscall.UTF16PtrFromString(subKey)
	if err != nil {
		return ""
	}
	var hKey uintptr
	r1, _, _ := procRegOpenKeyExW.Call(root, uintptr(unsafe.Pointer(subPtr)), 0, 0x20019, uintptr(unsafe.Pointer(&hKey)))
	if r1 != 0 {
		return ""
	}
	defer procRegCloseKey.Call(hKey)

	valPtr, _ := syscall.UTF16PtrFromString(valueName)
	var dataType uint32
	var bufLen uint32 = 2048
	buf := make([]uint16, 1024)
	r2, _, _ := procRegQueryValueExW.Call(
		hKey,
		uintptr(unsafe.Pointer(valPtr)),
		0,
		uintptr(unsafe.Pointer(&dataType)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bufLen)),
	)
	if r2 != 0 || bufLen < 2 {
		return ""
	}
	return syscall.UTF16ToString(buf[:bufLen/2])
}

func scanRegistryUninstallRoot(root uintptr, uninstallPath string) string {
	pathPtr, err := syscall.UTF16PtrFromString(uninstallPath)
	if err != nil {
		return ""
	}
	var hRoot uintptr
	r1, _, _ := procRegOpenKeyExW.Call(root, uintptr(unsafe.Pointer(pathPtr)), 0, 0x20019, uintptr(unsafe.Pointer(&hRoot)))
	if r1 != 0 {
		return ""
	}
	defer procRegCloseKey.Call(hRoot)

	nameBuf := make([]uint16, 260)
	for idx := uint32(0); idx < 2000; idx++ {
		nameLen := uint32(len(nameBuf))
		rEnum, _, _ := procRegEnumKeyExW.Call(
			hRoot,
			uintptr(idx),
			uintptr(unsafe.Pointer(&nameBuf[0])),
			uintptr(unsafe.Pointer(&nameLen)),
			0, 0, 0, 0,
		)
		if rEnum != 0 {
			break
		}
		subName := syscall.UTF16ToString(nameBuf[:nameLen])
		fullSub := uninstallPath + `\` + subName
		dispName := strings.ToLower(readRegistryString(root, fullSub, "DisplayName"))
		installLoc := strings.ToLower(readRegistryString(root, fullSub, "InstallLocation"))
		dispIcon := strings.ToLower(readRegistryString(root, fullSub, "DisplayIcon"))
		if !strings.Contains(dispName, "雷神") &&
			!strings.Contains(dispName, "leigod") &&
			!strings.Contains(strings.ToLower(subName), "leigod") &&
			!strings.Contains(installLoc, "leigod") &&
			!strings.Contains(dispIcon, "leigod") {
			continue
		}
		for _, field := range []string{"InstallLocation", "DisplayIcon", "UninstallString"} {
			raw := strings.TrimSpace(readRegistryString(root, fullSub, field))
			if raw == "" {
				continue
			}
			// Strip trailing ",0" icon index or quotes
			if comma := strings.Index(raw, ","); comma > 0 {
				raw = raw[:comma]
			}
			raw = strings.Trim(raw, `"' `)
			if dir, _, ok := locator.ValidateLeigodDir(raw); ok {
				return dir
			}
		}
	}
	return ""
}

func FindLeigodInstallDir() string {
	if _, runningDir := IsLeigodRunning(); runningDir != "" {
		return runningDir
	}
	const (
		hkeyCurrentUser  = uintptr(0x80000001)
		hkeyLocalMachine = uintptr(0x80000002)
	)
	for _, item := range []struct {
		root uintptr
		path string
	}{
		{hkeyLocalMachine, `SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`},
		{hkeyLocalMachine, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`},
		{hkeyCurrentUser, `Software\Microsoft\Windows\CurrentVersion\Uninstall`},
	} {
		if dir := scanRegistryUninstallRoot(item.root, item.path); dir != "" {
			return dir
		}
	}
	for _, cand := range locator.CommonCandidateDirs() {
		if dir, _, ok := locator.ValidateLeigodDir(cand); ok {
			return dir
		}
	}
	return ""
}

func xmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

func encodeUTF16LEWithBOM(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(u16)*2)
	out[0] = 0xFF
	out[1] = 0xFE
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(out[2+i*2:], v)
	}
	return out
}

// resolveCanonicalWinPath returns the exact NTFS on-disk casing of path (matching Windows Security Event 4688 NewProcessName).
func resolveCanonicalWinPath(p string) string {
	cleaned := filepath.Clean(p)
	f, err := os.Open(cleaned)
	if err != nil {
		return cleaned
	}
	defer f.Close()

	buf := make([]uint16, 1024)
	n, _, _ := procGetFinalPathNameByHandleW.Call(
		f.Fd(),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0,
	)
	if n == 0 || int(n) >= len(buf) {
		return cleaned
	}
	resolved := syscall.UTF16ToString(buf[:n])
	resolved = strings.TrimPrefix(resolved, `\\?\`)
	if resolved == "" {
		return cleaned
	}
	return resolved
}

func buildProcessCreationEventTriggerXML(leigodDir string) string {
	var targetPaths []string
	seen := make(map[string]bool, 8)
	addCandidate := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		targetPaths = append(targetPaths, p)
	}

	if strings.TrimSpace(leigodDir) != "" {
		for _, exe := range []string{"leigod_launcher.exe", "leigod.exe"} {
			raw := filepath.Join(leigodDir, exe)
			canon := resolveCanonicalWinPath(raw)
			addCandidate(canon)
			addCandidate(filepath.Clean(raw))
			if len(canon) >= 2 && canon[1] == ':' {
				lowerDrive := strings.ToLower(canon[:1]) + canon[1:]
				addCandidate(lowerDrive)
			}
		}
	}

	if len(targetPaths) == 0 {
		addCandidate(`C:\Program Files (x86)\LeiGod_Acc\leigod_launcher.exe`)
		addCandidate(`C:\Program Files (x86)\LeiGod_Acc\leigod.exe`)
	}

	conds := make([]string, 0, len(targetPaths))
	for _, p := range targetPaths {
		conds = append(conds, fmt.Sprintf("Data[@Name='NewProcessName']='%s'", xmlEscape(p)))
	}
	queryXML := fmt.Sprintf(
		`<QueryList><Query Id="0" Path="Security"><Select Path="Security">*[System[Provider[@Name='Microsoft-Windows-Security-Auditing'] and EventID=4688]] and *[EventData[%s]]</Select></Query></QueryList>`,
		strings.Join(conds, " or "),
	)
	return fmt.Sprintf(`    <EventTrigger>
      <Enabled>true</Enabled>
      <Subscription>%s</Subscription>
    </EventTrigger>`, xmlEscape(queryXML))
}

func InstallScheduledTask(daemonExePath string, leigodDir string, runMode string) error {
	curUser, err := user.Current()
	userIdTag := ""
	if err == nil && curUser.Username != "" {
		userIdTag = fmt.Sprintf("<UserId>%s</UserId>", xmlEscape(curUser.Username))
	}

	var triggerXML string
	if runMode == "always_on" {
		triggerXML = fmt.Sprintf(`    <LogonTrigger>
      <Enabled>true</Enabled>
      %s
    </LogonTrigger>`, userIdTag)
	} else {
		// Enable Windows Security Event 4688 (Process Creation) success auditing using locale-independent subcategory GUID.
		if out, aErr := runHiddenCmd("auditpol.exe", "/set", "/subcategory:{0CCE922B-69AE-11D9-BED3-505054503030}", "/success:enable"); aErr != nil {
			return fmt.Errorf("启用系统进程创建事件监听失败: %v (%s)", aErr, out)
		}
		triggerXML = buildProcessCreationEventTriggerXML(leigodDir)
	}

	taskXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>雷神加速器自动停止加速与暂停时长无感守护服务（随雷神按需启停 + 免疫官方更新 + 关机防漏时长）</Description>
  </RegistrationInfo>
  <Triggers>
%s
  </Triggers>
  <Principals>
    <Principal id="Author">
      %s
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>%s</Command>
      <Arguments>--daemon</Arguments>
      <WorkingDirectory>%s</WorkingDirectory>
    </Exec>
  </Actions>
</Task>`, triggerXML, userIdTag, xmlEscape(daemonExePath), xmlEscape(filepath.Dir(daemonExePath)))

	tmpXML, err := os.CreateTemp("", "leigod-autopause-task-*.xml")
	if err != nil {
		return err
	}
	tmpPath := tmpXML.Name()
	defer os.Remove(tmpPath)

	if _, err := tmpXML.Write(encodeUTF16LEWithBOM(taskXML)); err != nil {
		_ = tmpXML.Close()
		return err
	}
	_ = tmpXML.Close()

	out, err := runHiddenCmd("schtasks.exe", "/Create", "/TN", ScheduledTaskName, "/XML", tmpPath, "/F")
	if err != nil {
		return fmt.Errorf("创建开机自启计划任务失败: %v (%s)", err, out)
	}
	return nil
}

func StartScheduledTask() error {
	out, err := runHiddenCmd("schtasks.exe", "/Run", "/TN", ScheduledTaskName)
	if err != nil {
		return fmt.Errorf("启动计划任务失败: %v (%s)", err, out)
	}
	return nil
}

func UninstallScheduledTask() error {
	_, _ = runHiddenCmd("schtasks.exe", "/Delete", "/TN", ScheduledTaskName, "/F")
	return nil
}

func IsScheduledTaskInstalled() bool {
	_, err := runHiddenCmd("schtasks.exe", "/Query", "/TN", ScheduledTaskName)
	return err == nil
}

func runHiddenCmd(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindowFlag,
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return strings.TrimSpace(buf.String()), err
}

func OpenStandaloneAppWindow(url string) error {
	var browserCandidates []string
	for _, envName := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		base := os.Getenv(envName)
		if base == "" {
			continue
		}
		browserCandidates = append(browserCandidates,
			filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
			filepath.Join(base, `Google\Chrome\Application\chrome.exe`),
		)
	}
	for _, bin := range browserCandidates {
		if info, err := os.Stat(bin); err == nil && !info.IsDir() {
			cmd := exec.Command(bin, fmt.Sprintf("--app=%s", url), "--window-size=780,700")
			cmd.SysProcAttr = &syscall.SysProcAttr{
				HideWindow:    true,
				CreationFlags: createNoWindowFlag,
			}
			if sErr := cmd.Start(); sErr == nil {
				return nil
			}
		}
	}

	// Fallback to system default browser
	cmd := exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindowFlag,
	}
	return cmd.Start()
}

func ShowErrorBox(title, message string) {
	tPtr, _ := syscall.UTF16PtrFromString(title)
	mPtr, _ := syscall.UTF16PtrFromString(message)
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(mPtr)), uintptr(unsafe.Pointer(tPtr)), 0x10)
}
