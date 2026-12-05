package asar

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	// PluginMarker identifies that dist/main/main.js already has our injected payload.
	PluginMarker = "/* __LEIGOD_AUTO_PAUSE_V3__ */"
	// MainEntryPath is the Electron main process bootstrapper inside Leigod's app.asar.
	MainEntryPath = "dist/main/main.js"
	// OrigBackupEntryPath stores the exact original dist/main/main.js inside the same app.asar,
	// ensuring version-matched restoration even across multiple official client updates.
	OrigBackupEntryPath = "dist/main/main.orig.js"
	// integrityBlockSize matches @electron/asar default 4 MiB block size.
	integrityBlockSize = 4 * 1024 * 1024
)

var (
	ErrInvalidAsar     = errors.New("invalid asar archive format")
	ErrEntryNotFound   = errors.New("target entry not found in asar archive")
	ErrBackupNotFound  = errors.New("original backup entry not found in asar archive")
)

type integrityInfo struct {
	Algorithm string   `json:"algorithm"`
	Hash      string   `json:"hash"`
	BlockSize int      `json:"blockSize"`
	Blocks    []string `json:"blocks"`
}

// headerNode represents either a directory (Files != nil) or a file/link entry in ASAR JSON.
// Extra fields (executable, unpacked, link) are preserved losslessly.
type headerNode struct {
	Files      map[string]*headerNode `json:"files,omitempty"`
	Size       int64                  `json:"size,omitempty"`
	Offset     string                 `json:"offset,omitempty"`
	Unpacked   bool                   `json:"unpacked,omitempty"`
	Executable bool                   `json:"executable,omitempty"`
	Link       string                 `json:"link,omitempty"`
	Integrity  *integrityInfo         `json:"integrity,omitempty"`

	// rawSizeZero ensures 0-byte packed files still serialize "size": 0.
	isFile bool `json:"-"`
}

// MarshalJSON ensures packed 0-byte files still emit "size":0 while directories only emit "files".
func (n *headerNode) MarshalJSON() ([]byte, error) {
	if n.Files != nil {
		return json.Marshal(struct {
			Files    map[string]*headerNode `json:"files"`
			Unpacked bool                   `json:"unpacked,omitempty"`
		}{
			Files:    n.Files,
			Unpacked: n.Unpacked,
		})
	}
	if n.Link != "" {
		return json.Marshal(struct {
			Link string `json:"link"`
		}{Link: n.Link})
	}
	if n.Unpacked {
		return json.Marshal(struct {
			Size       int64          `json:"size"`
			Unpacked   bool           `json:"unpacked"`
			Executable bool           `json:"executable,omitempty"`
			Integrity  *integrityInfo `json:"integrity,omitempty"`
		}{
			Size:       n.Size,
			Unpacked:   true,
			Executable: n.Executable,
			Integrity:  n.Integrity,
		})
	}
	return json.Marshal(struct {
		Size       int64          `json:"size"`
		Offset     string         `json:"offset"`
		Executable bool           `json:"executable,omitempty"`
		Integrity  *integrityInfo `json:"integrity,omitempty"`
	}{
		Size:       n.Size,
		Offset:     n.Offset,
		Executable: n.Executable,
		Integrity:  n.Integrity,
	})
}

func computeIntegrity(data []byte) *integrityInfo {
	full := sha256.Sum256(data)
	var blocks []string
	if len(data) == 0 {
		emptyHash := sha256.Sum256(nil)
		blocks = []string{hex.EncodeToString(emptyHash[:])}
	} else {
		for off := 0; off < len(data); off += integrityBlockSize {
			end := off + integrityBlockSize
			if end > len(data) {
				end = len(data)
			}
			bh := sha256.Sum256(data[off:end])
			blocks = append(blocks, hex.EncodeToString(bh[:]))
		}
	}
	return &integrityInfo{
		Algorithm: "SHA256",
		Hash:      hex.EncodeToString(full[:]),
		BlockSize: integrityBlockSize,
		Blocks:    blocks,
	}
}

