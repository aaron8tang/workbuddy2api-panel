// risk.go Qoder 国际版签到风控身份（UMID）。
//
// 事实依据（本机 Qoder 客户端 0.5.3）：
//  1. resources/app.asar.unpacked/node_modules/@qoder-ai/qoder-agent-sdk/dist/_worker/
//     qoder-worker-runtime.obf.mjs 中 requireMachineIdentity() 给 sash 请求加
//     Cosy-MachineId / Cosy-MachineCode / Cosy-MachineToken / Cosy-MachineType /
//     Cosy-MachineHostname 头；后端据此下发国际版每日 campaign。
//  2. resources/umid/runtime-info.exe 是官方设备身份组件，调用方式：
//     echo '{"account":"<uid>"}' | runtime-info.exe <env> --account-stdin
//     输出一行 JSON：{"machineCode":"...","machineToken":"...","machineType":"..."}。
//     env 3 = 桌面客户端，4 = CLI（thirdparty 的 qoder checkin 文档同口径）。
//  3. 2026-11-06 定论（推翻此前「服务端按账号+时间窗下发」的结论）：
//     桌面主进程 N1x() 给 sash 请求带 Cosy-ClientType = String(q5.clientType) = "10"
//     （q5 见 out/main/electronMain.js），不是 "qoder"/"qoderapp"/"desktop" 这类名称。
//     实测：字符串 clientType → campaigns 恒空、hasClaimableCampaign=false；
//     改成 "10" → showCampaign=true；"10" + UMID 风控头 → claimable=true，且下发
//     act-20261102-999（CLAIM_BENEFIT / CREDITS 100 / RELATIVE_DAYS 30）可领取行。
//     空列表是请求口径错误，与账号、时间窗、token 类型无关。
//  4. 「每天领 100 Credits」= campaigns 体系（桌面权益中心是
//     growth-page/activity-iframe 页面经 campaign:apiRequest 代理调用），
//     卡片/通知状态与 GET /sash/api/v1/me/notifications 的
//     hasClaimableCampaign 同源。
//  5. 容器（Linux）无法执行 Windows 的 runtime-info.exe，因此支持把宿主机生成
//     的身份写成 .json，由 qoder.umid_path 指向（见 cmd/umidgen -all）。
package qoder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// riskTTL machineToken 有效期 1h，提前 10 分钟重取。
const riskTTL = 50 * time.Minute

// sashClientType 桌面客户端向 sash 控制面声明的客户端类型（数值 10）。
// 服务端按该值下发每日 campaign：字符串值（qoder/desktop/qoderapp/...）一律返回
// 空列表与 hasClaimableCampaign=false。依据：out/main/electronMain.js 中
// q5.clientType=10 与 N1x() 请求头工厂；实测见文件头注释。
const sashClientType = "10"

// ErrRiskUnavailable 本机缺少 UMID 组件（国际版签到无法带风控身份）。
var ErrRiskUnavailable = errors.New("qoder UMID component not found")

// RiskIdentity UMID 输出的设备风控三元组。
// 也支持从宿主机生成的 identity JSON 读取（额外带 machineId/expiresAt），
// 用于容器（Linux 无法执行 Windows 的 runtime-info.exe）。
type RiskIdentity struct {
	MachineToken string `json:"machineToken"`
	MachineCode  string `json:"machineCode"`
	MachineType  string `json:"machineType"`
	MachineID    string `json:"machineId,omitempty"`
	Account      string `json:"account,omitempty"`
	ExpiresAt    int64  `json:"expiresAt,omitempty"`
}

// riskRefreshAhead 令牌到期前提前换新的窗口（避免一次长请求途中失效）。
const riskRefreshAhead = 5 * time.Minute

type cachedRisk struct {
	id  RiskIdentity
	at  time.Time
	ttl time.Duration
}

var riskCache sync.Map // uid -> cachedRisk

