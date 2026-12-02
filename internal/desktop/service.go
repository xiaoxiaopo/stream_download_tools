package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/local/hlsgo/internal/tools"
)

// ---------------------------------------------------------------------------
// 外部工具：检查、自动下载、更新、手动指定
// ---------------------------------------------------------------------------

// installState 是自动下载 yt-dlp / FFmpeg 的进度，网页据此显示进度条。
type installState struct {
	Running    bool   `json:"running"`
	Tool       string `json:"tool"`
	Stage      string `json:"stage"`
	Downloaded int64  `json:"downloaded"`
	Total      int64  `json:"total"`
	DirectURL  string `json:"direct_url"`
	PageURL    string `json:"page_url"`
	// Stalled 表示连续 5 秒没有收到数据，网页会提示可以改用直链手动下载。
	Stalled  bool   `json:"stalled"`
	Error    string `json:"error"`
	Finished bool   `json:"finished"`

	lastBytes    int64
	lastActivity time.Time
}

// updateState 是“更新 yt-dlp”的结果。
type updateState struct {
	Running  bool   `json:"running"`
	Output   string `json:"output"`
	Error    string `json:"error"`
	Finished bool   `json:"finished"`
}

// checkTools 在后台定位 yt-dlp 和 FFmpeg 并读取版本号，已经在检查时直接返回。
//
// 必须异步：tools.Find 要对每个候选启动子进程验证，还会探测 pip 安装的解释器，
// 最慢要十几秒；HTTP 请求不能等这么久。
func (a *App) checkTools() {
	a.mu.Lock()
	if a.toolsChecking {
		a.mu.Unlock()
		return
	}
	a.toolsChecking = true
	ytPath, ffPath := a.state.YTDLPPath, a.state.FFmpegPath
	a.mu.Unlock()
	a.notify()
	go func() {
		set := tools.Find(a.rootDir, ytPath, ffPath)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var ytVer, ffVer string
		if set.YTDLP.Path != "" {
			args := append(append([]string{}, set.YTDLP.PrefixArgs...), "--version")
			ytVer = tools.ToolVersion(ctx, set.YTDLP.Path, args...)
		}
		if set.FFmpeg != "" {
			ffVer = shortFFmpegVersion(tools.ToolVersion(ctx, set.FFmpeg, "-version"))
		}
		a.mu.Lock()
		a.applyAuthLocked(&set)
		a.toolSet = set
		a.ytVersion, a.ytVersionPath = ytVer, set.YTDLP.Path
		a.ffVersion, a.ffVersionPath = ffVer, set.FFmpeg
		a.toolsChecking = false
		a.mu.Unlock()
		if set.YTDLP.Path != "" {
			a.logApp("info", "找到 yt-dlp %s：%s", ytVer, set.YTDLP.Path)
		} else {
			a.logApp("warn", "没有找到 yt-dlp，网页链接无法解析")
		}
		if set.FFmpeg != "" {
			a.logApp("info", "找到 FFmpeg %s：%s", ffVer, set.FFmpeg)
		} else {
			a.logApp("warn", "没有找到 FFmpeg，无法合并音视频或转换格式")
		}
		a.notify()
	}()
}

