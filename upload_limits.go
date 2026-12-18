package main

// 网站里能放多大的文件：按"这台机器扛不扛得住"分档限。
//
// 为什么按档位、不给一堆勾选框：上传的人不懂"这台机器月流量多少G"，懂的是
// 管理员，但管理员也不想一个个填数字。真正卡脖子的只有一件事——这台机器能
// 承受多少。所以让他选一个档，面板自己套一组限额，上传页上把那组数字直接用
// 白话说出来。
//
// 视频一律不收：一个 100MB 的片子十个人看就是 1G 流量，轻量云那点流量几天就
// 见底；备份包也跟着变胖，异地再送一份，来回都是钱。真要用视频，传 B 站、拿
// 嵌入代码贴外链，比放本机既省钱又有播放数据。

import (
	"bufio"
	"io"
	"strconv"
	"strings"
)

const (
	tierLight  = "light"  // 省流量：月流量 500G 以内，或者 1 核 1G 的小机器
	tierNormal = "normal" // 普通：500G 到 2T
	tierOpen   = "open"   // 放开：2T 以上，或者境外不限流量
	tierCustom = "custom" // 自定义：懂行的自己填
)

// 设置项的键。放在 db.Settings 里，不动 Store 结构，老 store.json 不用迁移。
const (
	setUploadTier      = "upload_tier"
	setUploadImageMB   = "upload_image_mb"
	setUploadAudioMB   = "upload_audio_mb"
	setUploadTotalMB   = "upload_total_mb"
	setUploadFlowGB    = "upload_flow_gb"    // 管理员填的月流量，只用来推荐档位和提示
	setUploadTierAsked = "upload_tier_asked" // 1 表示已经问过流量、定过档
	setUploadBigOK     = "upload_big_ok"     // 1 表示管理员临时放开单文件大小
)

// uploadLimit 一档的四个数。VideoMax 恒为 0（视频一律不收），留着字段是为了
// 让"以后有人想放开"这件事有地方落，而不是到处散着 if。
type uploadLimit struct {
	Tier     string
	ImageMax int64
	AudioMax int64
	VideoMax int64
	TotalMax int64
	BigOK    bool // 管理员临时放开：不按档卡大小，只留 256MB 的硬顶
}

// 预设三档。数字改动只在这里，别的地方一律读这个函数。
func tierLimit(tier string) uploadLimit {
	switch tier {
	case tierLight:
		return uploadLimit{Tier: tierLight, ImageMax: 2 << 20, AudioMax: 10 << 20, TotalMax: 200 << 20}
	case tierOpen:
		return uploadLimit{Tier: tierOpen, ImageMax: 5 << 20, AudioMax: 500 << 20, TotalMax: 2048 << 20}
	case tierCustom:
		return uploadLimit{Tier: tierCustom, ImageMax: 2 << 20, AudioMax: 10 << 20, TotalMax: 200 << 20}
	default:
		return uploadLimit{Tier: tierNormal, ImageMax: 3 << 20, AudioMax: 50 << 20, TotalMax: 1024 << 20}
	}
}

// currentUploadLimit 取当前生效的限额。没设置过按"普通"档，宁可先严一点。
func currentUploadLimit() uploadLimit {
	// db 还没就绪时不能崩（启动早期、单测里都可能碰到），按普通档算
	if db == nil {
		return tierLimit(tierNormal)
	}
	tier := strings.TrimSpace(db.Settings[setUploadTier])
	switch tier {
	case tierLight, tierNormal, tierOpen, tierCustom:
	default:
		tier = tierNormal
	}
	l := tierLimit(tier)
	if tier == tierCustom {
		// 自定义只认正整数，填错了退回预设，不留一个 0 字节的上限把上传全堵死
		if v := settingMB(setUploadImageMB); v > 0 {
			l.ImageMax = v
		}
		if v := settingMB(setUploadAudioMB); v > 0 {
			l.AudioMax = v
		}
		if v := settingMB(setUploadTotalMB); v > 0 {
			l.TotalMax = v
		}
	}
	// 合计不可能小于单个，否则传什么都过不去
	if l.TotalMax < l.ImageMax {
		l.TotalMax = l.ImageMax
	}
	// 管理员临时放开：偶尔要传一张自己拍的原图当首图，卡在 3MB 会骂人。
	// 只放开大小，视频照样不收，页面上写明"传完记得关掉"。
	if db.Settings[setUploadBigOK] == "1" {
		l.BigOK = true
		l.ImageMax = uploadPartMax
		l.AudioMax = uploadPartMax
		l.TotalMax = uploadTotalMax
	}
	return l
}

