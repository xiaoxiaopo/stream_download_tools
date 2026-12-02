# HLSGo

HLSGo 是一个使用 Go 和 Wails v3 编写的 Windows 图形界面视频下载工具。窗口里显示的是嵌在程序中的网页（HTML/CSS/JS），由系统自带的 WebView2（Edge 内核）渲染。Go 下载核心负责处理 HLS 播放列表、并发下载分片、AES-128 解密、断点续传和分片合并；yt-dlp 负责解析网页及下载 Go 核心不支持的格式；FFmpeg 用于合并音视频流或封装视频。

请仅下载你有权保存的视频内容。DRM 加密内容不在支持范围内。

## 功能

- 批量粘贴链接并解析可用清晰度。
- 选择清晰度上限和保存目录。
- HLS 由 Go 核心下载，支持主播放列表清晰度选择、并发分片下载、重试、HTTP Range、AES-128-CBC 解密和分片续传。
- 非 HLS 格式由 yt-dlp 下载；需要时使用 FFmpeg 合并或重新封装。
- 下载队列支持暂停、继续、取消、失败重试，并显示进度、速度和剩余时间；可同时下载多个任务。
- 本地保存任务状态和下载历史；历史记录支持单条删除和全部清空。删除历史记录不会删除已下载的视频文件。
- 自动检查 yt-dlp 和 FFmpeg；缺少工具时可确认后下载到项目的 `bin` 目录；可一键更新 yt-dlp。
- 支持配置 HTTP、HTTPS 和 SOCKS5 代理，也可以在设置页选择用户自行下载的工具目录。
- 遇到 Cloudflare 或登录验证时，可在设置页选择浏览器 Cookie 来源，并填写浏览器 User-Agent；启用后网页任务由 yt-dlp 下载。

## 下载方式说明

对于网页链接，HLSGo 调用 yt-dlp 获取视频信息和格式列表。可由 Go 处理的 HLS 格式使用 Go 分片下载核心；其他格式交给 yt-dlp 下载，并按选择的格式和清晰度处理。直接输入 `.m3u8` 地址时，Go 核心会解析播放列表并下载分片。

HLSGo 目前不支持需要 DRM 解密的内容。具体网站和格式是否可用，取决于 yt-dlp 的站点支持情况、视频访问权限及网络环境。

## 环境要求

- Windows
- Go 1.26 或更高版本
- WebView2 运行时（Windows 10/11 一般自带）。不需要 CGO、MinGW、Node.js 或 npm
- yt-dlp 和 FFmpeg。首次启动时，程序会检查项目 `bin` 目录和 `PATH`；也会尝试查找通过 pip 安装的 yt-dlp。缺少工具时，程序会询问是否自动下载。

程序也支持在设置页指定本地 yt-dlp 或 FFmpeg 所在文件夹。

## 在 VS Code 中打开和运行

在 PowerShell 中进入项目目录：

```powershell
cd D:\.vscode\download_tools
```

运行图形界面：

```powershell
go run ./cmd/hlsgo
```

也可以在 VS Code 中用“文件 → 打开文件夹”打开 `D:\.vscode\download_tools`，在内置终端里运行上面的命令。第一次启动时，程序会检查 yt-dlp 和 FFmpeg；缺少时窗口里会出现“自动下载”按钮，工具会放入项目的 `bin` 目录。

## 构建 Windows 图形界面程序

在项目根目录执行：

```powershell
go build -tags production -ldflags="-H windowsgui -s -w" -o HLSGo.exe .\cmd\hlsgo
```

`-tags production` 让 Wails 使用正式版的资源服务器；`-H windowsgui` 让 Windows 启动程序时不显示额外的命令行窗口；`-s -w` 去掉调试信息，让 exe 小一些。

## 基本使用

1. 在下载队列页点击“新建任务”，粘贴一个或多个视频网页链接或 `.m3u8` 地址。
2. 点击“解析链接”，结果会一条条出现。
3. 为每条链接选择清晰度，确认保存目录。
4. 点击“加入队列并开始下载”（也可以按 Ctrl+Enter）。
5. 在下载队列中查看进度，暂停、继续或取消任务；下载完成、失败或取消的任务会显示在下载历史页，失败的任务可以重试。

任务记录和设置保存在 `%AppData%\HLSGo\tasks.json`。同一时间只运行一个 HLSGo，否则会互相覆盖记录。

## 项目结构

```text
cmd/hlsgo/                  程序入口：创建 Wails 窗口
internal/desktop/           界面后端：下载队列、设置、任务记录、网页调用的接口
internal/desktop/frontend/  网页界面（index.html、app.css、app.js），编译时嵌入 exe
internal/tools/             yt-dlp、FFmpeg 检测、安装、解析和 yt-dlp 下载
internal/hls/               HLS 播放列表解析、分片下载、解密和合并
bin/                        可选的本地 yt-dlp、FFmpeg 工具目录
```
