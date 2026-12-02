package desktop

import (
	"bufio"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/local/hlsgo/internal/tools"
)

// task 是一个下载任务，同时也是写入 tasks.json 的持久化记录。
//
// Status 的取值构成一个简单状态机：
// 等待中 → 下载中 → 已完成 / 失败；下载中 ↔ 暂停中；任意非终态 → 已取消。
// 终态任务会从"下载队列"页签移到"下载历史"页签。
type task struct {
	// ID 由纳秒时间戳和当前队列长度拼成，仅用于在界面和回调中定位任务。
	ID string `json:"id"`
	// Source 是用户粘贴的原始链接。
	Source string `json:"source"`
	// Title 是解析得到的视频标题，可能为空（此时界面回退显示 Source）。
	Title string `json:"title"`
	// FormatID 是选中的清晰度标识。
	FormatID string `json:"format_id"`
	// FormatName 是选中清晰度的展示文案，用于任务卡片副标题。
	FormatName string `json:"format_name"`
	// UseYTDLP 为 true 时该任务交给 yt-dlp 下载，否则走 Go 分片下载核心。
	UseYTDLP bool `json:"use_yt_dlp,omitempty"`
	// YTDLPFormat 是交给 yt-dlp 的 --format 表达式，仅 UseYTDLP 时使用。
	YTDLPFormat string `json:"yt_dlp_format,omitempty"`
	// Height 是选中格式的高度，0 表示未知。
	Height int `json:"height"`
	// MaxHeight 是加入队列时的清晰度上限快照，重新解析时保持一致。
	MaxHeight int `json:"max_height"`
	// Output 是最终输出文件的绝对路径。
	Output string `json:"output"`
	// Status 是当前状态，取值见上面的状态机说明。
	Status string `json:"status"`
	// Done 是已完成量：Go 核心为分片数，yt-dlp 为字节数。
	Done int `json:"done"`
	// Total 是总量，单位与 Done 一致；未知时为 0。
	Total int `json:"total"`
	// Error 是失败原因，成功或进行中为空。
	Error string `json:"error,omitempty"`
	// UpdatedAt 是最后一次状态或进度更新的时间。
	UpdatedAt time.Time `json:"updated_at"`
	// OutputFormat 是输出格式（mp4 / mkv / ts / m4a），旧记录为空时按 Output 的扩展名判断。
	OutputFormat string `json:"output_format,omitempty"`
	// Note 是给用户看的补充说明，例如“这个视频的编码放不进 TS，已保存为 MP4”。
	Note string `json:"note,omitempty"`
	// Stage 是下载中的收尾阶段："merging" 正在合并视频，"converting" 正在转换格式，空表示还在下载。
	// 只在内存里有意义，程序重启时会被清空。
	Stage string `json:"stage,omitempty"`
	// Leftovers 是下载成功后删不掉的临时文件，界面会提醒用户手动删除。
	Leftovers []string `json:"leftovers,omitempty"`
}

