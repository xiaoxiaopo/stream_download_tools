package hls

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// parseMaster 解析主播放列表并挑选一个变体流。
//
// 返回值含义：
//   - isMaster 为 false 时，输入本身就是媒体播放列表，返回的 URI 无意义，
//     调用方应继续用原始地址解析媒体列表；
//   - isMaster 为 true 时，返回的 URI 是选中变体流的绝对地址。
//
// 选择规则：先按 maxHeight 过滤（maxHeight<=0、高度未知的流一律保留），
// 再在候选集中取 BANDWIDTH 最大者。这样"自动最高"会退化为取最高码率，
// 而给定上限时会取该上限以内码率最高的一路。
//
// base 用于把相对地址解析成绝对地址；只有紧跟 #EXT-X-STREAM-INF 的
// 第一行非空、非注释行才被视为变体流地址。
func parseMaster(data []byte, base *url.URL, maxHeight int) (string, bool, error) {
	s := bufio.NewScanner(bytes.NewReader(data))
	var next *variant
	var choices []variant
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			v := variant{}
			v.Bandwidth, _ = strconv.ParseInt(attrs["BANDWIDTH"], 10, 64)
			if res := strings.SplitN(attrs["RESOLUTION"], "x", 2); len(res) == 2 {
				v.Height, _ = strconv.Atoi(res[1])
			}
			next = &v
			continue
		}
		if next != nil && line != "" && !strings.HasPrefix(line, "#") {
			ref, err := base.Parse(line)
			if err != nil {
				return "", true, err
			}
			next.URI = ref.String()
			choices = append(choices, *next)
			next = nil
		}
	}
	if err := s.Err(); err != nil {
		return "", true, err
	}
	if len(choices) == 0 {
		return "", false, nil
	}
	eligible := choices[:0]
	for _, v := range choices {
		if maxHeight <= 0 || v.Height == 0 || v.Height <= maxHeight {
			eligible = append(eligible, v)
		}
	}
	if len(eligible) == 0 {
		return "", true, fmt.Errorf("no HLS variant is at or below max height %d", maxHeight)
	}
	best := eligible[0]
	for _, v := range eligible[1:] {
		if v.Bandwidth > best.Bandwidth {
			best = v
		}
	}
	return best.URI, true, nil
}

