package asar

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// createMockAsar builds a valid Electron ASAR archive on disk with nested dirs, packed files, and an unpacked native addon.
func createMockAsar(t *testing.T, dir string, mainJS string) string {
	t.Helper()
	mainBytes := []byte(mainJS)
	jscBytes := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x01, 0x02, 0x03}
	pkgBytes := []byte(`{"name":"leigod-electron-app","main":"dist/main/main.js"}`)

	root := &headerNode{
		Files: map[string]*headerNode{
			"package.json": {
				Size:      int64(len(pkgBytes)),
				Offset:    "0",
				Integrity: computeIntegrity(pkgBytes),
			},
			"dist": {
				Files: map[string]*headerNode{
					"main": {
						Files: map[string]*headerNode{
							"main.js": {
								Size:      int64(len(mainBytes)),
								Offset:    "57",
								Integrity: computeIntegrity(mainBytes),
							},
							"main.jsc": {
								Size:      int64(len(jscBytes)),
								Offset:    "114",
								Integrity: computeIntegrity(jscBytes),
							},
						},
					},
				},
			},
			"native": {
				Files: map[string]*headerNode{
					"driver.node": {
						Size:     98765,
						Unpacked: true,
					},
				},
			},
		},
	}

	// Recalculate exact offsets deterministically:
	offPkg := 0
	offMain := offPkg + len(pkgBytes)
	offJsc := offMain + len(mainBytes)
	root.Files["package.json"].Offset = "0"
	root.Files["dist"].Files["main"].Files["main.js"].Offset = intToStr(offMain)
	root.Files["dist"].Files["main"].Files["main.jsc"].Offset = intToStr(offJsc)

	jsonBytes, err := json.Marshal(root)
	if err != nil {
		t.Fatalf("marshal mock header: %v", err)
	}
	jsonLen := uint32(len(jsonBytes))
	aligned := (jsonLen + 3) & ^uint32(3)
	jsonPickle := 4 + aligned
	headerSize := 4 + jsonPickle

	var buf bytes.Buffer
	var pre [16]byte
	binary.LittleEndian.PutUint32(pre[0:4], 4)
	binary.LittleEndian.PutUint32(pre[4:8], headerSize)
	binary.LittleEndian.PutUint32(pre[8:12], jsonPickle)
	binary.LittleEndian.PutUint32(pre[12:16], jsonLen)
	buf.Write(pre[:])
	buf.Write(jsonBytes)
	if pad := int(aligned - jsonLen); pad > 0 {
		buf.Write(make([]byte, pad))
	}
	buf.Write(pkgBytes)
	buf.Write(mainBytes)
	buf.Write(jscBytes)

	out := filepath.Join(dir, "app.asar")
	if err := os.WriteFile(out, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write mock asar: %v", err)
	}
	return out
}

func intToStr(v int) string {
	return jsonNumber(v)
}

func jsonNumber(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestPatchIdempotentAndRestore(t *testing.T) {
	tmp := t.TempDir()
	origMain := `"use strict";require("bytenode");require("./main.jsc");`
	asarPath := createMockAsar(t, tmp, origMain)
	origAsarBytes, err := os.ReadFile(asarPath)
	if err != nil {
		t.Fatalf("read initial mock asar: %v", err)
	}

	patched, hasOrig, err := InspectStatus(asarPath)
	if err != nil {
		t.Fatalf("InspectStatus initial: %v", err)
	}
	if patched || hasOrig {
		t.Fatalf("expected unpatched initially, got patched=%v hasOrig=%v", patched, hasOrig)
	}

	// Patch v1
	if err := Patch(asarPath, `console.log("hook v1");`); err != nil {
		t.Fatalf("Patch v1: %v", err)
	}
	patched, hasOrig, err = InspectStatus(asarPath)
	if err != nil || !patched || !hasOrig {
		t.Fatalf("after Patch v1: patched=%v hasOrig=%v err=%v", patched, hasOrig, err)
	}

	gotMain, err := ReadFile(asarPath, MainEntryPath)
	if err != nil {
		t.Fatalf("ReadFile patched main.js: %v", err)
	}
	if !strings.Contains(string(gotMain), "hook v1") || !strings.Contains(string(gotMain), origMain) {
		t.Fatalf("unexpected patched main.js: %s", string(gotMain))
	}

	gotOrig, err := ReadFile(asarPath, OrigBackupEntryPath)
	if err != nil {
		t.Fatalf("ReadFile main.orig.js: %v", err)
	}
	if string(gotOrig) != origMain {
		t.Fatalf("main.orig.js mismatch: got %q want %q", string(gotOrig), origMain)
	}

	// Verify main.jsc and package.json remain byte-identical!
	gotJsc, err := ReadFile(asarPath, "dist/main/main.jsc")
	if err != nil || !bytes.Equal(gotJsc, []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x01, 0x02, 0x03}) {
		t.Fatalf("main.jsc corrupted: %v %x", err, gotJsc)
	}
	gotPkg, err := ReadFile(asarPath, "package.json")
	if err != nil || !strings.Contains(string(gotPkg), "leigod-electron-app") {
		t.Fatalf("package.json corrupted: %v %s", err, string(gotPkg))
	}

	// Verify unpacked node is preserved without offset!
	f, _ := os.Open(asarPath)
	root, _, _ := parseAsarHeader(f)
	f.Close()
	unpackedNode, _, _, err := lookupNode(root, "native/driver.node")
	if err != nil || !unpackedNode.Unpacked || unpackedNode.Offset != "" || unpackedNode.Size != 98765 {
		t.Fatalf("unpacked node not preserved properly: %+v err=%v", unpackedNode, err)
	}

	// Patch v2 (re-patching an already patched archive should update main.js while keeping original main.orig.js!)
	if err := Patch(asarPath, `console.log("hook v2");`); err != nil {
		t.Fatalf("Patch v2: %v", err)
	}
	gotMain2, _ := ReadFile(asarPath, MainEntryPath)
	if !strings.Contains(string(gotMain2), "hook v2") || strings.Contains(string(gotMain2), "hook v1") {
		t.Fatalf("Patch v2 did not update payload cleanly: %s", string(gotMain2))
	}
	gotOrig2, _ := ReadFile(asarPath, OrigBackupEntryPath)
	if string(gotOrig2) != origMain {
		t.Fatalf("Patch v2 overwrote main.orig.js! got %q", string(gotOrig2))
	}

	// Restore back to exact unpatched state (byte-for-byte identical via .orig.bak!)
	if err := Restore(asarPath); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoredAsarBytes, err := os.ReadFile(asarPath)
	if err != nil || !bytes.Equal(restoredAsarBytes, origAsarBytes) {
		t.Fatalf("expected byte-for-byte identical app.asar after Restore (got %d bytes, want %d bytes)", len(restoredAsarBytes), len(origAsarBytes))
	}
	patched, hasOrig, err = InspectStatus(asarPath)
	if err != nil || patched || hasOrig {
		t.Fatalf("after Restore: patched=%v hasOrig=%v err=%v", patched, hasOrig, err)
	}
	restoredMain, err := ReadFile(asarPath, MainEntryPath)
	if err != nil || string(restoredMain) != origMain {
		t.Fatalf("restored main.js mismatch: got %q want %q err=%v", string(restoredMain), origMain, err)
	}
}
