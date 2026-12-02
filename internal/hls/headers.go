// Package hls 实现了一个不依赖外部工具的 HLS（HTTP Live Streaming）下载核心。
//
// 该包负责以下环节：
//   - 解析主播放列表（master playlist），按清晰度上限挑选合适的变体流；
//   - 解析媒体播放列表（media playlist），提取分片地址、字节范围、初始化段和 AES-128 密钥信息；
//   - 以固定并发数下载分片，支持失败重试、HTTP Range 请求和 AES-128-CBC 解密；
//   - 通过 resume.json 记录已完成分片，实现进程重启后的断点续传；
//   - 合并分片，并按需调用 FFmpeg 重新封装为目标容器格式。
//
// 该包不处理 DRM（SAMPLE-AES、Widevine 等）内容，也不支持 live 播放列表。
package hls

import (
	"fmt"
	"net/http"
	"strings"
)

// ParseHeaders 把多行文本解析成 http.Header，供播放列表和分片请求复用。
//
// 输入格式为每行一个 "Name: Value"，行分隔符同时接受 CRLF 和 LF，
// 空行会被忽略；名字或值两端的空白会被裁剪。
// 任意一行缺少冒号或名字为空时，整个解析失败并返回带行内容的错误，
// 便于在设置界面直接把问题反馈给用户。
//
// 注意：同一名字重复出现时使用 Set，后出现的值会覆盖先前的值。
func ParseHeaders(raw string) (http.Header, error) {
	h := make(http.Header)
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("invalid HTTP header %q; expected Name: Value", line)
		}
		h.Set(strings.TrimSpace(name), strings.TrimSpace(value))
	}
	return h, nil
}