// appState 是需要跨启动保留的全部配置与任务数据，序列化为 tasks.json。
type appState struct {
	// Tasks 是全部任务，包含进行中和历史任务。
	Tasks []task `json:"tasks"`
	// OutputDir 是默认保存目录。
	OutputDir string `json:"output_dir"`
	// MaxHeight 是清晰度上限，0 表示自动最高。
	MaxHeight int `json:"max_height"`
	// YTDLPPath 是用户指定的 yt-dlp 路径，为空表示自动查找。
	YTDLPPath string `json:"yt_dlp_path,omitempty"`
	// FFmpegPath 是用户指定的 FFmpeg 路径，为空表示自动查找。
	FFmpegPath string `json:"ffmpeg_path,omitempty"`
	// ProxyURL 是代理地址，同时用于工具下载、解析和分片下载。
	ProxyURL string `json:"proxy_url,omitempty"`
	// BrowserCookies 是 yt-dlp 的浏览器 Cookie 来源标识，如 "chrome"。
	BrowserCookies string `json:"browser_cookies,omitempty"`
	// CookiesFile 是手动导入的 cookies.txt 路径，与 BrowserCookies 二选一。
	CookiesFile string `json:"cookies_file,omitempty"`
	// UserAgent 是自定义 User-Agent，用于绕过 UA 校验。
	// 同时作用于 yt-dlp（--user-agent）和 Go 下载核心的分片请求。
	UserAgent string `json:"user_agent,omitempty"`
	// Referer 是 Go 下载核心在请求播放列表、密钥和分片时携带的 Referer。
	//
	// 为什么需要它：很多站点用 Referer 做防盗链，直接请求 m3u8 会返回 403。
	// 这类站点只查请求头、不查 TLS 指纹，因此配上 Referer 就能下载，
	// 不需要额外的指纹伪装。留空则不发送该请求头。
	//
	// 该值只对 Go 核心生效；yt-dlp 自己会从网页里取到正确的 Referer。
	Referer string `json:"referer,omitempty"`
	// MaxConcurrent 是同时下载的任务数，0 表示使用默认值 defaultMaxConcurrent。
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// SegmentWorkers 是单个 HLS 任务的分片并发数，0 表示使用默认值 defaultSegmentWorkers。
	SegmentWorkers int `json:"segment_workers,omitempty"`
	// Retries 是单个请求失败后的最大重试次数，0 表示使用默认值 defaultRetries。
	Retries int `json:"retries,omitempty"`
	// OutputFormat 是默认输出格式，为空表示 mp4。
	OutputFormat string `json:"output_format,omitempty"`
}

// 下载参数默认值。
const (
	defaultMaxConcurrent  = 2
	defaultSegmentWorkers = 8
	defaultRetries        = 5
	// maxHistoryTasks 是最多保留的历史记录条数，超出时删掉最旧的。
	// 只删记录，不删视频文件。
	maxHistoryTasks = 300
	// progressPersistInterval 是下载中进度写盘的最小间隔。
	progressPersistInterval = 2 * time.Second
)

// defaultBrowserUA 是未配置 UA 时使用的默认值。
// 取一个常见且较新的 Chrome UA，避免被最简单的 UA 黑名单拦下。
const defaultBrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// findProjectRoot 从 start 开始向上查找包含 go.mod 的目录。
// 找不到时返回 start 本身，保证调用方总能拿到一个可用的绝对路径。
func findProjectRoot(start string) string {
	current, err := filepath.Abs(start)
	if err != nil {
		return start
	}
	for {
		if _, err := os.Stat(filepath.Join(current, "go.mod")); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return start
		}
		current = parent
	}
}

// isHistoryTask 判断任务是否已进入终态，终态任务显示在历史页签。
// 暂停中的任务不算终态，仍留在下载队列里等待用户继续或取消。
func isHistoryTask(status string) bool {
	return status == "已完成" || status == "失败" || status == "已取消"
}