// riskIdentity 返回账号的风控身份。优先读宿主机生成的 <uid>.json；临期/缺失
// 且配置了 qoder.umid_agent_url 时，直接向宿主机代理按需签发并回写文件，
// 不再依赖外部定时任务的文件刷新窗口。第二个返回值是给面板/日志的可读说明。
func (g *Gateway) riskIdentity(uid string) (*RiskIdentity, string) {
	now := time.Now()
	if v, ok := riskCache.Load(uid); ok {
		c := v.(cachedRisk)
		if now.Sub(c.at) < c.ttl {
			return &c.id, ""
		}
		riskCache.Delete(uid)
	}

	src := findUMID(g.cfg.UmidPath)
	filePath := ""
	if src != "" {
		if st, err := os.Stat(src); err == nil && st.IsDir() {
			// 目录形式：每个账号一份 <uid>.json。
			filePath = filepath.Join(src, uid+".json")
		} else if strings.HasSuffix(strings.ToLower(src), ".json") {
			filePath = src
		}
	}

	var id *RiskIdentity
	var note string
	if filePath != "" {
		var ok bool
		if id, ok = loadIdentityFile(filePath); ok {
			if id.ExpiresAt > 0 && now.Unix() > id.ExpiresAt {
				note = "UMID identity 已过期（expiresAt=" + strconv.FormatInt(id.ExpiresAt, 10) + "）"
				id = nil
			}
		} else {
			note = "未找到/无法解析 UMID identity：" + filePath
		}
	}

	// 缺失或临期（<5min）时优先向宿主机代理要一份新的。
	needsFresh := id == nil || (id.ExpiresAt > 0 && time.Unix(id.ExpiresAt, 0).Sub(now) < riskRefreshAhead)
	var agentErr error
	if needsFresh && strings.TrimSpace(g.cfg.UmidAgentURL) != "" {
		var fresh *RiskIdentity
		if fresh, agentErr = g.mintViaAgent(uid); agentErr == nil {
			if filePath != "" {
				_ = WriteIdentityFile(filePath, fresh) // 回写供其他进程/重启复用
			}
			g.cacheIdentity(uid, fresh, now)
			return fresh, ""
		}
	}
	if id != nil {
		g.cacheIdentity(uid, id, now)
		return id, ""
	}
	if note == "" {
		note = "UMID identity 缺失"
	}
	if agentErr != nil {
		note += "；宿主机 UMID 代理签发失败：" + agentErr.Error()
	} else if strings.TrimSpace(g.cfg.UmidAgentURL) == "" {
		note += "；未配置 qoder.umid_agent_url（容器场景建议在宿主机运行 cmd/umidagent）"
	}

	// 无文件身份：可能是原生 Windows 直接执行 runtime-info.exe。
	if src == "" {
		return nil, note + "；也未找到 runtime-info.exe（可用 qoder.umid_path 指向组件或 umid 目录）"
	}
	if filePath != "" {
		return nil, note
	}
	if runtime.GOOS != "windows" && strings.HasSuffix(strings.ToLower(src), ".exe") {
		return nil, note + "；容器内无法执行 Windows 的 runtime-info.exe"
	}
	env := g.cfg.UmidEnv
	if env <= 0 {
		env = 3
	}
	fresh, err := runUMID(src, env, uid)
	if err != nil {
		return nil, note + "；UMID 生成设备身份失败：" + err.Error()
	}
	g.cacheIdentity(uid, fresh, now)
	return fresh, ""
}

// cacheIdentity 缓存身份；TTL 同时受 riskTTL 与令牌有效期约束（至少 30s）。
func (g *Gateway) cacheIdentity(uid string, id *RiskIdentity, now time.Time) {
	ttl := riskTTL
	if id.ExpiresAt > 0 {
		if d := time.Unix(id.ExpiresAt, 0).Sub(now) - riskRefreshAhead; d < ttl {
			ttl = d
		}
	}
	if ttl < 30*time.Second {
		ttl = 30 * time.Second
	}
	riskCache.Store(uid, cachedRisk{id: *id, at: now, ttl: ttl})
}

// mintViaAgent 调宿主机 cmd/umidagent 的 POST /mint（Windows 侧执行 runtime-info）。
func (g *Gateway) mintViaAgent(uid string) (*RiskIdentity, error) {
	base := strings.TrimRight(strings.TrimSpace(g.cfg.UmidAgentURL), "/")
	body, _ := json.Marshal(map[string]string{"account": uid})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/mint", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(g.cfg.UmidAgentToken); tok != "" {
		req.Header.Set("X-Umid-Token", tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var id RiskIdentity
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, fmt.Errorf("解析代理响应失败：%w", err)
	}
	if id.MachineToken == "" || id.MachineCode == "" {
		return nil, errors.New("代理返回身份不完整（machineToken/machineCode 缺失）")
	}
	if id.ExpiresAt == 0 {
		id.ExpiresAt = time.Now().Add(time.Hour).Unix()
	}
	return &id, nil
}

