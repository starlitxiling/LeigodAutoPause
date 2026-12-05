package payload

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"leigod-autopause/internal/asar"
)

func TestPluginJSElectronLifecycleSimulation(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed, skipping Electron JS simulation")
	}

	homeDir := t.TempDir()
	simDir := t.TempDir()

	// Create main.orig.js and patched main.js using the exact production BuildPatchedMainJS output!
	origJS := `global.__MAIN_ORIG_LOADED__ = true;`
	if err := os.WriteFile(filepath.Join(simDir, "main.orig.js"), []byte(origJS), 0o644); err != nil {
		t.Fatal(err)
	}
	patchedBytes := asar.BuildPatchedMainJS(PluginJS)
	if err := os.WriteFile(filepath.Join(simDir, "main.js"), patchedBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	harness := `
const Module = require("module");
const vm = require("vm");
const assert = require("assert");
const path = require("path");
const fs = require("fs");

const events = {};
const ipcHandlers = {};
const executedRendererScripts = [];
const simplifyCalls = [];
let exitedWithCode = null;
let windowHidden = false;

const mockWin = {
  _winEvents: {},
  isDestroyed: () => false,
  hide: () => { windowHidden = true; },
  on: function(ev, cb) { this._winEvents[ev] = cb; },
  webContents: {
    _wcEvents: {},
    on: function(ev, cb) { this._wcEvents[ev] = cb; },
    getURL: () => "file:///C:/LeiGod_Acc/resources/renderer.asar/index.html",
    executeJavaScript: async (code) => {
      // Validate syntax of EVERY dynamically generated renderer JS snippet!
      new vm.Script(code, { filename: "renderer_eval.js" });
      executedRendererScripts.push(code);
      if (code.includes('invoke("stop-acc"')) {
        simplifyCalls.push("stop-acc");
        return { code: 200 };
      }
      if (code.includes('invoke("pause-user-time")')) {
        simplifyCalls.push("pause-user-time");
        return { code: 0 };
      }
      if (code.includes('get-login-info')) {
        return [{ account_token: "TEST_DUMMY_" + "A".repeat(20) }];
      }
      return null;
    }
  }
};

const mockElectron = {
  app: {
    getPath: () => process.env.LEIGOD_AUTOPAUSE_HOME,
    on: (ev, cb) => { (events[ev] = events[ev] || []).push(cb); },
    exit: (code) => { exitedWithCode = code; },
    quit: () => { exitedWithCode = 0; }
  },
  ipcMain: {
    handle: (ch, fn) => { ipcHandlers[ch] = fn; }
  },
  Notification: class { show() {} }
};

const EventEmitter = require("events");
const httpsRequests = [];
const mockHttps = {
  request: (opts, cb) => {
    httpsRequests.push(opts.hostname + opts.path);
    const req = new EventEmitter();
    req.write = () => {};
    req.destroy = () => {};
    req.end = () => {
      const res = new EventEmitter();
      res.statusCode = 200;
      cb(res);
      process.nextTick(() => {
        res.emit("data", Buffer.from(JSON.stringify({ code: 0, msg: "ok" })));
        res.emit("end");
      });
    };
    return req;
  }
};

const origLoad = Module._load;
Module._load = function(req, parent, isMain) {
  if (req === "electron") return mockElectron;
  if (req === "https") return mockHttps;
  return origLoad.apply(this, arguments);
};

// 1. Load patched main.js (which installs hooks BEFORE main.orig.js runs)
require(path.join(process.env.SIM_DIR, "main.js"));
assert.strictEqual(global.__MAIN_ORIG_LOADED__, true, "main.orig.js must be loaded");

// 2. Simulate main.jsc registering its IPC handlers through hooked ipcMain.handle:
mockElectron.ipcMain.handle("leigod-simplify-login", async () => ({
  result: { account_token: "TEST_LOGIN_" + "B".repeat(20) }
}));
mockElectron.ipcMain.handle("leigod-simplify-get-login-info", async () => ({
  result: { account_token: "TEST_IPC_" + "C".repeat(22) }
}));
mockElectron.ipcMain.handle("leigod-simplify-hide-window-to-tray", async () => ({ hidden: true }));
mockElectron.ipcMain.handle("leigod-simplify-open-external", async (_e, url) => ({ opened: url }));

(async () => {
  // 3. Simulate BrowserWindow creation & renderer load
  for (const cb of (events["browser-window-created"] || [])) {
    cb({}, mockWin);
  }
  await mockWin.webContents._wcEvents["did-finish-load"]();

  // Trigger IPC login-info so token is captured & persisted
  await ipcHandlers["leigod-simplify-get-login-info"]({});

  // 4. Test UI toggle command over leigod-autopause:// protocol
  const cmdUri = "leigod-autopause://" + encodeURIComponent(JSON.stringify({
    action: "update_settings",
    game_monitor_enabled: false,
    grace_period_seconds: 300
  }));
  const toggleRes = await ipcHandlers["leigod-simplify-open-external"]({}, cmdUri);
  assert.strictEqual(toggleRes.ok, true, "toggle settings via protocol must succeed");

  // 5. Simulate user clicking × button (which invokes hide-window-to-tray in Leigod default config!)
  await ipcHandlers["leigod-simplify-hide-window-to-tray"]({});

  // Wait briefly for async stop-acc -> pause-user-time -> rawAppExit(0)
  await new Promise((r) => setTimeout(r, 300));

  assert.strictEqual(windowHidden, true, "window must hide immediately on click ×");
  const stopIdx = simplifyCalls.indexOf("stop-acc");
  const pauseIdx = simplifyCalls.indexOf("pause-user-time");
  assert.ok(stopIdx >= 0, "stop-acc must be called");
  assert.ok(pauseIdx > stopIdx, "pause-user-time must be called AFTER stop-acc");
  assert.strictEqual(exitedWithCode, 0, "app must exit cleanly with code 0");

  console.log("SIMULATION_OK calls=" + simplifyCalls.join("->"));
  process.exit(0);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	harnessPath := filepath.Join(simDir, "harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("node", harnessPath)
	cmd.Env = append(os.Environ(),
		"LEIGOD_AUTOPAUSE_HOME="+homeDir,
		"SIM_DIR="+simDir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Electron JS simulation failed: %v\nOutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "SIMULATION_OK calls=stop-acc->pause-user-time") {
		t.Fatalf("unexpected simulation output: %s", string(out))
	}

	// Verify runtime_state.json and config.json written by plugin.js match Go's expected JSON schema!
	rtRaw, err := os.ReadFile(filepath.Join(homeDir, "runtime_state.json"))
	if err != nil {
		t.Fatalf("missing runtime_state.json: %v", err)
	}
	var rtMap map[string]any
	if err := json.Unmarshal(rtRaw, &rtMap); err != nil {
		t.Fatalf("invalid runtime_state.json: %v", err)
	}
	if rtMap["last_pause_reason"] != "window-x-button" {
		t.Fatalf("expected last_pause_reason=window-x-button, got %v", rtMap["last_pause_reason"])
	}
	if tok, _ := rtMap["account_token"].(string); !strings.HasPrefix(tok, "TEST_IPC_") && !strings.HasPrefix(tok, "TEST_DUMMY_") {
		t.Fatalf("expected persisted account_token, got %q", tok)
	}

	cfgRaw, err := os.ReadFile(filepath.Join(homeDir, "config.json"))
	if err != nil {
		t.Fatalf("missing config.json: %v", err)
	}
	var cfgMap map[string]any
	if err := json.Unmarshal(cfgRaw, &cfgMap); err != nil {
		t.Fatalf("invalid config.json: %v", err)
	}
	if cfgMap["game_monitor_enabled"] != false || int(cfgMap["grace_period_seconds"].(float64)) != 300 {
		t.Fatalf("unexpected saved config.json: %+v", cfgMap)
	}
}