// explainYTDLPError 把 yt-dlp 的常见报错翻译成可操作的中文说明。
//
// 只替换特征明确、且下一步动作清楚的错误，其余原样返回，
// 避免把真实错误掩盖成一句含糊的建议：
//   - DPAPI 解密失败：Chrome 127+ 把 Cookie 密钥绑定到浏览器进程，
//     外部程序读不出来，必须改用 cookies.txt；
//   - 浏览器 Cookie 读取失败：Chromium 系浏览器会锁定 Cookie 数据库，
//     必须完全退出浏览器（含后台进程）后重试；
//   - 手动 cookies.txt 读取失败：文件被移动、无读取权限、不是 Netscape
//     格式或内容不完整；
//   - 提取器失效：报错里出现 unable to extract / unsupported url 等特征，
//     说明目标站点改版后旧版 yt-dlp 解析器已经跟不上，需要更新。
func explainYTDLPError(message string, yt tools.Tool) string {
	lower := strings.ToLower(message)

	// DPAPI 必须排在"浏览器 Cookie 读取失败"之前判定。
	// 两者的报错都含 cookie 相关字样，而前者的解决办法是改用文件、
	// 后者是关掉浏览器重试 —— 顺序错了会把用户引到没用的方向上。
	if isDPAPIFailure(lower) {
		return describeDPAPIWorkaround()
	}

	browserCopyFailed := strings.Contains(lower, "could not copy") && strings.Contains(lower, "cookie")
	if !browserCopyFailed && strings.TrimSpace(yt.CookiesFromBrowser) != "" {
		browserCopyFailed = strings.Contains(lower, "permissionerror") && strings.Contains(lower, "cookie")
	}
	if browserCopyFailed {
		return "读取浏览器 Cookie 失败。\n\n可能原因：浏览器或其后台进程仍在运行并占用了 Cookie 数据库；当前 Windows 用户对浏览器配置目录没有读取权限；较新版本的 Chrome、Edge 等 Chromium 浏览器限制了 Cookie 数据库复制。\n\n请先完全退出所选浏览器后重试。如果仍失败，请在“设置 → Cloudflare / 登录验证”中手动选择已导出的 Netscape / Mozilla 格式 cookies.txt。yt-dlp 的相关说明：github.com/yt-dlp/yt-dlp/issues/7271。"
	}

	if strings.TrimSpace(yt.CookiesFile) != "" && strings.Contains(lower, "cookie") {
		fileReadFailed := strings.Contains(lower, "invalid") || strings.Contains(lower, "failed to load") ||
			strings.Contains(lower, "could not load") || strings.Contains(lower, "unable to read") ||
			strings.Contains(lower, "error reading") || strings.Contains(lower, "cookie file")
		if fileReadFailed {
			return "读取手动 Cookie 文件失败。可能原因：文件已移动或无读取权限；文件不是 Netscape / Mozilla 格式；文件内容不完整或已失效。请重新导出 cookies.txt，并在“设置 → Cloudflare / 登录验证”中重新选择。Cookie 文件包含登录凭据，请勿分享。"
		}
	}

	if isExtractorFailure(lower) {
		return "yt-dlp 无法解析这个链接，通常说明目标站点改版后，旧版解析器已经跟不上。\n\n" + describeYTDLPUpdate(yt)
	}
	return message
}