// loadIdentityFile 若路径是宿主机生成的 identity JSON（而非 exe），直接解析。
// 判定：扩展名 .json（或文件头是 '{'）且体积 < 64KB。
func loadIdentityFile(path string) (*RiskIdentity, bool) {
	lower := strings.ToLower(path)
	if !strings.HasSuffix(lower, ".json") {
		if st, err := os.Stat(path); err != nil || st.Size() > 64<<10 {
			return nil, false
		}
		head, err := os.ReadFile(path)
		if err != nil || len(head) == 0 || head[0] != '{' {
			return nil, false
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var id RiskIdentity
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, false
	}
	if id.MachineToken == "" || id.MachineCode == "" {
		return nil, false
	}
	return &id, true
}

// GenerateRiskIdentity 供宿主机小工具（cmd/umidgen）调用：执行 runtime-info 生成
// 一次设备身份。容器无法执行 Windows 组件，所以由宿主机生成 JSON 给服务读取。
func GenerateRiskIdentity(exe string, env int, uid string) (*RiskIdentity, error) {
	return runUMID(exe, env, uid)
}

// runUMID 调官方组件生成设备身份（25s 超时，stdin 传 account）。
func runUMID(exe string, env int, uid string) (*RiskIdentity, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, strconv.Itoa(env), "--account-stdin")
	// runtime-info.exe 是控制台子系统程序：不抑制的话每次调用都会在桌面上
	// 弹出一个可见的 cmd 窗口（umidagent 每 30 分钟批量刷新时尤其明显）。
	hideConsoleWindow(cmd)
	cmd.Stdin = strings.NewReader(`{"account":` + strconv.Quote(uid) + `}`)
	raw, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("timeout")
		}
		return nil, err
	}
	line := strings.TrimSpace(string(raw))
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if line == "" {
		return nil, errors.New("empty output")
	}
	var id RiskIdentity
	if err := json.Unmarshal([]byte(line), &id); err != nil {
		return nil, fmt.Errorf("parse output: %w", err)
	}
	if id.MachineToken == "" || id.MachineCode == "" {
		return nil, errors.New("incomplete identity (machineToken/machineCode missing)")
	}
	return &id, nil
}

// sashHeaders 签到/领取请求头：Bearer dt + 客户端身份 + UMID 风控（缺组件时省略）。
func (g *Gateway) sashHeaders(cr *Cred) (map[string]string, string) {
	ver := firstNonEmpty(g.cfg.ClientVersion, g.cfg.Upstream.OAuth.ClientVersion, "0.5.3")
	h := map[string]string{
		"Accept":          "application/json",
		"Authorization":   "Bearer " + cr.DT,
		"User-Agent":      firstNonEmpty(g.cfg.Upstream.UserAgent, "Qoder"),
		"Cosy-Version":    ver,
		"Cosy-ClientType": sashClientType,
		"Cosy-MachineOS":  machineOS(),
	}
	if cr.MachineID != "" {
		h["Cosy-MachineId"] = cr.MachineID
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		h["Cosy-MachineHostname"] = host
	}
	id, note := g.riskIdentity(cr.UID)
	if id != nil {
		h["Cosy-MachineToken"] = id.MachineToken
		h["Cosy-MachineCode"] = id.MachineCode
		if id.MachineType != "" {
			h["Cosy-MachineType"] = id.MachineType
		}
		if id.MachineID != "" {
			// 桌面客户端的 Cosy-MachineId 来自本机 machineid（非登录时生成的 uid 级 id）。
			h["Cosy-MachineId"] = id.MachineID
		}
	}
	return h, note
}

// machineOS 与客户端 Cosy-MachineOS 口径一致：<arch>_<goos>。
func machineOS() string {
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}
	osName := runtime.GOOS
	if osName == "windows" {
		osName = "win32"
	}
	return arch + "_" + osName
}
