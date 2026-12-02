// Package tools 负责外部工具（yt-dlp、FFmpeg）的发现、安装，以及基于
// yt-dlp 的视频解析与下载。
//
// 该包把"工具从哪来"和"工具怎么用"分开处理：
//   - Find / Ensure / InstallMissing 负责定位与安装可执行文件；
//   - ListHLSFormats / ResolveHLS 负责把网页链接解析成可下载的流；
//   - DownloadWithYTDLP 负责 Go 下载核心不支持的格式。
//
// 自动安装仅支持 Windows，安装目标固定为 <工作目录>/bin。
package tools

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 自动安装使用的下载地址与对应的人工下载页面。
// 直链固定指向 GitHub / gyan.dev 的 latest 版本，因此每次安装都会得到最新构建；
// PageURL 在自动下载失败时展示给用户，便于手动获取。
const (
	ytDlpURL      = "https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp.exe"
	ytDlpPageURL  = "https://github.com/yt-dlp/yt-dlp/releases/latest"
	ffmpegZipURL  = "https://www.gyan.dev/ffmpeg/builds/ffmpeg-release-essentials.zip"
	ffmpegPageURL = "https://ffmpeg.org/download.html"
)

// Tool 描述一个可执行的外部工具及其调用时的附加参数。
//
// Path 为空表示未找到该工具。PrefixArgs 用于非直接可执行的情况，
// 例如通过 `py -3 -m yt_dlp` 调用 pip 安装的 yt-dlp。
// 其余字段只在 yt-dlp 上有意义，会在解析和下载时转换成对应命令行参数。
type Tool struct {
	// Path 是可执行文件路径，或解释器路径（配合 PrefixArgs 使用）。
	Path string
	// PrefixArgs 是放在真实参数之前的固定参数，例如 ["-3", "-m", "yt_dlp"]。
	PrefixArgs []string
	// Proxy 是传给 yt-dlp 的 --proxy 参数，为空表示不传。
	Proxy string
	// CookiesFromBrowser 是 --cookies-from-browser 的取值，如 "chrome"。
	CookiesFromBrowser string
	// CookiesFile 是 --cookies 的取值，指向导出的 cookies.txt。
	// 与 CookiesFromBrowser 二选一，前者优先。
	CookiesFile string
	// UserAgent 是 --user-agent 的取值，用于绕过 Cloudflare 等 UA 校验。
	UserAgent string
	// Log 接收 yt-dlp 输出的警告、错误以及清理失败等事件，level 为 info / warn / error。可为 nil。
	Log func(level, msg string)
}

// logf 把一条事件交给 Tool.Log；没设置 Log 时什么也不做。
func (t Tool) logf(level, format string, args ...any) {
	if t.Log != nil {
		t.Log(level, fmt.Sprintf(format, args...))
	}
}

// Set 是程序运行所需的外部工具集合。
type Set struct {
	// YTDLP 是解析和下载网页视频所需的 yt-dlp。
	YTDLP Tool
	// FFmpeg 是 FFmpeg 可执行文件路径，用于合并音视频或重新封装。
	FFmpeg string
}

// DownloadProgress 是一次工具下载的进度事件。
//
// Stage 是给用户看的阶段文案；Downloaded/Total 在无法得知总长度时
// Total 可能为 0，此时界面只展示已下载字节数。
type DownloadProgress struct {
	// ToolName 是被下载的工具名，用于界面提示。
	ToolName string
	// DirectURL 是直链地址，下载卡住时展示给用户手动下载。
	DirectURL string
	// PageURL 是官方发布页面地址。
	PageURL string
	// Stage 是当前阶段的中文描述，例如"正在下载…"。
	Stage string
	// Downloaded 是已下载字节数。
	Downloaded int64
	// Total 是总字节数，未知时为 0。
	Total int64
}

// Find 按"显式指定 → 项目 bin 目录 → PATH"的优先级定位工具。
//
// ytOverride 和 ffmpegOverride 只有在能成功运行版本命令时才被采用，
// 因此用户填错路径不会导致后续调用失败，而是回退到自动查找。
// 查找过程会真实启动进程做验证，可能耗时数秒。
// 每次验证都带 5 秒超时（见 isUsable），因此即使指向一个会弹窗或挂死的
// 可执行文件，也只会拖慢这次查找，不会把调用方永久阻塞。
func Find(workingDir, ytOverride, ffmpegOverride string) Set {
	binDir := filepath.Join(workingDir, "bin")
	set := Set{YTDLP: findYTDLP(binDir)}
	if ytOverride != "" && isUsable(ytOverride, "--version") {
		set.YTDLP = Tool{Path: ytOverride}
	}
	if ffmpegOverride != "" {
		if isUsable(ffmpegOverride, "-version") {
			set.FFmpeg = ffmpegOverride
		}
	} else {
		set.FFmpeg = findExecutable(binDir, "ffmpeg.exe", "ffmpeg", "-version")
	}
	return set
}

