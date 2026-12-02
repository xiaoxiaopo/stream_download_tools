package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/local/hlsgo/internal/hls"
	"github.com/local/hlsgo/internal/tools"
)

// loadState 从 tasks.json 读取配置和任务。
//
// 容错策略：文件不存在或 JSON 损坏时静默保留 newApp 设置的默认值，
// 让程序仍能启动，而不是因为配置损坏就打不开。
// 只覆盖确实读到值的字段，OutputDir 为空时保留默认目录。
//
// 关键修复：上次退出时处于"下载中"的任务会被改成"暂停中"。
// 进程退出后没有任何协程在跑这些任务，若不改写，界面上会永久显示
// 一个不会前进的进度条，而调度协程也不会去拾取它。
func (a *App) loadState() {
	b, err := os.ReadFile(a.statePath)
	if err != nil {
		return
	}
	var state appState
	if json.Unmarshal(b, &state) != nil {
		return
	}
	if state.OutputDir != "" {
		a.state.OutputDir = state.OutputDir
	}
	a.state.MaxHeight = state.MaxHeight
	a.state.YTDLPPath = state.YTDLPPath
	a.state.FFmpegPath = state.FFmpegPath
	a.state.ProxyURL = state.ProxyURL
	a.state.BrowserCookies = state.BrowserCookies
	a.state.CookiesFile = state.CookiesFile
	a.state.UserAgent = state.UserAgent
	a.state.Referer = state.Referer
	a.state.MaxConcurrent = state.MaxConcurrent
	a.state.SegmentWorkers = state.SegmentWorkers
	a.state.Retries = state.Retries
	a.state.OutputFormat = state.OutputFormat
	for i := range state.Tasks {
		if state.Tasks[i].Status == "下载中" {
			state.Tasks[i].Status = "暂停中"
		}
		state.Tasks[i].Stage = ""
	}
	a.state.Tasks = state.Tasks
	a.trimHistoryLocked()
}

// saveLocked 把当前配置和任务列表交给后台写盘，调用方必须已持有 a.mu。
//
// 锁内只做序列化（拿到一份一致的快照），真正的写文件放到 saveWriter 所在的
// 后台 goroutine：原来在锁内写盘，历史一多每次要写几百 KB，期间所有下载线程的
// 进度回调都要排队等锁。
//
// 连续多次保存只写最后一份：pendingSave 只保留最新的快照，saveSignal 容量为 1，
// 后台来不及写时中间版本会被直接覆盖，写盘次数不会随调用次数线性增长。
func (a *App) saveLocked() {
	b, err := json.MarshalIndent(a.state, "", "  ")
	if err != nil {
		return
	}
	a.saveMu.Lock()
	a.pendingSave = b
	a.saveMu.Unlock()
	select {
	case a.saveSignal <- struct{}{}:
	default:
	}
}

// saveWriter 是后台写盘 goroutine，在 newApp 里启动，伴随程序整个生命周期。
func (a *App) saveWriter() {
	for range a.saveSignal {
		a.flushSave()
	}
}

// flushSave 把最新一份待写快照写入 tasks.json。
//
// 先拿 writeMu 再取 pendingSave：保证后开始的写入一定拿到更新的快照，
// 不会出现“新数据先写、旧数据后写把它盖掉”的情况。程序退出时 Run 会再调用
// 一次，把最后几秒的进度补写下去。
// 先写 .tmp 再 Rename：Windows 上 os.Rename 会直接替换已有文件，中途崩溃也不会
// 留下损坏的 JSON。所有错误都被忽略，最坏结果是丢失一次进度记录。
func (a *App) flushSave() {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	a.saveMu.Lock()
	b := a.pendingSave
	a.pendingSave = nil
	a.saveMu.Unlock()
	if b == nil {
		return
	}
	tmp := a.statePath + ".tmp"
	if os.WriteFile(tmp, b, 0600) != nil {
		return
	}
	_ = os.Rename(tmp, a.statePath)
}

// downloadLimitsLocked 返回当前生效的同时任务数、分片并发数和重试次数，调用方必须持有 a.mu。
func (a *App) downloadLimitsLocked() (concurrent, workers, retries int) {
	concurrent, workers, retries = a.state.MaxConcurrent, a.state.SegmentWorkers, a.state.Retries
	if concurrent <= 0 {
		concurrent = defaultMaxConcurrent
	}
	if workers <= 0 {
		workers = defaultSegmentWorkers
	}
	if retries <= 0 {
		retries = defaultRetries
	}
	return concurrent, workers, retries
}

