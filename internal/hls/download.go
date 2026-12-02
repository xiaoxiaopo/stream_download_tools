package hls

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// resumeFlushInterval 是 resume.json 的定时写盘间隔。
//
// 原来每完成一个分片就重写整个记录：几百个分片就是几百次全量序列化加写盘，
// 而且每次都在锁内进行，写盘期间所有 worker 都被挡住。
// 改成脏标记加定时落盘后，写盘次数只与下载时长有关，与分片数解耦。
const resumeFlushInterval = 2 * time.Second

// Download 下载一个 HLS 点播（VOD）播放列表并写出最终视频文件。
//
// 完整流程：
//  1. 校验参数：Output 必填且不得已存在，URL 必须是 http/https，
//     非 .ts 输出必须有 FFmpegPath；
//  2. 抓取播放列表；若为主播放列表，按 MaxHeight 选变体后再次抓取；
//  3. 解析媒体播放列表，要求带 EXT-X-ENDLIST（live 流直接报错）；
//  4. 读取/校验 resume.json，已完成分片会被跳过，实现断点续传；
//  5. 下载 EXT-X-MAP 初始化段（fMP4）；
//  6. 用 Workers 个 goroutine 并发下载剩余分片，进度按 resumeFlushInterval 定时落盘；
//  7. 按顺序合并分片；.ts 直接移动到输出位置，其它格式交给 FFmpeg 重新封装。
//
// 错误语义：任一分片失败即整体失败并返回第一个错误，但不会中断其它
// 已在运行的分片；ctx 被取消时返回 ctx.Err()。
//
// 副作用：下载过程中会在 WorkDir 留下分片文件、resume.json 和 merged.ts，用于断点续传；
// 成功后默认清理这些文件并删除空的 WorkDir（Options.KeepWorkDir 为 true 时保留）。
// 失败、暂停或取消时一律保留，下次可以接着下。
func Download(ctx context.Context, opt Options) error {
	if opt.Output == "" {
		return errors.New("output path is required")
	}
	if _, err := os.Stat(opt.Output); err == nil {
		return fmt.Errorf("output file already exists; refusing to overwrite: %s", opt.Output)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check output file: %w", err)
	}
	if !strings.EqualFold(filepath.Ext(opt.Output), ".ts") && opt.FFmpegPath == "" {
		return fmt.Errorf("output extension %q requires --ffmpeg for remuxing", filepath.Ext(opt.Output))
	}
	if opt.Workers < 1 {
		opt.Workers = 1
	}
	if opt.Retries < 0 {
		opt.Retries = 0
	}
	parsed, err := url.Parse(opt.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errors.New("url must be an http or https URL")
	}
	if err := os.MkdirAll(filepath.Dir(opt.Output), 0755); err != nil {
		return err
	}
	if opt.WorkDir == "" {
		opt.WorkDir = opt.Output + ".work"
	}
	if err := os.MkdirAll(opt.WorkDir, 0755); err != nil {
		return err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if strings.TrimSpace(opt.Proxy) != "" {
		proxy, parseErr := url.Parse(strings.TrimSpace(opt.Proxy))
		if parseErr != nil || proxy.Host == "" || (proxy.Scheme != "http" && proxy.Scheme != "https" && proxy.Scheme != "socks5" && proxy.Scheme != "socks5h") {
			return errors.New("代理地址无效：请使用 http://、https:// 或 socks5:// 地址")
		}
		transport.Proxy = http.ProxyURL(proxy)
	}
	// 不设整体 Timeout：它会把"下载完整个分片"的时间也算进去，网速慢时大分片永远下不完。
	// 改成两段式超时：等响应头最多 responseHeaderTimeout；开始传输以后，
	// 由 fetchSegmentOnce 的看门狗在"连续 stallTimeout 没收到数据"时才判定超时。
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	client := &http.Client{Transport: transport}
	f := &fetcher{client: client, headers: opt.Headers.Clone(), retries: opt.Retries, workDir: opt.WorkDir, keys: make(map[string][]byte), log: opt.Log}
	if f.headers == nil {
		f.headers = make(http.Header)
	}

	manifest, err := f.get(ctx, opt.URL, "")
	if err != nil {
		return fmt.Errorf("fetch playlist: %w", err)
	}
	manifestURL := opt.URL
	if variantURL, isMaster, err := parseMaster(manifest, parsed, opt.MaxHeight); err != nil {
		return err
	} else if isMaster {
		manifestURL = variantURL
		manifest, err = f.get(ctx, manifestURL, "")
		if err != nil {
			return fmt.Errorf("fetch selected variant playlist: %w", err)
		}
	}
	base, _ := url.Parse(manifestURL)
	p, err := parseMedia(manifest, base)
	if err != nil {
		return err
	}
	if !p.EndList {
		return errors.New("live HLS playlists are not yet supported; a finite playlist with EXT-X-ENDLIST is required")
	}
	// fMP4 分片（带 EXT-X-MAP）拼起来是 MP4 数据，不能直接当 TS 用，
	// 要由 FFmpeg 换成 TS 封装；没有 FFmpeg 时只能报错。
	if p.InitURI != "" && strings.EqualFold(filepath.Ext(opt.Output), ".ts") && opt.FFmpegPath == "" {
		return errors.New("这个视频是 fMP4 分片，保存为 TS 需要 FFmpeg 转换；请先在设置里准备好 FFmpeg，或改选 MP4 / MKV")
	}

	statePath := filepath.Join(opt.WorkDir, "resume.json")
	state, err := loadState(statePath, manifestURL, p.InitURI, p.Segments)
	if err != nil {
		return err
	}
	if p.InitURI != "" {
		initPath := filepath.Join(opt.WorkDir, "init.bin")
		initData, err := f.get(ctx, p.InitURI, "")
		if err != nil {
			return fmt.Errorf("fetch HLS initialization section: %w", err)
		}
		if err := os.WriteFile(initPath+".tmp", initData, 0600); err != nil {
			return err
		}
		if err := replaceFile(initPath+".tmp", initPath); err != nil {
			return err
		}
	}
	var mu sync.Mutex
	completedCount := 0
	for _, done := range state.Completed {
		if done {
			completedCount++
		}
	}
	if opt.Progress != nil {
		opt.Progress(Progress{Done: completedCount, Total: len(p.Segments)})
	}
	// dirty 表示"自上次写盘以来有分片完成"，由 mu 保护。
	// flushState 只在锁内拷贝一份 Completed，序列化和写盘都在锁外完成，
	// 这样写盘期间 worker 仍能继续下载，不会被几毫秒的 IO 卡住。
	dirty := false
	flushState := func() {
		mu.Lock()
		if !dirty {
			mu.Unlock()
			return
		}
		dirty = false
		snapshot := state
		snapshot.Completed = append([]bool(nil), state.Completed...)
		mu.Unlock()
		// 写盘失败刻意不处理：分片文件已经在磁盘上，下次启动 loadState
		// 会按文件存在性重建记录，最坏情况只是重新下载已完成的片段。
		_ = saveState(statePath, snapshot)
	}
	// 定时落盘，让写盘次数与下载时长挂钩，而不是与分片数挂钩。
	flushStop := make(chan struct{})
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		ticker := time.NewTicker(resumeFlushInterval)
		defer ticker.Stop()
		// 进度心跳：大分片下载期间没有分片完成，也每秒上报一次已收字节数，
		// 让界面上的速度和剩余时间持续更新，而不是卡住直到下一个分片下完。
		progressTicker := time.NewTicker(progressHeartbeat)
		defer progressTicker.Stop()
		for {
			select {
			case <-flushStop:
				return
			case <-ticker.C:
				flushState()
			case <-progressTicker.C:
				if opt.Progress != nil {
					mu.Lock()
					count := completedCount
					mu.Unlock()
					opt.Progress(Progress{Done: count, Total: len(p.Segments), Bytes: f.bytes.Load()})
				}
			}
		}
	}()
	jobs := make(chan job)
	results := make(chan result, opt.Workers)
	var workers sync.WaitGroup
	for w := 0; w < opt.Workers; w++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := range jobs {
				mu.Lock()
				alreadyDone := state.Completed[j.index]
				mu.Unlock()
				if alreadyDone {
					results <- result{index: j.index}
					continue
				}
				path := filepath.Join(opt.WorkDir, fmt.Sprintf("segment-%08d.bin", j.index))
				err := f.downloadSegment(ctx, j.index, j.seg, path)
				if err == nil {
					mu.Lock()
					state.Completed[j.index] = true
					dirty = true
					completedCount++
					count := completedCount
					mu.Unlock()
					if opt.Progress != nil {
						opt.Progress(Progress{Done: count, Total: len(p.Segments), Bytes: f.bytes.Load()})
					}
				}
				results <- result{index: j.index, err: err}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for i, seg := range p.Segments {
			mu.Lock()
			done := state.Completed[i]
			mu.Unlock()
			if done {
				continue
			}
			select {
			case jobs <- job{index: i, seg: seg}:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { workers.Wait(); close(results) }()
	var firstErr error
	for res := range results {
		if res.err != nil && firstErr == nil {
			firstErr = res.err
		}
	}
	// 停掉定时写盘并补最后一次：成功和失败都要落盘，
	// 否则已经下好的分片在下次启动时会被当成未完成而重下。
	close(flushStop)
	<-flushDone
	flushState()
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	report := func(stage string) {
		if opt.Progress != nil {
			opt.Progress(Progress{Done: len(p.Segments), Total: len(p.Segments), Bytes: f.bytes.Load(), Stage: stage})
		}
	}
	report("merging")
	f.logf("info", "%d 个分片已全部下载，开始合并", len(p.Segments))
	merged := filepath.Join(opt.WorkDir, "merged.ts")
	if err := concatenate(opt.WorkDir, merged, len(p.Segments), p.InitURI != ""); err != nil {
		return err
	}
	if strings.EqualFold(filepath.Ext(opt.Output), ".ts") && p.InitURI == "" {
		// 合并结果直接"挪"到输出位置，而不是再复制一份：同一个盘上几乎瞬间完成，也不多占空间。
		if err := moveNoReplace(merged, opt.Output); err != nil {
			return err
		}
	} else {
		if opt.FFmpegPath == "" {
			return fmt.Errorf("output extension %q requires --ffmpeg for remuxing", filepath.Ext(opt.Output))
		}
		ext := filepath.Ext(opt.Output)
		remuxOutput := filepath.Join(opt.WorkDir, "remux"+ext)
		_ = os.Remove(remuxOutput)
		defer os.Remove(remuxOutput)
		args := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", merged, "-c", "copy"}
		lowerExt := strings.ToLower(ext)
		if lowerExt == ".m4a" || lowerExt == ".ts" {
			// 仅音频要把声音单独取出来，fMP4 存成 TS 要换盒子：这两种都算“转换格式”。
			report("converting")
		}
		if lowerExt == ".m4a" {
			// 仅音频：丢掉画面，声音原样复制。
			args = append(args, "-vn")
		}
		if lowerExt == ".mp4" || lowerExt == ".mov" || lowerExt == ".m4a" {
			args = append(args, "-movflags", "+faststart")
		}
		args = append(args, remuxOutput)
		cmd := exec.CommandContext(ctx, opt.FFmpegPath, args...)
		if output, err := cmd.CombinedOutput(); err != nil {
			f.logf("error", "FFmpeg 封装失败：%v：%s", err, strings.TrimSpace(string(output)))
			return fmt.Errorf("ffmpeg remux failed: %w: %s", err, strings.TrimSpace(string(output)))
		}
		if err := moveNoReplace(remuxOutput, opt.Output); err != nil {
			return err
		}
	}
	// 成功后清理工作目录：分片、merged.ts、resume.json 都已经没用了，
	// 留着会让一个视频在硬盘上占约三份空间。失败、暂停、取消走不到这里，会保留以便续传。
	if !opt.KeepWorkDir {
		for _, lf := range cleanupWorkDir(opt.WorkDir, len(p.Segments)) {
			f.logf("warn", "临时文件删不掉（已重试 6 次，可能被杀毒软件或其他程序占用），请手动删除：%s（%v）", lf.path, lf.err)
			if opt.OnLeftover != nil {
				opt.OnLeftover(lf.path, lf.err)
			}
		}
	}
	f.logf("info", "已保存到 %s", opt.Output)
	return nil
}

// loadState 读取断点续传记录，并在记录不适用时重建。
//
// 重建条件（任一成立即视为旧记录失效）：文件不存在、JSON 解析失败、
// Version 不匹配、Source/InitURI 变化、分片身份列表不一致、Completed 长度不符。
// 即使记录通过校验，也会逐个确认对应分片文件仍存在于磁盘，
// 缺失的分片会被重置为未完成，避免用残缺数据合并出损坏视频。
//
// 无论走哪条路径，返回前都会把最新状态写回磁盘。
func loadState(path, source, initURI string, segments []segment) (resumeState, error) {
	state := resumeState{Version: 1, Source: source, InitURI: initURI, Segments: make([]string, len(segments)), Completed: make([]bool, len(segments))}
	for i, s := range segments {
		state.Segments[i] = segmentIdentity(s)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, saveState(path, state)
	}
	if err != nil {
		return state, err
	}
	var old resumeState
	if json.Unmarshal(data, &old) != nil || old.Version != state.Version || old.Source != source || old.InitURI != initURI || !equalStrings(old.Segments, state.Segments) || len(old.Completed) != len(segments) {
		return state, saveState(path, state)
	}
	state.Completed = old.Completed
	for i, done := range state.Completed {
		if done {
			if _, err := os.Stat(filepath.Join(filepath.Dir(path), fmt.Sprintf("segment-%08d.bin", i))); err != nil {
				state.Completed[i] = false
			}
		}
	}
	return state, saveState(path, state)
}

// saveState 以"写临时文件再替换"的方式持久化续传记录。
//
// 直接覆盖原文件在写入中途崩溃时会留下半截 JSON，导致下次启动丢掉全部
// 进度；临时文件 + replaceFile 可以把这个窗口压缩到重命名这一步。
// 文件权限固定为 0600，因为记录里包含视频源地址。
func saveState(path string, state resumeState) error {
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return replaceFile(tmp, path)
}

// replaceFile 用 src 覆盖 dst。
//
// 先删除目标再重命名，因此不是原子操作：删除成功而重命名失败的瞬间，
// 目标文件会处于不存在状态。调用方总是先把数据写到临时文件，
// 所以最坏情况是丢失一次进度写入，不会留下损坏文件。
func replaceFile(src, dst string) error {
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(src, dst)
}

// equalStrings 逐元素比较两个字符串切片，用于校验分片身份列表是否一致。
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// maxGetBytes 是 get 允许读入内存的响应体上限。
//
// get 只用于播放列表、初始化段和 AES 密钥，正常都在几百 KB 以内。
// 设上限是为了防止异常或恶意服务器用一个巨大响应体把进程内存吃光：
// io.ReadAll 没有内建限制，会一直读到连接结束为止。
const maxGetBytes = 8 << 20

// defaultUserAgent 是调用方没有提供 User-Agent 时使用的兜底值。
//
// 这里刻意用浏览器样式的串而不是 "HLSGo/x.y"：后者等于在请求里自报
// "我是下载器"，很多站点的 UA 黑名单会直接回 403。真正希望控制 UA 的
// 调用方（例如界面层）应该通过 Options.Headers 显式传入。
const defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// withDefaults 返回请求头副本，并补齐 User-Agent 与 Accept。
//
// 关键点：调用方传入的 User-Agent 优先级最高。早期版本在这里无条件写
// "HLSGo/0.1"，会把界面层配置的浏览器 UA 覆盖掉，导致抓包时看到的是
// 非浏览器身份。现在只有确实缺失时才填默认值。
func (f *fetcher) withDefaults() http.Header {
	h := f.headers.Clone()
	if h == nil {
		h = make(http.Header)
	}
	if h.Get("User-Agent") == "" {
		h.Set("User-Agent", defaultUserAgent)
	}
	if h.Get("Accept") == "" {
		h.Set("Accept", "*/*")
	}
	return h
}

// get 发起一次带重试的 GET 请求并把响应体完整读入内存。
//
// 用于播放列表、初始化段和 AES 密钥这类小文件，每次尝试最多 smallRequestTimeout。
// 重试策略见 isRetryable / retryDelay：403、404 这类"服务器明确拒绝"的错误直接失败，
// 429 和 5xx 按 Retry-After 或指数退避（带随机抖动）重试，最大重试次数为 f.retries。
//
// 响应体上限为 maxGetBytes，超出即判为失败，因此它不适合下载大文件——
// 分片请走 downloadSegment，那条路径是流式写盘的。
func (f *fetcher) get(ctx context.Context, rawURL, byteRange string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		body, err := f.getOnce(ctx, rawURL, byteRange)
		if err == nil {
			if attempt > 0 {
				f.logf("info", "请求 %s 第 %d 次尝试成功", rawURL, attempt+1)
			}
			return body, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !isRetryable(err) || attempt >= f.retries {
			f.logf("error", "请求 %s 失败：%s", rawURL, explainErr(err))
			return nil, err
		}
		delay := retryDelay(attempt, err)
		f.logf("warn", "请求 %s 第 %d 次失败：%s，%.1f 秒后重试", rawURL, attempt+1, explainErr(err), delay.Seconds())
		if err := sleepCtx(ctx, delay); err != nil {
			return nil, err
		}
	}
}

// getOnce 执行一次 GET（不重试），状态码只接受 200 和 206（206 用于带 Range 的请求）。
func (f *fetcher) getOnce(ctx context.Context, rawURL, byteRange string) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, smallRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &permanentError{err}
	}
	req.Header = f.withDefaults()
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, newStatusError(resp, rawURL)
	}
	// 两层限制：先看 Content-Length 快速拒绝（省流量），
	// 再用 LimitReader 兜住分块传输或谎报长度的情况。
	// 多读 1 字节是为了区分"刚好等于上限"和"超过上限"。
	if resp.ContentLength > maxGetBytes {
		return nil, &permanentError{fmt.Errorf("response body too large (%d bytes) for %s", resp.ContentLength, rawURL)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGetBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxGetBytes {
		return nil, &permanentError{fmt.Errorf("response body exceeds %d MiB limit for %s", maxGetBytes>>20, rawURL)}
	}
	return body, nil
}

// downloadSegment 下载单个分片到 path，必要时就地解密。
//
// 执行顺序：
//  1. 按重试策略（见 isRetryable / retryDelay）调用 fetchSegmentOnce，
//     把响应体流式写入 <path>.cipher.tmp（避免分片整体驻留内存）；
//  2. 未加密时直接把密文文件重命名为临时结果；
//  3. 已加密时用 AES-128-CBC 解密到 <path>.tmp，IV 缺省值由分片序号推导；
//  4. 用 replaceFile 把结果原子地放到 path，成功后 resume 才会标记完成。
//
// 中间文件统一使用 .tmp/.cipher.tmp 后缀，失败路径由 defer 清理密文文件，
// 不会污染分片目录，也不会让 loadState 误判为已完成。
func (f *fetcher) downloadSegment(ctx context.Context, index int, seg segment, path string) error {
	cipherPath := path + ".cipher.tmp"
	defer os.Remove(cipherPath)
	for attempt := 0; ; attempt++ {
		err := f.fetchSegmentOnce(ctx, seg, cipherPath)
		if err == nil {
			if attempt > 0 {
				f.logf("info", "分片 #%d 第 %d 次尝试成功", index+1, attempt+1)
			}
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryable(err) {
			f.logf("error", "分片 #%d 下载失败：%s。这类错误重试也没用，不再重试", index+1, explainErr(err))
			return err
		}
		if attempt >= f.retries {
			f.logf("error", "分片 #%d 下载失败：%s。已重试 %d 次，放弃", index+1, explainErr(err), f.retries)
			return err
		}
		delay := retryDelay(attempt, err)
		f.logf("warn", "分片 #%d 第 %d 次失败：%s，%.1f 秒后重试", index+1, attempt+1, explainErr(err), delay.Seconds())
		if err := sleepCtx(ctx, delay); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if seg.Key != nil {
		key, err := f.key(ctx, seg.Key.URI)
		if err != nil {
			return err
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return err
		}
		iv := seg.Key.IV
		if len(iv) == 0 {
			iv = make([]byte, aes.BlockSize)
			for i := 0; i < 8; i++ {
				iv[15-i] = byte(seg.Sequence >> (8 * i))
			}
		}
		if err := decryptAES128CBCFile(cipherPath, tmp, block, iv); err != nil {
			return err
		}
	} else {
		if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(cipherPath, tmp); err != nil {
			return err
		}
	}
	return replaceFile(tmp, path)
}

// fetchSegmentOnce 请求一次分片并流式写入 dst（不重试）。
//
// 超时判定是"停滞超时"而不是"总时长超时"：看门狗计时器每收到一批数据就重置，
// 只有连续 stallTimeout 没有任何数据到达时才取消本次请求。这样网速慢但一直在传的
// 大分片可以慢慢下完，真正卡死的连接也会在 stallTimeout 后被放弃并重试。
//
// 带字节范围的分片要求服务器返回 206；服务器忽略 Range 返回 200 时判为失败且不重试，
// 因为同一个服务器下次照样会忽略。
func (f *fetcher) fetchSegmentOnce(ctx context.Context, seg segment, dst string) error {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, seg.URI, nil)
	if err != nil {
		return &permanentError{err}
	}
	req.Header = f.withDefaults()
	if seg.HasRange {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", seg.RangeStart, seg.RangeStart+seg.RangeLength-1))
	}
	watchdog := time.AfterFunc(stallTimeout, cancel)
	defer watchdog.Stop()
	resp, err := f.client.Do(req)
	if err != nil {
		return stallError(ctx, reqCtx, err)
	}
	defer resp.Body.Close()
	validStatus := (!seg.HasRange && resp.StatusCode == http.StatusOK) || (seg.HasRange && resp.StatusCode == http.StatusPartialContent)
	if !validStatus {
		return newStatusError(resp, seg.URI)
	}
	file, err := os.Create(dst)
	if err != nil {
		return &permanentError{err}
	}
	_, copyErr := io.Copy(file, &stallReader{r: resp.Body, timer: watchdog, timeout: stallTimeout, counter: &f.bytes})
	closeErr := file.Close()
	if copyErr != nil {
		return stallError(ctx, reqCtx, copyErr)
	}
	if closeErr != nil {
		return &permanentError{closeErr}
	}
	return nil
}

// decryptAES128CBCFile 把 AES-128-CBC 加密的分片解密到 destination。
//
// 采用分块流式处理（每块最多 64KB），内存占用与分片大小无关。
// 只有最后 16 字节参与 PKCS#7 去填充，因此循环条件是 remaining > BlockSize；
// 每次 CryptBlocks 都会推进 CBC 内部链式状态，所以分块调用与一次性解密等价。
//
// 任何长度或填充异常都返回错误并删除未完成的输出文件，
// 避免把半截明文当成有效分片写进续传记录。
func decryptAES128CBCFile(source, destination string, block cipher.Block, iv []byte) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if info.Size() == 0 || info.Size()%aes.BlockSize != 0 {
		return errors.New("AES-128 segment has invalid ciphertext length")
	}
	output, err := os.Create(destination)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		output.Close()
		if !completed {
			os.Remove(destination)
		}
	}()
	decrypter := cipher.NewCBCDecrypter(block, iv)
	remaining := info.Size()
	const chunkLimit = 64 * 1024
	for remaining > aes.BlockSize {
		chunkSize := int64(chunkLimit)
		if chunkSize > remaining-aes.BlockSize {
			chunkSize = remaining - aes.BlockSize
		}
		chunkSize -= chunkSize % aes.BlockSize
		ciphertext := make([]byte, int(chunkSize))
		if _, err := io.ReadFull(input, ciphertext); err != nil {
			return err
		}
		plaintext := make([]byte, len(ciphertext))
		decrypter.CryptBlocks(plaintext, ciphertext)
		if _, err := output.Write(plaintext); err != nil {
			return err
		}
		remaining -= chunkSize
	}
	lastCiphertext := make([]byte, aes.BlockSize)
	if _, err := io.ReadFull(input, lastCiphertext); err != nil {
		return err
	}
	lastPlaintext := make([]byte, aes.BlockSize)
	decrypter.CryptBlocks(lastPlaintext, lastCiphertext)
	padding := int(lastPlaintext[len(lastPlaintext)-1])
	if padding < 1 || padding > aes.BlockSize {
		return errors.New("AES-128 segment has invalid PKCS#7 padding")
	}
	for _, value := range lastPlaintext[len(lastPlaintext)-padding:] {
		if int(value) != padding {
			return errors.New("AES-128 segment has invalid PKCS#7 padding")
		}
	}
	if _, err := output.Write(lastPlaintext[:aes.BlockSize-padding]); err != nil {
		return err
	}
	if err := output.Sync(); err != nil {
		return err
	}
	if err := output.Close(); err != nil {
		return err
	}
	completed = true
	return nil
}

// key 按 URI 获取并缓存 AES-128 密钥。
//
// 同一 URI 的密钥只会下载一次：先查缓存，未命中才发起请求，
// 下载后校验长度必须为 16 字节再写入缓存。多个 worker 可能同时未命中，
// 此时会有重复请求，但结果一致，属于可接受的权衡。
func (f *fetcher) key(ctx context.Context, rawURL string) ([]byte, error) {
	f.keyMu.Lock()
	cached, ok := f.keys[rawURL]
	f.keyMu.Unlock()
	if ok {
		return cached, nil
	}
	data, err := f.get(ctx, rawURL, "")
	if err != nil {
		return nil, fmt.Errorf("fetch AES key: %w", err)
	}
	if len(data) != aes.BlockSize {
		return nil, fmt.Errorf("AES-128 key must be 16 bytes, got %d", len(data))
	}
	f.keyMu.Lock()
	f.keys[rawURL] = data
	f.keyMu.Unlock()
	return data, nil
}

// segmentIdentity 生成用于续传校验的分片指纹串。
//
// 指纹包含地址、序号、字节范围和密钥信息。播放列表内容变化（例如换源、
// 调整分片切分、轮换密钥）时指纹随之改变，resume.json 会被判为失效，
// 从而避免把旧分片拼进新视频。
func segmentIdentity(s segment) string {
	keyURI, iv := "", ""
	if s.Key != nil {
		keyURI = s.Key.URI
		iv = fmt.Sprintf("%x", s.Key.IV)
	}
	return fmt.Sprintf("%s|%d|%t|%d|%d|%s|%s", s.URI, s.Sequence, s.HasRange, s.RangeStart, s.RangeLength, keyURI, iv)
}

// concatenate 按序号把全部分片顺序拼接成一个文件。
//
// hasInit 为 true 时先写入 init.bin，因为 fMP4 的 moov 等初始化信息必须位于最前。
// 输出先写到 output+".tmp"，全部成功后再替换，任何缺失或读写错误都会
// 删除临时文件并返回错误，避免留下长度不对的中间产物。
func concatenate(dir, output string, count int, hasInit bool) error {
	tmp := output + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if hasInit {
		init, err := os.Open(filepath.Join(dir, "init.bin"))
		if err != nil {
			out.Close()
			os.Remove(tmp)
			return err
		}
		_, copyErr := io.Copy(out, init)
		closeErr := init.Close()
		if copyErr != nil {
			out.Close()
			os.Remove(tmp)
			return copyErr
		}
		if closeErr != nil {
			out.Close()
			os.Remove(tmp)
			return closeErr
		}
	}
	for i := 0; i < count; i++ {
		in, err := os.Open(filepath.Join(dir, fmt.Sprintf("segment-%08d.bin", i)))
		if err != nil {
			out.Close()
			os.Remove(tmp)
			return fmt.Errorf("missing segment %d: %w", i, err)
		}
		_, copyErr := io.Copy(out, in)
		closeErr := in.Close()
		if copyErr != nil {
			out.Close()
			os.Remove(tmp)
			return copyErr
		}
		if closeErr != nil {
			out.Close()
			os.Remove(tmp)
			return closeErr
		}
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return replaceFile(tmp, output)
}

// copyFile 把 src 复制到一个新建的 dst，目标已存在时报错。
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyReaderToNewFile(in, dst)
}

// copyFileNoReplace 与 copyFile 行为一致：都以"不覆盖已有文件"的方式复制。
// 两个名字并存是历史原因，实际实现共用 copyReaderToNewFile。
func copyFileNoReplace(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyReaderToNewFile(in, dst)
}

// copyReaderToNewFile 把 src 的内容写入一个必须不存在的 dst。
//
// 使用 O_EXCL 创建目标文件，把"检查是否存在"和"开始写入"合并成一次
// 原子操作，避免并发任务或外部程序在检查与写入之间插入同名文件。
// 中途失败会删除半成品，成功时先 Sync 再 Close，确保数据真正落盘。
func copyReaderToNewFile(src io.Reader, dst string) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("output file already exists; refusing to overwrite: %s", dst)
		}
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return err
	}
	return nil
}