// FindToolInFolder 在用户选择的文件夹里递归查找可运行的目标程序。
//
// 之所以要递归，是因为 FFmpeg 的官方压缩包解压后是
// ffmpeg-<version>-essentials_build/bin/ffmpeg.exe 这种嵌套结构，
// 用户往往直接选中解压后的根目录。
//
// 限制：最多向下 5 层，避免在盘符根目录这类大树上耗时过久；
// 找到第一个能成功执行版本命令的文件就停止，因此同一目录存在多个
// 版本时结果取决于遍历顺序，不做版本比较。
//
// executable 只按文件名匹配，"yt-dlp.exe" 用 --version 验证，
// 其它（如 ffmpeg.exe）用 -version 验证。
func FindToolInFolder(folder, executable string) (string, error) {
	root, err := filepath.Abs(folder)
	if err != nil {
		return "", err
	}
	versionArg := "-version"
	if strings.EqualFold(executable, "yt-dlp.exe") {
		versionArg = "--version"
	}
	var found string
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			if rel != "." && strings.Count(rel, string(filepath.Separator)) >= 5 {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(d.Name(), executable) && isUsable(path, versionArg) {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("在所选文件夹及其子文件夹中未找到可运行的 %s", executable)
	}
	return found, nil
}

// InstallError 包装自动安装失败的原因，并携带可供用户手动下载的地址。
//
// 界面通过 errors.As 识别该类型，从而在报错时同时给出直链和发布页，
// 让网络受限的用户可以自己把文件放到 bin 目录。
type InstallError struct {
	// ToolName 是失败的工具名，用于标题展示。
	ToolName string
	// DirectURL 是自动下载使用的直链。
	DirectURL string
	// PageURL 是官方发布页面。
	PageURL string
	// Err 是底层失败原因，可被 errors.Is / errors.As 继续展开。
	Err error
}

// Error 实现 error 接口，输出面向用户的中文描述。
func (e *InstallError) Error() string { return fmt.Sprintf("下载 %s 失败：%v", e.ToolName, e.Err) }

// Unwrap 暴露底层错误，支持 errors.Is 判断 context.Canceled 等哨兵错误。
func (e *InstallError) Unwrap() error { return e.Err }

// DownloadURLs 返回指定工具的下载直链和发布页地址。
// 除 "yt-dlp" 以外的任何名字都按 FFmpeg 处理。
func DownloadURLs(toolName string) (string, string) {
	if strings.EqualFold(toolName, "yt-dlp") {
		return ytDlpURL, ytDlpPageURL
	}
	return ffmpegZipURL, ffmpegPageURL
}

// Missing 返回集合中尚未找到的工具名，用于提示用户安装。
// 返回顺序固定为 yt-dlp、FFmpeg，便于文案稳定。
func Missing(set Set) []string {
	var missing []string
	if set.YTDLP.Path == "" {
		missing = append(missing, "yt-dlp")
	}
	if set.FFmpeg == "" {
		missing = append(missing, "FFmpeg")
	}
	return missing
}

// InstallMissing 把缺少的工具下载到 <workingDir>/bin 并验证可执行。
//
// needYTDLP / needFFmpeg 决定本次尝试安装哪些工具，已经存在的会被跳过，
// 因此可以安全地重复调用。proxy 为空表示直连，支持 http/https/socks5。
//
// FFmpeg 的官方包是 ZIP，函数内部会解压出其中的 bin/ffmpeg.exe；
// 两个工具在下载后都会执行一次版本命令，确认没有被截断或被杀软隔离。
// onProgress 可为 nil，进度事件会被丢弃。
//
// 返回的 Set 是"尽力而为"的结果：某个工具安装失败时，已经装好的
// 部分仍会随错误一起返回，方便界面展示当前状态。
func InstallMissing(ctx context.Context, workingDir string, needYTDLP, needFFmpeg bool, proxy string, output io.Writer, onProgress func(DownloadProgress)) (Set, error) {
	if runtime.GOOS != "windows" {
		return Set{}, errors.New("automatic tool installation currently supports Windows only")
	}
	set := Find(workingDir, "", "")
	binDir := filepath.Join(workingDir, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return set, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if strings.TrimSpace(proxy) != "" {
		u, err := url.Parse(strings.TrimSpace(proxy))
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
			return set, fmt.Errorf("代理地址无效：请使用 http://、https:// 或 socks5:// 地址")
		}
		transport.Proxy = http.ProxyURL(u)
	}
	client := &http.Client{Timeout: 20 * time.Minute, Transport: transport}
	if needYTDLP && set.YTDLP.Path == "" {
		dst := filepath.Join(binDir, "yt-dlp.exe")
		if err := downloadFile(ctx, client, ytDlpURL, dst, output, "yt-dlp", onProgress); err != nil {
			return set, &InstallError{ToolName: "yt-dlp", DirectURL: ytDlpURL, PageURL: ytDlpPageURL, Err: err}
		}
		if err := verify(ctx, dst, "--version"); err != nil {
			return set, fmt.Errorf("下载的 yt-dlp 无法运行：%w", err)
		}
		set.YTDLP = Tool{Path: dst}
	}
	if needFFmpeg && set.FFmpeg == "" {
		dst := filepath.Join(binDir, "ffmpeg.exe")
		if err := downloadFFmpeg(ctx, client, ffmpegZipURL, dst, output, onProgress); err != nil {
			return set, &InstallError{ToolName: "FFmpeg", DirectURL: ffmpegZipURL, PageURL: ffmpegPageURL, Err: err}
		}
		if err := verify(ctx, dst, "-version"); err != nil {
			return set, fmt.Errorf("下载的 FFmpeg 无法运行：%w", err)
		}
		set.FFmpeg = dst
	}
	return set, nil
}

// Ensure 定位 yt-dlp 和 FFmpeg，缺少时通过命令行确认后自动下载。
//
// 这是面向控制台场景的简化入口：缺少工具时向 output 打印提示，
// 从 input 读取一行回答，只有明确输入 y/yes 才会开始下载。
// 图形界面使用的是 Find + InstallMissing 组合，以便展示进度条。
//
// 下载位置固定为 <workingDir>/bin；ffmpegOverride 若不可运行会直接报错，
// 而不是静默回退，避免用户以为自己的配置已生效。
func Ensure(ctx context.Context, workingDir, ffmpegOverride string, input io.Reader, output io.Writer) (Set, error) {
	if runtime.GOOS != "windows" {
		return Set{}, errors.New("automatic tool installation currently supports Windows only")
	}
	set := Find(workingDir, "", ffmpegOverride)
	if ffmpegOverride != "" && set.FFmpeg == "" {
		return set, fmt.Errorf("指定的 FFmpeg 不可运行")
	}
	missing := Missing(set)
	if len(missing) == 0 {
		return set, nil
	}

	binDir := filepath.Join(workingDir, "bin")
	fmt.Fprintf(output, "未找到：%s。是否下载到 %s？[y/N]: ", strings.Join(missing, "、"), binDir)
	answer, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return set, err
	}
	answer = strings.TrimSpace(answer)
	if !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
		return set, errors.New("用户选择不下载缺少的工具")
	}
	installed, err := InstallMissing(ctx, workingDir, set.YTDLP.Path == "", set.FFmpeg == "", "", output, nil)
	if err != nil {
		return installed, err
	}
	if ffmpegOverride != "" {
		installed.FFmpeg = ffmpegOverride
	}
	return installed, nil
}

// findYTDLP 查找 yt-dlp：先看 bin 目录和 PATH，再尝试 pip 安装的形态。
//
// pip 安装的 yt-dlp 没有独立 exe，需要以 `py -3 -m yt_dlp` 这类方式调用，
// 因此会把解释器路径写进 Path、把模块调用写进 PrefixArgs。
// 每个候选解释器都单独计时探测，避免某个卡死的解释器拖住整个启动流程。
// 全部失败时返回零值 Tool，其 Path 为空即代表"未找到"。
func findYTDLP(binDir string) Tool {
	if p := findExecutable(binDir, "yt-dlp.exe", "yt-dlp", "--version"); p != "" {
		return Tool{Path: p}
	}
	// yt-dlp is also distributed as a Python package; support installations made with pip.
	for _, candidate := range []struct {
		name string
		args []string
	}{
		{"py", []string{"-3", "-m", "yt_dlp"}},
		{"python", []string{"-m", "yt_dlp"}},
		{"python3", []string{"-m", "yt_dlp"}},
	} {
		p, err := exec.LookPath(candidate.name)
		probeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		probeErr := error(nil)
		if err == nil {
			probeErr = verify(probeCtx, p, append(append([]string{}, candidate.args...), "--version")...)
		}
		cancel()
		if err == nil && probeErr == nil {
			return Tool{Path: p, PrefixArgs: candidate.args}
		}
	}
	return Tool{}
}