// trimHistoryLocked 把历史记录控制在 maxHistoryTasks 条以内，按更新时间删掉最旧的，
// 调用方必须持有 a.mu。只删记录，不删视频文件。
func (a *App) trimHistoryLocked() {
	var idx []int
	for i, t := range a.state.Tasks {
		if isHistoryTask(t.Status) {
			idx = append(idx, i)
		}
	}
	if len(idx) <= maxHistoryTasks {
		return
	}
	sort.Slice(idx, func(x, y int) bool {
		return a.state.Tasks[idx[x]].UpdatedAt.Before(a.state.Tasks[idx[y]].UpdatedAt)
	})
	drop := make(map[int]bool, len(idx)-maxHistoryTasks)
	for _, i := range idx[:len(idx)-maxHistoryTasks] {
		drop[i] = true
	}
	kept := make([]task, 0, len(a.state.Tasks)-len(drop))
	for i, t := range a.state.Tasks {
		if !drop[i] {
			kept = append(kept, t)
		}
	}
	a.state.Tasks = kept
}

// buildHLSHeaders 为 Go 下载核心构造请求头。
//
// 为什么要单独做这件事：Go 核心（internal/hls）默认只发一个自带的 UA，
// 而很多站点靠 Referer 做防盗链、靠 Cookie 校验登录态。N_m3u8DL-CLI 的
// --headers 就是这个用途，这里把它补齐。
//
// 三个来源合并，后写入的优先：
//   - User-Agent：用户填的浏览器 UA，留空则用下面的默认值；
//   - Referer：防盗链参考页，留空不发送；
//   - Cookie：从 cookies.txt 里按目标域名过滤后拼成一行。
//
// 默认 UA 故意保留带 Mozilla/5.0 前缀的浏览器样式，而不是 "HLSGo/x.y"：
// 后者等于向服务器自报"我不是浏览器"，会被简单的 UA 黑名单直接拦掉。
func (a *App) buildHLSHeaders(target *url.URL) http.Header {
	a.mu.Lock()
	userAgent := strings.TrimSpace(a.state.UserAgent)
	referer := strings.TrimSpace(a.state.Referer)
	cookiesFile := a.state.CookiesFile
	a.mu.Unlock()

	h := make(http.Header)
	if userAgent == "" {
		userAgent = defaultBrowserUA
	}
	h.Set("User-Agent", userAgent)
	h.Set("Accept", "*/*")
	h.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	if referer != "" {
		h.Set("Referer", referer)
		// Origin 只在能从 Referer 里解析出合法 scheme://host 时才发，
		// 否则 Set("Origin", "") 会产生一个值为空串的头，有些服务器
		// 会把它当成非法 CORS 请求直接拒绝。
		if origin := originOf(referer); origin != "" {
			h.Set("Origin", origin)
		}
	}
	if target != nil && cookiesFile != "" {
		if cookie := cookieHeaderForFile(cookiesFile, target.Hostname()); cookie != "" {
			h.Set("Cookie", cookie)
		}
	}
	return h
}