// 网络超时与重试参数。
const (
	// responseHeaderTimeout 是发出请求后等待服务器响应头的最长时间。
	responseHeaderTimeout = 30 * time.Second
	// stallTimeout 是分片传输过程中"连续多久没收到数据"才判定卡死。
	stallTimeout = 30 * time.Second
	// smallRequestTimeout 是播放列表、密钥等小文件单次请求的总时长上限。
	smallRequestTimeout = 60 * time.Second
	// baseBackoff / maxBackoff 是指数退避的起点和上限：0.5s、1s、2s、4s……最多 30s。
	baseBackoff = 500 * time.Millisecond
	maxBackoff  = 30 * time.Second
	// maxRetryAfter 是服务器 Retry-After 的采纳上限，防止被要求等上几小时。
	maxRetryAfter = 60 * time.Second
	// progressHeartbeat 是下载中上报已收字节数的间隔，供界面计算速度。
	progressHeartbeat = time.Second
)

// statusError 表示服务器返回了不可接受的状态码，携带重试判断需要的信息。
type statusError struct {
	Code       int
	Status     string
	URL        string
	RetryAfter time.Duration
}

func (e *statusError) Error() string { return fmt.Sprintf("HTTP %s for %s", e.Status, e.URL) }

// newStatusError 从响应里提取状态码和 Retry-After。
func newStatusError(resp *http.Response, rawURL string) *statusError {
	return &statusError{Code: resp.StatusCode, Status: resp.Status, URL: rawURL, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
}

// parseRetryAfter 解析 Retry-After 头，支持"秒数"和"HTTP 日期"两种写法，解析不了返回 0。
func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// permanentError 标记"重试也没用"的错误，例如地址格式错误、本地磁盘写不进去。
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// isRetryable 判断一个错误值不值得重试。
//
// 打个比方：服务器回 403/404，相当于门卫明确说"你不能进/这里没有"，再敲多少次门都一样，
// 直接失败省得白等；429（太频繁）、408（超时）、425 和 5xx（服务器自己出错）是"现在不方便"，
// 等一会儿再试有希望。网络层错误（断线、超时、连接被重置）也值得重试。
func isRetryable(err error) bool {
	var permanent *permanentError
	if errors.As(err, &permanent) {
		return false
	}
	var se *statusError
	if errors.As(err, &se) {
		switch se.Code {
		case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
			return true
		}
		return se.Code >= 500
	}
	return true
}

// retryDelay 计算第 attempt 次失败（从 0 开始）后要等多久再试。
//
// 服务器给了 Retry-After 就照它说的等（最多 maxRetryAfter）；否则指数退避，
// 并在 [d/2, d] 之间随机取值：8 个 worker 同时失败时如果同时重试，
// 会一起再次撞上限流，加一点随机抖动让它们错开。
func retryDelay(attempt int, err error) time.Duration {
	var se *statusError
	if errors.As(err, &se) && se.RetryAfter > 0 {
		if se.RetryAfter > maxRetryAfter {
			return maxRetryAfter
		}
		return se.RetryAfter
	}
	d := baseBackoff
	for i := 0; i < attempt && d < maxBackoff; i++ {
		d *= 2
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	return d/2 + rand.N(d/2+1)
}

// sleepCtx 等待 d，期间 ctx 被取消（用户暂停/取消）时立即返回。
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// stallError 把"看门狗触发导致的取消"翻译成可读的超时错误；用户主动取消时原样返回。
func stallError(parent, reqCtx context.Context, err error) error {
	if parent.Err() == nil && reqCtx.Err() != nil {
		return fmt.Errorf("连续 %d 秒没有收到数据，已中断本次请求: %w", int(stallTimeout/time.Second), err)
	}
	return err
}

// stallReader 包装响应体：每读到数据就重置看门狗计时器，并累加已收字节数。
type stallReader struct {
	r       io.Reader
	timer   *time.Timer
	timeout time.Duration
	counter *atomic.Int64
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.timer.Reset(s.timeout)
		s.counter.Add(int64(n))
	}
	return n, err
}

// moveNoReplace 把 src 移到 dst，dst 已存在时拒绝覆盖。
//
// 优先用"硬链接 + 删除源文件"实现移动：同一个盘上不复制任何数据，瞬间完成；
// 而且目标已存在时创建硬链接会直接失败，天然具备"不覆盖"的语义
// （os.Rename 在 Windows 上会直接替换已有文件，所以不能用它）。
// 跨盘、或文件系统不支持硬链接（FAT32、exFAT、部分网络盘）时，退回到复制后删除源文件。
func moveNoReplace(src, dst string) error {
	err := os.Link(src, dst)
	if err == nil {
		_ = os.Remove(src)
		return nil
	}
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("output file already exists; refusing to overwrite: %s", dst)
	}
	if err := copyFile(src, dst); err != nil {
		return err
	}
	_ = os.Remove(src)
	return nil
}