// isExtractorFailure 判断报错是否属于"yt-dlp 解析器跟不上站点改版"这一类。
//
// 只匹配 yt-dlp 自己输出的固定措辞：命中率有限，但误报率低。
// 刻意不收 "unable to download webpage" 这类网络错误——那是连不上站点，
// 更新 yt-dlp 解决不了，给了建议反而把用户带偏。
func isExtractorFailure(lower string) bool {
	for _, marker := range []string{
		"unable to extract",
		"unsupported url",
		"no video formats found",
		"nsig extraction failed",
		"signature extraction failed",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// describeYTDLPUpdate 生成"如何更新 yt-dlp"的具体步骤。
//
// 分三条写，是因为这个程序里的 yt-dlp 有三种来源，更新命令各不相同：
// 自动下载到 bin 的 exe、用户手动指定的 exe、以及 pip 安装的模块。
// pip 形态可以从 PrefixArgs 反推解释器（形如 ["-3","-m","yt_dlp"]），
// 直接拼出对应的 pip 命令，比让用户自己猜解释器名字省事。
func describeYTDLPUpdate(yt tools.Tool) string {
	var b strings.Builder
	b.WriteString("建议先更新 yt-dlp 再重试，任选一种：\n")
	b.WriteString("1. 程序内：删除 bin 目录下的 yt-dlp.exe，然后在设置页点“检查 / 安装工具”，程序会重新下载最新版。\n")
	if len(yt.PrefixArgs) >= 2 && yt.Path != "" {
		interp := append([]string{yt.Path}, yt.PrefixArgs[:len(yt.PrefixArgs)-2]...)
		b.WriteString(fmt.Sprintf("2. 命令行（当前是 pip 安装）：%s -m pip install -U yt-dlp\n", strings.Join(interp, " ")))
	} else if yt.Path != "" {
		b.WriteString(fmt.Sprintf("2. 命令行（先关闭本程序）：\"%s\" -U\n", yt.Path))
	}
	b.WriteString("3. 更新后仍然失败，可能是该站点不受 yt-dlp 支持，或链接需要登录（可在设置页配置浏览器 Cookie）。")
	return b.String()
}

// isDPAPIFailure 判断报错是否属于"Windows 无法解密浏览器 Cookie"。
//
// 背景：Chrome / Edge 在 Windows 上把 Cookie 值用 DPAPI 加密存储，
// 解密需要当前用户的登录密钥。Chrome 127 起引入 App-Bound Encryption，
// 进一步把密钥绑定到浏览器进程，外部程序（含 yt-dlp）基本拿不到。
// yt-dlp 对此的固定输出是 "Failed to decrypt with DPAPI"。
//
// 这种情况换 yt-dlp 版本、关浏览器都解决不了，唯一可靠的替代方案是
// 导出 cookies.txt 让 yt-dlp 用 --cookies 读取明文文件。
//
// 只匹配 yt-dlp 的固定措辞，不用单独一个 "dpapi" 作为标记：
// 万一站点 URL 或视频标题里恰好含这个词，会把无关错误误判成 Cookie 问题。
// 只匹配 yt-dlp 的固定措辞，不用单独一个 "dpapi" 作为标记：
// 万一站点 URL 或视频标题里恰好含这个词，会把无关错误误判成 Cookie 问题。
func isDPAPIFailure(lower string) bool {
	return strings.Contains(lower, "failed to decrypt with dpapi")
}

// describeDPAPIWorkaround 给出绕开 DPAPI 的具体操作步骤。
//
// 必须同时强调两件事，缺一个都不生效：
//  1. 导出 cookies.txt 并在设置页选择它；
//  2. 把"浏览器"下拉改回"不使用浏览器 Cookie" —— 否则程序仍会传
//     --cookies-from-browser，继续撞同一个 DPAPI 错误。
func describeDPAPIWorkaround() string {
	var b strings.Builder
	b.WriteString("读取浏览器 Cookie 失败：Windows 无法解密浏览器保存的 Cookie。\n\n")
	b.WriteString("这不是本程序的配置错误。Chrome 127 及更高版本引入了 App-Bound Encryption，\n")
	b.WriteString("把 Cookie 解密密钥绑定到浏览器进程，任何外部程序（包括 yt-dlp）都读不出来。\n")
	b.WriteString("关闭浏览器、更新 yt-dlp 都不能解决。\n\n")
	b.WriteString("请改用 cookies.txt 文件，三步：\n")
	b.WriteString("1. 在浏览器里装一个导出扩展，例如 Chrome 商店的 “Get cookies.txt LOCALLY”；\n")
	b.WriteString("2. 打开目标网站并播放一次视频，然后点扩展导出，保存为 cookies.txt；\n")
	b.WriteString("3. 回到本程序设置页：把“浏览器”下拉改回“不使用浏览器 Cookie”，\n")
	b.WriteString("   再点“选择 cookies.txt…”选中刚导出的文件。\n\n")
	b.WriteString("第 3 步的两个动作必须都做。只选文件而不改下拉框，程序仍会尝试读取浏览器 Cookie，\n")
	b.WriteString("并继续报同一个错误。")
	return b.String()
}

// summarizeError 把多行错误压成单行摘要并按字符数截断。
//
// 先合并空白再按 rune 截断，避免把中文或 emoji 截成半个字符；
// 截断后追加省略号提示还有更多内容，完整信息由详情对话框提供。
func summarizeError(message string) string {
	compact := strings.Join(strings.Fields(message), " ")
	const limit = 160
	runes := []rune(compact)
	if len(runes) <= limit {
		return compact
	}
	return string(runes[:limit]) + "…"
}

// parseURLQuietly 是 url.Parse 的容错封装，解析失败返回 nil 而不是错误。
// 调用方（buildHLSHeaders）把 nil 当作"不知道目标域名"处理，
// 此时只会跳过 Cookie 头，其余请求头照常设置。
func parseURLQuietly(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	return u
}

// originOf 从 Referer 里取出 scheme://host[:port]，用于填 Origin 头。
// Referer 本身不是合法 URL 时返回空串，调用方会跳过头。
func originOf(referer string) string {
	u, err := url.Parse(referer)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// cookieHeaderForFile 从 Netscape 格式的 cookies.txt 里筛出适用于 host 的条目，
// 拼成 "k=v; k2=v2" 形式的 Cookie 请求头。
//
// 三个匹配规则，任何一个成立即采用：
//   - cookie 域等于 host；
//   - cookie 域去掉前导点后等于 host；
//   - host 以 ".<cookie域>" 结尾（子域继承父域 cookie）。
//
// 以 #HttpOnly_ 开头的行必须保留：# 是注释前缀，但这类行是真实 Cookie，
// 只是浏览器把它标成了 HttpOnly。yt-dlp 认这个前缀，这里也必须认，
// 否则最关键的那几个 Cookie（比如 Cloudflare 的 __cf_bm）会被当成注释丢掉。
//
// 文件读不到或格式异常时返回空串而不是报错：Cookie 只是增强，
// 不该因为它缺失就让整个下载失败。
func cookieHeaderForFile(path, host string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	host = strings.ToLower(host)
	seen := make(map[string]bool)
	pairs := make([]string, 0, 16)

	scanner := bufio.NewScanner(f)
	// cookie 值可能很长，放宽默认的 64KB 单行限制
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "#HttpOnly_") {
			continue
		}
		line = strings.TrimPrefix(line, "#HttpOnly_")
		// Netscape 格式固定 7 列，TAB 分隔：domain flag path secure expire name value
		fields := strings.Split(line, "\t")
		if len(fields) < 7 {
			continue
		}
		domain := strings.ToLower(strings.TrimPrefix(fields[0], "."))
		if !cookieDomainMatches(domain, host) {
			continue
		}
		name := fields[5]
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		pairs = append(pairs, name+"="+fields[6])
	}
	return strings.Join(pairs, "; ")
}

// cookieDomainMatches 判断 cookie 的域名是否适用于目标主机。
// 子域可以继承父域 cookie，所以用后缀匹配；但要排除 example.com
// 匹配到 notexample.com 这种跨越域名边界的情况。
func cookieDomainMatches(domain, host string) bool {
	if domain == host {
		return true
	}
	if domain == "" {
		return false
	}
	return strings.HasSuffix(host, "."+domain)
}

// splitURLs 把多行输入拆成去重后的链接列表。
//
// 分隔符包含换行、回车、制表符和空格，因此从聊天窗口或表格里
// 直接粘贴的多个链接也能正确拆分。去重保持首次出现的顺序，
// 避免同一条链接被重复加入队列。空行被忽略。
func splitURLs(raw string) []string {
	lines := strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == '\r' || r == '\t' || r == ' ' })
	seen := map[string]bool{}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	return out
}