// parseAsarHeader reads the Chromium Pickle header from r and returns root headerNode and dataOffset.
func parseAsarHeader(r io.ReadSeeker) (*headerNode, int64, error) {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, 0, err
	}
	var preamble [16]byte
	if _, err := io.ReadFull(r, preamble[:]); err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrInvalidAsar, err)
	}
	sizePicklePayload := binary.LittleEndian.Uint32(preamble[0:4])
	headerSize := binary.LittleEndian.Uint32(preamble[4:8])
	jsonPicklePayload := binary.LittleEndian.Uint32(preamble[8:12])
	jsonLen := binary.LittleEndian.Uint32(preamble[12:16])

	if sizePicklePayload != 4 || headerSize < 8 || jsonPicklePayload > headerSize || jsonLen == 0 || jsonLen > headerSize {
		return nil, 0, fmt.Errorf("%w: invalid pickle lengths (%d, %d, %d, %d)",
			ErrInvalidAsar, sizePicklePayload, headerSize, jsonPicklePayload, jsonLen)
	}

	jsonBytes := make([]byte, jsonLen)
	if _, err := io.ReadFull(r, jsonBytes); err != nil {
		return nil, 0, fmt.Errorf("%w: reading header json: %v", ErrInvalidAsar, err)
	}

	var root headerNode
	if err := json.Unmarshal(jsonBytes, &root); err != nil {
		return nil, 0, fmt.Errorf("%w: unmarshaling header json: %v", ErrInvalidAsar, err)
	}
	if root.Files == nil {
		return nil, 0, fmt.Errorf("%w: root node has no files map", ErrInvalidAsar)
	}

	dataOffset := int64(8) + int64(headerSize)
	return &root, dataOffset, nil
}

func splitArchivePath(relPath string) []string {
	cleaned := strings.Trim(strings.ReplaceAll(relPath, "\\", "/"), "/")
	if cleaned == "" {
		return nil
	}
	return strings.Split(cleaned, "/")
}

func lookupNode(root *headerNode, relPath string) (*headerNode, *headerNode, string, error) {
	parts := splitArchivePath(relPath)
	if len(parts) == 0 {
		return nil, nil, "", ErrEntryNotFound
	}
	cur := root
	for i := 0; i < len(parts)-1; i++ {
		if cur.Files == nil {
			return nil, nil, "", ErrEntryNotFound
		}
		next, ok := cur.Files[parts[i]]
		if !ok || next == nil {
			return nil, nil, "", ErrEntryNotFound
		}
		cur = next
	}
	leafName := parts[len(parts)-1]
	if cur.Files == nil {
		return nil, nil, "", ErrEntryNotFound
	}
	leaf, ok := cur.Files[leafName]
	if !ok || leaf == nil {
		return nil, cur, leafName, ErrEntryNotFound
	}
	return leaf, cur, leafName, nil
}