// startInstall 在后台把缺少的工具下载到项目 bin 目录，进度写进 a.install。
func (a *App) startInstall() error {
	a.mu.Lock()
	if a.install.Running {
		a.mu.Unlock()
		return errors.New("正在下载工具，请稍候。")
	}
	if a.toolsChecking {
		a.mu.Unlock()
		return errors.New("正在检查工具，请稍后再试。")
	}
	needYT, needFF := a.toolSet.YTDLP.Path == "", a.toolSet.FFmpeg == ""
	if !needYT && !needFF {
		a.mu.Unlock()
		return errors.New("yt-dlp 和 FFmpeg 都已可用，不需要下载。")
	}
	proxy := a.state.ProxyURL
	ctx, cancel := context.WithCancel(context.Background())
	a.install = installState{Running: true, Stage: "正在准备下载…", lastActivity: time.Now()}
	a.installCancel = cancel
	a.mu.Unlock()
	a.logApp("info", "开始自动下载工具（yt-dlp：%t，FFmpeg：%t）", needYT, needFF)
	a.notify()
	go func() {
		_, err := tools.InstallMissing(ctx, a.rootDir, needYT, needFF, proxy, io.Discard, func(p tools.DownloadProgress) {
			a.mu.Lock()
			in := &a.install
			if p.ToolName != in.Tool || p.Stage != in.Stage || p.Downloaded > in.lastBytes {
				in.lastActivity = time.Now()
			}
			in.lastBytes = p.Downloaded
			in.Tool, in.Stage, in.Downloaded, in.Total = p.ToolName, p.Stage, p.Downloaded, p.Total
			in.DirectURL, in.PageURL = p.DirectURL, p.PageURL
			a.mu.Unlock()
		})
		cancel()
		a.mu.Lock()
		a.install.Running = false
		a.installCancel = nil
		switch {
		case errors.Is(err, context.Canceled):
			a.install.Stage = "已取消下载"
			a.logApp("info", "用户取消了工具下载")
		case err != nil:
			a.logApp("error", "工具下载失败：%v", err)
			a.install.Error = err.Error()
			var ie *tools.InstallError
			if errors.As(err, &ie) {
				a.install.Tool, a.install.DirectURL, a.install.PageURL = ie.ToolName, ie.DirectURL, ie.PageURL
			}
		default:
			a.install.Finished = true
			a.install.Stage = "工具已准备好"
			a.logApp("info", "工具下载完成")
		}
		a.mu.Unlock()
		a.checkTools()
	}()
	return nil
}

// cancelInstall 取消正在进行的工具下载。
func (a *App) cancelInstall() {
	a.mu.Lock()
	if a.installCancel != nil {
		a.installCancel()
	}
	a.mu.Unlock()
}

// dismissInstall 清掉已结束的下载结果，网页关闭提示条时调用。
func (a *App) dismissInstall() {
	a.mu.Lock()
	if !a.install.Running {
		a.install = installState{}
	}
	a.mu.Unlock()
}

// startUpdate 在后台把 yt-dlp 更新到最新版。
//
// 有任务正在下载时拒绝更新：独立 exe 形态的 yt-dlp 更新时会替换自身文件，
// 正在使用它的下载可能因此出错。
func (a *App) startUpdate() error {
	a.mu.Lock()
	if a.update.Running {
		a.mu.Unlock()
		return errors.New("正在更新 yt-dlp，请稍候。")
	}
	if busy := len(a.active); busy > 0 {
		a.mu.Unlock()
		return fmt.Errorf("当前有 %d 个任务正在下载。更新时 yt-dlp 会替换自身文件，请等下载结束或先暂停后再更新。", busy)
	}
	yt := a.toolSet.YTDLP
	if yt.Path == "" {
		a.mu.Unlock()
		return errors.New("还没有找到 yt-dlp，请先检查或下载工具。")
	}
	yt.Proxy = a.state.ProxyURL
	a.update = updateState{Running: true}
	a.mu.Unlock()
	a.notify()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		output, err := tools.UpdateYTDLP(ctx, yt)
		if output == "" {
			output = "（yt-dlp 没有输出任何信息）"
		}
		a.mu.Lock()
		a.update = updateState{Finished: true, Output: output}
		if err != nil {
			a.update.Error = err.Error()
			a.logApp("error", "更新 yt-dlp 失败：%v：%s", err, output)
		} else {
			a.logApp("info", "更新 yt-dlp：%s", output)
		}
		a.mu.Unlock()
		a.checkTools()
	}()
	return nil
}

// dismissUpdate 清掉已结束的更新结果。
func (a *App) dismissUpdate() {
	a.mu.Lock()
	if !a.update.Running {
		a.update = updateState{}
	}
	a.mu.Unlock()
}