func settingMB(key string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(db.Settings[key]), 10, 64)
	if err != nil || n <= 0 || n > 100000 {
		return 0
	}
	return n << 20
}

// tierName 给人看的名字
func tierName(tier string) string {
	switch tier {
	case tierLight:
		return "省流量"
	case tierOpen:
		return "放开"
	case tierCustom:
		return "自定义"
	default:
		return "普通"
	}
}

// ---------- 认文件是什么 ----------

const (
	kindOther = iota
	kindImage
	kindAudio
	kindVideo
)

// sniffUpKind 判断这个文件到底是图、是音频、还是视频。
//
// 光看后缀不行：把 .mp4 改成 .jpg 就绕过去了，所以先看文件头（前 12 个字节），
// 认不出来才退回看后缀。文件头判断不消耗数据——调用方给的是 bufio 的 Peek
// 结果，后面照样从头读。
func sniffUpKind(head []byte, name string) int {
	ext := strings.ToLower(strings.TrimPrefix(filepathExt(name), "."))

	// 视频容器：MP4/MOV/M4V 系都是 ftyp 开头，靠后面的 brand 再分
	if len(head) >= 12 && string(head[4:8]) == "ftyp" {
		brand := strings.ToLower(string(head[8:12]))
		switch {
		case strings.HasPrefix(brand, "avi"), strings.HasPrefix(brand, "heic"),
			strings.HasPrefix(brand, "heix"), strings.HasPrefix(brand, "heim"),
			strings.HasPrefix(brand, "heis"), strings.HasPrefix(brand, "mif1"),
			strings.HasPrefix(brand, "msf1"):
			return kindImage
		case strings.HasPrefix(brand, "m4a"):
			return kindAudio
		default: // isom / mp41 / mp42 / qt 这些是视频
			return kindVideo
		}
	}
	// WebM / MKV
	if len(head) >= 4 && head[0] == 0x1A && head[1] == 0x45 && head[2] == 0xDF && head[3] == 0xA3 {
		return kindVideo
	}
	// RIFF 这一族：WAVE 是音频、WEBP 是图片、AVI 是视频。
	// 注意 WEBP 必须先判，否则会被当成视频误杀。
	if len(head) >= 12 && string(head[0:4]) == "RIFF" {
		switch string(head[8:12]) {
		case "WAVE":
			return kindAudio
		case "WEBP":
			return kindImage
		}
		return kindVideo
	}
	// 音频：ID3 / OggS / fLaC / MPEG 帧同步
	if len(head) >= 3 && string(head[0:3]) == "ID3" {
		return kindAudio
	}
	if len(head) >= 4 && string(head[0:4]) == "OggS" {
		return kindAudio
	}
	if len(head) >= 4 && string(head[0:4]) == "fLaC" {
		return kindAudio
	}
	if len(head) >= 2 && head[0] == 0xFF && (head[1]&0xE0) == 0xE0 {
		return kindAudio
	}
	// 图片魔数
	if len(head) >= 8 && head[0] == 0x89 && string(head[1:4]) == "PNG" {
		return kindImage
	}
	if len(head) >= 3 && head[0] == 0xFF && head[1] == 0xD8 && head[2] == 0xFF {
		return kindImage
	}
	if len(head) >= 6 && (string(head[0:6]) == "GIF87a" || string(head[0:6]) == "GIF89a") {
		return kindImage
	}
	if len(head) >= 2 && head[0] == 'B' && head[1] == 'M' {
		return kindImage
	}

	// 头认不出来：退回看后缀，别因为一个奇怪格式就放过去
	return kindByExt(ext)
}