// ReadFile extracts a single packed file from an ASAR archive without unpacking the archive.
func ReadFile(asarPath string, relPath string) ([]byte, error) {
	f, err := os.Open(asarPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	root, dataOffset, err := parseAsarHeader(f)
	if err != nil {
		return nil, err
	}
	node, _, _, err := lookupNode(root, relPath)
	if err != nil {
		return nil, err
	}
	if node.Files != nil || node.Unpacked || node.Link != "" {
		return nil, fmt.Errorf("%w: %s is not a packed regular file", ErrEntryNotFound, relPath)
	}
	off, err := strconv.ParseInt(node.Offset, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid offset %q for %s", ErrInvalidAsar, node.Offset, relPath)
	}
	if node.Size < 0 || node.Size > 256*1024*1024 {
		return nil, fmt.Errorf("%w: unreasonable file size %d for %s", ErrInvalidAsar, node.Size, relPath)
	}
	buf := make([]byte, node.Size)
	if _, err := f.ReadAt(buf, dataOffset+off); err != nil {
		return nil, fmt.Errorf("reading %s payload: %w", relPath, err)
	}
	return buf, nil
}

// InspectStatus checks whether app.asar exists and whether dist/main/main.js contains PluginMarker.
func InspectStatus(asarPath string) (patched bool, hasOrigBackup bool, err error) {
	f, err := os.Open(asarPath)
	if err != nil {
		return false, false, err
	}
	defer f.Close()

	root, dataOffset, err := parseAsarHeader(f)
	if err != nil {
		return false, false, err
	}
	if _, _, _, bErr := lookupNode(root, OrigBackupEntryPath); bErr == nil {
		hasOrigBackup = true
	}
	node, _, _, err := lookupNode(root, MainEntryPath)
	if err != nil {
		return false, hasOrigBackup, err
	}
	if node.Files != nil || node.Unpacked || node.Link != "" {
		return false, hasOrigBackup, fmt.Errorf("%w: %s not packed", ErrEntryNotFound, MainEntryPath)
	}
	off, err := strconv.ParseInt(node.Offset, 10, 64)
	if err != nil {
		return false, hasOrigBackup, err
	}
	readLen := node.Size
	if readLen > 4*1024*1024 {
		readLen = 4 * 1024 * 1024
	}
	buf := make([]byte, readLen)
	if _, err := f.ReadAt(buf, dataOffset+off); err != nil {
		return false, hasOrigBackup, err
	}
	return strings.Contains(string(buf), PluginMarker), hasOrigBackup, nil
}

// BuildPatchedMainJS combines PluginMarker, the injected plugin code, and the original main.js bootstrapper
// directly inside dist/main/main.js so module.parent.filename seen by main.jsc remains dist/main/main.js!
func BuildPatchedMainJS(pluginJS string, origMain []byte) []byte {
	var sb strings.Builder
	sb.WriteString(PluginMarker)
	sb.WriteString("\n")
	sb.WriteString("try {\n")
	sb.WriteString(pluginJS)
	sb.WriteString("\n} catch (pluginErr) {\n")
	sb.WriteString("  try { console.error('[LeigodAutoPause] init error:', pluginErr); } catch (_) {}\n")
	sb.WriteString("}\n")
	sb.Write(origMain)
	sb.WriteString("\n")
	return []byte(sb.String())
}

type writeAction struct {
	oldOffset int64
	oldSize   int64
	override  []byte // non-nil when replacing/inserting from memory
}

// rewriteAsar surgically rewrites asarPath in-stream with overrides/deletions,
// without extracting thousands of files to %TEMP%.
func rewriteAsar(asarPath string, overrides map[string][]byte, deletions map[string]bool) error {
	srcFile, err := os.Open(asarPath)
	if err != nil {
		return err
	}
	srcInfo, err := srcFile.Stat()
	if err != nil {
		srcFile.Close()
		return err
	}

	root, oldDataOffset, err := parseAsarHeader(srcFile)
	if err != nil {
		srcFile.Close()
		return err
	}

	// Apply deletions first.
	for delPath := range deletions {
		_, parent, name, lErr := lookupNode(root, delPath)
		if lErr == nil && parent != nil {
			delete(parent.Files, name)
		}
	}

	// Ensure override nodes exist in the directory tree.
	overrideClean := make(map[string][]byte, len(overrides))
	for rawPath, content := range overrides {
		cleanPath := strings.Join(splitArchivePath(rawPath), "/")
		overrideClean[cleanPath] = content
		_, parent, name, lErr := lookupNode(root, cleanPath)
		if errors.Is(lErr, ErrEntryNotFound) {
			if parent == nil {
				srcFile.Close()
				return fmt.Errorf("parent directory missing in asar for %s", cleanPath)
			}
			parent.Files[name] = &headerNode{isFile: true}
		} else if lErr != nil {
			srcFile.Close()
			return lErr
		}
	}

	var actions []writeAction
	var nextOffset int64

	var walk func(prefix string, dir *headerNode) error
	walk = func(prefix string, dir *headerNode) error {
		keys := make([]string, 0, len(dir.Files))
		for k := range dir.Files {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		for _, name := range keys {
			child := dir.Files[name]
			if child == nil {
				continue
			}
			fullPath := name
			if prefix != "" {
				fullPath = prefix + "/" + name
			}
			if child.Files != nil {
				if err := walk(fullPath, child); err != nil {
					return err
				}
				continue
			}
			if child.Link != "" || child.Unpacked {
				// Unpacked files live in app.asar.unpacked on disk and have no offset in app.asar.
				continue
			}
			if newBytes, ok := overrideClean[fullPath]; ok {
				child.Size = int64(len(newBytes))
				child.Offset = strconv.FormatInt(nextOffset, 10)
				child.Integrity = computeIntegrity(newBytes)
				actions = append(actions, writeAction{override: newBytes})
				nextOffset += int64(len(newBytes))
			} else {
				oldOff, pErr := strconv.ParseInt(child.Offset, 10, 64)
				if pErr != nil {
					return fmt.Errorf("%w: bad offset %q on %s", ErrInvalidAsar, child.Offset, fullPath)
				}
				child.Offset = strconv.FormatInt(nextOffset, 10)
				actions = append(actions, writeAction{
					oldOffset: oldOff,
					oldSize:   child.Size,
				})
				nextOffset += child.Size
			}
		}
		return nil
	}

	if err := walk("", root); err != nil {
		srcFile.Close()
		return err
	}

	jsonBytes, err := json.Marshal(root)
	if err != nil {
		srcFile.Close()
		return fmt.Errorf("marshaling updated asar header: %w", err)
	}

	jsonLen := uint32(len(jsonBytes))
	alignedJsonLen := (jsonLen + 3) & ^uint32(3)
	jsonPicklePayload := 4 + alignedJsonLen
	headerSize := 4 + jsonPicklePayload

	dirPath := filepath.Dir(asarPath)
	tmpFile, err := os.CreateTemp(dirPath, "app.asar.patch-*.tmp")
	if err != nil {
		srcFile.Close()
		return fmt.Errorf("creating temp asar file in %s (check Administrator permissions): %w", dirPath, err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		tmpFile.Close()
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	var preamble [16]byte
	binary.LittleEndian.PutUint32(preamble[0:4], 4)
	binary.LittleEndian.PutUint32(preamble[4:8], headerSize)
	binary.LittleEndian.PutUint32(preamble[8:12], jsonPicklePayload)
	binary.LittleEndian.PutUint32(preamble[12:16], jsonLen)

	if _, err := tmpFile.Write(preamble[:]); err != nil {
		srcFile.Close()
		return err
	}
	if _, err := tmpFile.Write(jsonBytes); err != nil {
		srcFile.Close()
		return err
	}
	if pad := int(alignedJsonLen - jsonLen); pad > 0 {
		zeros := make([]byte, pad)
		if _, err := tmpFile.Write(zeros); err != nil {
			srcFile.Close()
			return err
		}
	}

	copyBuf := make([]byte, 256*1024)
	for _, act := range actions {
		if act.override != nil {
			if _, err := tmpFile.Write(act.override); err != nil {
				srcFile.Close()
				return err
			}
			continue
		}
		section := io.NewSectionReader(srcFile, oldDataOffset+act.oldOffset, act.oldSize)
		if _, err := io.CopyBuffer(tmpFile, section, copyBuf); err != nil {
			srcFile.Close()
			return fmt.Errorf("copying packed payload: %w", err)
		}
	}

	if err := tmpFile.Sync(); err != nil {
		srcFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		srcFile.Close()
		return err
	}
	// Close srcFile BEFORE rename on Windows so NTFS allows atomic replacement!
	if err := srcFile.Close(); err != nil {
		return err
	}

	_ = os.Chmod(tmpPath, srcInfo.Mode())
	if err := os.Rename(tmpPath, asarPath); err != nil {
		return fmt.Errorf("replacing %s (is leigod.exe still running?): %w", asarPath, err)
	}
	cleanupTmp = false
	return nil
}

// Patch injects pluginJS into dist/main/main.js inside asarPath while preserving the exact
// original dist/main/main.js at dist/main/main.orig.js (idempotent across re-patches).
func Patch(asarPath string, pluginJS string) error {
	currentMain, err := ReadFile(asarPath, MainEntryPath)
	if err != nil {
		return err
	}

	overrides := make(map[string][]byte, 2)
	var origBytes []byte
	// Only record main.orig.js if current main.js is NOT already patched.
	if !strings.Contains(string(currentMain), PluginMarker) {
		origBytes = currentMain
		overrides[OrigBackupEntryPath] = currentMain
		bakPath := asarPath + ".orig.bak"
		if srcBytes, rErr := os.ReadFile(asarPath); rErr == nil && len(srcBytes) < 128*1024*1024 {
			_ = os.WriteFile(bakPath, srcBytes, 0o644)
		}
	} else {
		savedOrig, origErr := ReadFile(asarPath, OrigBackupEntryPath)
		if origErr != nil {
			return fmt.Errorf("asar has marker but %s is missing: %w", OrigBackupEntryPath, origErr)
		}
		origBytes = savedOrig
	}

	overrides[MainEntryPath] = BuildPatchedMainJS(pluginJS, origBytes)
	return rewriteAsar(asarPath, overrides, nil)
}

// Restore reverts app.asar back to its byte-exact original backup (.orig.bak) first so
// Leigod's verify_app_asar=1 MD5 / ElectronAsarIntegrity header hash remains 100% intact.
func Restore(asarPath string) error {
	bakPath := asarPath + ".orig.bak"
	if bakData, bErr := os.ReadFile(bakPath); bErr == nil && len(bakData) > 16 {
		tmpPath := asarPath + ".restore.tmp"
		if wErr := os.WriteFile(tmpPath, bakData, 0o644); wErr == nil {
			if rErr := os.Rename(tmpPath, asarPath); rErr == nil {
				return nil
			}
			_ = os.Remove(tmpPath)
		}
		return os.WriteFile(asarPath, bakData, 0o644)
	}

	origBytes, err := ReadFile(asarPath, OrigBackupEntryPath)
	if err != nil {
		patched, _, sErr := InspectStatus(asarPath)
		if sErr == nil && !patched {
			return nil // Already unpatched!
		}
		return fmt.Errorf("%w: %v", ErrBackupNotFound, err)
	}
	overrides := map[string][]byte{
		MainEntryPath: origBytes,
	}
	deletions := map[string]bool{
		OrigBackupEntryPath: true,
	}
	return rewriteAsar(asarPath, overrides, deletions)
}