// toolKind 把网页传来的工具名转换成可执行文件名和选择框标题。
func toolKind(kind string) (exe, title string, err error) {
	switch kind {
	case "yt-dlp":
		return "yt-dlp.exe", "选择包含 yt-dlp.exe 的文件夹", nil
	case "ffmpeg":
		return "ffmpeg.exe", "选择包含 ffmpeg.exe 的文件夹（选解压后的根目录也可以）", nil
	}
	return "", "", fmt.Errorf("未知工具：%s", kind)
}

// chooseTool 弹出文件夹选择框，在选中的文件夹里找到能运行的工具后保存为手动指定路径。
// 用户取消选择时返回空路径和 nil 错误。
func (a *App) chooseTool(kind string) (string, error) {
	exe, title, err := toolKind(kind)
	if err != nil {
		return "", err
	}
	folder, err := pickNativeFolder(title)
	if err != nil || folder == "" {
		return "", err
	}
	found, err := tools.FindToolInFolder(folder, exe)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	if kind == "yt-dlp" {
		a.state.YTDLPPath = found
	} else {
		a.state.FFmpegPath = found
	}
	a.saveLocked()
	a.mu.Unlock()
	a.checkTools()
	return found, nil
}

// resetTool 取消手动指定的路径，恢复自动查找。
func (a *App) resetTool(kind string) error {
	if _, _, err := toolKind(kind); err != nil {
		return err
	}
	a.mu.Lock()
	if kind == "yt-dlp" {
		a.state.YTDLPPath = ""
	} else {
		a.state.FFmpegPath = ""
	}
	a.saveLocked()
	a.mu.Unlock()
	a.checkTools()
	return nil
}

// ---------------------------------------------------------------------------
// 解析链接与加入队列
// ---------------------------------------------------------------------------

// parsedItem 是一条链接的解析结果。
type parsedItem struct {
	Source   string               `json:"source"`
	Title    string               `json:"title"`
	Choices  []tools.FormatChoice `json:"choices"`
	Selected string               `json:"selected"`
	Err      string               `json:"error,omitempty"`
}

// startParse 在后台逐条解析链接，每解析完一条就追加到 parseItems，网页可以边解析边显示。
//
// 逐条串行而不是并发：yt-dlp 每次调用都会启动一个进程并可能读取浏览器 Cookie，
// 并发容易触发目标站点的频率限制，也会让错误归因变得困难。每条链接单独 5 分钟超时。
// 默认选中候选列表的最后一项，通常就是最高清晰度。
func (a *App) startParse(raw string, maxHeight int) error {
	urls := splitURLs(raw)
	if len(urls) == 0 {
		return errors.New("请先粘贴至少一个视频链接。")
	}
	if maxHeight < 0 {
		maxHeight = 0
	}
	a.mu.Lock()
	if a.parsing {
		a.mu.Unlock()
		return errors.New("正在解析，请稍候。")
	}
	a.parsing = true
	a.parseTotal = len(urls)
	a.parseItems = nil
	a.state.MaxHeight = maxHeight
	a.saveLocked()
	toolSet := a.toolSet
	a.applyAuthLocked(&toolSet)
	a.mu.Unlock()
	a.notify()
	go func() {
		for _, source := range urls {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			choices, title, _, err := tools.ListHLSFormats(ctx, toolSet.YTDLP, source, maxHeight)
			cancel()
			item := parsedItem{Source: source, Title: title, Choices: choices}
			switch {
			case err != nil:
				item.Err = explainYTDLPError(err.Error(), toolSet.YTDLP)
				a.logApp("error", "解析失败 %s：%v", source, err)
			case len(choices) == 0:
				item.Err = "没有解析到可用的视频格式。请检查链接是否可访问，或该网站是否受 yt-dlp 支持。"
				a.logApp("warn", "解析 %s 没有得到可用的格式", source)
			default:
				item.Selected = choices[len(choices)-1].ID
			}
			a.mu.Lock()
			a.parseItems = append(a.parseItems, item)
			a.mu.Unlock()
			a.notify()
		}
		a.mu.Lock()
		a.parsing = false
		a.mu.Unlock()
		a.notify()
	}()
	return nil
}