// startQueue 按“同时下载任务数”设置启动等待中的任务。
//
// 调度方式是“补位”而不是常驻循环：每次调用都在锁内数一下正在下载的任务数，
// 不够上限就从队列前面挑“等待中”的任务启动，每个任务一个 goroutine（runTask）。
// 任务结束后 runTask 会再调用一次 startQueue，把空出来的位置补上。
// 因此新增任务、继续暂停的任务、调大并发数之后调用它即可，重复调用是安全的。
//
// 跳过仍在 active 里的任务：用户刚点暂停又马上点继续时，上一轮下载可能还在收尾，
// 此时再开一个 goroutine 会让两个下载同时写同一个工作目录。等上一轮退出后，
// 它的 runTask 会调用 startQueue 把这个任务接上。
func (a *App) startQueue() {
	a.mu.Lock()
	limit, _, _ := a.downloadLimitsLocked()
	launched := 0
	for i := range a.state.Tasks {
		if len(a.active) >= limit {
			break
		}
		if a.state.Tasks[i].Status != "等待中" {
			continue
		}
		id := a.state.Tasks[i].ID
		if _, busy := a.active[id]; busy {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		a.active[id] = cancel
		a.state.Tasks[i].Status = "下载中"
		a.state.Tasks[i].Stage = ""
		a.state.Tasks[i].Leftovers = nil
		a.state.Tasks[i].UpdatedAt = time.Now()
		launched++
		go a.runTask(ctx, cancel, a.state.Tasks[i])
	}
	if launched > 0 {
		a.saveLocked()
	}
	a.mu.Unlock()
	if launched > 0 {
		a.notify()
	}
}

// runTask 执行一个任务并根据结果更新状态，结束后释放并发名额、补位下一个任务。
//
// 结果判定与原来一致：被用户暂停/取消的保持原状；成功则置为已完成并把 Done
// 对齐到 Total；失败则记录错误信息。每个任务结束都会写盘、刷新界面，
// 并顺手把超出上限的旧历史记录裁掉。
func (a *App) runTask(ctx context.Context, cancel context.CancelFunc, t task) {
	err := a.downloadTask(ctx, t)
	cancel()
	a.mu.Lock()
	for i := range a.state.Tasks {
		if a.state.Tasks[i].ID != t.ID {
			continue
		}
		cur := &a.state.Tasks[i]
		status := cur.Status
		cur.Stage = ""
		if status == "暂停中" || status == "已取消" || (status == "等待中" && errors.Is(err, context.Canceled)) {
			// 用户主动暂停/取消（或暂停后又点了继续）：保持用户设定的状态。
		} else if err != nil {
			cur.Status = "失败"
			cur.Error = err.Error()
			a.logTask(*cur, "error", "下载失败：%s", err.Error())
		} else {
			cur.Status = "已完成"
			cur.Done = cur.Total
			msg := "下载完成：" + cur.Output
			if cur.Note != "" {
				msg += "（" + cur.Note + "）"
			}
			a.logTask(*cur, "info", "%s", msg)
			if n := len(cur.Leftovers); n > 0 {
				a.logTask(*cur, "warn", "有 %d 个临时文件没删掉，需要手动删除：%s", n, strings.Join(cur.Leftovers, "；"))
			}
		}
		cur.UpdatedAt = time.Now()
		break
	}
	delete(a.active, t.ID)
	delete(a.meters, t.ID)
	a.trimHistoryLocked()
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
	a.startQueue()
}

// downloadTask 执行单个任务，按 UseYTDLP 选择下载路径。
//
// 两条路径：
//   - yt-dlp：直接交给 tools.DownloadWithYTDLP，它负责合并音视频和封装；
//   - Go 核心：先用 ResolveHLSFormat 把链接重新解析成具体流地址
//     （格式地址通常有时效性，不能复用解析阶段拿到的 URL），
//     再调用 hls.Download，分片并发数和重试次数取自设置页。
//
// 进度回调只做两件事：在锁内更新任务进度和测速器，按 progressPersistInterval
// 节流写盘。界面由网页每隔一小段时间来拉取最新状态，这里不需要通知界面重画。
//
// 失败时会把 yt-dlp 的原始报错经过 explainYTDLPError 翻译，让 Cookie 类问题有明确的
// 操作指引；用户暂停/取消导致的退出直接返回 ctx.Err()，以免被当成普通错误误判为“失败”。
func (a *App) downloadTask(ctx context.Context, t task) error {
	a.mu.Lock()
	toolSet := a.toolSet
	proxyURL := a.state.ProxyURL
	toolSet.YTDLP.CookiesFromBrowser = a.state.BrowserCookies
	toolSet.YTDLP.CookiesFile = a.state.CookiesFile
	toolSet.YTDLP.UserAgent = a.state.UserAgent
	_, workers, retries := a.downloadLimitsLocked()
	a.meters[t.ID] = &speedMeter{}
	a.mu.Unlock()
	toolSet.YTDLP.Proxy = proxyURL
	logf := a.taskLogger(t)
	toolSet.YTDLP.Log = logf
	method := "Go 分片下载"
	if t.UseYTDLP {
		method = "yt-dlp"
	}
	a.logTask(t, "info", "开始下载：%s，格式 %s，方式 %s，保存到 %s", t.Source, strings.ToUpper(normalizeFormat(t.OutputFormat)), method, t.Output)
	if proxyURL != "" {
		a.logTask(t, "info", "使用代理 %s", proxyURL)
	}
	setStage := func(stage string) {
		a.mu.Lock()
		for i := range a.state.Tasks {
			if a.state.Tasks[i].ID == t.ID {
				if a.state.Tasks[i].Stage != stage {
					a.state.Tasks[i].Stage = stage
					a.state.Tasks[i].UpdatedAt = time.Now()
				}
				break
			}
		}
		a.mu.Unlock()
		a.notify()
	}
	addLeftover := func(path string) {
		a.mu.Lock()
		for i := range a.state.Tasks {
			if a.state.Tasks[i].ID == t.ID {
				a.state.Tasks[i].Leftovers = append(a.state.Tasks[i].Leftovers, path)
				break
			}
		}
		a.saveLocked()
		a.mu.Unlock()
		a.notify()
	}
	if t.UseYTDLP {
		lastPersist := time.Now()
		res, err := tools.DownloadWithYTDLP(ctx, toolSet.YTDLP, t.Source, t.YTDLPFormat, t.Output, toolSet.FFmpeg, t.MaxHeight, func(done, total int64) {
			a.mu.Lock()
			for i := range a.state.Tasks {
				if a.state.Tasks[i].ID == t.ID {
					a.state.Tasks[i].Done = int(done)
					a.state.Tasks[i].Total = int(total)
					a.state.Tasks[i].UpdatedAt = time.Now()
					break
				}
			}
			if m := a.meters[t.ID]; m != nil {
				m.sampleBytes(done, total)
			}
			if done >= total || time.Since(lastPersist) >= progressPersistInterval {
				a.saveLocked()
				lastPersist = time.Now()
			}
			a.mu.Unlock()
			a.notify()
		}, setStage)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New(explainYTDLPError(err.Error(), toolSet.YTDLP))
		}
		for _, path := range res.Leftovers {
			addLeftover(path)
		}
		// yt-dlp 实际保存的文件和预期不同时（例如 TS 转换失败退回 MP4），把任务的路径和说明改过来，
		// 这样“打开所在文件夹”能选中真正的文件。
		if (res.Path != "" && res.Path != t.Output) || res.Note != "" {
			a.mu.Lock()
			for i := range a.state.Tasks {
				if a.state.Tasks[i].ID == t.ID {
					if res.Path != "" {
						a.state.Tasks[i].Output = res.Path
					}
					a.state.Tasks[i].Note = res.Note
					break
				}
			}
			a.saveLocked()
			a.mu.Unlock()
			a.notify()
		}
		return nil
	}
	stream, err := tools.ResolveHLSFormat(ctx, toolSet.YTDLP, t.Source, t.FormatID, t.MaxHeight)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.logTask(t, "error", "重新解析链接失败：%v", err)
		return err
	}
	if stream.URL == "" {
		stream.URL = t.Source
	}
	a.logTask(t, "info", "视频流地址：%s（%d 条并发，失败最多重试 %d 次）", stream.URL, workers, retries)
	lastPersist := time.Now()
	// 用最终的分片地址构造请求头：Cookie 要按真实目标域名过滤，
	// 而 stream.URL 的域名可能和用户粘贴的页面地址不同（CDN 独立域名）。
	headers := a.buildHLSHeaders(parseURLQuietly(stream.URL))
	return hls.Download(ctx, hls.Options{URL: stream.URL, Output: t.Output, WorkDir: t.Output + ".work", Headers: headers, Workers: workers, Retries: retries, MaxHeight: t.MaxHeight, FFmpegPath: toolSet.FFmpeg, Proxy: proxyURL, Log: logf, OnLeftover: func(path string, _ error) { addLeftover(path) }, Progress: func(p hls.Progress) {
		a.mu.Lock()
		changed := false
		for i := range a.state.Tasks {
			if a.state.Tasks[i].ID == t.ID {
				if a.state.Tasks[i].Stage != p.Stage {
					a.state.Tasks[i].Stage = p.Stage
					changed = true
				}
				if a.state.Tasks[i].Done != p.Done || a.state.Tasks[i].Total != p.Total {
					a.state.Tasks[i].Done = p.Done
					a.state.Tasks[i].Total = p.Total
					a.state.Tasks[i].UpdatedAt = time.Now()
					changed = true
				}
				break
			}
		}
		if m := a.meters[t.ID]; m != nil {
			m.sampleSegments(p.Done, p.Total, p.Bytes)
		}
		// 每秒的心跳回调只带来新的字节数（用于测速），分片数没变就不写盘。
		if changed && (p.Done >= p.Total || time.Since(lastPersist) >= progressPersistInterval) {
			a.saveLocked()
			lastPersist = time.Now()
		}
		a.mu.Unlock()
		a.notify()
	}})
}