// findExecutable 先在工作目录的 bin 子目录里找，再退回 PATH 查找。
// 两条路径都会实际执行版本命令验证，返回空字符串表示不可用。
func findExecutable(binDir, localName, pathName, versionArg string) string {
	if local, err := FindToolInFolder(binDir, localName); err == nil {
		return local
	}
	if path, err := exec.LookPath(pathName); err == nil && isUsable(path, versionArg) {
		return path
	}
	return ""
}

// isUsable 用 5 秒超时执行版本命令，判断该路径是否为可用程序。
//
// 只看退出码，不看输出内容，因此任何能正常响应 --version / -version
// 的可执行文件都会通过；这足以过滤掉占位文件、被截断的下载和错误架构。
func isUsable(path, versionArg string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return verify(ctx, path, versionArg) == nil
}

// verify 静默执行一次命令并只返回错误，用于工具可用性探测。
// 标准输出和错误输出都被丢弃，避免探测过程污染界面。
func verify(ctx context.Context, path string, args ...string) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

// StreamInfo 是一条已经解析完毕、可以直接交给下载核心的流。
//
// URL 对 HLS 来说是 m3u8 地址，对直链来说是媒体文件地址；
// Title 来自 yt-dlp 的元数据，用于生成输出文件名。
type StreamInfo struct {
	// URL 是可直接请求的媒体或播放列表地址。
	URL string
	// Title 是视频标题，可能为空。
	Title string
	// FormatID 是 yt-dlp 的格式 id，用于回查选择。
	FormatID string
	// Height 是视频高度，0 表示未知。
	Height int
}

// FormatChoice 是展示给用户的清晰度选项。
//
// Supported 区分两条下载路径：true 表示 Go 核心能直接处理（HLS 分片），
// false 表示需要转交 yt-dlp；YTDLPFormat 就是交给 yt-dlp 的 --format 表达式。
type FormatChoice struct {
	// ID 是内部标识，HLS 直连时为 "auto"，直链回退时为 "direct"，其余为格式 id。
	ID string `json:"id"`
	// Label 是界面展示文案，包含高度、容器和格式 id。
	Label string `json:"label"`
	// Height 是视频高度，0 表示未知。
	Height int `json:"height"`
	// URL 是该格式的媒体地址。
	URL string `json:"url,omitempty"`
	// Protocol 是 yt-dlp 报告的协议名，如 m3u8_native。
	Protocol string `json:"protocol,omitempty"`
	// Supported 为 true 表示可交给 Go 下载核心处理。
	Supported bool `json:"supported"`
	// YTDLPFormat 是转交 yt-dlp 时使用的格式表达式。
	YTDLPFormat string `json:"yt_dlp_format,omitempty"`
}

// extractorResult 是 `yt-dlp --dump-single-json` 输出中本项目关心的字段。
// 只声明用得到的部分，其余字段由 encoding/json 忽略。
type extractorResult struct {
	// Title 是视频标题。
	Title string `json:"title"`
	// URL 是 yt-dlp 认为的最佳直链，仅在没有任何可用格式时作为兜底。
	URL string `json:"url"`
	// Formats 是全部可选格式。
	Formats []format `json:"formats"`
}

// format 是 yt-dlp 格式列表中的一项。
// FileSize 与 FileSizeApprox 分别对应精确和估算大小，后者常用于 HLS。
type format struct {
	// URL 是媒体地址。
	URL string `json:"url"`
	// FormatID 是格式 id，例如 "137" 或 "hls-720p"。
	FormatID string `json:"format_id"`
	// Protocol 是协议名，用于判断是否为 HLS。
	Protocol string `json:"protocol"`
	// Height 是视频高度，0 表示未知（纯音频或未标注）。
	Height int `json:"height"`
	// FileSize 是精确文件大小，未知时为 0。
	FileSize int64 `json:"filesize"`
	// FileSizeApprox 是估算文件大小，未知时为 0。
	FileSizeApprox int64 `json:"filesize_approx"`
	// TBR 是总码率，单位 kbit/s。
	TBR float64 `json:"tbr"`
	// VCodec 是视频编码，"none" 表示无视频轨。
	VCodec string `json:"vcodec"`
	// ACodec 是音频编码，"none" 表示无音频轨。
	ACodec string `json:"acodec"`
	// Ext 是容器扩展名，如 mp4、webm。
	Ext string `json:"ext"`
}

// ResolveHLS 询问 yt-dlp 并挑选一个最适合 Go 核心的 HLS 格式。
//
// 直接输入 .m3u8 时不做任何解析，原样返回（direct=false），
// 由 Go 播放列表解析器自己处理变体选择，避免多一次进程调用。
//
// 返回值 usedYTDLP 为 true 表示拿到的是 yt-dlp 解析出的网页视频流；
// 为 false 时 URL 就是调用方传入的地址。
// 候选列表按 ListHLSFormats 的顺序排列，因此 choices[0] 即首选。
func ResolveHLS(ctx context.Context, yt Tool, sourceURL string, maxHeight int) (StreamInfo, bool, error) {
	choices, title, direct, err := ListHLSFormats(ctx, yt, sourceURL, maxHeight)
	if err != nil {
		return StreamInfo{}, false, err
	}
	if direct {
		return StreamInfo{URL: sourceURL}, false, nil
	}
	if len(choices) == 0 {
		return StreamInfo{}, false, errors.New("yt-dlp 没有提供可供 Go 下载器处理的 HLS 音视频合并流")
	}
	best := choices[0]
	return StreamInfo{URL: best.URL, Title: title, FormatID: best.ID, Height: best.Height}, true, nil
}