// clearParse 清空解析结果，网页关闭“新建任务”窗口并选择清空时调用。
func (a *App) clearParse() {
	a.mu.Lock()
	if !a.parsing {
		a.parseItems = nil
		a.parseTotal = 0
	}
	a.mu.Unlock()
}

// addTasks 把当前解析结果中可下载的条目加入队列并启动调度，返回加入的条数。
//
// selections 是网页上用户为每条链接选的清晰度（键为原始链接），没有的用默认选择。
// 需要 yt-dlp 的条件是“该格式 Go 核心不支持”或“启用了 Cookie”——后者是因为
// Go 下载核心不携带浏览器 Cookie，只有 yt-dlp 能复用登录态。
//
// format 是输出格式（mp4 / mkv / ts / m4a），为空时用设置里的默认格式；这次的选择会记成新的默认值。
// 仅音频（m4a）且有 yt-dlp 时一律交给 yt-dlp：它能只下载音频轨，Go 核心得把整段视频下完再提取声音。
func (a *App) addTasks(selections map[string]string, outDir, format string) (int, error) {
	a.mu.Lock()
	if a.parsing {
		a.mu.Unlock()
		return 0, errors.New("还在解析，请等解析完成后再加入队列。")
	}
	outDir = strings.TrimSpace(outDir)
	if outDir == "" {
		outDir = a.state.OutputDir
	}
	items := append([]parsedItem(nil), a.parseItems...)
	if strings.TrimSpace(format) == "" {
		format = a.state.OutputFormat
	}
	format = normalizeFormat(format)
	a.mu.Unlock()
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return 0, fmt.Errorf("创建保存目录失败：%w", err)
	}
	a.mu.Lock()
	maxHeight := a.state.MaxHeight
	useCookies := a.state.BrowserCookies != "" || a.state.CookiesFile != ""
	added := 0
	for _, item := range items {
		if item.Err != "" {
			continue
		}
		selected := item.Selected
		if s, ok := selections[item.Source]; ok && s != "" {
			selected = s
		}
		var choice *tools.FormatChoice
		for i := range item.Choices {
			if item.Choices[i].ID == selected {
				choice = &item.Choices[i]
				break
			}
		}
		if choice == nil {
			continue
		}
		name := safeName(item.Title)
		if name == "" {
			name = fmt.Sprintf("video_%d", time.Now().UnixNano())
		}
		outputPath := uniqueOutputPath(outDir, name+"."+format, a.state.Tasks)
		useYTDLP := !choice.Supported || useCookies
		ytFormat := choice.YTDLPFormat
		if useYTDLP && ytFormat == "" && choice.ID != "auto" && choice.ID != "direct" {
			ytFormat = choice.ID
		}
		if format == "m4a" && a.toolSet.YTDLP.Path != "" {
			useYTDLP = true
			ytFormat = "bestaudio[ext=m4a]/bestaudio/best"
		}
		a.state.Tasks = append(a.state.Tasks, task{
			ID:          fmt.Sprintf("%d_%d", time.Now().UnixNano(), len(a.state.Tasks)),
			Source:      item.Source,
			Title:       item.Title,
			FormatID:    choice.ID,
			FormatName:  choice.Label,
			UseYTDLP:    useYTDLP,
			YTDLPFormat: ytFormat,
			Height:      choice.Height,
			MaxHeight:   maxHeight,
			Output:      outputPath,
			OutputFormat: format,
			Status:      "等待中",
			UpdatedAt:   time.Now(),
		})
		added++
	}
	if added == 0 {
		a.mu.Unlock()
		return 0, errors.New("没有可下载的任务：请先解析链接，并为至少一条链接选择清晰度。")
	}
	a.state.OutputDir = outDir
	a.state.OutputFormat = format
	a.logApp("info", "加入 %d 个任务，格式 %s，保存到 %s", added, strings.ToUpper(format), outDir)
	a.parseItems = nil
	a.parseTotal = 0
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
	a.startQueue()
	return added, nil
}