// parseHeight 把清晰度下拉框的文案解析成像素高度。
// "自动最高"等非数字文案会解析失败并返回 0，正好表示"不限制"。
func parseHeight(label string) int { var n int; _, _ = fmt.Sscanf(label, "%dp", &n); return n }

// heightLabel 把像素高度还原成下拉框文案，是 parseHeight 的逆操作。
// 0 或负数统一显示为"自动最高"。
func heightLabel(h int) string {
	if h <= 0 {
		return "自动最高"
	}
	return fmt.Sprintf("%dp", h)
}

// safeName 把视频标题清洗成可用的 Windows 文件名主干。
//
// 处理三类问题：
//   - 非法字符 < > : " / \ | ? * 统一替换成下划线；
//   - 结尾的点和空格会被 Windows 静默去掉，导致文件名与预期不符，
//     因此主动裁剪；
//   - 过长的标题会超过路径长度限制，按 rune 截断到 120 个字符，
//     避免把中文标题截成半个字。
//
// 另外会避开 Windows 保留设备名（CON、NUL、COM1 等）：这些名字即便带了扩展名
// 也无法创建，会让下载在最后写文件那一步失败，而标题本身看起来毫无异常。
//
// 注意：结果可能为空字符串（例如标题全是非法字符），调用方需要兜底命名。
func safeName(s string) string {
	s = strings.TrimSpace(s)
	replacer := strings.NewReplacer("<", "_", ">", "_", ":", "_", "\"", "_", "/", "_", "\\", "_", "|", "_", "?", "_", "*", "_")
	s = replacer.Replace(s)
	s = strings.Trim(s, " .")
	if runes := []rune(s); len(runes) > 120 {
		s = string(runes[:120])
	}
	if s == "" {
		return ""
	}
	// Windows 把设备名当作特殊路径，CON.mp4 这种同样创建不了，
	// 因此只要第一个点之前是保留名，就统一加下划线前缀。
	stem := s
	if idx := strings.IndexByte(stem, '.'); idx >= 0 {
		stem = stem[:idx]
	}
	if isWindowsReservedName(stem) {
		s = "_" + s
	}
	return s
}