// pauseTask 请求暂停正在下载的任务。
//
// 先把状态改成"暂停中"，再取消 context：顺序很重要，因为调度协程在
// 下载返回后会读取状态字段来判断这是"用户暂停"还是"真的失败"。
// 若先取消再改状态，存在被误判为失败的竞态窗口。
//
// 已下载的分片会保留在工作目录，继续时会自动跳过。
func (a *App) pauseTask(id string) {
	a.mu.Lock()
	for i := range a.state.Tasks {
		if a.state.Tasks[i].ID == id && a.state.Tasks[i].Status == "下载中" {
			if a.state.Tasks[i].Stage != "" {
				// 合并、转换格式通常几十秒就结束，中途暂停下次也要从头合并，所以不允许暂停，只能取消。
				break
			}
			a.logTask(a.state.Tasks[i], "info", "用户暂停")
			a.state.Tasks[i].Status = "暂停中"
			a.state.Tasks[i].UpdatedAt = time.Now()
			if cancel, ok := a.active[id]; ok {
				cancel()
			}
			break
		}
	}
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
}

// resumeTask 把暂停中的任务放回等待队列并尝试启动调度。
//
// 恢复不是"就地续传"，而是重新排队：调度协程会重新解析链接并读取
// resume.json 跳过已完成分片。这样恢复逻辑与首次下载完全一致，
// 少一条分支也就少一类状态不一致的可能。
func (a *App) resumeTask(id string) {
	a.mu.Lock()
	for i := range a.state.Tasks {
		if a.state.Tasks[i].ID == id && a.state.Tasks[i].Status == "暂停中" {
			a.logTask(a.state.Tasks[i], "info", "用户继续下载")
			a.state.Tasks[i].Status = "等待中"
			a.state.Tasks[i].Error = ""
			a.state.Tasks[i].UpdatedAt = time.Now()
			break
		}
	}
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
	a.startQueue()
}