// leftover 是一个删不掉的临时文件及原因。
type leftover struct {
	path string
	err  error
}

// cleanupWorkDir 删除下载成功后不再需要的中间文件，然后尝试删除工作目录，返回删不掉的文件。
//
// 只按名字删除本包自己创建的文件，不用 os.RemoveAll：万一调用方把 WorkDir
// 指到了一个放着别的东西的目录，也不会误删。目录不为空时 os.Remove 会失败，
// 目录就保留下来，这是有意为之。
//
// 在 Windows 上，刚写完、刚读完的文件常被杀毒软件扫描占用，删除会失败；
// removeWithRetry 会隔一会儿再试，6 次都失败才算删不掉。
func cleanupWorkDir(dir string, count int) []leftover {
	var failed []leftover
	remove := func(path string) {
		if err := removeWithRetry(path); err != nil {
			failed = append(failed, leftover{path: path, err: err})
		}
	}
	for i := 0; i < count; i++ {
		base := filepath.Join(dir, fmt.Sprintf("segment-%08d.bin", i))
		remove(base)
		remove(base + ".tmp")
		remove(base + ".cipher.tmp")
	}
	for _, name := range []string{"init.bin", "init.bin.tmp", "merged.ts", "merged.ts.tmp", "resume.json", "resume.json.tmp"} {
		remove(filepath.Join(dir, name))
	}
	_ = os.Remove(dir)
	return failed
}