// ListHLSFormats 解析链接并返回可选的清晰度列表。
//
// 三级回退策略：
//  1. 优先收集同时含音视频轨、协议为 m3u8 的格式，这些能直接交给 Go 核心；
//  2. 若一个都没有，则退化为"直链 + yt-dlp 下载"：先找音视频合一的渐进式格式，
//     再退到纯视频流（此时 YTDLPFormat 会拼成 "<id>+bestaudio/<id>" 让 yt-dlp
//     自动补音频），并按高度、文件大小、格式 id 依次升序排序；
//  3. 若连格式列表都为空，则用顶层 url 兜底，仍是 m3u8 就交给 Go，否则交给 yt-dlp。
//
// 第二个返回值是标题，第三个返回值 isDirect 表示"输入本身就是 m3u8"，
// 此时返回的列表只有一个占位的 auto 选项。
// maxHeight>0 时会过滤掉超高的格式，高度未知（0）的格式始终保留。
func ListHLSFormats(ctx context.Context, yt Tool, sourceURL string, maxHeight int) ([]FormatChoice, string, bool, error) {
	parsed, err := url.Parse(sourceURL)
	if err != nil {
		return nil, "", false, err
	}
	if strings.EqualFold(filepath.Ext(parsed.Path), ".m3u8") {
		return []FormatChoice{{ID: "auto", Label: "自动选择清晰度", Height: 0, URL: sourceURL, Protocol: "m3u8", Supported: true}}, "", true, nil
	}
	if yt.Path == "" {
		return nil, "", false, errors.New("yt-dlp is unavailable")
	}
	args := append([]string{}, yt.PrefixArgs...)
	args = append(args, "--dump-single-json", "--no-warnings", "--no-playlist", "--skip-download", "--no-update")
	if strings.TrimSpace(yt.Proxy) != "" {
		args = append(args, "--proxy", strings.TrimSpace(yt.Proxy))
	}
	args = appendYTDLPAuthArgs(args, yt)
	args = append(args, sourceURL)
	cmd := exec.CommandContext(ctx, yt.Path, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	if err != nil {
		return nil, "", false, fmt.Errorf("yt-dlp 解析失败：%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var info extractorResult
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, "", false, fmt.Errorf("解析 yt-dlp 输出失败：%w", err)
	}
	choices := make([]FormatChoice, 0)
	for _, f := range info.Formats {
		if f.URL == "" || !isHLSFormat(f) || f.VCodec == "none" || f.VCodec == "" || f.ACodec == "none" || f.ACodec == "" {
			continue
		}
		if maxHeight > 0 && f.Height > maxHeight {
			continue
		}
		label := fmt.Sprintf("%dp · %s · %s", f.Height, f.Ext, f.FormatID)
		if f.Height == 0 {
			label = fmt.Sprintf("%s · %s", f.Ext, f.FormatID)
		}
		choices = append(choices, FormatChoice{ID: f.FormatID, Label: label, Height: f.Height, URL: f.URL, Protocol: f.Protocol, Supported: true})
	}
	if len(choices) == 0 {
		// Match the Python tool's direct URL selection: prefer progressive formats,
		// then fall back to a video-only stream when no combined format exists.
		var progressive, videoOnly []format
		for _, f := range info.Formats {
			if f.URL == "" || f.VCodec == "none" || f.VCodec == "" || (maxHeight > 0 && f.Height > maxHeight) {
				continue
			}
			videoOnly = append(videoOnly, f)
			if f.ACodec != "none" && f.ACodec != "" {
				progressive = append(progressive, f)
			}
		}
		fallback := progressive
		if len(fallback) == 0 {
			fallback = videoOnly
		}
		sort.SliceStable(fallback, func(i, j int) bool {
			if fallback[i].Height != fallback[j].Height {
				return fallback[i].Height < fallback[j].Height
			}
			size := func(f format) int64 {
				if f.FileSize > 0 {
					return f.FileSize
				}
				return f.FileSizeApprox
			}
			if size(fallback[i]) != size(fallback[j]) {
				return size(fallback[i]) < size(fallback[j])
			}
			return fallback[i].FormatID < fallback[j].FormatID
		})
		for _, f := range fallback {
			protocol := f.Protocol
			if protocol == "" {
				if parsedURL, parseErr := url.Parse(f.URL); parseErr == nil {
					protocol = parsedURL.Scheme
				}
			}
			ytDlpFormat := f.FormatID
			if f.ACodec == "none" || f.ACodec == "" {
				ytDlpFormat = f.FormatID + "+bestaudio/" + f.FormatID
			}
			label := fmt.Sprintf("直链 · %dp · %s · %s（yt-dlp下载）", f.Height, protocol, f.FormatID)
			if f.Height == 0 {
				label = fmt.Sprintf("直链 · %s · %s（yt-dlp下载）", protocol, f.FormatID)
			}
			choices = append(choices, FormatChoice{ID: f.FormatID, Label: label, Height: f.Height, URL: f.URL, Protocol: protocol, YTDLPFormat: ytDlpFormat})
		}
	}
	if len(choices) == 0 && info.URL != "" {
		if isM3U8(info.URL) {
			return []FormatChoice{{ID: "auto", Label: "自动选择清晰度", URL: info.URL, Protocol: "m3u8", Supported: true}}, info.Title, false, nil
		}
		return []FormatChoice{{ID: "direct", Label: "直链（yt-dlp下载）", URL: info.URL, Protocol: "direct", YTDLPFormat: bestYTDLPFormat(maxHeight)}}, info.Title, false, nil
	}
	return choices, info.Title, false, nil
}

// ResolveHLSFormat 按格式 id 取回具体的流地址，用于开始下载前重新解析。
//
// formatID 为 "auto" 时直接取候选列表的第一项，忽略 id 匹配；
// 找不到对应 id（例如站点改了格式列表）时返回错误，由界面提示用户重新解析。
func ResolveHLSFormat(ctx context.Context, yt Tool, sourceURL, formatID string, maxHeight int) (StreamInfo, error) {
	choices, title, direct, err := ListHLSFormats(ctx, yt, sourceURL, maxHeight)
	if err != nil {
		return StreamInfo{}, err
	}
	if direct {
		return StreamInfo{URL: sourceURL}, nil
	}
	for _, choice := range choices {
		if choice.ID == formatID || formatID == "auto" {
			return StreamInfo{URL: choice.URL, Title: title, FormatID: choice.ID, Height: choice.Height}, nil
		}
	}
	return StreamInfo{}, fmt.Errorf("清晰度 %q 不存在或超出高度限制", formatID)
}

// bestYTDLPFormat 生成 yt-dlp 的默认格式表达式。
// 给了高度上限时优先在该上限内取最佳视频轨并配最佳音频，
// 否则取 yt-dlp 认为的最佳组合（bv*+ba/b）。
func bestYTDLPFormat(maxHeight int) string {
	if maxHeight > 0 {
		return fmt.Sprintf("bestvideo[height<=%d]+bestaudio/best[height<=%d]", maxHeight, maxHeight)
	}
	return "bv*+ba/b"
}

// appendYTDLPAuthArgs 把 Cookie 和 User-Agent 配置追加成 yt-dlp 参数。
//
// Cookie 二选一：显式 cookies.txt 优先于浏览器读取，
// 因为文件方式不受浏览器运行状态和配置目录权限影响，成功率更高。
// 两个字段都为空时不追加任何参数。
func appendYTDLPAuthArgs(args []string, yt Tool) []string {
	if cookieFile := strings.TrimSpace(yt.CookiesFile); cookieFile != "" {
		args = append(args, "--cookies", cookieFile)
	} else if browser := strings.TrimSpace(yt.CookiesFromBrowser); browser != "" {
		args = append(args, "--cookies-from-browser", browser)
	}
	if userAgent := strings.TrimSpace(yt.UserAgent); userAgent != "" {
		args = append(args, "--user-agent", userAgent)
	}
	return args
}

// ytProgressPattern 匹配 yt-dlp 的下载进度行，例如：
//
//	[download]  42.3% of ~ 123.45MiB at 1.20MiB/s ETA 00:12
//
// 捕获百分比、总大小数值和单位三部分，供 parseYTDLPProgress 换算成字节数。
// 单位同时覆盖 SI（KB/MB）和二进制（KiB/MiB）两种写法。
var ytProgressPattern = regexp.MustCompile(`\[download\]\s+([0-9]+(?:\.[0-9]+)?)% of\s+~?([0-9]+(?:\.[0-9]+)?)\s*(B|KiB|MiB|GiB|TiB|KB|MB|GB|TB)`)

// YTDLPResult 是 yt-dlp 下载成功后的结果。
type YTDLPResult struct {
	// Path 是最终文件的路径。通常就是调用方给的 output；TS 转换失败退回 MP4，
	// 或 yt-dlp 实际产出的格式和预期不同时，会是另一个路径。
	Path string
	// Note 是给用户看的补充说明，例如“TS 转换失败，已保存为 MP4”；没有时为空。
	Note string
	// Leftovers 是下载成功后仍然删不掉的临时文件（多半被杀毒软件占用），需要用户手动删除。
	Leftovers []string
}

// DownloadWithYTDLP 用 yt-dlp 下载，输出格式由 output 的扩展名决定，进度通过回调上报。
//
// 适用于 Go 核心无法处理的场景：需要合并分离的音视频轨、站点有特殊协议，
// 或需要复用浏览器 Cookie 才能通过验证。
//
// 四种输出格式的做法（打个比方：视频文件是快递，格式是盒子，画面和声音是里面的东西）：
//   - mp4 / mkv：让 yt-dlp 合并后直接装进对应的盒子（--merge-output-format / --remux-video）；
//   - m4a：只要声音（--extract-audio --audio-format m4a），声音本来就是 AAC 时原样取出；
//   - ts：yt-dlp 不支持直接装进 TS，先装成 MP4 中间文件，再由 FFmpeg 原样换成 TS 盒子；
//     有些编码（例如 VP9）放不进 TS，转换失败时保留为 MP4，并在 Note 里说明。
//
// 输出用 “<文件名主干>.%(ext)s” 模板，扩展名交给 yt-dlp 按实际产物填写，
// 这样合并、换盒子、取声音时产生的中间文件都以同一个主干命名，结束后方便清理。
//
// 下载成功后会调用 cleanupYTDLPLeftovers 再清一遍残留：yt-dlp 正常会自己删掉
// .part-FragN 分片，但在 Windows 上，刚写完的最后一个分片常被杀毒软件占用，
// 删除失败时 yt-dlp 只打一行警告，残留就会留在保存目录里。
//
// onProgress 的 done/total 单位为字节，total 在无法得知时为 0。
// onStage 在进入收尾阶段时调用："merging" 表示正在合并视频，"converting" 表示正在转换格式。可为 nil。
func DownloadWithYTDLP(ctx context.Context, yt Tool, sourceURL, selector, output, ffmpegPath string, maxHeight int, onProgress func(done, total int64), onStage func(stage string)) (YTDLPResult, error) {
	if yt.Path == "" {
		return YTDLPResult{}, errors.New("yt-dlp 不可用，请在设置中选择 yt-dlp 文件夹")
	}
	if _, err := os.Stat(output); err == nil {
		return YTDLPResult{}, fmt.Errorf("输出文件已存在，为保护已有文件，本次下载未覆盖：%s", output)
	} else if !errors.Is(err, os.ErrNotExist) {
		return YTDLPResult{}, fmt.Errorf("检查输出文件失败：%w", err)
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(output), "."))
	stem := strings.TrimSuffix(output, filepath.Ext(output))
	workStem := stem
	producedExt := ext
	if ext == "ts" {
		if strings.TrimSpace(ffmpegPath) == "" {
			return YTDLPResult{}, errors.New("保存为 TS 需要 FFmpeg 转换，请先在设置里准备好 FFmpeg")
		}
		// 中间文件用单独的主干，避免和同名的 .mp4 文件撞车。
		workStem = stem + ".hlsgo-tmp"
		producedExt = "mp4"
	}
	if strings.TrimSpace(selector) == "" {
		selector = bestYTDLPFormat(maxHeight)
	}
	args := append([]string{}, yt.PrefixArgs...)
	args = append(args, "--no-playlist", "--no-update", "--no-overwrites", "--continue", "--newline", "--progress", "--retries", "10", "--fragment-retries", "10", "--format", selector, "--output", escapeOutputTemplate(workStem)+".%(ext)s")
	switch ext {
	case "m4a":
		args = append(args, "--extract-audio", "--audio-format", "m4a")
	case "mkv":
		args = append(args, "--merge-output-format", "mkv", "--remux-video", "mkv")
	default: // mp4，以及先下成 mp4 再转的 ts
		args = append(args, "--merge-output-format", "mp4", "--remux-video", "mp4")
	}
	if strings.TrimSpace(yt.Proxy) != "" {
		args = append(args, "--proxy", strings.TrimSpace(yt.Proxy))
	}
	args = appendYTDLPAuthArgs(args, yt)
	if strings.TrimSpace(ffmpegPath) != "" {
		args = append(args, "--ffmpeg-location", filepath.Dir(ffmpegPath))
	}
	args = append(args, sourceURL)
	cmd := exec.CommandContext(ctx, yt.Path, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return YTDLPResult{}, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return YTDLPResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return YTDLPResult{}, fmt.Errorf("启动 yt-dlp 失败：%w", err)
	}
	type outputLine struct {
		text   string
		stderr bool
	}
	lines := make(chan outputLine, 128)
	var readers sync.WaitGroup
	readLines := func(reader io.Reader, isStderr bool) {
		defer readers.Done()
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			lines <- outputLine{text: scanner.Text(), stderr: isStderr}
		}
	}
	readers.Add(2)
	go readLines(stdout, false)
	go readLines(stderr, true)
	go func() { readers.Wait(); close(lines) }()
	var stderrText strings.Builder
	stage := ""
	for line := range lines {
		if line.stderr {
			stderrText.WriteString(line.text)
			stderrText.WriteByte('\n')
		}
		text := strings.TrimSpace(line.text)
		switch {
		case strings.HasPrefix(text, "WARNING:"):
			yt.logf("warn", "yt-dlp %s", text)
		case strings.HasPrefix(text, "ERROR:"):
			yt.logf("error", "yt-dlp %s", text)
		}
		if s := ytdlpStage(text); s != "" && s != stage {
			stage = s
			yt.logf("info", "yt-dlp 进入%s阶段：%s", stageName(s), text)
			if onStage != nil {
				onStage(s)
			}
		}
		if done, total, ok := parseYTDLPProgress(line.text); ok && onProgress != nil {
			onProgress(done, total)
		}
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return YTDLPResult{}, ctx.Err()
	}
	if waitErr != nil {
		return YTDLPResult{}, fmt.Errorf("yt-dlp 下载失败：%w: %s", waitErr, strings.TrimSpace(stderrText.String()))
	}

	leftovers := cleanupYTDLPLeftovers(workStem, yt)
	produced := workStem + "." + producedExt
	if _, err := os.Stat(produced); err != nil {
		// yt-dlp 没能换成预期的盒子（例如源文件本来就是别的格式且无法封装），
		// 找一找同一主干下实际产出的文件。
		alt := findYTDLPProduct(workStem)
		if alt == "" {
			return YTDLPResult{}, fmt.Errorf("yt-dlp 显示下载完成，但找不到输出文件：%s", produced)
		}
		produced = alt
	}
	if ext != "ts" {
		res := YTDLPResult{Path: produced, Leftovers: leftovers}
		if !strings.EqualFold(produced, output) {
			res.Note = "实际保存为 " + strings.ToUpper(strings.TrimPrefix(filepath.Ext(produced), ".")) + " 格式"
			yt.logf("warn", "yt-dlp 没能保存成 %s，%s：%s", strings.ToUpper(ext), res.Note, produced)
		}
		return res, nil
	}
	if onStage != nil {
		onStage("converting")
	}
	res, err := convertToTS(ctx, yt, ffmpegPath, produced, output, stem)
	res.Leftovers = append(leftovers, res.Leftovers...)
	return res, err
}