// retryTask 把失败或已取消的任务放回等待队列。已下载的分片会保留，重试时接着下。
func (a *App) retryTask(id string) {
	a.mu.Lock()
	for i := range a.state.Tasks {
		t := &a.state.Tasks[i]
		if t.ID == id && (t.Status == "失败" || t.Status == "已取消") {
			a.logTask(*t, "info", "用户点了重新下载")
			t.Status = "等待中"
			t.Error = ""
			t.UpdatedAt = time.Now()
			break
		}
	}
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
	a.startQueue()
}

// taskOutput 返回任务的输出路径，找不到任务时返回空串。
func (a *App) taskOutput(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.state.Tasks {
		if t.ID == id {
			return t.Output
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// 设置
// ---------------------------------------------------------------------------

// settingsPatch 是网页提交的设置修改，只包含被修改的字段（nil 表示不改）。
type settingsPatch struct {
	OutputDir      *string `json:"output_dir"`
	MaxHeight      *int    `json:"max_height"`
	ProxyURL       *string `json:"proxy_url"`
	BrowserCookies *string `json:"browser_cookies"`
	CookiesFile    *string `json:"cookies_file"`
	UserAgent      *string `json:"user_agent"`
	Referer        *string `json:"referer"`
	MaxConcurrent  *int    `json:"max_concurrent"`
	SegmentWorkers *int    `json:"segment_workers"`
	Retries        *int    `json:"retries"`
	OutputFormat   *string `json:"output_format"`
}

// knownBrowsers 是 yt-dlp --cookies-from-browser 支持、界面上提供的浏览器。
var knownBrowsers = map[string]bool{"": true, "chrome": true, "edge": true, "firefox": true, "brave": true, "chromium": true, "opera": true, "vivaldi": true, "whale": true}

// applySettings 校验并保存设置修改，任何一项不合法都整体拒绝，返回的错误文字直接显示给用户。
//
// Cookie 两种来源强制二选一：选了浏览器就清掉 cookies.txt，选了 cookies.txt
// 就清掉浏览器，避免两个参数同时传给 yt-dlp 导致行为不明确。
func (a *App) applySettings(p settingsPatch) error {
	trim := func(s *string) {
		if s != nil {
			*s = strings.TrimSpace(*s)
		}
	}
	trim(p.OutputDir)
	trim(p.ProxyURL)
	trim(p.BrowserCookies)
	trim(p.CookiesFile)
	trim(p.UserAgent)
	trim(p.Referer)
	if p.ProxyURL != nil {
		if err := validateProxy(*p.ProxyURL); err != nil {
			return err
		}
	}
	if p.Referer != nil {
		if err := validateReferer(*p.Referer); err != nil {
			return err
		}
	}
	if p.OutputFormat != nil {
		f := strings.ToLower(strings.TrimSpace(*p.OutputFormat))
		if !outputFormats[f] {
			return fmt.Errorf("不支持的输出格式：%s", *p.OutputFormat)
		}
		p.OutputFormat = &f
	}
	if p.BrowserCookies != nil && !knownBrowsers[*p.BrowserCookies] {
		return fmt.Errorf("不支持的浏览器：%s", *p.BrowserCookies)
	}
	if p.CookiesFile != nil && *p.CookiesFile != "" {
		info, err := os.Stat(*p.CookiesFile)
		if err != nil {
			return fmt.Errorf("无法读取所选 Cookie 文件：%v", err)
		}
		if !info.Mode().IsRegular() {
			return errors.New("请选择一个 cookies.txt 文件，而不是文件夹。")
		}
	}
	inRange := func(v *int, lo, hi int, name string) error {
		if v != nil && (*v < lo || *v > hi) {
			return fmt.Errorf("%s 必须在 %d 到 %d 之间", name, lo, hi)
		}
		return nil
	}
	if err := inRange(p.MaxConcurrent, 1, 5, "同时下载任务数"); err != nil {
		return err
	}
	if err := inRange(p.SegmentWorkers, 1, 32, "分片并发数"); err != nil {
		return err
	}
	if err := inRange(p.Retries, 1, 10, "失败重试次数"); err != nil {
		return err
	}
	if err := inRange(p.MaxHeight, 0, 4320, "清晰度上限"); err != nil {
		return err
	}

	a.mu.Lock()
	s := &a.state
	if p.OutputDir != nil && *p.OutputDir != "" {
		s.OutputDir = *p.OutputDir
	}
	if p.MaxHeight != nil {
		s.MaxHeight = *p.MaxHeight
	}
	if p.ProxyURL != nil {
		s.ProxyURL = *p.ProxyURL
	}
	if p.BrowserCookies != nil {
		s.BrowserCookies = *p.BrowserCookies
		if s.BrowserCookies != "" {
			s.CookiesFile = ""
		}
	}
	if p.CookiesFile != nil {
		s.CookiesFile = *p.CookiesFile
		if s.CookiesFile != "" {
			s.BrowserCookies = ""
		}
	}
	if p.UserAgent != nil {
		s.UserAgent = *p.UserAgent
	}
	if p.Referer != nil {
		s.Referer = *p.Referer
	}
	if p.MaxConcurrent != nil {
		s.MaxConcurrent = *p.MaxConcurrent
	}
	if p.SegmentWorkers != nil {
		s.SegmentWorkers = *p.SegmentWorkers
	}
	if p.Retries != nil {
		s.Retries = *p.Retries
	}
	if p.OutputFormat != nil {
		s.OutputFormat = *p.OutputFormat
	}
	a.applyAuthLocked(&a.toolSet)
	a.saveLocked()
	a.mu.Unlock()
	if p.ProxyURL != nil {
		if *p.ProxyURL == "" {
			a.logApp("info", "代理已关闭，改为直连")
		} else {
			a.logApp("info", "代理改为 %s", *p.ProxyURL)
		}
	}
	if p.MaxConcurrent != nil || p.SegmentWorkers != nil || p.Retries != nil {
		concurrent, workers, retries := a.downloadLimits()
		a.logApp("info", "下载性能设置：同时 %d 个任务，每个任务 %d 条连接，失败最多重试 %d 次", concurrent, workers, retries)
	}
	a.notify()
	// 调大同时任务数后立即补位；调小不会打断正在下载的任务。
	if p.MaxConcurrent != nil {
		a.startQueue()
	}
	return nil
}

// ---------------------------------------------------------------------------
// 状态快照：网页每次轮询拿到的全部数据
// ---------------------------------------------------------------------------

type taskView struct {
	task
	// Speed 是“3.2 MB/s · 剩余 1:20”这样的展示文字，只在下载中有值。
	Speed string `json:"speed,omitempty"`
	// Rate 是平滑后的速度（字节/秒），网页用它算总速度。
	Rate float64 `json:"rate,omitempty"`
	// ErrorSummary 是压成一行并截断的错误摘要，完整错误在 Error 里。
	ErrorSummary string `json:"error_summary,omitempty"`
}

type toolView struct {
	Found   bool   `json:"found"`
	Path    string `json:"path"`
	Version string `json:"version"`
	Source  string `json:"source"`
	// Override 是手动指定的路径，为空表示自动查找。
	Override string `json:"override"`
}

type settingsView struct {
	OutputDir      string `json:"output_dir"`
	MaxHeight      int    `json:"max_height"`
	ProxyURL       string `json:"proxy_url"`
	BrowserCookies string `json:"browser_cookies"`
	CookiesFile    string `json:"cookies_file"`
	UserAgent      string `json:"user_agent"`
	Referer        string `json:"referer"`
	MaxConcurrent  int    `json:"max_concurrent"`
	SegmentWorkers int    `json:"segment_workers"`
	Retries        int    `json:"retries"`
	OutputFormat   string `json:"output_format"`
}

type stateView struct {
	Rev      int64        `json:"rev"`
	Tasks    []taskView   `json:"tasks"`
	Settings settingsView `json:"settings"`
	Tools    struct {
		Checking bool     `json:"checking"`
		YTDLP    toolView `json:"ytdlp"`
		FFmpeg   toolView `json:"ffmpeg"`
	} `json:"tools"`
	Parse struct {
		Running bool         `json:"running"`
		Total   int          `json:"total"`
		Items   []parsedItem `json:"items"`
	} `json:"parse"`
	Install installState `json:"install"`
	Update  updateState  `json:"update"`
}

// snapshot 在锁内拷贝一份完整状态。
func (a *App) snapshot() stateView {
	a.mu.Lock()
	defer a.mu.Unlock()
	var v stateView
	v.Rev = a.rev.Load()
	v.Tasks = make([]taskView, 0, len(a.state.Tasks))
	for _, t := range a.state.Tasks {
		tv := taskView{task: t}
		if m := a.meters[t.ID]; m != nil && t.Status == "下载中" && t.Stage == "" {
			tv.Speed = m.text()
			tv.Rate = m.rate
		}
		if t.Error != "" {
			tv.ErrorSummary = summarizeError(t.Error)
		}
		v.Tasks = append(v.Tasks, tv)
	}
	concurrent, workers, retries := a.downloadLimitsLocked()
	s := a.state
	v.Settings = settingsView{OutputDir: s.OutputDir, MaxHeight: s.MaxHeight, ProxyURL: s.ProxyURL, BrowserCookies: s.BrowserCookies,
		CookiesFile: s.CookiesFile, UserAgent: s.UserAgent, Referer: s.Referer, MaxConcurrent: concurrent, SegmentWorkers: workers, Retries: retries, OutputFormat: normalizeFormat(s.OutputFormat)}

	v.Tools.Checking = a.toolsChecking
	set := a.toolSet
	v.Tools.YTDLP = toolView{Found: set.YTDLP.Path != "", Path: set.YTDLP.Path, Override: s.YTDLPPath}
	if set.YTDLP.Path != "" {
		v.Tools.YTDLP.Source = a.toolSource(set.YTDLP.Path, len(set.YTDLP.PrefixArgs) > 0, s.YTDLPPath)
		if a.ytVersionPath == set.YTDLP.Path {
			v.Tools.YTDLP.Version = a.ytVersion
		}
	}
	v.Tools.FFmpeg = toolView{Found: set.FFmpeg != "", Path: set.FFmpeg, Override: s.FFmpegPath}
	if set.FFmpeg != "" {
		v.Tools.FFmpeg.Source = a.toolSource(set.FFmpeg, false, s.FFmpegPath)
		if a.ffVersionPath == set.FFmpeg {
			v.Tools.FFmpeg.Version = a.ffVersion
		}
	}

	v.Parse.Running = a.parsing
	v.Parse.Total = a.parseTotal
	v.Parse.Items = append([]parsedItem(nil), a.parseItems...)

	v.Install = a.install
	stage := a.install.Stage
	v.Install.Stalled = a.install.Running && (stage == "正在连接下载服务器…" || stage == "正在下载…") && time.Since(a.install.lastActivity) >= 5*time.Second
	v.Update = a.update
	return v
}

// downloadLimits 是 downloadLimitsLocked 的加锁版本。
func (a *App) downloadLimits() (concurrent, workers, retries int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.downloadLimitsLocked()
}
