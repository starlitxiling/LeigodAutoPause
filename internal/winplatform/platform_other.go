//go:build !windows

package winplatform

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"leigod-autopause/internal/locator"
)

const ScheduledTaskName = "LeigodAutoPause"

func AcquireSingleInstance(_ string) (func(), bool, error) {
	return func() {}, false, nil
}

func IsProcessElevated() bool {
	return os.Geteuid() == 0
}

func RunElevatedSelf(args []string) error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exePath, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func InstallShutdownInterceptor(_ func(reason string)) error {
	return nil
}

type LeigodProcessSnapshot struct {
	Running              bool
	LauncherRunning      bool
	MainPID              uint32
	ExeDir               string
	HasVisibleMainWindow bool
	RunningProcesses     map[string]bool
	HasSteamGameRunning  bool
}

func InspectLeigodState() LeigodProcessSnapshot {
	return LeigodProcessSnapshot{
		RunningProcesses: map[string]bool{},
	}
}

func IsLeigodRunning() (bool, string) {
	return false, ""
}

func TerminateLeigodProcesses() error {
	return nil
}

func TerminateSdkOnly() error {
	return nil
}

func TerminateProcessByPID(_ int) error {
	return nil
}

func LaunchLeigodClient(_ string) error {
	return fmt.Errorf("launching Windows LeiGod client requires Windows OS (current=%s)", runtime.GOOS)
}

func FindLeigodInstallDir() string {
	for _, cand := range locator.CommonCandidateDirs() {
		if dir, _, ok := locator.ValidateLeigodDir(cand); ok {
			return dir
		}
	}
	return ""
}

func InstallScheduledTask(_, _, _ string) error { return nil }
func StartScheduledTask() error           { return nil }
func UninstallScheduledTask() error       { return nil }
func IsScheduledTaskInstalled() bool      { return false }

func OpenStandaloneAppWindow(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}

func ShowErrorBox(title, message string) {
	fmt.Fprintf(os.Stderr, "[%s] %s\n", title, message)
}