// ytdlpStage 根据 yt-dlp 输出行的前缀判断是否进入了收尾阶段，不是收尾阶段返回空串。
func ytdlpStage(line string) string {
	switch {
	case strings.HasPrefix(line, "[ExtractAudio]"):
		return "converting"
	case strings.HasPrefix(line, "[Merger]"), strings.HasPrefix(line, "[VideoRemuxer]"), strings.HasPrefix(line, "[Fixup"):
		return "merging"
	}
	return ""
}

// stageName 把阶段标识翻译成中文。
func stageName(stage string) string {
	if stage == "converting" {
		return "转换格式"
	}
	return "合并视频"
}

// convertToTS 用 FFmpeg 把 produced 原样换成 TS 盒子写到 output，成功后删除中间文件。
// 换不了时（编码放不进 TS）把中间文件改名成 <主干>.mp4 保留下来，并在 Note 里说明。
func convertToTS(ctx context.Context, yt Tool, ffmpegPath, produced, output, stem string) (YTDLPResult, error) {
	tmp := output + ".hlsgo-tmp"
	_ = os.Remove(tmp)
	cmd := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-loglevel", "error", "-y", "-i", produced, "-map", "0", "-c", "copy", "-f", "mpegts", tmp)
	convErr := cmd.Run()
	if ctx.Err() != nil {
		_ = os.Remove(tmp)
		return YTDLPResult{}, ctx.Err()
	}
	if convErr == nil {
		if err := os.Rename(tmp, output); err != nil {
			_ = os.Remove(tmp)
			return YTDLPResult{}, fmt.Errorf("保存 TS 文件失败：%w", err)
		}
		res := YTDLPResult{Path: output}
		if err := removeWithRetry(produced); err != nil {
			yt.logf("warn", "临时文件删不掉（已重试 6 次，可能被杀毒软件或其他程序占用），请手动删除：%s（%v）", produced, err)
			res.Leftovers = append(res.Leftovers, produced)
		}
		return res, nil
	}
	yt.logf("warn", "FFmpeg 转换成 TS 失败，改为保留 MP4：%v", convErr)
	_ = os.Remove(tmp)
	fallback := produced
	for _, candidate := range []string{stem + ".mp4", stem + " (MP4).mp4"} {
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			if os.Rename(produced, candidate) == nil {
				fallback = candidate
			}
			break
		}
	}
	return YTDLPResult{Path: fallback, Note: "这个视频的编码放不进 TS，已保存为 MP4"}, nil
}

