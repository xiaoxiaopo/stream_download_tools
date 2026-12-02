// Package desktop 是 HLSGo 的 Wails 版界面后端。
//
// 打个比方：界面像餐厅的前厅，交给网页（frontend 目录下的 HTML/CSS/JS）；
// 这个包是后厨，只负责“干活”：
// 管理下载队列、调用 internal/hls 和 internal/tools、保存设置和任务记录。
//
// 网页和 Go 之间用最朴素的方式通信：网页通过 fetch 请求 /api/... 接口，
// 由本包的 http.Handler 处理并返回 JSON。下载进度不用 Go 主动推送，
// 网页每隔半秒请求一次 /api/state 拿最新状态。这样不依赖 Wails 的绑定生成、
// 也不需要 npm 和前端构建工具，改完 HTML 直接重新编译 Go 就行。
//
// 线程模型约定：
//   - App.mu 保护 state、toolSet、active、meters 以及工具检查、解析、安装、更新的状态；
//   - 写 tasks.json 由 saveWriter 后台 goroutine 完成，下载线程只在锁内序列化；
//   - HTTP 处理函数可能被并发调用，所有共享字段都在 mu 内读写。
//
// 任务记录保存在 %AppData%\HLSGo\tasks.json。同一时间只运行一个 HLSGo，
// 否则两个进程会互相覆盖记录。
package desktop

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/local/hlsgo/internal/tools"
)

// App 是 Wails 版后端的全部可变状态。
type App struct {
	// rootDir 是项目根目录（含 go.mod 的目录），决定 bin 和 downloads 的位置。
	rootDir string
	// statePath 是 tasks.json 的完整路径。
	statePath string
	// logs 是运行日志，写到 %AppData%\HLSGo\logs。
	logs *logger

	// mu 保护下面这些跨 goroutine 共享的字段。
	mu sync.Mutex
	// state 是持久化的配置与任务数据。
	state appState
	// toolSet 是当前生效的 yt-dlp / FFmpeg 组合，已带上代理和 Cookie 配置。
	toolSet tools.Set
	// active 记录正在下载的任务及其取消函数，键为任务 ID。
	active map[string]context.CancelFunc
	// meters 是每个下载中任务的测速器，只存在内存里，不写盘。
	meters map[string]*speedMeter

	// saveMu 保护 pendingSave；writeMu 保证同一时刻只有一个 goroutine 在写 tasks.json。
	saveMu      sync.Mutex
	writeMu     sync.Mutex
	pendingSave []byte
	saveSignal  chan struct{}

	// rev 每次状态有变化就加一，网页可以据此判断要不要重画（目前只用于调试显示）。
	rev atomic.Int64

	// 工具检查状态与最近一次读到的版本号；*VersionPath 记录版本号对应哪个路径。
	toolsChecking            bool
	ytVersion, ytVersionPath string
	ffVersion, ffVersionPath string

	// 解析状态：parseItems 按解析完成的顺序逐条追加，网页可以边解析边显示。
	parsing    bool
	parseTotal int
	parseItems []parsedItem

	// 工具安装与 yt-dlp 更新的进度。
	install       installState
	installCancel context.CancelFunc
	update        updateState
}

// New 创建后端：确定项目根目录和配置文件位置、读取已保存的任务和设置，
// 启动后台写盘 goroutine，并在后台检查一次 yt-dlp / FFmpeg。
//
// 项目根目录通过向上查找 go.mod 确定；直接双击 exe 运行时工作目录是 exe 所在目录，
// 找不到 go.mod 就用这个目录，bin 和 downloads 都放在它下面。
func New() *App {
	root, _ := os.Getwd()
	root = findProjectRoot(root)
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		// 不是从项目目录启动（例如直接双击 exe）：以 exe 所在目录为起点再向上找一次 go.mod，
		// 找不到就直接用 exe 所在目录。
		if exe, exeErr := os.Executable(); exeErr == nil {
			root = findProjectRoot(filepath.Dir(exe))
		}
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		configDir = root
	}
	configDir = filepath.Join(configDir, "HLSGo")
	_ = os.MkdirAll(configDir, 0755)
	a := &App{
		rootDir:    root,
		statePath:  filepath.Join(configDir, "tasks.json"),
		active:     make(map[string]context.CancelFunc),
		meters:     make(map[string]*speedMeter),
		saveSignal: make(chan struct{}, 1),
		logs:       newLogger(filepath.Join(configDir, "logs")),
	}
	a.state.OutputDir = filepath.Join(root, "downloads")
	a.loadState()
	a.logApp("info", "HLSGo 启动，项目目录 %s，任务记录 %s", root, a.statePath)
	go a.saveWriter()
	a.checkTools()
	return a
}

// Shutdown 在程序退出前调用：把正在下载的任务改成“暂停中”并停止它们，然后补写一次状态。
//
// 为什么要先改成暂停再取消：直接取消的话，runTask 会把“被取消”当成失败记下来；
// 先标成暂停，下次打开程序时这些任务显示为“暂停中”，点继续就能接着下。
// 取消还能顺带结束 yt-dlp 子进程，避免窗口关了它还在后台偷偷下载。
func (a *App) Shutdown() {
	a.mu.Lock()
	for i := range a.state.Tasks {
		id := a.state.Tasks[i].ID
		if cancel, ok := a.active[id]; ok && a.state.Tasks[i].Status == "下载中" {
			a.logTask(a.state.Tasks[i], "info", "程序退出，任务自动暂停，下次打开可以继续")
			a.state.Tasks[i].Status = "暂停中"
			a.state.Tasks[i].UpdatedAt = time.Now()
			cancel()
		}
	}
	if a.installCancel != nil {
		a.installCancel()
	}
	a.saveLocked()
	a.mu.Unlock()
	a.flushSave()
	a.logApp("info", "HLSGo 退出")
	a.logs.close()
}

// notify 标记“状态有变化”。网页靠定时拉取刷新，这里只是把版本号加一。
func (a *App) notify() { a.rev.Add(1) }

// applyAuthLocked 把当前的代理、Cookie 和 User-Agent 设置写进工具集合，调用方必须持有 a.mu。
func (a *App) applyAuthLocked(set *tools.Set) {
	set.YTDLP.Proxy = a.state.ProxyURL
	set.YTDLP.CookiesFromBrowser = a.state.BrowserCookies
	set.YTDLP.CookiesFile = a.state.CookiesFile
	set.YTDLP.UserAgent = a.state.UserAgent
	set.YTDLP.Log = func(level, msg string) { a.logs.write(level, "", "", msg) }
}