// cancelTask 取消一个尚未结束的任务。
//
// 与暂停的区别是终态：取消后任务进入"已取消"并移到历史页签，
// 不会再被调度。正在下载的任务会立即收到 context 取消，
// 已写入的分片文件保留在磁盘上，需要时可用"打开目录"手动清理。
func (a *App) cancelTask(id string) {
	a.mu.Lock()
	for i := range a.state.Tasks {
		if a.state.Tasks[i].ID == id && (a.state.Tasks[i].Status == "等待中" || a.state.Tasks[i].Status == "暂停中" || a.state.Tasks[i].Status == "下载中") {
			a.logTask(a.state.Tasks[i], "info", "用户取消（状态：%s）", a.state.Tasks[i].Status)
			a.state.Tasks[i].Status = "已取消"
			a.state.Tasks[i].Stage = ""
			a.state.Tasks[i].UpdatedAt = time.Now()
			if cancel, ok := a.active[id]; ok {
				cancel()
			}
			break
		}
	}
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
}

// deleteHistoryTask 删除一条历史记录。
//
// 只删除终态任务：即使传入的 ID 属于进行中的任务也会被忽略，
// 避免误删正在下载的任务导致调度协程找不到目标。
// 这里复用底层切片做原地过滤，并把结果重新赋给 a.state.Tasks。
func (a *App) deleteHistoryTask(id string) {
	a.mu.Lock()
	filtered := a.state.Tasks[:0]
	for _, t := range a.state.Tasks {
		if t.ID == id && isHistoryTask(t.Status) {
			continue
		}
		filtered = append(filtered, t)
	}
	a.state.Tasks = filtered
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
}

// clearHistory 删除全部历史记录，保留进行中的任务。
// 只影响任务记录，不会删除磁盘上的视频文件或工作目录。
func (a *App) clearHistory() {
	a.mu.Lock()
	filtered := a.state.Tasks[:0]
	for _, t := range a.state.Tasks {
		if !isHistoryTask(t.Status) {
			filtered = append(filtered, t)
		}
	}
	a.state.Tasks = filtered
	a.saveLocked()
	a.mu.Unlock()
	a.notify()
}

// toolSource 用一个短词说明工具是从哪里找到的。
func (a *App) toolSource(path string, pip bool, override string) string {
	if pip {
		return "pip 安装"
	}
	if override != "" && strings.EqualFold(filepath.Clean(path), filepath.Clean(override)) {
		return "手动指定"
	}
	bin := filepath.Join(a.rootDir, "bin")
	if rel, err := filepath.Rel(bin, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "项目 bin 目录"
	}
	return "系统 PATH"
}