// escapeOutputTemplate 转义 yt-dlp 输出模板里的特殊字符：% 要写成 %%，
// 否则标题或路径里的 % 会被当成模板字段。
func escapeOutputTemplate(s string) string { return strings.ReplaceAll(s, "%", "%%") }

// ytLeftoverPattern 匹配 yt-dlp 合并前分别下载的音视频文件，例如 “f137.mp4”“f140.m4a.part”。
var ytLeftoverPattern = regexp.MustCompile(`^f[0-9]+\.[A-Za-z0-9]+(\..*)?$`)

// isYTDLPLeftover 判断“主干.”之后的那部分文件名是不是 yt-dlp 的中间产物。
func isYTDLPLeftover(rest string) bool {
	switch {
	case strings.Contains(rest, "part-Frag"), // 分片：mp4.part-Frag12
		strings.HasSuffix(rest, ".part"),      // 没下完的文件：mp4.part
		strings.HasSuffix(rest, ".ytdl"),      // 续传记录：mp4.ytdl
		strings.HasPrefix(rest, "temp."),      // 合并时的临时文件：temp.mp4
		ytLeftoverPattern.MatchString(rest):   // 合并前的音视频：f137.mp4
		return true
	}
	return false
}

// cleanupYTDLPLeftovers 删除保存目录里以 “<主干>.” 开头的 yt-dlp 中间产物。
//
// 只删文件名以主干开头、并且符合 isYTDLPLeftover 的文件，最终视频（主干.mp4 等）不会被误删；
// 别的任务的文件主干不同（例如 “标题 (1)”），也不会被碰到。
// 删不掉时隔一会儿重试几次，等杀毒软件放开文件。
//
// 返回 6 次都删不掉的文件，并通过 yt.Log 记一条警告。
func cleanupYTDLPLeftovers(stem string, yt Tool) []string {
	dir, base := filepath.Dir(stem), filepath.Base(stem)+"."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var failed []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, base) || !isYTDLPLeftover(name[len(base):]) {
			continue
		}
		path := filepath.Join(dir, name)
		yt.logf("info", "清理 yt-dlp 没删掉的临时文件：%s", name)
		if err := removeWithRetry(path); err != nil {
			yt.logf("warn", "临时文件删不掉（已重试 6 次，可能被杀毒软件或其他程序占用），请手动删除：%s（%v）", path, err)
			failed = append(failed, path)
		}
	}
	return failed
}