// parseMedia 解析媒体播放列表，提取分片列表、初始化段和加密信息。
//
// 支持的标签：EXT-X-MEDIA-SEQUENCE、EXT-X-KEY（NONE / AES-128）、
// EXT-X-BYTERANGE、EXT-X-MAP、EXT-X-ENDLIST；其余标签（如
// EXT-X-DISCONTINUITY、EXT-X-PROGRAM-DATE-TIME）被安全忽略。
//
// 关键状态说明：
//   - sequence 从 EXT-X-MEDIA-SEQUENCE 起算，每个分片自增，用于推导隐式 IV；
//   - currentKey 在遇到新的 EXT-X-KEY 时替换，写入分片前会深拷贝，
//     因此同一分片不会被后续标签改写的密钥影响；
//   - pendingRange 暂存 EXT-X-BYTERANGE，由下一个分片地址消费；
//   - 省略偏移量的字节范围（"length@offset" 中的 @offset）按 HLS 规范
//     续接同一 URI 上一次的结束位置，URI 变化时报错。
//
// 不支持的加密方式（SAMPLE-AES 等 DRM）会直接返回错误，避免产出损坏文件。
func parseMedia(data []byte, base *url.URL) (playlist, error) {
	var p playlist
	s := bufio.NewScanner(bytes.NewReader(data))
	s.Buffer(make([]byte, 4096), 2*1024*1024)
	sequence := uint64(0)
	var pendingRange string
	var previousRangeEnd int64
	var previousRangeURI string
	var currentKey *keyInfo
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			n, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")), 10, 64)
			if err != nil {
				return p, fmt.Errorf("invalid media sequence: %w", err)
			}
			sequence = n
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			if strings.EqualFold(attrs["METHOD"], "NONE") {
				currentKey = nil
				continue
			}
			if !strings.EqualFold(attrs["METHOD"], "AES-128") {
				return p, fmt.Errorf("unsupported HLS encryption method %q", attrs["METHOD"])
			}
			keyURL, err := base.Parse(attrs["URI"])
			if err != nil || attrs["URI"] == "" {
				return p, fmt.Errorf("invalid AES-128 key URI")
			}
			k := &keyInfo{URI: keyURL.String()}
			if iv := strings.TrimPrefix(strings.ToLower(attrs["IV"]), "0x"); iv != "" {
				if len(iv)%2 != 0 {
					iv = "0" + iv
				}
				decoded, err := hex.DecodeString(iv)
				if err != nil || len(decoded) > 16 {
					return p, fmt.Errorf("invalid AES IV")
				}
				k.IV = make([]byte, 16)
				copy(k.IV[16-len(decoded):], decoded)
			}
			currentKey = k
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			pendingRange = strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"))
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			u, err := base.Parse(attrs["URI"])
			if err != nil || attrs["URI"] == "" {
				return p, fmt.Errorf("invalid EXT-X-MAP URI")
			}
			p.InitURI = u.String()
		case line == "#EXT-X-ENDLIST":
			p.EndList = true
		case line != "" && !strings.HasPrefix(line, "#"):
			u, err := base.Parse(line)
			if err != nil {
				return p, err
			}
			seg := segment{URI: u.String(), Sequence: sequence, Key: cloneKey(currentKey)}
			if pendingRange != "" {
				lengthText, offsetText, hasOffset := strings.Cut(pendingRange, "@")
				length, err := strconv.ParseInt(lengthText, 10, 64)
				if err != nil || length <= 0 {
					return p, fmt.Errorf("invalid HLS byte range %q", pendingRange)
				}
				start := previousRangeEnd
				if hasOffset {
					start, err = strconv.ParseInt(offsetText, 10, 64)
					if err != nil || start < 0 {
						return p, fmt.Errorf("invalid HLS byte range offset %q", pendingRange)
					}
				} else if previousRangeURI != u.String() {
					return p, fmt.Errorf("implicit byte range offset requires consecutive ranges from the same URI")
				}
				seg.RangeStart, seg.RangeLength, seg.HasRange = start, length, true
				previousRangeEnd = start + length
				previousRangeURI = u.String()
			} else {
				previousRangeEnd = 0
				previousRangeURI = ""
			}
			p.Segments = append(p.Segments, seg)
			sequence++
			pendingRange = ""
		}
	}
	if err := s.Err(); err != nil {
		return p, err
	}
	if len(p.Segments) == 0 {
		return p, fmt.Errorf("playlist contains no media segments")
	}
	return p, nil
}

// cloneKey 深拷贝密钥信息，保证每个分片持有独立的 IV 切片。
//
// 播放列表里一个 EXT-X-KEY 会作用到其后所有分片，如果直接共享同一个
// *keyInfo，后续标签改写 IV 时会连带影响已入列的分片。
func cloneKey(k *keyInfo) *keyInfo {
	if k == nil {
		return nil
	}
	c := *k
	c.IV = append([]byte(nil), k.IV...)
	return &c
}

// parseAttrs 解析 HLS 标签中以逗号分隔的 KEY=VALUE 属性列表。
//
// 双引号内的逗号不作为分隔符，因此 URI="a,b.m3u8" 这类取值能被正确保留。
// 结果键值两端的空白会被裁剪，值两端的双引号会被去掉。
// 不含等号的片段（格式错误）被跳过而不是报错，以兼容不规范的播放列表。
// 注意：本函数不处理转义引号（\"），符合 HLS 属性列表不使用转义的约定。
func parseAttrs(s string) map[string]string {
	out := map[string]string{}
	var b strings.Builder
	quoted := false
	parts := []string{}
	for _, r := range s {
		if r == '"' {
			quoted = !quoted
		}
		if r == ',' && !quoted {
			parts = append(parts, b.String())
			b.Reset()
			continue
		}
		b.WriteRune(r)
	}
	parts = append(parts, b.String())
	for _, p := range parts {
		k, v, ok := strings.Cut(p, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), "\"")
	}
	return out
}
