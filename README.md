# LeigodAutoPause — 雷神加速器自动停止加速与暂停时长守护（零侵入永久版）

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Platform: Windows 10/11](https://img.shields.io/badge/Platform-Windows%2010%2F11%20x64-0078D6)](https://github.com/starlitxiling/LeigodAutoPause/releases)

针对 Windows 版雷神加速器（完美适配最新 v11.3+ 开启 `verify_app_asar: 1` 官方文件完整性校验版本）打造的**零侵入、零外网依赖、单文件无感守护工具**。

完全**不修改雷神客户端任何文件（`app.asar` 保持 100% 官方原版）**，从根源上杜绝客户端自检闪退与反作弊（Riot Vanguard / ACE）误报，并且**天然永久免疫雷神未来的任何版本自动更新**。

---

## 核心特性

### 1. 点 `×` 关闭即「停止加速 + 暂停时长 + 彻底退出」
- 通过原生 Win32 窗口状态与 `WINDOWPLACEMENT` 监听雷神主窗口：
  - 点击 **`_`（最小化到任务栏）**：保持正常后台加速，绝不误杀；
  - 点击 **`×`（关闭窗口，哪怕雷神默认设置为最小化到系统托盘）** 或从**托盘右键退出**：立即结束 `leigod.exe` / `leishenSdk.exe` 断开加速隧道（**停止加速**），并同步调用云端主备双域名接口 `/api/user/pause`（**暂停时长**）。

### 2. 电脑关机 / 重启 / 注销 100% 防漏时长
- **全自动无感提取凭证**：自动从雷神客户端本地运行日志（`resources\llogs\main-*.log`）与 Chromium LevelDB 提取并更新最新 `account_token`，无需浏览器抓包或手动填写密码。
- **Win32 最高关机优先级拦截**：注册顶层隐藏消息窗口并设置 `SetProcessShutdownParameters(0x3FF, 0)`（早于普通桌面程序收到 `WM_QUERYENDSESSION`），配合 `ShutdownBlockReasonCreate` 合法延迟关机约 2~3 秒，在进程内直接完成双域名暂停请求并清理关闭雷神进程。

### 3. 随雷神官方更新永久存在（零闪退 · 无需替换桌面快捷方式）
- 守护程序部署在系统独立目录 `%LOCALAPPDATA%\LeigodAutoPause\LeigodAutoPause.exe`，通过 Windows 计划任务（`LogonTrigger` + `HighestAvailable`）开机无感静默自启（**无控制台黑框、无 UAC 弹窗、笔记本电池供电不中断**）。
- 完全不触碰雷神安装目录下的二进制与 `app.asar` 包，完美兼容雷神 `11.3.3.2+` 新增的 `"verify_app_asar": 1` 校验，客户端任意自动升级均持续生效。
- **日常直接使用雷神官方桌面快捷方式、开始菜单或开机自启即可。**

### 4. 游戏进程退出倒计时自动停加速并暂停
- 实时解析雷神加速状态事件，自动识别当前加速的游戏（内置无畏契约 `VALORANT` 等常见游戏进程映射，并自动识别任意 Steam 游戏库 `steamapps\common\` 下的运行进程）。
- 游戏退出达到设定宽限时间（默认 10 分钟，支持在面板切换 3 / 5 / 10 / 15 分钟或一键关闭）仍未重开时，自动停止雷神加速并暂停账号时长。

---

## 快速安装（Windows 10 / 11）

1. 前往 [Releases](https://github.com/starlitxiling/LeigodAutoPause/releases) 下载最新版单文件 **`LeigodAutoPause.exe`**，双击运行。
2. 在弹出的管理面板中点击 **「一键安装并开启永久守护」**（首次安装确认一次 UAC 授权）。
3. 顶部显示 **「零侵入守护已生效 · 免疫更新」** 后即可关闭面板——守护已在后台无感常驻（不占任务栏与系统托盘）。
4. 日后如需查看实时监控状态、查询/手动暂停云端时长、修改策略或一键卸载，再次双击 `LeigodAutoPause.exe` 即可唤出面板。

---

## 从源码构建

环境要求：Go 1.22+（纯标准库编译，无任何第三方外部依赖）。

```bash
git clone https://github.com/starlitxiling/LeigodAutoPause.git
cd LeigodAutoPause

go test -v ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -H=windowsgui" -o dist/LeigodAutoPause.exe ./cmd/leigod-autopause
```

## License

[MIT License](LICENSE)