// findYTDLPProduct 在 “<主干>.*” 里找 yt-dlp 实际产出的成品文件（排除中间产物），
// 有多个时取最近修改的一个；找不到返回空串。
func findYTDLPProduct(stem string) string {
	dir, base := filepath.Dir(stem), filepath.Base(stem)+"."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var best string
	var bestTime time.Time
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, base) || isYTDLPLeftover(name[len(base):]) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if best == "" || info.ModTime().After(bestTime) {
			best, bestTime = filepath.Join(dir, name), info.ModTime()
		}
	}
	return best
}

// removeWithRetry 删除文件，文件不存在也算成功；失败时（多半是被杀毒软件或播放器占用）
// 最多再试 5 次，每次间隔 300 毫秒。6 次都失败时返回最后一次的错误。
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

// parseYTDLPProgress 从一行 yt-dlp 输出中解析出已下载和总字节数。
//
// 单位换算规则：单位名含小写 i（KiB/MiB…）按 1024 进制，否则按 1000 进制，
// 与 yt-dlp 的展示习惯保持一致。百分比只保留一位小数，因此换算出的
// done 是估算值，界面显示到 MB 级足够，不作为文件校验依据。
//
// 第三个返回值表示该行是否匹配进度格式；不匹配时调用方应忽略这一行。
func parseYTDLPProgress(line string) (int64, int64, bool) {
	m := ytProgressPattern.FindStringSubmatch(line)
	if len(m) != 4 {
		return 0, 0, false
	}
	pct, err1 := strconv.ParseFloat(m[1], 64)
	size, err2 := strconv.ParseFloat(m[2], 64)
	if err1 != nil || err2 != nil || pct < 0 {
		return 0, 0, false
	}
	unit := strings.ToUpper(m[3])
	multiplier := int64(1000)
	if strings.Contains(m[3], "i") {
		multiplier = 1024
	}
	units := map[string]int{"B": 0, "KB": 1, "MB": 2, "GB": 3, "TB": 4, "KIB": 1, "MIB": 2, "GIB": 3, "TIB": 4}
	power, ok := units[unit]
	if !ok {
		return 0, 0, false
	}
	factor := int64(1)
	for i := 0; i < power; i++ {
		factor *= multiplier
	}
	total := int64(size * float64(factor))
	done := int64(float64(total) * pct / 100)
	return done, total, true
}

// isHLSFormat 判断一个格式是否为 HLS。
// 协议名含 m3u8 或地址本身以 .m3u8 结尾都算，兼容 yt-dlp 的各种协议命名。
func isHLSFormat(f format) bool {
	protocol := strings.ToLower(f.Protocol)
	return strings.Contains(protocol, "m3u8") || isM3U8(f.URL)
}

// isM3U8 判断地址的路径部分是否以 .m3u8 结尾（忽略大小写）。
// 只看路径不看查询串，避免把带 ?format=m3u8 的普通页面误判为播放列表。
func isM3U8(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(filepath.Ext(u.Path), ".m3u8")
}

// downloadFile 把一个 URL 下载到 destination，支持进度回调。
//
// 先写到 destination+".download" 临时文件，成功后再替换目标，
// 因此中断不会留下看起来完整的半截可执行文件。开始前会清理可能残留的
// 同名临时文件，避免续写到上次的垃圾数据。
//
// 进度回调会先上报"正在连接"，拿到响应头后再上报总长度，
// 让界面在等待首字节时也能显示阶段。onProgress 可为 nil。
func downloadFile(ctx context.Context, client *http.Client, source, destination string, output io.Writer, toolName string, onProgress func(DownloadProgress)) error {
	directURL, pageURL := DownloadURLs(toolName)
	if onProgress != nil {
		onProgress(DownloadProgress{ToolName: toolName, DirectURL: directURL, PageURL: pageURL, Stage: "正在连接下载服务器…"})
	}
	tmp := destination + ".download"
	_ = os.Remove(tmp)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	if onProgress != nil {
		onProgress(DownloadProgress{ToolName: toolName, DirectURL: directURL, PageURL: pageURL, Stage: "正在下载…", Total: resp.ContentLength})
	}
	file, err := os.Create(tmp)
	if err != nil {
		return err
	}
	var copyErr error
	copyErr = copyWithProgress(file, resp.Body, resp.ContentLength, output, toolName, directURL, pageURL, onProgress)
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	return replace(tmp, destination)
}

// progressInterval 是下载进度回调的最小间隔。
//
// 复制循环每 128KB 走一圈，500MB 的文件就是约 4000 次回调；而界面那边
// 每次都要加锁更新进度状态，回调太密只是白白消耗 CPU。
// 限制到每秒 5 次既能保证进度条看起来是连续的，又把开销压掉两个数量级。
const progressInterval = 200 * time.Millisecond