// removeWithRetry 删除文件，文件不存在也算成功；失败时最多再试 5 次，每次间隔 300 毫秒。
// 6 次都失败时返回最后一次的错误。
func removeWithRetry(path string) error {
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		err = os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return err
}

// logf 把一条事件交给 Options.Log；没设置 Log 时什么也不做。
func (f *fetcher) logf(level, format string, args ...any) {
	if f.log != nil {
		f.log(level, fmt.Sprintf(format, args...))
	}
}

// explainErr 把网络错误翻译成大白话，后面附上原始错误，方便在日志里一眼看出是哪类问题：
// 超时、被拒绝、被重置、域名解析失败，或者服务器返回了哪种状态码。
func explainErr(err error) string {
	kind := ""
	var se *statusError
	if errors.As(err, &se) {
		switch {
		case se.Code == http.StatusForbidden:
			kind = "服务器拒绝访问 (HTTP 403)，可能需要 Referer、Cookie 或链接已过期"
		case se.Code == http.StatusNotFound:
			kind = "地址不存在 (HTTP 404)"
		case se.Code == http.StatusTooManyRequests:
			kind = "请求太频繁，被服务器限流 (HTTP 429)"
		case se.Code >= 500:
			kind = fmt.Sprintf("服务器出错 (HTTP %d)", se.Code)
		default:
			kind = "服务器返回 HTTP " + se.Status
		}
		return kind
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "没有收到数据"):
		kind = "长时间没有收到数据"
	case strings.Contains(msg, "actively refused") || strings.Contains(msg, "connection refused"):
		kind = "连接被拒绝"
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		kind = "连接超时"
	case strings.Contains(msg, "connection reset") || strings.Contains(msg, "forcibly closed"):
		kind = "连接被重置"
	case strings.Contains(msg, "no such host"):
		kind = "域名解析失败"
	case strings.Contains(msg, "eof"):
		kind = "连接被提前关闭"
	case strings.Contains(msg, "certificate") || strings.Contains(msg, "tls"):
		kind = "安全连接（TLS）失败"
	}
	if kind == "" {
		return err.Error()
	}
	return kind + "：" + err.Error()
}
