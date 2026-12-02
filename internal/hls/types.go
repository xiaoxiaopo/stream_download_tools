package hls

import (
	"net/http"
	"sync"
	"sync/atomic"
)

// Options 是 Download 的输入参数集合。
//
// 零值不安全：Output 和 URL 必须由调用方提供，其余字段为零值时由 Download
// 填入默认值（Workers=1、Retries=0、WorkDir=Output+".work"）。
type Options struct {
	// URL 是播放列表地址，可以是主播放列表（master）或媒体播放列表（media），
	// 也允许是 .m3u8 的直接地址。必须是 http 或 https 协议。
	URL string
	// Output 是最终输出文件路径。扩展名决定后续处理方式：
	// .ts 直接复制合并结果，其它扩展名需要 FFmpegPath 才能重新封装。
	Output string
	// WorkDir 存放分片、初始化段和 resume.json 的工作目录。
	// 为空时使用 Output + ".work"。下载成功后默认会被清理，见 KeepWorkDir。
	WorkDir string
	// Headers 是附加到播放列表、分片和密钥请求上的 HTTP 头，
	// 常用于携带 Referer、Cookie、Origin 等防盗链信息。
	Headers http.Header
	// Workers 是并发下载分片的 goroutine 数量，小于 1 时按 1 处理。
	Workers int
	// Retries 是单个请求的最大重试次数（首次请求之外），负数按 0 处理。
	Retries int
	// MaxHeight 是清晰度上限，单位为像素行数；0 表示不限制。
	// 仅在输入为主播放列表、需要选择变体流时生效。
	MaxHeight int
	// FFmpegPath 是 FFmpeg 可执行文件路径，非 .ts 输出时为必填。
	FFmpegPath string
	// Proxy 是 HTTP/HTTPS/SOCKS5 代理地址，为空表示直连。
	Proxy string
	// KeepWorkDir 为 true 时下载成功后保留 WorkDir（分片、resume.json 等），便于排错。
	// 默认 false：成功后清理工作目录，避免一个视频在硬盘上占三份空间。
	// 失败、暂停或取消时无论如何都会保留，以便断点续传。
	KeepWorkDir bool
	// Progress 是进度回调。它由多个下载 worker 并发调用，
	// 实现方需要自行保证线程安全，且不要在回调里做耗时操作。
	Progress func(Progress)
	// Log 接收下载过程中的事件（网络错误、重试、清理失败等），level 为 info / warn / error。
	// 可为 nil。它可能被多个 worker 并发调用，实现方需要自行保证线程安全。
	Log func(level, msg string)
	// OnLeftover 在下载成功后清理工作目录时，有文件删不掉（多半被杀毒软件占用）时调用，
	// 每个删不掉的文件调用一次。可为 nil。
	OnLeftover func(path string, err error)
}

// Progress 表示分片级别的下载进度快照。
//
// Done 为已完成分片数，Total 为播放列表中的分片总数；
// Bytes 是本次运行累计从网络收到的字节数（不含以前已经下好的分片），用于计算下载速度。
type Progress struct {
	Done, Total int
	Bytes       int64
	// Stage 是分片下完之后的收尾阶段：为空表示还在下载分片，
	// "merging" 表示正在合并视频，"converting" 表示正在转换格式（TS、仅音频 M4A）。
	Stage string
}

// playlist 是解析后的媒体播放列表。
type playlist struct {
	// Segments 是按播放顺序排列的分片列表。
	Segments []segment
	// InitURI 是 EXT-X-MAP 指定的初始化段地址，仅 fMP4 流使用；为空表示无初始化段。
	InitURI string
	// EndList 表示播放列表包含 EXT-X-ENDLIST，即点播（有限）流。
	// 为 false 时说明是 live 流，Download 会直接报错拒绝处理。
	EndList bool
}

// segment 是单个媒体分片的全部下载所需信息。
type segment struct {
	// URI 是解析后的绝对地址。
	URI string
	// Sequence 是该分片的媒体序号，AES-128 未显式给出 IV 时用它推导 IV。
	Sequence uint64
	// Key 是该分片使用的加密信息，nil 表示未加密。
	// 解析时已做深拷贝，同一分片后续不会被后续 EXT-X-KEY 覆盖。
	Key *keyInfo
	// RangeStart 和 RangeLength 描述 EXT-X-BYTERANGE 字节范围。
	RangeStart int64
	// RangeLength 是字节范围的字节数。
	RangeLength int64
	// HasRange 为 true 时请求需携带 Range 头，并要求服务器返回 206。
	HasRange bool
}

// keyInfo 描述一个 EXT-X-KEY 标签中的 AES-128 密钥信息。
type keyInfo struct {
	// URI 是密钥的绝对地址，多个分片共享同一 URI 时只会下载一次。
	URI string
	// IV 是 16 字节初始向量；为空时由分片序号按 HLS 规范推导。
	IV []byte
}

// variant 是主播放列表中的一个变体流。
type variant struct {
	// URI 是变体流播放列表的绝对地址。
	URI string
	// Bandwidth 是 BANDWIDTH 属性，用于在多个候选中挑选最高码率。
	Bandwidth int64
	// Height 是 RESOLUTION 属性的高度部分，未知时为 0。
	Height int
}

// resumeState 是持久化到 resume.json 的断点续传记录。
//
// 该结构同时充当"播放列表指纹"：Source、InitURI 和 Segments 全部一致时，
// 才认为旧记录仍然适用于本次播放列表，否则丢弃进度重新下载。
type resumeState struct {
	// Version 是记录格式版本，不匹配时直接作废旧记录。
	Version int `json:"version"`
	// Source 是实际解析的媒体播放列表地址（主播放列表已解析到变体流）。
	Source string `json:"source"`
	// InitURI 是初始化段地址，参与指纹比对。
	InitURI string `json:"init_uri,omitempty"`
	// Segments 是每个分片的身份串，由 segmentIdentity 生成，参与指纹比对。
	Segments []string `json:"segments"`
	// Completed 与 Segments 等长，标记对应分片是否已下载完成。
	Completed []bool `json:"completed"`
}

// job 是投递给下载 worker 的任务单元。
type job struct {
	// index 是分片在 playlist.Segments 中的下标，同时决定分片文件名。
	index int
	// seg 是该分片的下载参数。
	seg segment
}

// result 是下载 worker 回传给主 goroutine 的执行结果。
type result struct {
	// index 是分片下标，仅用于诊断。
	index int
	// err 非空表示该分片下载或解密失败。
	err error
}

// fetcher 负责实际发起 HTTP 请求，并在多个 worker 之间共享。
//
// 它被设计为并发安全：headers 只读，keys 由 keyMu 保护。
type fetcher struct {
	// client 是带超时和可选代理的 HTTP 客户端。
	client *http.Client
	// headers 是每次请求都会克隆附加的 HTTP 头。
	headers http.Header
	// retries 是单个请求的最大重试次数。
	retries int
	// workDir 是工作目录，保留给需要落盘临时文件的调用方使用。
	workDir string
	// keyMu 保护 keys，避免多个 worker 同时下载同一密钥。
	keyMu sync.Mutex
	// keys 按密钥 URI 缓存已下载的 AES-128 密钥。
	keys map[string][]byte
	// log 是 Options.Log，可为 nil；通过 logf 调用。
	log func(level, msg string)
	// bytes 累计本次运行从网络收到的分片字节数，多个 worker 并发累加，用于计算下载速度。
	bytes atomic.Int64
}