// copyWithProgress 带进度地把 src 复制到 dst，并同时驱动回调与控制台输出。
//
// 使用 128KB 缓冲减少系统调用。进度回调按 progressInterval 节流：
// 首次复制立即上报一次（让界面马上从"正在连接"切到百分比），之后按间隔上报。
// 结束时的完成事件不受节流影响，保证一定送达——它是最后一次状态更新，
// 丢了界面就永远停在半路。
// 控制台文本单独按 750ms 刷新，避免在终端里刷屏。
// total 为 0（服务器未给 Content-Length）时只显示已下载字节数。
func copyWithProgress(dst io.Writer, src io.Reader, total int64, output io.Writer, toolName, directURL, pageURL string, onProgress func(DownloadProgress)) error {
	buf := make([]byte, 128*1024)
	var copied int64
	lastReport := time.Now()
	// 零值时间戳让 time.Since 返回一个极大的值，因此首次调用必定放行。
	var lastProgress time.Time
	reportProgress := func() {
		if onProgress == nil || time.Since(lastProgress) < progressInterval {
			return
		}
		lastProgress = time.Now()
		onProgress(DownloadProgress{ToolName: toolName, DirectURL: directURL, PageURL: pageURL, Stage: "正在下载…", Downloaded: copied, Total: total})
	}
	for {
		n, err := src.Read(buf)
		if n > 0 {
			written, writeErr := dst.Write(buf[:n])
			copied += int64(written)
			if writeErr != nil {
				return writeErr
			}
			reportProgress()
			if time.Since(lastReport) >= 750*time.Millisecond {
				if total > 0 {
					fmt.Fprintf(output, "\r下载中：%3.0f%%", 100*float64(copied)/float64(total))
				} else {
					fmt.Fprintf(output, "\r已下载：%s", humanBytes(copied))
				}
				lastReport = time.Now()
			}
		}
		if err == io.EOF {
			// 完成事件不走节流：它是最后一次状态更新，丢了界面就永远停在半路。
			if onProgress != nil {
				onProgress(DownloadProgress{ToolName: toolName, DirectURL: directURL, PageURL: pageURL, Stage: "下载完成", Downloaded: copied, Total: total})
			}
			fmt.Fprintln(output, "\r下载完成      ")
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// humanBytes 把字节数格式化为人类可读的大小，最多保留一位小数。
// 采用 1024 进制，与 Windows 资源管理器的显示习惯一致。
func humanBytes(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	value := float64(size)
	for _, suffix := range []string{"KB", "MB", "GB", "TB"} {
		value /= unit
		if value < unit || suffix == "TB" {
			return fmt.Sprintf("%.1f %s", value, suffix)
		}
	}
	return fmt.Sprintf("%d B", size)
}

// downloadFFmpeg 下载 FFmpeg 官方 ZIP 并只取出其中的 bin/ffmpeg.exe。
//
// gyan.dev 的 essentials 包结构为 ffmpeg-<version>-essentials_build/bin/ffmpeg.exe，
// 因此按后缀匹配而不写死版本号。压缩包里的其它文件（ffplay、文档、DLL）
// 全部丢弃，减少磁盘占用和误执行风险。
//
// 安全措施：条目名不参与拼接目标路径，因此不存在 zip slip；
// 解压大小上限 500MB，防止被构造的超大条目撑爆磁盘。
// 压缩包本身在函数返回时删除，解压结果同样先写临时文件再替换。
func downloadFFmpeg(ctx context.Context, client *http.Client, source, destination string, output io.Writer, onProgress func(DownloadProgress)) error {
	archivePath := destination + ".zip"
	defer os.Remove(archivePath)
	if err := downloadFile(ctx, client, source, archivePath, output, "FFmpeg", onProgress); err != nil {
		return err
	}
	if onProgress != nil {
		onProgress(DownloadProgress{ToolName: "FFmpeg", DirectURL: ffmpegZipURL, PageURL: ffmpegPageURL, Stage: "下载完成，正在解压 FFmpeg…", Downloaded: 1, Total: 1})
	}
	archive, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer archive.Close()
	for _, entry := range archive.File {
		if !strings.HasSuffix(strings.ToLower(filepath.ToSlash(entry.Name)), "/bin/ffmpeg.exe") {
			continue
		}
		if entry.UncompressedSize64 > 500*1024*1024 {
			return errors.New("ffmpeg.exe archive entry is unexpectedly large")
		}
		r, err := entry.Open()
		if err != nil {
			return err
		}
		tmp := destination + ".download"
		f, err := os.Create(tmp)
		if err != nil {
			r.Close()
			return err
		}
		_, copyErr := io.Copy(f, r)
		closeRErr := r.Close()
		closeFErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return copyErr
		}
		if closeRErr != nil {
			_ = os.Remove(tmp)
			return closeRErr
		}
		if closeFErr != nil {
			_ = os.Remove(tmp)
			return closeFErr
		}
		return replace(tmp, destination)
	}
	return errors.New("ffmpeg.exe was not found in the downloaded ZIP archive")
}

// replace 用 src 覆盖 dst。
// 先删除再重命名，非原子操作；调用方总是先把数据写入临时文件，
// 因此最坏情况只是丢失一次写入，不会留下损坏的目标文件。
func replace(src, dst string) error {
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(src, dst)
}

// UpdateYTDLP 把 yt-dlp 更新到最新版本，返回命令输出供界面展示。
//
// 两种形态分开处理：
//   - 独立 exe（自动下载到 bin 的、PATH 里的或用户指定的）：执行 yt-dlp -U，
//     由 yt-dlp 自己下载新版本并替换自身；
//   - pip 安装的模块（PrefixArgs 形如 ["-3","-m","yt_dlp"]）：yt-dlp -U 对 pip 版无效，
//     改为执行 <解释器> -m pip install -U yt-dlp。
//
// 配置了代理时一并传给 yt-dlp / pip。通过 winget、scoop 等包管理器安装的 yt-dlp
// 会拒绝自更新并提示改用包管理器，这条提示会原样返回给用户。
func UpdateYTDLP(ctx context.Context, yt Tool) (string, error) {
	if yt.Path == "" {
		return "", errors.New("yt-dlp 不可用，请先在设置页点“检查 / 安装工具”")
	}
	proxy := strings.TrimSpace(yt.Proxy)
	var args []string
	if len(yt.PrefixArgs) >= 2 {
		args = append(args, yt.PrefixArgs[:len(yt.PrefixArgs)-2]...)
		args = append(args, "-m", "pip", "install", "-U", "yt-dlp")
		if proxy != "" {
			args = append(args, "--proxy", proxy)
		}
	} else {
		if proxy != "" {
			args = append(args, "--proxy", proxy)
		}
		args = append(args, "-U")
	}
	output, err := exec.CommandContext(ctx, yt.Path, args...).CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		if ctx.Err() != nil {
			return text, ctx.Err()
		}
		return text, fmt.Errorf("更新 yt-dlp 失败：%w", err)
	}
	return text, nil
}

// ToolVersion 运行版本命令并返回输出的第一行，失败时返回空串。
// 用于设置页显示 yt-dlp / FFmpeg 的版本号。
func ToolVersion(ctx context.Context, path string, args ...string) string {
	out, err := exec.CommandContext(ctx, path, args...).Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(out), "\n")
	return strings.TrimSpace(line)
}