// isWindowsReservedName 判断名字是否为 Windows 保留设备名（不区分大小写）。
//
// 保留的是 CON、PRN、AUX、NUL 以及 COM1-COM9、LPT1-LPT9 共 22 个名字。
// Windows 在解析路径时会把它们当作设备，无论后面跟什么扩展名，
// 所以判断只看第一个点之前的部分。
func isWindowsReservedName(name string) bool {
	upper := strings.ToUpper(name)
	switch upper {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) {
		return upper[3] >= '1' && upper[3] <= '9'
	}
	return false
}

// uniqueOutputPath 在 dir 下为 filename 找一个不冲突的路径。
//
// 冲突来源有两处，都要检查：
//   - 磁盘上已存在的同名文件（例如上次下载完成但记录被删除）；
//   - 队列中已占用的路径（并发加入的多个任务可能算出同一个名字）。
// 冲突时依次尝试 "名字 (1).ext"、"名字 (2).ext" 这样的后缀。
//
// 比较时统一转成小写并 Clean，因为 Windows 文件系统不区分大小写，
// 只按字符串比较会漏判 "A.mp4" 与 "a.mp4" 这类冲突。
//
// 若 Stat 返回的既不是"不存在"也不是 nil（例如权限不足），
// 直接把候选路径交给调用方：下载层会以不覆盖的方式打开文件并报出真实错误，
// 比在这里猜一个名字更可靠。
func uniqueOutputPath(dir, filename string, tasks []task) string {
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	used := make(map[string]struct{}, len(tasks))
	for _, t := range tasks {
		used[strings.ToLower(filepath.Clean(t.Output))] = struct{}{}
	}
	for suffix := 0; ; suffix++ {
		candidateName := filename
		if suffix > 0 {
			candidateName = fmt.Sprintf("%s (%d)%s", stem, suffix, ext)
		}
		candidate := filepath.Join(dir, candidateName)
		if _, exists := used[strings.ToLower(filepath.Clean(candidate))]; exists {
			continue
		}
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		} else if err != nil {
			// The downloader will surface an access error; it also refuses overwrites.
			return candidate
		}
	}
}