func kindByExt(ext string) int {
	switch ext {
	case "png", "jpg", "jpeg", "gif", "webp", "avif", "ico", "svg", "bmp", "tif", "tiff", "heic", "heif":
		return kindImage
	case "mp3", "wav", "m4a", "ogg", "oga", "flac", "aac", "opus", "wma":
		return kindAudio
	case "mp4", "webm", "mov", "m4v", "avi", "mkv", "flv", "wmv", "mpeg", "mpg", "3gp", "ts", "m3u8":
		return kindVideo
	}
	return kindOther
}

// filepathExt 取小写后缀（含点）。单独抽出来是为了测试好打桩，也避免到处 import path/filepath。
func filepathExt(name string) string {
	i := strings.LastIndexByte(name, '.')
	if i < 0 || i == len(name)-1 {
		return ""
	}
	return strings.ToLower(name[i:])
}

// limitFor 某类文件在这一档里最多能让多大。0 表示这一类不收。
func (l uploadLimit) limitFor(kind int) int64 {
	switch kind {
	case kindImage:
		return l.ImageMax
	case kindAudio:
		return l.AudioMax
	case kindVideo:
		return l.VideoMax
	}
	return l.TotalMax // 代码、字体、PDF 这些不单独卡，跟着合计走
}

// videoRefusal 视频被拒时给的话：告诉他为什么、怎么办，不是干巴巴一句"超出限制"。
func videoRefusal() string {
	return "视频咱们不收。一个片子十个人看就是 1G 流量，服务器那点流量几天就见底。" +
		"传 B 站：视频页 → 分享 → 嵌入代码，把那一段贴到网页里，站里只留一行代码，一点都不占流量。"
}

// sizeRefusal 图片、音频超了给的话。带上实际大小和上限，再给一个能照着做的办法。
func (l uploadLimit) sizeRefusal(kind int, name string, size int64) string {
	what := "图片"
	tip := "手机相册里「编辑 → 调整大小」存一遍再传，一般能小到原来的十分之一"
	max := l.ImageMax
	if kind == kindAudio {
		what = "音频"
		tip = "导出时选低一点的码率（128k 够用），或者截短一点"
		max = l.AudioMax
	}
	// size 是"读到上限+1 就停"的那个数，不是文件真实大小。写具体数字会说成
	// "有 2.0MB、上限 2.0MB"，用户以为面板算错——只说超了，不说多大。
	return name + " 超过这一档" + what + "的上限 " + humanSize(max) + "。" +
		"面板不会替你把文件改小，你处理一下再传：" + tip + "。"
}

// uploadLimitsPayload 给前端和 AI 规则接口用的一份说明。
// 让上传页面和 AI 都能一次读全"这一档收什么、收多大、视频怎么办"。
func uploadLimitsPayload() map[string]any {
	l := currentUploadLimit()
	return map[string]any{
		"tier":           l.Tier,
		"tier_name":      tierName(l.Tier),
		"image_max":      l.ImageMax,
		"audio_max":      l.AudioMax,
		"video_max":      l.VideoMax,
		"total_max":      l.TotalMax,
		"big_ok":         l.BigOK,
		"video_rule":     "视频一律不收，传 B 站用嵌入代码贴外链",
		"other_max":      l.TotalMax,
		"refusal_sample": videoRefusal(),
	}
}

// peekHead 从流里偷看前 12 个字节，不往后挪读指针。
// bufio 的 Peek 只是把数据读进它自己的缓冲区，后面照样从头读得到，
// 所以落盘内容和原来一个字节都不差。
func peekHead(br *bufio.Reader) []byte {
	head, _ := br.Peek(12)
	return head
}

// limitedCopy 把 part 写进 dst，最多写 limit+1 个字节。
// 多写这一个字节是为了分辨"正好等于上限"和"超了"，不是多收一点。
func limitedCopy(dst io.Writer, src io.Reader, limit int64) (int64, error) {
	return io.Copy(dst, io.LimitReader(src, limit+1))
}
