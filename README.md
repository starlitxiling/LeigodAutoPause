# LeigodAutoPause — 雷神加速器自动停止加速与暂停时长守护（永久自愈版）

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Platform: Windows 10/11](https://img.shields.io/badge/Platform-Windows%2010%2F11%20x64-0078D6)](https://github.com/starlitxiling/LeigodAutoPause/releases)

针对 Windows 版雷神加速器（Electron v11+ 架构）打造的**零外网依赖、单文件无感守护工具**。

采用「**内部 Electron 生命周期接管 + 外部系统级自愈守护**」双层架构，解决传统自动暂停脚本在**雷神客户端自动更新后失效、点 `×` 只最小化或只停加速不暂停时长、电脑直接关机漏暂停**等痛点。

---

## 核心特性

### 1. 点 `×` 关闭即「停止加速 + 暂停时长 + 彻底退出」
- 自动接管雷神默认的「点击关闭最小化到托盘」（`hide-window-to-tray`）、窗口 `close`、任务栏关闭窗口以及托盘右键「退出」（`before-quit` / `app.quit` / `app.exit`）。
- 严格按顺序执行：**`stop-acc`（断开加速驱动与路由） → `pause-user-time`（内部 IPC 暂停计时） + 云端 `/api/user/pause` 双通道确认 → 彻底退出进程**。
- 点击 `×` 时窗口瞬间隐藏，后台在约 0.3~1 秒内完成停加速与暂停请求后静默退出，无卡顿感。

### 2. 电脑关机 / 重启 / 注销 100% 防漏时长
- **全渠道自动提取凭证**：无需当次手输密码才捕获 Token；只要日常打开过已登录的雷神客户端，插件会自动从 `get-login-info`、`get-cached-user-info`、HTTP IPC 与 `localStorage` 提取最新 `account_token` 并同步至本地（同时内置 Chromium LevelDB 离线扫描兜底）。
- **Win32 最高关机优先级拦截**：外部守护进程注册顶层隐藏消息窗口并设置 `SetProcessShutdownParameters(0x3FF, 0)`（早于普通 GUI 应用收到 `WM_QUERYENDSESSION`），配合 `ShutdownBlockReasonCreate` 合法延迟关机约 2~3 秒，在进程内直接请求主备双域名（`webapi.leigod.com` / `webapi.nn.com`）暂停时长并清理关闭雷神进程，避免外部拉起 `curl.exe` 在关机阶段被系统 `ERROR_SHUTDOWN_IN_PROGRESS` (`0x45B`) 拦截的问题。

### 3. 随雷神官方更新永久生效（无需替换桌面快捷方式）
- 守护程序部署在独立目录 `%LOCALAPPDATA%\LeigodAutoPause\LeigodAutoPause.exe`，通过 Windows 计划任务（`LogonTrigger` + `HighestAvailable`）开机无感静默自启（**无控制台黑框、无 UAC 弹窗、笔记本电池供电不中断**）。
- 内置**纯离线流式 ASAR 解包/封包引擎**（零依赖，无需安装 Node.js / Python / .NET，也不访问任何外网代码托管平台，50ms 内完成流式重写并在包内保存匹配当前版本的原版 `dist/main/main.orig.js`）。
- 每 3 秒轻量检查 `resources\app.asar` 指纹：一旦雷神官方自动更新覆盖了 `app.asar`，守护进程会自动重新注入；哪怕处于刚更新完尚未重启的单次运行窗口期，外部守护也会在雷神退出或关机时通过云端接口兜底暂停。
- **日常照常使用雷神官方桌面快捷方式、开始菜单或开机自启即可。**

### 4. 雷神顶部状态胶囊与游戏倒计时一键开关
- 雷神顶部搜索栏右侧展示状态胶囊：`⚙️ 自动监控` / `🟢 监控中` / `⏳ 09:59` / `🔗 绑定进程` / `⏸️ 退出即停`。
- 点击胶囊直接在雷神内打开快捷面板：支持**一键开启/关闭「游戏退出倒计时自动暂停」**、切换等待宽限时间（3 / 5 / 10 / 15 分钟）、为未收录游戏本地绑定 `.exe` 进程名，或立即手动停加速并暂停时长。

---

## 快速安装（Windows 10 / 11）

1. 前往 [Releases](https://github.com/starlitxiling/LeigodAutoPause/releases) 下载最新版单文件 **`LeigodAutoPause.exe`**，放到任意位置并**双击运行**。
2. 在自动弹出的管理面板中确认识别到的雷神安装目录无误后，点击 **「一键安装并开启永久守护」**（首次安装会请求一次管理员 UAC 授权）。
3. 顶部状态显示 **「全链路守护已生效」** 后关闭面板即可——守护服务已在后台无感常驻（不占任务栏与系统托盘）。
4. 后续如需查看状态、查询/手动暂停云端时长、调整关闭策略，或**一键卸载并完整还原官方原版雷神文件**，随时再次双击 `LeigodAutoPause.exe` 即可打开管理面板。

### 命令行参数（可选）

```powershell
# 查看当前守护、补丁注入与 Token 同步状态 (JSON)
.\LeigodAutoPause.exe --status

# 立即通过云端接口暂停账号时长
.\LeigodAutoPause.exe --pause-now
```

---

## 从源码构建

环境要求：Go 1.22+（无任何第三方依赖库，纯标准库编译）。

```bash
git clone https://github.com/starlitxiling/LeigodAutoPause.git
cd LeigodAutoPause

# 运行单元测试与 Electron 插件模拟测试
go test -v ./...

# 编译 Windows x64 无黑框单文件可执行程序
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -H=windowsgui" -o dist/LeigodAutoPause.exe ./cmd/leigod-autopause
```

---

## 致谢与免责声明

- 早期设计灵感参考了社区开源项目 `assortest/Leigod_Auto_Pause`。
- **免责声明**：本项目仅用于个人桌面效率自动化与技术学习研究，与雷神加速器官方无关。仓库不包含任何雷神客户端专有二进制、字节码或解包资源文件；使用前请确保符合当地法律法规及软件服务条款。

## License

[MIT License](LICENSE)
