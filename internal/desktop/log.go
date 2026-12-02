package desktop

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// 运行日志。
//
// 打个比方：日志就像行车记录仪，平时不用看，出了问题能回放当时发生了什么。
// 网络超时、连接被拒、服务器返回 403、每一次重试、yt-dlp 的警告、临时文件删不掉……
// 都会按时间写进 %AppData%\HLSGo\logs\<日期>.log，每天一个文件，只保留最近 logKeepDays 天。
//
// 每行格式：
//
//	2026-11-23 23:13:05  警告  [1732371185000000000_3] 视频标题 | 分片 #12 第 1 次失败：连接超时……
//
// 方括号里是任务 ID（程序本身的事件写“程序”），“查看日志”按任务 ID 筛选，所以重启程序后也能看到。
//
// 隐私：日志里不写 Cookie 和请求头；链接只保留“协议 + 域名 + 路径”，问号后面的参数
// （常带临时凭证 token、签名）和代理地址里的用户名密码都会被隐藏，日志发给别人看也不会泄露登录信息。

// logKeepDays 是日志保留的天数。
const logKeepDays = 7

// logger 把事件写进按天分割的日志文件，可以被多个 goroutine 并发调用。
type logger struct {
	dir string

	mu   sync.Mutex
	day  string
	file *os.File
}

// newLogger 创建日志目录并删掉超过 logKeepDays 天的旧日志。
func newLogger(dir string) *logger {
	_ = os.MkdirAll(dir, 0755)
	l := &logger{dir: dir}
	l.prune()
	return l
}

// levelNames 是日志级别的中文名。
var levelNames = map[string]string{"info": "信息", "warn": "警告", "error": "错误"}

// write 写一条日志。taskID 为空表示程序本身的事件；title 是任务标题，可为空。
func (l *logger) write(level, taskID, title, msg string) {
	if l == nil {
		return
	}
	name := levelNames[level]
	if name == "" {
		name = "信息"
	}
	tag := "程序"
	if taskID != "" {
		tag = taskID
	}
	msg = redact(strings.Join(strings.Fields(msg), " "))
	now := time.Now()
	line := fmt.Sprintf("%s  %s  [%s]", now.Format("2006-01-02 15:04:05"), name, tag)
	if title != "" {
		line += " " + oneLine(title, 60) + " |"
	}
	line += " " + msg + "\n"

	l.mu.Lock()
	defer l.mu.Unlock()
	day := now.Format("2006-01-02")
	if l.file == nil || l.day != day {
		if l.file != nil {
			_ = l.file.Close()
		}
		f, err := os.OpenFile(filepath.Join(l.dir, day+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			l.file = nil
			return
		}
		l.file, l.day = f, day
	}
	_, _ = l.file.WriteString(line)
}

// close 关闭当前日志文件，程序退出时调用。
func (l *logger) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// files 返回日志目录里的日志文件，按日期从旧到新排列。
func (l *logger) files() []string {
	matches, _ := filepath.Glob(filepath.Join(l.dir, "????-??-??.log"))
	sort.Strings(matches)
	return matches
}

// prune 删掉超过 logKeepDays 天的日志文件。
func (l *logger) prune() {
	cutoff := time.Now().AddDate(0, 0, -logKeepDays).Format("2006-01-02")
	for _, f := range l.files() {
		if strings.TrimSuffix(filepath.Base(f), ".log") < cutoff {
			_ = os.Remove(f)
		}
	}
}

// read 读取日志行：taskID 不为空时只返回这个任务的记录，为空时返回全部；
// 最多返回最新的 limit 行。
func (l *logger) read(taskID string, limit int) []string {
	l.mu.Lock()
	if l.file != nil {
		_ = l.file.Sync()
	}
	l.mu.Unlock()
	needle := ""
	if taskID != "" {
		needle = "[" + taskID + "]"
	}
	var lines []string
	for _, path := range l.files() {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 64*1024), 1024*1024)
		for s.Scan() {
			if needle == "" || strings.Contains(s.Text(), needle) {
				lines = append(lines, s.Text())
			}
		}
		_ = f.Close()
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}

// urlPattern 匹配日志里出现的网址和代理地址。
var urlPattern = regexp.MustCompile(`(?i)\b(?:https?|socks5h?)://[^\s"'<>()（），。]+`)

// redact 隐藏网址里的敏感部分：问号后面的参数、#后面的片段、地址里的用户名密码。
func redact(s string) string {
	return urlPattern.ReplaceAllStringFunc(s, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return raw
		}
		out := u.Scheme + "://"
		if u.User != nil {
			out += "***@"
		}
		out += u.Host + u.EscapedPath()
		if u.RawQuery != "" || u.Fragment != "" {
			out += "?…"
		}
		return out
	})
}

// oneLine 把文字压成一行并按字数截断。
func oneLine(s string, limit int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return string(r)
}

// logApp 记一条程序本身的事件。
func (a *App) logApp(level, format string, args ...any) {
	a.logs.write(level, "", "", fmt.Sprintf(format, args...))
}

// logTask 记一条某个任务的事件。
func (a *App) logTask(t task, level, format string, args ...any) {
	a.logs.write(level, t.ID, taskTitle(t), fmt.Sprintf(format, args...))
}

// taskLogger 返回一个可以交给下载核心和 yt-dlp 的日志函数，写出的每条记录都归到这个任务名下。
func (a *App) taskLogger(t task) func(level, msg string) {
	title := taskTitle(t)
	return func(level, msg string) { a.logs.write(level, t.ID, title, msg) }
}

// taskTitle 返回任务的标题，没有标题时用原始链接。
func taskTitle(t task) string {
	if t.Title != "" {
		return t.Title
	}
	return t.Source
}
