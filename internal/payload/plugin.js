"use strict";

(() => {
  const PLUGIN_VERSION = "3.0.0";
  const PROTOCOL_PREFIX = "leigod-autopause://";
  const API_HOSTS = ["https://webapi.leigod.com", "https://webapi.nn.com"];
  const API_COMMON_QUERY = "?os_type=4&region_code=1&src_channel=guanwang&lang=zh_CN";
  const CODE_ALREADY_PAUSED = 400803;
  const MAX_LOG_BYTES = 1024 * 1024;
  const STARTUP_TRAY_GRACE_MS = 3000;

  const CommunityGameDB = {
    "1559": "VALORANT-Win64-Shipping.exe",
    "137": "vermintide2_dx12.exe,vermintide2.exe",
    "254": "EscapeFromTarkov.exe",
    "5226": "PioneerGame.exe",
    "7288": "Aion2.exe",
    "2661": "Discovery.exe,Discovery-d.exe,Discovery-e.exe",
    "6338": "F1_25.exe",
    "188": "Titanfall2.exe",
    "5406": "EpicSeven.exe",
    "3043": "StarRail.exe",
    "232": "HuntGame.exe",
    "6985": "NBA2K26.exe",
    "1693": "EternalReturn.exe",
    "6546": "BlueArchive.exe",
    "8538": "Nioh3.exe",
    "230": "hl2.exe,tf_win64.exe,tf.exe",
    "5345": "FlightSimulator2024.exe",
    "4684": "deadlock.exe",
    "8688": "John Carpenter's Toxic Commando.exe",
    "3219": "Photoshop.exe,Lightroom.exe",
    "6536": "PEAK.exe",
    "6129": "Marathon.exe",
    "3424": "forza_steamworks_release_final.exe",
    "192": "Adjust.exe,javaw.exe,usched.exe,java.exe",
    "2639": "Adjust.exe,javaw.exe,usched.exe,java.exe"
  };

  const DEFAULT_EXCLUDED_IDS = [109, 437, 1544, 274, 1921, 1342, 860, 2529];

  const { app, ipcMain, Notification } = require("electron");
  const { execFile } = require("child_process");
  const https = require("https");
  const path = require("path");
  const fs = require("fs");

  const rawAppExit = app.exit.bind(app);
  const rawAppQuit = app.quit.bind(app);

  const baseDataDir =
    process.env.LEIGOD_AUTOPAUSE_HOME ||
    path.join(
      process.env.LOCALAPPDATA || path.join(app.getPath("home"), "AppData", "Local"),
      "LeigodAutoPause"
    );
  const configFilePath = path.join(baseDataDir, "config.json");
  const runtimeStatePath = path.join(baseDataDir, "runtime_state.json");
  const logFilePath = path.join(baseDataDir, "plugin.log");

  let globalUserToken = "";
  let tokenSource = "";
  let mainWindow = null;
  let mainWindowLoadedAt = 0;
  let isClosingOrExiting = false;
  let cleanExitFinished = false;
  let currentGameId = 0;
  let currentGameName = "";
  let isCurrentlyAccelerating = false;

  function ensureBaseDir() {
    try {
      fs.mkdirSync(baseDataDir, { recursive: true });
    } catch (_) {}
  }

  function writeLog(msg) {
    try {
      ensureBaseDir();
      try {
        const st = fs.statSync(logFilePath);
        if (st.size > MAX_LOG_BYTES) {
          fs.renameSync(logFilePath, logFilePath + ".old");
        }
      } catch (_) {}
      const line = `[${new Date().toISOString()}] ${msg}\n`;
      fs.appendFileSync(logFilePath, line, "utf8");
    } catch (_) {}
  }

  function loadConfig() {
    const defaults = {
      leigod_dir: "",
      close_action: "exit_and_pause",
      game_monitor_enabled: true,
      grace_period_seconds: 600,
      auto_repatch_on_update: true,
      custom_game_processes: {},
      excluded_game_ids: DEFAULT_EXCLUDED_IDS.slice()
    };
    try {
      if (!fs.existsSync(configFilePath)) {
        return defaults;
      }
      const raw = fs.readFileSync(configFilePath, "utf8");
      const parsed = JSON.parse(raw);
      return {
        ...defaults,
        ...parsed,
        grace_period_seconds: Math.max(
          30,
          Math.min(3600, Number(parsed.grace_period_seconds) || 600)
        ),
        custom_game_processes:
          parsed.custom_game_processes && typeof parsed.custom_game_processes === "object"
            ? parsed.custom_game_processes
            : {},
        excluded_game_ids: Array.isArray(parsed.excluded_game_ids)
          ? parsed.excluded_game_ids
          : defaults.excluded_game_ids
      };
    } catch (err) {
      writeLog(`[Config] read fallback due to error: ${err.message}`);
      return defaults;
    }
  }

  function saveConfig(patch) {
    try {
      ensureBaseDir();
      const merged = { ...loadConfig(), ...patch };
      const tmp = configFilePath + ".tmp." + process.pid;
      fs.writeFileSync(tmp, JSON.stringify(merged, null, 2), "utf8");
      try {
        fs.renameSync(tmp, configFilePath);
      } catch (_) {
        fs.writeFileSync(configFilePath, JSON.stringify(merged, null, 2), "utf8");
        try { fs.unlinkSync(tmp); } catch (_e) {}
      }
      return merged;
    } catch (err) {
      writeLog(`[Config] save failed: ${err.message}`);
      return loadConfig();
    }
  }

  function persistRuntimeState(extra = {}) {
    try {
      ensureBaseDir();
      let prev = {};
      try {
        if (fs.existsSync(runtimeStatePath)) {
          prev = JSON.parse(fs.readFileSync(runtimeStatePath, "utf8")) || {};
        }
      } catch (_) {}
      const next = {
        ...prev,
        plugin_version: PLUGIN_VERSION,
        leigod_pid: process.pid,
        account_token: globalUserToken || prev.account_token || "",
        token_source: tokenSource || prev.token_source || "",
        is_accelerating: isCurrentlyAccelerating,
        current_game_id: currentGameId,
        current_game_name: currentGameName,
        watched_processes: MonitoringManager.targetProcesses.join(", "),
        monitor_state: MonitoringManager.currentStateCode,
        updated_at_unix: Math.floor(Date.now() / 1000),
        ...extra
      };
      const tmp = runtimeStatePath + ".tmp." + process.pid;
      fs.writeFileSync(tmp, JSON.stringify(next, null, 2), "utf8");
      try {
        fs.renameSync(tmp, runtimeStatePath);
      } catch (_) {
        fs.writeFileSync(runtimeStatePath, JSON.stringify(next, null, 2), "utf8");
        try { fs.unlinkSync(tmp); } catch (_e) {}
      }
    } catch (err) {
      writeLog(`[State] persist failed: ${err.message}`);
    }
  }

  function updateCapturedToken(candidate, source) {
    if (typeof candidate !== "string") return false;
    const trimmed = candidate.trim();
    if (trimmed.length < 16 || trimmed.length > 128) return false;
    if (trimmed === globalUserToken) return true;
    globalUserToken = trimmed;
    tokenSource = source;
    writeLog(`[Token] updated via ${source} (prefix=${trimmed.slice(0, 8)}...)`);
    persistRuntimeState({
      account_token: globalUserToken,
      token_source: source,
      token_updated_at: new Date().toISOString()
    });
    return true;
  }

  function extractTokenFromObject(obj, source, depth = 0) {
    if (!obj || typeof obj !== "object" || depth > 4) return false;
    for (const key of ["account_token", "user_token"]) {
      if (typeof obj[key] === "string" && updateCapturedToken(obj[key], source)) {
        return true;
      }
    }
    for (const subKey of ["result", "data", "login_info", "userInfo", "info"]) {
      if (obj[subKey] && typeof obj[subKey] === "object") {
        if (extractTokenFromObject(obj[subKey], source, depth + 1)) {
          return true;
        }
      }
    }
    return false;
  }

  // Load previously persisted token immediately so even 0-second shutdown works!
  try {
    if (fs.existsSync(runtimeStatePath)) {
      const prev = JSON.parse(fs.readFileSync(runtimeStatePath, "utf8"));
      if (prev && typeof prev.account_token === "string" && prev.account_token.length >= 16) {
        globalUserToken = prev.account_token;
        tokenSource = prev.token_source || "cached_state";
      }
    }
  } catch (_) {}

  function notifyUser(title, body, silent = true) {
    if (process.platform !== "win32") return;
    try {
      const n = new Notification({ title, body, silent });
      n.show();
    } catch (_) {}
  }

  function parseProcessNames(raw) {
    if (!raw || typeof raw !== "string") return [];
    return raw
      .split(",")
      .map((s) => s.trim().replace(/^["']|["']$/g, ""))
      .filter((s) => s.length > 0)
      .map((s) => (s.toLowerCase().endsWith(".exe") ? s : s + ".exe"));
  }

  function formatMMSS(ms) {
    const clamped = Math.max(0, Math.ceil(ms / 1000));
    const m = String(Math.floor(clamped / 60)).padStart(2, "0");
    const s = String(clamped % 60).padStart(2, "0");
    return `${m}:${s}`;
  }

  // Single-call CSV tasklist check (avoids spawning cmd.exe or N processes!)
  function checkAnyProcessRunning(processNames) {
    return new Promise((resolve) => {
      if (!Array.isArray(processNames) || processNames.length === 0) {
        resolve(false);
        return;
      }
      const wanted = new Set(processNames.map((n) => n.trim().toLowerCase()).filter(Boolean));
      if (wanted.size === 0) {
        resolve(false);
        return;
      }
      execFile(
        "tasklist",
        ["/FO", "CSV", "/NH"],
        { windowsHide: true, timeout: 4000, maxBuffer: 4 * 1024 * 1024 },
        (err, stdout) => {
          if (err || !stdout) {
            resolve(false);
            return;
          }
          const lines = stdout.split(/\r?\n/);
          for (const line of lines) {
            if (!line) continue;
            const firstQuoteEnd = line.indexOf('","');
            const rawName =
              firstQuoteEnd > 1
                ? line.slice(1, firstQuoteEnd).toLowerCase()
                : line.split(",")[0].replace(/"/g, "").trim().toLowerCase();
            if (wanted.has(rawName)) {
              resolve(true);
              return;
            }
          }
          resolve(false);
        }
      );
    });
  }

  function postHttpsJsonOnce(fullUrl, bodyObj, timeoutMs) {
    return new Promise((resolve) => {
      let settled = false;
      const done = (val) => {
        if (!settled) {
          settled = true;
          resolve(val);
        }
      };
      try {
        const u = new URL(fullUrl);
        const payload = Buffer.from(JSON.stringify(bodyObj), "utf8");
        const req = https.request(
          {
            protocol: u.protocol,
            hostname: u.hostname,
            port: u.port || 443,
            path: u.pathname + u.search,
            method: "POST",
            timeout: timeoutMs,
            headers: {
              "Content-Type": "application/json",
              "Content-Length": payload.length,
              Accept: "application/json, text/plain, */*",
              Origin: "https://www.leigod.com",
              Referer: "https://www.leigod.com/user/",
              "User-Agent":
                "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36"
            }
          },
          (res) => {
            const chunks = [];
            res.on("data", (c) => chunks.push(c));
            res.on("end", () => {
              const txt = Buffer.concat(chunks).toString("utf8");
              try {
                const parsed = JSON.parse(txt);
                done({ ok: true, status: res.statusCode, body: parsed });
              } catch (_) {
                done({ ok: false, status: res.statusCode, raw: txt.slice(0, 160) });
              }
            });
          }
        );
        req.on("timeout", () => {
          try { req.destroy(); } catch (_) {}
          done({ ok: false, error: "timeout" });
        });
        req.on("error", (err) => {
          done({ ok: false, error: err.message });
        });
        req.write(payload);
        req.end();
      } catch (err) {
        done({ ok: false, error: err.message });
      }
    });
  }

  async function pauseViaHttpsDirect(token, timeoutMs = 2200) {
    if (!token) return { ok: false, reason: "empty-token" };
    for (const host of API_HOSTS) {
      const url = `${host}/api/user/pause${API_COMMON_QUERY}`;
      const res = await postHttpsJsonOnce(
        url,
        { account_token: token, lang: "zh_CN", os_type: 4 },
        timeoutMs
      );
      if (res.ok && res.body && (res.body.code === 0 || res.body.code === CODE_ALREADY_PAUSED)) {
        writeLog(`[HTTPS Pause] success on ${host} (code=${res.body.code})`);
        return { ok: true, code: res.body.code, host };
      }
      writeLog(`[HTTPS Pause] fail on ${host}: ${JSON.stringify(res)}`);
    }
    return { ok: false, reason: "all-hosts-failed" };
  }

  function invokeRendererJS(jsExpr, timeoutMs = 2000) {
    return new Promise((resolve) => {
      if (!mainWindow || mainWindow.isDestroyed() || !mainWindow.webContents) {
        resolve({ ok: false, error: "no-window" });
        return;
      }
      let finished = false;
      const timer = setTimeout(() => {
        if (!finished) {
          finished = true;
          resolve({ ok: false, error: "timeout" });
        }
      }, timeoutMs);

      mainWindow.webContents
        .executeJavaScript(jsExpr)
        .then((val) => {
          if (!finished) {
            finished = true;
            clearTimeout(timer);
            resolve({ ok: true, data: val });
          }
        })
        .catch((err) => {
          if (!finished) {
            finished = true;
            clearTimeout(timer);
            resolve({ ok: false, error: err && err.message ? err.message : String(err) });
          }
        });
    });
  }

  async function probeRendererForToken(timeoutMs = 1500) {
    const probeScript = `(async () => {
      const candidates = [];
      try {
        if (window.leigodSimplify && typeof window.leigodSimplify.invoke === "function") {
          try {
            const loginInfo = await window.leigodSimplify.invoke("get-login-info");
            if (loginInfo) candidates.push(loginInfo);
          } catch (_) {}
          try {
            const cachedInfo = await window.leigodSimplify.invoke("get-cached-user-info");
            if (cachedInfo) candidates.push(cachedInfo);
          } catch (_) {}
        }
      } catch (_) {}
      try {
        for (let i = 0; i < localStorage.length; i++) {
          const k = localStorage.key(i);
          if (/token|user|login|account/i.test(k || "")) {
            const raw = localStorage.getItem(k);
            if (!raw) continue;
            if (raw.startsWith("{")) {
              try { candidates.push(JSON.parse(raw)); } catch (_) {}
            } else if (/^[A-Za-z0-9_-]{20,96}$/.test(raw.trim()) && /account_token/i.test(k)) {
              candidates.push({ account_token: raw.trim() });
            }
          }
        }
      } catch (_) {}
      return candidates;
    })()`;
    const res = await invokeRendererJS(probeScript, timeoutMs);
    if (res.ok && Array.isArray(res.data)) {
      for (const item of res.data) {
        if (extractTokenFromObject(item, "renderer_probe")) {
          return true;
        }
      }
    }
    return Boolean(globalUserToken);
  }

  // Unified stop-acc + pause-user-time helper (used by both Game Countdown and Exit/Close flows)
  async function executeStopAccAndPauseTime(reason, timeoutMs = 2400) {
    writeLog(`[StopAndPause] triggered (reason=${reason})`);
    await probeRendererForToken(Math.min(900, timeoutMs));

    // 1. Stop acceleration first so tunnel/driver cleanly disconnects
    const stopRes = await invokeRendererJS(
      `(async () => {
        if (!window.leigodSimplify) return null;
        return await window.leigodSimplify.invoke("stop-acc", { reason: "other" });
      })()`,
      timeoutMs
    );
    writeLog(`[StopAndPause] stop-acc result: ${JSON.stringify(stopRes)}`);
    isCurrentlyAccelerating = false;

    // 2. Pause user billing time via BOTH IPC and direct HTTPS cloud API
    const ipcPausePromise = invokeRendererJS(
      `(async () => {
        if (!window.leigodSimplify) return null;
        return await window.leigodSimplify.invoke("pause-user-time");
      })()`,
      timeoutMs
    );
    const httpsPausePromise = globalUserToken
      ? pauseViaHttpsDirect(globalUserToken, timeoutMs)
      : Promise.resolve({ ok: false, reason: "no-token" });

    const [ipcRes, apiRes] = await Promise.all([ipcPausePromise, httpsPausePromise]);
    writeLog(`[StopAndPause] pause-user-time IPC=${JSON.stringify(ipcRes)} HTTPS=${JSON.stringify(apiRes)}`);

    const nowSec = Math.floor(Date.now() / 1000);
    persistRuntimeState({
      is_accelerating: false,
      monitor_state: "idle",
      last_pause_at: new Date().toISOString(),
      last_pause_reason: reason,
      last_pause_unix: nowSec
    });
  }

  async function performGracefulCloseAndExit(reason) {
    if (isClosingOrExiting) return;
    isClosingOrExiting = true;
    writeLog(`[ExitFlow] starting graceful stop+pause+exit (reason=${reason})`);
    MonitoringManager.stop(true);

    if (mainWindow && !mainWindow.isDestroyed()) {
      try { mainWindow.hide(); } catch (_) {}
    }

    const hardDeadline = setTimeout(() => {
      writeLog("[ExitFlow] hard deadline reached, exiting now");
      cleanExitFinished = true;
      rawAppExit(0);
    }, 4800);

    try {
      await executeStopAccAndPauseTime(reason, 2200);
    } catch (err) {
      writeLog(`[ExitFlow] error: ${err && err.message ? err.message : err}`);
    } finally {
      clearTimeout(hardDeadline);
      cleanExitFinished = true;
      writeLog("[ExitFlow] completed, exiting process 0");
      rawAppExit(0);
    }
  }

  // ========== Game Process Monitor State Machine ==========
  const UI_BADGES = {
    IDLE: { color: "#b8b5ad", bg: "rgba(255,255,255,0.10)", text: "⚙️ 自动监控", code: "idle" },
    ACTIVE: { color: "#4ade80", bg: "rgba(74, 222, 128, 0.16)", text: "🟢 监控中", code: "active" },
    COUNTING: { color: "#fbbf24", bg: "rgba(251, 191, 36, 0.20)", text: "⏳ 倒计时", code: "counting" },
    MISSING: { color: "#60a5fa", bg: "rgba(96, 165, 250, 0.18)", text: "🔗 绑定进程", code: "missing" },
    DISABLED: { color: "#9ca3af", bg: "rgba(255,255,255,0.07)", text: "⏸️ 退出即停", code: "disabled" }
  };

  const MonitoringManager = {
    targetProcesses: [],
    currentStateCode: "idle",
    activeTimer: null,
    gracePollTimer: null,
    countdownUiTimer: null,
    debounceTimer: null,
    generation: 0,

    refreshBadgeForIdle() {
      const cfg = loadConfig();
      const mode = cfg.game_monitor_enabled ? "IDLE" : "DISABLED";
      this.currentStateCode = UI_BADGES[mode].code;
      updateTopbarPill(mode);
      persistRuntimeState();
    },

    async start(processList) {
      const cfg = loadConfig();
      if (!cfg.game_monitor_enabled) {
        writeLog("[Monitor] game_monitor_enabled=false, skipping process countdown (exit/shutdown pause still active).");
        this.stop(true);
        return;
      }
      if (this.debounceTimer) return;
      this.debounceTimer = setTimeout(() => {
        this.debounceTimer = null;
      }, 1500);

      this.stop(false);
      if (!Array.isArray(processList) || processList.length === 0) {
        this.currentStateCode = "missing";
        updateTopbarPill("MISSING");
        persistRuntimeState();
        return;
      }

      this.targetProcesses = processList.slice();
      writeLog(`[Monitor] watching processes: ${this.targetProcesses.join(", ")}`);
      const running = await checkAnyProcessRunning(this.targetProcesses);
      if (running) {
        this.enterActive();
      } else {
        this.enterGraceCountdown();
      }
    },

    stop(resetToIdle = true) {
      if (this.activeTimer) clearInterval(this.activeTimer);
      if (this.gracePollTimer) clearInterval(this.gracePollTimer);
      if (this.countdownUiTimer) clearInterval(this.countdownUiTimer);
      this.activeTimer = null;
      this.gracePollTimer = null;
      this.countdownUiTimer = null;

      if (resetToIdle) {
        this.generation++;
        this.targetProcesses = [];
        if (this.debounceTimer) {
          clearTimeout(this.debounceTimer);
          this.debounceTimer = null;
        }
        const cfg = loadConfig();
        const mode = cfg.game_monitor_enabled ? "IDLE" : "DISABLED";
        this.currentStateCode = UI_BADGES[mode].code;
        updateTopbarPill(mode);
        persistRuntimeState();
      }
    },

    enterActive() {
      this.currentStateCode = "active";
      updateTopbarPill("ACTIVE");
      persistRuntimeState();
      this.activeTimer = setInterval(async () => {
        if (!loadConfig().game_monitor_enabled) {
          this.stop(true);
          return;
        }
        const running = await checkAnyProcessRunning(this.targetProcesses);
        if (!running) {
          writeLog("[Monitor] target game exited, entering grace countdown");
          this.stop(false);
          this.enterGraceCountdown();
        }
      }, 8000);
    },

    enterGraceCountdown() {
      const cfg = loadConfig();
      const graceMs = (Number(cfg.grace_period_seconds) || 600) * 1000;
      const endAt = Date.now() + graceMs;
      let lastText = "";
      this.currentStateCode = "counting";
      notifyUser(
        "已进入自动暂停倒计时",
        `未检测到游戏运行，${Math.round(graceMs / 60000)} 分钟后将自动停止加速并暂停时长`,
        true
      );
      updateTopbarPill("COUNTING", `⏳ ${formatMMSS(graceMs)}`);
      persistRuntimeState();

      this.countdownUiTimer = setInterval(async () => {
        if (!loadConfig().game_monitor_enabled) {
          this.stop(true);
          return;
        }
        const remain = endAt - Date.now();
        if (remain <= 0) {
          this.stop(false);
          const stillRunning = await checkAnyProcessRunning(this.targetProcesses);
          if (stillRunning) {
            this.enterActive();
            return;
          }
          this.stop(true);
          notifyUser("自动暂停已触发", "倒计时结束仍未检测到游戏，正在停止加速并暂停时长", false);
          await executeStopAccAndPauseTime("game-exit-countdown", 3000);
          return;
        }
        const nextText = formatMMSS(remain);
        if (nextText !== lastText) {
          lastText = nextText;
          updateTopbarPill("COUNTING", `⏳ ${nextText}`);
        }
      }, 250);

      this.gracePollTimer = setInterval(async () => {
        const running = await checkAnyProcessRunning(this.targetProcesses);
        if (running) {
          writeLog("[Monitor] game started during grace period -> active");
          this.stop(false);
          this.enterActive();
        }
      }, 4000);
    }
  };

  async function resolveGameInfo(gameId) {
    // Dynamic IndexedDB scan (compatible with any leigod_database_* version!) + get-game-info IPC
    const dbQuery = `(async () => {
      try {
        if (!window.indexedDB || !indexedDB.databases) return null;
        const dbs = await indexedDB.databases();
        for (const info of dbs) {
          if (!info.name || !/^leigod_database_/i.test(info.name)) continue;
          const db = await new Promise((res, rej) => {
            const r = indexedDB.open(info.name);
            r.onsuccess = () => res(r.result);
            r.onerror = () => rej(r.error);
          });
          try {
            if (!db.objectStoreNames.contains("game_list")) continue;
            const item = await new Promise((res) => {
              const tx = db.transaction("game_list", "readonly");
              const store = tx.objectStore("game_list");
              const q = store.indexNames.contains("id")
                ? store.index("id").get(${Number(gameId)})
                : store.get(${Number(gameId)});
              q.onsuccess = () => res(q.result || null);
              q.onerror = () => res(null);
            });
            if (item) return item;
          } finally {
            try { db.close(); } catch (_) {}
          }
        }
      } catch (_) {}
      return null;
    })()`;

    const apiQuery = `(async () => {
      try {
        return await window.leigodSimplify.invoke("get-game-info", { game_id: ${Number(gameId)} });
      } catch (_) {
        return null;
      }
    })()`;

    const [dbRes, apiRes] = await Promise.all([
      invokeRendererJS(dbQuery, 2500),
      invokeRendererJS(apiQuery, 2500)
    ]);

    const dbInfo = dbRes.ok ? dbRes.data : null;
    const apiList = apiRes.ok && Array.isArray(apiRes.data) ? apiRes.data : [];
    const apiMatch = apiList.find((it) => it && typeof it.game_process === "string" && it.game_process.trim() !== "");

    if (apiMatch) {
      return {
        ...apiMatch,
        is_free: dbInfo && dbInfo.is_free ? dbInfo.is_free : apiMatch.is_free,
        title: (dbInfo && (dbInfo.title || dbInfo.name)) || apiMatch.title || ""
      };
    }
    return dbInfo;
  }

  async function onAccelerationStarted(gameInfoArg) {
    if (!gameInfoArg || !gameInfoArg.game_id) return;
    currentGameId = Number(gameInfoArg.game_id) || 0;
    currentGameName = String(gameInfoArg.title || gameInfoArg.game_name || "");
    isCurrentlyAccelerating = true;

    const cfg = loadConfig();
    if (!cfg.game_monitor_enabled) {
      MonitoringManager.refreshBadgeForIdle();
      return;
    }

    const idKey = String(currentGameId);
    // Priority 1: User's local custom binding
    if (cfg.custom_game_processes && cfg.custom_game_processes[idKey]) {
      const list = parseProcessNames(cfg.custom_game_processes[idKey]);
      if (list.length > 0) {
        await MonitoringManager.start(list);
        return;
      }
    }

    // Priority 2: Built-in verified CommunityGameDB
    if (CommunityGameDB[idKey]) {
      await MonitoringManager.start(parseProcessNames(CommunityGameDB[idKey]));
      return;
    }

    // Priority 3: Leigod API + Dynamic IndexedDB
    const resolved = await resolveGameInfo(currentGameId);
    if (resolved && resolved.title && !currentGameName) {
      currentGameName = String(resolved.title);
    }
    if (!resolved) {
      MonitoringManager.stop(false);
      MonitoringManager.currentStateCode = "missing";
      updateTopbarPill("MISSING");
      persistRuntimeState();
      return;
    }

    if (cfg.excluded_game_ids.includes(currentGameId) || String(resolved.is_free) === "1") {
      writeLog(`[Monitor] skipped platform/free game id=${currentGameId}`);
      MonitoringManager.stop(true);
      return;
    }

    const parsed = parseProcessNames(resolved.game_process || "");
    if (parsed.length === 0) {
      MonitoringManager.stop(false);
      MonitoringManager.currentStateCode = "missing";
      updateTopbarPill("MISSING");
      persistRuntimeState();
      return;
    }
    await MonitoringManager.start(parsed);
  }

  // ========== Renderer UI Indicator & Interactive Control Popover ==========
  function updateTopbarPill(badgeKey, overrideText = null) {
    const badge = UI_BADGES[badgeKey] || UI_BADGES.IDLE;
    const text = overrideText || badge.text;
    const watchedStr = MonitoringManager.targetProcesses.join(", ");
    const js = `(() => {
      const pill = document.getElementById("leigod-autopause-pill");
      const label = document.getElementById("leigod-autopause-label");
      if (!pill || !label) return;
      pill.style.color = ${JSON.stringify(badge.color)};
      pill.style.background = ${JSON.stringify(badge.bg)};
      pill.dataset.state = ${JSON.stringify(badge.code)};
      pill.dataset.watched = ${JSON.stringify(watchedStr)};
      pill.dataset.gameId = ${JSON.stringify(String(currentGameId || ""))};
      pill.dataset.gameName = ${JSON.stringify(currentGameName || "")};
      label.textContent = ${JSON.stringify(text)};
      pill.title = ${JSON.stringify(
        watchedStr
          ? `监控进程: ${watchedStr}（点击打开自动暂停设置）`
          : "点击打开雷神自动暂停设置（关闭窗口/关机自动停加速+暂停时长已守护）"
      )};
    })()`;
    invokeRendererJS(js, 1000);
  }

  function buildRendererUiScript() {
    const initialCfg = loadConfig();
    const initBadge = initialCfg.game_monitor_enabled ? UI_BADGES.IDLE : UI_BADGES.DISABLED;
    return `(() => {
      if (window.__LEIGOD_AUTOPAUSE_UI_MOUNTED__) return;
      window.__LEIGOD_AUTOPAUSE_UI_MOUNTED__ = true;

      const sendPluginCmd = (payload) => {
        const uri = ${JSON.stringify(PROTOCOL_PREFIX)} + encodeURIComponent(JSON.stringify(payload));
        return window.leigodSimplify.invoke("open-external", uri);
      };

      const mountPill = () => {
        if (document.getElementById("leigod-autopause-pill")) return true;
        const navControl = document.querySelector(".nav-control") || document.querySelector("header");
        if (!navControl) return false;

        const pill = document.createElement("div");
        pill.id = "leigod-autopause-pill";
        pill.dataset.state = ${JSON.stringify(initBadge.code)};
        pill.style.cssText = [
          "height:26px",
          "min-width:96px",
          "padding:0 11px",
          "margin-right:10px",
          "border-radius:9999px",
          "display:inline-flex",
          "align-items:center",
          "justify-content:center",
          "cursor:pointer",
          "font-size:12px",
          "font-family:'Microsoft YaHei',system-ui,sans-serif",
          "font-variant-numeric:tabular-nums",
          "user-select:none",
          "-webkit-app-region:no-drag",
          "transition:opacity 150ms ease, transform 150ms ease",
          "border:1px solid rgba(255,255,255,0.10)",
          "color:" + ${JSON.stringify(initBadge.color)},
          "background:" + ${JSON.stringify(initBadge.bg)}
        ].join(";");

        const label = document.createElement("span");
        label.id = "leigod-autopause-label";
        label.textContent = ${JSON.stringify(initBadge.text)};
        pill.appendChild(label);

        pill.addEventListener("mouseenter", () => { pill.style.opacity = "0.88"; });
        pill.addEventListener("mouseleave", () => { pill.style.opacity = "1"; });
        pill.addEventListener("click", async (ev) => {
          ev.stopPropagation();
          openControlModal();
        });

        const anchor = document.querySelector(".recharge-enrty");
        if (anchor && anchor.parentNode === navControl) {
          navControl.insertBefore(pill, anchor);
        } else {
          navControl.insertBefore(pill, navControl.firstChild);
        }
        return true;
      };

      const openControlModal = async () => {
        const existing = document.getElementById("leigod-autopause-modal");
        if (existing) { existing.remove(); return; }

        let snap = {
          game_monitor_enabled: true,
          grace_period_seconds: 600,
          close_action: "exit_and_pause",
          current_game_id: 0,
          current_game_name: "",
          watched_processes: "",
          state: "idle",
          has_token: false
        };
        try {
          const res = await sendPluginCmd({ action: "get_status" });
          if (res && res.ok) snap = { ...snap, ...res };
        } catch (_) {}

        const overlay = document.createElement("div");
        overlay.id = "leigod-autopause-modal";
        overlay.style.cssText = [
          "position:fixed",
          "inset:0",
          "background:rgba(15,15,18,0.52)",
          "z-index:999999",
          "display:flex",
          "align-items:center",
          "justify-content:center",
          "-webkit-app-region:no-drag",
          "font-family:'Microsoft YaHei',system-ui,sans-serif"
        ].join(";");

        const card = document.createElement("div");
        card.style.cssText = [
          "width:380px",
          "background:#FAF9F6",
          "color:#1E1D1B",
          "border-radius:12px",
          "padding:20px 22px",
          "box-shadow:0 12px 32px rgba(0,0,0,0.22)",
          "border:1px solid rgba(24,24,27,0.08)",
          "text-align:left"
        ].join(";");

        const graceMin = Math.round((Number(snap.grace_period_seconds) || 600) / 60);
        const gameLabel = snap.current_game_id
          ? (snap.current_game_name ? snap.current_game_name + " (#" + snap.current_game_id + ")" : "游戏 ID #" + snap.current_game_id)
          : "当前未在加速特定游戏";

        card.innerHTML = \`
          <div style="display:flex;align-items:center;justify-content:space-between;margin-bottom:14px;">
            <div>
              <div style="font-size:15px;font-weight:600;color:#1E1D1B;">自动停止加速与暂停时长</div>
              <div style="font-size:12px;color:#6B6862;margin-top:2px;">点 × 关闭雷神 / 电脑关机均自动停加速并暂停时长</div>
            </div>
            <span style="display:inline-flex;align-items:center;gap:5px;font-size:11px;color:#15803d;background:rgba(21,128,61,0.10);padding:3px 8px;border-radius:9999px;">
              <span style="width:6px;height:6px;border-radius:50%;background:#16a34a;"></span>守护已激活
            </span>
          </div>

          <div style="background:#FFFFFF;border:1px solid rgba(24,24,27,0.08);border-radius:10px;padding:12px 14px;margin-bottom:12px;">
            <div style="display:flex;align-items:center;justify-content:space-between;gap:12px;">
              <div>
                <div style="font-size:13px;font-weight:600;color:#1E1D1B;">游戏退出倒计时自动暂停</div>
                <div style="font-size:12px;color:#6B6862;margin-top:2px;">关闭游戏达到等待时间后自动停止加速并暂停</div>
              </div>
              <input id="lgap-toggle-monitor" type="checkbox" \${snap.game_monitor_enabled ? "checked" : ""} style="width:18px;height:18px;cursor:pointer;accent-color:#1E1D1B;" />
            </div>

            <div style="margin-top:12px;padding-top:10px;border-top:1px solid rgba(24,24,27,0.06);display:flex;align-items:center;justify-content:space-between;">
              <span style="font-size:12px;color:#6B6862;">退出等待宽限期</span>
              <select id="lgap-grace-select" style="background:#FAF9F6;color:#1E1D1B;border:1px solid rgba(24,24,27,0.14);border-radius:8px;padding:4px 8px;font-size:12px;font-variant-numeric:tabular-nums;cursor:pointer;">
                <option value="180" \${graceMin === 3 ? "selected" : ""}>3 分钟</option>
                <option value="300" \${graceMin === 5 ? "selected" : ""}>5 分钟</option>
                <option value="600" \${graceMin === 10 ? "selected" : ""}>10 分钟（默认）</option>
                <option value="900" \${graceMin === 15 ? "selected" : ""}>15 分钟</option>
              </select>
            </div>
          </div>

          <div style="background:#FFFFFF;border:1px solid rgba(24,24,27,0.08);border-radius:10px;padding:12px 14px;margin-bottom:14px;">
            <div style="font-size:12px;color:#6B6862;margin-bottom:6px;">\${gameLabel}</div>
            <div style="display:flex;gap:8px;">
              <input id="lgap-proc-input" type="text" placeholder="手动绑定进程名，如 cs2.exe（逗号分隔）" value="\${(snap.watched_processes || "").replace(/"/g, "&quot;")}" style="flex:1;background:#FAF9F6;color:#1E1D1B;border:1px solid rgba(24,24,27,0.14);border-radius:8px;padding:6px 10px;font-size:12px;" />
              <button id="lgap-save-proc" \${snap.current_game_id ? "" : "disabled"} style="background:#FFFFFF;color:#1E1D1B;border:1px solid rgba(24,24,27,0.16);border-radius:8px;padding:6px 12px;font-size:12px;cursor:\${snap.current_game_id ? "pointer" : "not-allowed"};opacity:\${snap.current_game_id ? "1" : "0.5"};">绑定进程</button>
            </div>
          </div>

          <div style="display:flex;justify-content:space-between;align-items:center;gap:8px;">
            <div style="display:flex;gap:8px;">
              \${snap.state === "counting" ? '<button id="lgap-cancel-cd" style="background:#FFFFFF;color:#1E1D1B;border:1px solid rgba(24,24,27,0.14);border-radius:8px;padding:7px 12px;font-size:12px;cursor:pointer;">取消本次倒计时</button>' : ""}
              <button id="lgap-pause-now" style="background:#FFFFFF;color:#b45309;border:1px solid rgba(180,83,9,0.28);border-radius:8px;padding:7px 12px;font-size:12px;cursor:pointer;">立即停加速并暂停</button>
            </div>
            <button id="lgap-save-close" style="background:#1E1D1B;color:#FAF9F6;border:none;border-radius:8px;padding:7px 16px;font-size:12px;font-weight:500;cursor:pointer;">保存设置</button>
          </div>
        \`;

        overlay.appendChild(card);
        overlay.addEventListener("click", (e) => {
          if (e.target === overlay) overlay.remove();
        });
        document.body.appendChild(overlay);

        const saveBtn = document.getElementById("lgap-save-close");
        saveBtn.onclick = async () => {
          const enabled = document.getElementById("lgap-toggle-monitor").checked;
          const graceSec = Number(document.getElementById("lgap-grace-select").value) || 600;
          await sendPluginCmd({
            action: "update_settings",
            game_monitor_enabled: enabled,
            grace_period_seconds: graceSec
          });
          overlay.remove();
        };

        const bindBtn = document.getElementById("lgap-save-proc");
        if (bindBtn && snap.current_game_id) {
          bindBtn.onclick = async () => {
            const rawProc = document.getElementById("lgap-proc-input").value.trim();
            await sendPluginCmd({
              action: "bind_game_process",
              game_id: snap.current_game_id,
              processes: rawProc
            });
            overlay.remove();
          };
        }

        const cancelBtn = document.getElementById("lgap-cancel-cd");
        if (cancelBtn) {
          cancelBtn.onclick = async () => {
            await sendPluginCmd({ action: "cancel_countdown" });
            overlay.remove();
          };
        }

        const pauseNowBtn = document.getElementById("lgap-pause-now");
        if (pauseNowBtn) {
          pauseNowBtn.onclick = async () => {
            pauseNowBtn.disabled = true;
            pauseNowBtn.textContent = "正在停止并暂停...";
            await sendPluginCmd({ action: "stop_and_pause_now" });
            overlay.remove();
          };
        }
      };

      const pollTimer = setInterval(() => {
        if (mountPill()) clearInterval(pollTimer);
      }, 400);
    })()`;
  }

  async function handlePluginCommand(rawUri) {
    let payload = {};
    try {
      payload = JSON.parse(decodeURIComponent(rawUri.slice(PROTOCOL_PREFIX.length)));
    } catch (err) {
      return { ok: false, error: err.message };
    }

    switch (payload.action) {
      case "get_status": {
        const cfg = loadConfig();
        return {
          ok: true,
          game_monitor_enabled: cfg.game_monitor_enabled,
          grace_period_seconds: cfg.grace_period_seconds,
          close_action: cfg.close_action,
          current_game_id: currentGameId,
          current_game_name: currentGameName,
          watched_processes: MonitoringManager.targetProcesses.join(", "),
          state: MonitoringManager.currentStateCode,
          has_token: Boolean(globalUserToken)
        };
      }
      case "update_settings": {
        const updated = saveConfig({
          game_monitor_enabled: Boolean(payload.game_monitor_enabled),
          grace_period_seconds: Number(payload.grace_period_seconds) || 600
        });
        if (!updated.game_monitor_enabled) {
          MonitoringManager.stop(true);
        } else if (isCurrentlyAccelerating && currentGameId) {
          await onAccelerationStarted({ game_id: currentGameId, title: currentGameName });
        } else {
          MonitoringManager.refreshBadgeForIdle();
        }
        return { ok: true };
      }
      case "bind_game_process": {
        const gid = String(payload.game_id || currentGameId || "").trim();
        if (!gid) return { ok: false, error: "no-game-id" };
        const cfg = loadConfig();
        const nextMap = { ...(cfg.custom_game_processes || {}) };
        const cleaned = parseProcessNames(String(payload.processes || "")).join(",");
        if (cleaned) {
          nextMap[gid] = cleaned;
        } else {
          delete nextMap[gid];
        }
        saveConfig({ custom_game_processes: nextMap });
        if (isCurrentlyAccelerating && String(currentGameId) === gid) {
          await onAccelerationStarted({ game_id: currentGameId, title: currentGameName });
        }
        return { ok: true };
      }
      case "cancel_countdown": {
        MonitoringManager.stop(true);
        return { ok: true };
      }
      case "stop_and_pause_now": {
        MonitoringManager.stop(true);
        await executeStopAccAndPauseTime("manual-ui-button", 3000);
        return { ok: true };
      }
      default:
        return { ok: false, error: "unknown-action" };
    }
  }

  // ========== IPC & Window Lifecycle Interception ==========
  function installIpcHooks() {
    const origHandle = ipcMain.handle.bind(ipcMain);
    ipcMain.handle = (channel, listener) => {
      switch (channel) {
        case "leigod-simplify-login":
        case "leigod-simplify-get-login-info":
        case "leigod-simplify-get-cached-user-info":
          return origHandle(channel, async (event, ...args) => {
            const res = await listener(event, ...args);
            try { extractTokenFromObject(res, channel); } catch (_) {}
            return res;
          });

        case "leigod-simplify-logout":
          return origHandle(channel, async (event, ...args) => {
            globalUserToken = "";
            tokenSource = "logged_out";
            MonitoringManager.stop(true);
            persistRuntimeState({ account_token: "" });
            return listener(event, ...args);
          });

        case "leigod-simplify-http-request":
          return origHandle(channel, async (event, ...args) => {
            try { extractTokenFromObject(args[0], "http-req-arg"); } catch (_) {}
            const res = await listener(event, ...args);
            try { extractTokenFromObject(res, "http-req-res"); } catch (_) {}
            return res;
          });

        case "leigod-simplify-start-acc":
          return origHandle(channel, async (event, ...args) => {
            const gameArg = args[0];
            const genBefore = MonitoringManager.generation;
            const res = await listener(event, ...args);
            try {
              if (res && res.error && res.error.message && res.error.message.code === 10007) {
                return res;
              }
              if (genBefore !== MonitoringManager.generation) {
                return res;
              }
              if (res && res.result && res.result.code === 200) {
                onAccelerationStarted(gameArg);
              }
            } catch (err) {
              writeLog(`[IPC start-acc] post-hook error: ${err.message}`);
            }
            return res;
          });

        case "leigod-simplify-stop-acc":
          return origHandle(channel, async (event, ...args) => {
            isCurrentlyAccelerating = false;
            persistRuntimeState({ is_accelerating: false });
            return listener(event, ...args);
          });

        case "leigod-simplify-pause-user-time":
          return origHandle(channel, async (event, ...args) => {
            MonitoringManager.stop(true);
            isCurrentlyAccelerating = false;
            persistRuntimeState({
              is_accelerating: false,
              last_pause_at: new Date().toISOString(),
              last_pause_reason: "user-manual-pause",
              last_pause_unix: Math.floor(Date.now() / 1000)
            });
            return listener(event, ...args);
          });

        case "leigod-simplify-hide-window-to-tray":
          return origHandle(channel, async (event, ...args) => {
            const cfg = loadConfig();
            const isStartupAutoMinimize =
              mainWindowLoadedAt > 0 &&
              Date.now() - mainWindowLoadedAt < STARTUP_TRAY_GRACE_MS &&
              process.argv.some((a) => /tray|silent|minimized|autostart/i.test(a));

            if (cfg.close_action === "exit_and_pause" && !isStartupAutoMinimize) {
              writeLog("[Close Hook] intercepted hide-window-to-tray (× button) -> stopping acc, pausing time & exiting!");
              performGracefulCloseAndExit("window-x-button");
              return { ok: true };
            }
            return listener(event, ...args);
          });

        case "leigod-simplify-open-external":
          return origHandle(channel, async (event, ...args) => {
            if (typeof args[0] === "string" && args[0].startsWith(PROTOCOL_PREFIX)) {
              return handlePluginCommand(args[0]);
            }
            return listener(event, ...args);
          });

        default:
          return origHandle(channel, listener);
      }
    };
  }

  function attachMainWindowHooks(win) {
    // Attach IMMEDIATELY when main window is identified (zero 15-second race condition!)
    win.on("close", (event) => {
      if (cleanExitFinished) return;
      event.preventDefault();
      performGracefulCloseAndExit("window-close-event");
    });

    win.on("session-end", (event) => {
      writeLog("[Shutdown] Electron window session-end received!");
      try { event.preventDefault(); } catch (_) {}
      // Trigger immediate in-process HTTPS pause (External Guardian also intercepts WM_QUERYENDSESSION at 0x3FF!)
      if (globalUserToken) {
        pauseViaHttpsDirect(globalUserToken, 1800).finally(() => {
          cleanExitFinished = true;
          rawAppExit(0);
        });
      } else {
        performGracefulCloseAndExit("windows-session-end");
      }
    });
  }

  function installWindowObserver() {
    let mainCaptured = false;
    app.on("browser-window-created", (_event, win) => {
      win.webContents.on("did-finish-load", () => {
        try {
          const url = win.webContents.getURL() || "";
          if (!url.includes("renderer.asar/index.html")) return;

          if (!mainCaptured || !mainWindow || mainWindow.isDestroyed()) {
            mainWindow = win;
            mainWindowLoadedAt = Date.now();
            mainCaptured = true;
            writeLog("[Window] main renderer window captured, installing close/shutdown hooks & topbar pill.");
            attachMainWindowHooks(win);
          }

          invokeRendererJS(buildRendererUiScript(), 2000).then(() => {
            MonitoringManager.refreshBadgeForIdle();
          });

          // Probe token right after load and periodically every 25s
          setTimeout(() => { probeRendererForToken(2000); }, 1500).unref?.();
          setTimeout(() => { probeRendererForToken(2000); }, 6000).unref?.();
        } catch (err) {
          writeLog(`[Window] did-finish-load hook error: ${err.message}`);
        }
      });
    });

    setInterval(() => {
      if (mainWindow && !mainWindow.isDestroyed() && !isClosingOrExiting) {
        probeRendererForToken(1500);
      }
    }, 25000).unref?.();
  }

  // Wrap app.quit & app.exit so even Tray -> "退出" inside main.jsc cannot bypass stop-acc + pause-user-time!
  app.quit = function wrappedQuit() {
    if (cleanExitFinished) {
      return rawAppQuit();
    }
    performGracefulCloseAndExit("app-quit");
  };

  app.exit = function wrappedExit(exitCode = 0) {
    if (cleanExitFinished || isClosingOrExiting) {
      return rawAppExit(exitCode);
    }
    performGracefulCloseAndExit("app-exit");
  };

  app.on("before-quit", (event) => {
    if (cleanExitFinished) return;
    event.preventDefault();
    performGracefulCloseAndExit("before-quit");
  });

  // Install IPC hooks immediately BEFORE main.orig.js registers ipcMain.handle!
  installIpcHooks();
  installWindowObserver();
  persistRuntimeState({ monitor_state: "idle" });
  writeLog(`[Init] LeigodAutoPause plugin v${PLUGIN_VERSION} initialized (pid=${process.pid})`);
})();
