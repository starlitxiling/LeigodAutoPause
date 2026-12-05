package locator

import (
	"os"
	"path/filepath"
	"strings"
)

// ValidateLeigodDir checks if dir is a valid LeiGod installation root (or its resources subdir)
// and returns the normalized root dir and resources/app.asar path.
func ValidateLeigodDir(candidate string) (rootDir string, asarPath string, ok bool) {
	candidate = strings.TrimSpace(strings.Trim(candidate, `"'`))
	if candidate == "" {
		return "", "", false
	}

	// Handle if user passed leigod.exe, leigod_launcher.exe, or app.asar directly!
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		base := strings.ToLower(filepath.Base(candidate))
		if base == "app.asar" {
			candidate = filepath.Dir(filepath.Dir(candidate))
		} else {
			candidate = filepath.Dir(candidate)
		}
	}

	// Handle if user passed ...\LeiGod_Acc\resources
	if strings.EqualFold(filepath.Base(candidate), "resources") {
		candidate = filepath.Dir(candidate)
	}

	asar := filepath.Join(candidate, "resources", "app.asar")
	if info, err := os.Stat(asar); err == nil && !info.IsDir() && info.Size() > 16 {
		return candidate, asar, true
	}
	return "", "", false
}

// CommonCandidateDirs returns standard installation paths across Windows drives C:..G:.
func CommonCandidateDirs() []string {
	var dirs []string
	if exePath, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exePath))
	}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	for _, envKey := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		if base := os.Getenv(envKey); base != "" {
			dirs = append(dirs,
				filepath.Join(base, "LeiGod_Acc"),
				filepath.Join(base, "Leigod"),
				filepath.Join(base, "leigod_acc"),
			)
		}
	}
	for _, drive := range []string{"C:", "D:", "E:", "F:", "G:"} {
		for _, sub := range []string{
			`Program Files (x86)\LeiGod_Acc`,
			`Program Files\LeiGod_Acc`,
			`LeiGod_Acc`,
			`Leigod`,
			`Games\LeiGod_Acc`,
			`Software\LeiGod_Acc`,
		} {
			dirs = append(dirs, filepath.Join(drive+`\`, sub))
		}
	}
	return dirs
}