// formatBytes 把字节数格式化为人类可读的大小，最多保留一位小数。
// 与 tools.humanBytes 行为一致，界面侧单独实现以免把展示逻辑下沉到工具包。
func formatBytes(size int64) string {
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

// formatETA 把剩余时间格式化为 m:ss 或 h:mm:ss。
func formatETA(d time.Duration) string {
	d = d.Round(time.Second)
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// speedMeter 根据进度样本估算下载速度和剩余时间。
//
// 速度用指数平滑：每个新样本只占 30%，避免数字随单个分片的快慢上下乱跳。
// 两次采样间隔不足 0.5 秒时不计算，免得除以一个很小的时间放大误差。
type speedMeter struct {
	lastBytes int64
	lastTime  time.Time
	// rate 是平滑后的速度，单位字节/秒。
	rate float64
	// started / startDone 记录本次运行开始时已完成的分片数（HLS 断点续传时不为 0），
	// 用来估算“本次平均每个分片多大”。
	started   bool
	startDone int
	eta       time.Duration
	hasETA    bool
}

// sample 记录一个“累计字节数”样本并更新速度。
func (m *speedMeter) sample(bytes int64) {
	now := time.Now()
	if m.lastTime.IsZero() || bytes < m.lastBytes {
		// 第一次采样，或者 yt-dlp 开始下载下一个文件（先视频后音频）导致字节数归零。
		m.lastBytes, m.lastTime = bytes, now
		return
	}
	dt := now.Sub(m.lastTime).Seconds()
	if dt < 0.5 {
		return
	}
	instant := float64(bytes-m.lastBytes) / dt
	if m.rate == 0 {
		m.rate = instant
	} else {
		m.rate = 0.7*m.rate + 0.3*instant
	}
	m.lastBytes, m.lastTime = bytes, now
}

// sampleBytes 用于 yt-dlp 任务：done/total 都是字节数，剩余时间 = 剩余字节 ÷ 速度。
func (m *speedMeter) sampleBytes(done, total int64) {
	m.sample(done)
	m.hasETA = false
	if m.rate > 1 && total > done {
		m.eta = time.Duration(float64(total-done) / m.rate * float64(time.Second))
		m.hasETA = true
	}
}

// sampleSegments 用于 Go 核心任务：done/total 是分片数，bytes 是本次运行累计收到的字节数。
// 剩余时间 = 剩余分片数 × 本次平均每片字节数 ÷ 速度。
func (m *speedMeter) sampleSegments(done, total int, bytes int64) {
	if !m.started {
		m.started = true
		m.startDone = done
	}
	m.sample(bytes)
	m.hasETA = false
	finished := done - m.startDone
	if m.rate > 1 && finished > 0 && total > done {
		perSegment := float64(bytes) / float64(finished)
		m.eta = time.Duration(float64(total-done) * perSegment / m.rate * float64(time.Second))
		m.hasETA = true
	}
}

// text 返回“3.2 MB/s · 剩余 1:20”这样的展示文字；还没测出速度时返回空串。
func (m *speedMeter) text() string {
	if m == nil || m.rate <= 0 {
		return ""
	}
	s := formatBytes(int64(m.rate)) + "/s"
	if m.hasETA {
		s += " · 剩余 " + formatETA(m.eta)
	}
	return s
}

// shortFFmpegVersion 从 “ffmpeg version 9.0.2-essentials_build-www.gyan.dev Copyright…”
// 里取出 “9.0.2”，取不到时返回空串。
func shortFFmpegVersion(line string) string {
	fields := strings.Fields(line)
	if len(fields) < 3 || fields[1] != "version" {
		return ""
	}
	v := fields[2]
	if i := strings.IndexAny(v, "-_"); i > 0 {
		v = v[:i]
	}
	return v
}

// validateProxy 校验代理地址，空字符串表示直连，合法。
func validateProxy(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return errors.New("格式不对：请使用 http://、https:// 或 socks5:// 开头的地址，例如 http://127.0.0.1:7890")
	}
	return nil
}

// validateReferer 校验 Referer，空字符串表示不发送，合法。
func validateReferer(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("格式不对：请填写完整的网页地址，例如 https://example.com/watch/123")
	}
	return nil
}

// outputFormats 是可选的输出格式。打个比方：视频文件是快递，格式是盒子，
// 画面和声音是里面的东西；这几种都只是换盒子（或只取出声音），不重新编码，速度快、画质不变。
var outputFormats = map[string]bool{"mp4": true, "mkv": true, "ts": true, "m4a": true}

// normalizeFormat 把格式统一成小写；不认识或为空时返回 mp4。
func normalizeFormat(f string) string {
	f = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(f), "."))
	if outputFormats[f] {
		return f
	}
	return "mp4"
}
