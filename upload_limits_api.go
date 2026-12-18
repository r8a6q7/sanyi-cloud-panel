package main

// 上传限额的设置页接口：把当前限额、这台机器的底子、以及"建议用哪一档"一次给前端。
//
// 设计上刻意不给一堆开关：管理员只需要回答一个问题——"这台机器一个月多少流量"，
// 剩下的（图多大、音频多大、合计多大）由档位决定，面板自己算。

import (
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// machineFacts 选档时要看的几样东西。全是从系统里读出来的，不猜。
func machineFacts() (cores, memMB, diskFreeGB int) {
	cores = runtime.NumCPU()
	if m := memoryInfo(); m != nil {
		if v, ok := m["total"].(float64); ok && v > 0 {
			memMB = int(v)
		}
	}
	if memMB == 0 {
		memMB = 1024
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs("/", &st); err == nil {
		diskFreeGB = int(st.Bavail * uint64(st.Bsize) / (1 << 30))
	}
	return
}

// recommendTier 给一档建议。flowGB：-1 表示不知道，0 表示不限流量，其余是月流量。
//
// 判断顺序有讲究：先看流量（真正卡脖子的是它），再看内存核数（1 核 1G 的机器
// 光压图就费劲，流量再大也别放开）。两样都读不到就按普通档，宁严不松。
func recommendTier(cores, memMB, flowGB int) (tier, reason string) {
	switch {
	case flowGB == 0: // 不限流量
		return tierOpen, "你说流量不限，这档可以放开了用：图片 5MB、音频 500MB"
	case memMB <= 1536 || cores <= 1:
		return tierLight, "这台是 " + itoa(cores) + " 核 " + itoa(memMB) + "MB 内存，机器小，先按省流量档用着最稳"
	case flowGB > 0 && flowGB <= 500:
		return tierLight, "一个月 " + itoa(flowGB) + "G 流量，紧着用：图片 2MB 以内、视频不收"
	case flowGB > 2048:
		return tierOpen, "一个月 " + itoa(flowGB) + "G 以上，流量富裕，可以放开"
	}
	return tierNormal, "按普通档走：图片 3MB、音频 50MB、视频不收，一次合计 1GB 以内"
}

// apiUploadLimitsGet 当前限额 + 机器情况 + 建议。
func apiUploadLimitsGet(w http.ResponseWriter, r *http.Request) {
	cores, memMB, diskFreeGB := machineFacts()
	flowGB := -1
	if v := strings.TrimSpace(db.Settings[setUploadFlowGB]); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			flowGB = n
		}
	}
	tier, reason := recommendTier(cores, memMB, flowGB)
	okJSON(w, map[string]any{
		"limits": uploadLimitsPayload(),
		"custom": map[string]any{
			"image_mb": mbOf(db.Settings[setUploadImageMB]),
			"audio_mb": mbOf(db.Settings[setUploadAudioMB]),
			"total_mb": mbOf(db.Settings[setUploadTotalMB]),
		},
		"machine": map[string]any{
			"cores": cores, "mem_mb": memMB, "disk_free_gb": diskFreeGB,
			"public_ip": cachedPublicIP(),
		},
		"flow_gb":     flowGB,
		"asked":       db.Settings[setUploadTierAsked] == "1",
		"recommended": map[string]any{"tier": tier, "name": tierName(tier), "reason": reason},
		"tiers": []map[string]any{
			{"id": tierLight, "name": "省流量", "desc": "1 核 1G 的小机器，或者月流量 500G 以内", "image_mb": 2, "audio_mb": 10, "total_mb": 200},
			{"id": tierNormal, "name": "普通", "desc": "月流量 500G 到 2T", "image_mb": 3, "audio_mb": 50, "total_mb": 1024},
			{"id": tierOpen, "name": "放开", "desc": "月流量 2T 以上，或者不限流量", "image_mb": 5, "audio_mb": 500, "total_mb": 2048},
			{"id": tierCustom, "name": "自定义", "desc": "自己填图片、音频、合计三个数", "image_mb": 0, "audio_mb": 0, "total_mb": 0},
		},
	}, "ok")
}

func mbOf(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// apiUploadLimitsSave 保存档位。自定义档的三个数只认 1 到 10240 MB 之间的整数，
// 填错了当场说，不落一个能把上传全堵死的 0。
func apiUploadLimitsSave(w http.ResponseWriter, r *http.Request) {
	m := jsonBody(r)
	tier := strings.TrimSpace(strVal(m, "tier"))
	switch tier {
	case tierLight, tierNormal, tierOpen, tierCustom:
	default:
		failJSON(w, "不认识的档位", 1)
		return
	}
	updates := map[string]string{setUploadTier: tier}
	if tier == tierCustom {
		for _, f := range []struct {
			key string
			val any
			min int
		}{
			{setUploadImageMB, m["image_mb"], 1},
			{setUploadAudioMB, m["audio_mb"], 1},
			{setUploadTotalMB, m["total_mb"], 1},
		} {
			n := intValOf(f.val)
			if n < f.min || n > 10240 {
				failJSON(w, "自定义的数要在 1 到 10240 MB 之间", 1)
				return
			}
			updates[f.key] = itoa(n)
		}
	}
	if v, ok := m["flow_gb"]; ok {
		n := intValOf(v)
		if n < -1 || n > 1000000 {
			failJSON(w, "流量填得不对", 1)
			return
		}
		updates[setUploadFlowGB] = itoa(n)
	}
	updates[setUploadTierAsked] = "1"
	// 临时放开单文件大小：只认 true/1/"1"，其它一律当成关
	if v, ok := m["big_ok"]; ok {
		if b, isB := v.(bool); isB && b {
			updates[setUploadBigOK] = "1"
		} else {
			updates[setUploadBigOK] = ""
		}
	}

	for k, v := range updates {
		db.setSetting(k, v)
	}
	db.logOp(sessionOf(r).Username, "设置上传限额", "档位 "+tierName(tier))

	l := currentUploadLimit()
	okJSON(w, uploadLimitsPayload(), "记下了："+tierName(l.Tier)+"档，图片 "+humanSize(l.ImageMax)+
		" 以内、音频 "+humanSize(l.AudioMax)+" 以内、视频不收")
}

// intValOf 前端可能传数字也可能传字符串，统一成 int。
func intValOf(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(t))
		return n
	}
	return -999
}

// diskFreeFor 给测试用：磁盘剩余空间（GB）。
func diskFreeFor(path string) int {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0
	}
	return int(st.Bavail * uint64(st.Bsize) / (1 << 30))
}
