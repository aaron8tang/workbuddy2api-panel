// Package aiwork 实现 AiWork 渠道（D:\devhome\AiWorkCN 桌面端，dtagi.cn）。
//
// 协议证据来源（2026-12-06 逆向 .env 落盘 + 宿主机实测）：
//   - 数据面：https://aiwork-api.dtagi.cn/v1，标准 OpenAI 兼容（GET /models、
//     POST /chat/completions），仅需 Authorization: Bearer <sk>，无签名/无设备指纹。
//     SSE 中 delta.content 与 delta.reasoning_content 交替出现。
//   - 控制面：https://aiwork.dtagi.cn
//     POST /api/v1/token/refresh（body {"refreshToken":"..."}，轮换 RT 必须落盘）
//     POST /api/v1/router/apikey/exchange（Bearer access token → data.sk）
//     GET  /api/v1/user/usage-summary（credits 额度）
//     POST /api/v1/activity/signin（每日签到）
//     响应包装：{"success":true,"data":{...},"code":null,"errorCode":null,...}。
//   - 关键结论：对话层只需 sk；access/refresh token 仅供控制面（额度/签到），
//     可缺省。sk 失效后可用 access token 重新 exchange 换新 sk。
//
// 包结构对齐 doubao/loomy：pool 轮转 + upstream 客户端 + gateway 门面。
package aiwork

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Cred 单账号凭证。
//
// SK 是对话必需凭证；AccessToken/RefreshToken 供控制面（额度/签到/换 sk），
// 允许只填 SK（最小可用形态）。RefreshToken 会随刷新轮换，必须持久化。
type Cred struct {
	// UID 稳定账号标识（优先取 AGENTIX_USER_ID，缺省用 sk 哈希）。
	UID string `json:"uid,omitempty"`
	// SK 数据面 API Key（aiwork-router 的 sk，Bearer）。
	SK string `json:"sk,omitempty"`
	// AccessToken 控制面 access token（JWT，可选）。
	AccessToken string `json:"access_token,omitempty"`
	// RefreshToken 控制面 refresh token（可选；刷新时轮换）。
	RefreshToken string `json:"refresh_token,omitempty"`
	// ExpiresAt access token 过期时间（unix 秒，可选）。
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// ClientID 设备授权 client_id（缺省 AiWorkGUI）。
	ClientID string `json:"client_id,omitempty"`
	// RouterBaseURL 数据面根（缺省 https://aiwork-api.dtagi.cn/v1）。
	RouterBaseURL string `json:"router_base_url,omitempty"`
	// Nickname 账号备注（面板展示用；可空）。
	Nickname string `json:"nickname,omitempty"`
	// FilePath 落盘路径（LoadDir/SaveAtomic 维护）。
	FilePath string `json:"-"`
}

// Valid 有 sk 即可用于对话。
func (c *Cred) Valid() bool { return strings.TrimSpace(c.SK) != "" }

// HasControl 是否有控制面凭证（额度/签到可用）。
func (c *Cred) HasControl() bool {
	return c.AccessToken != "" || c.RefreshToken != ""
}

// SafeUID 账号标识：显式 UID 优先，否则取 sk 的 SHA-256 前 12 位十六进制。
//
// 不直接截取 sk 前缀——UID 会出现在文件名、state.json 与面板表格里，截取真前缀
// 等于把凭证散落到多处；哈希后不可逆推。
func (c *Cred) SafeUID() string {
	if u := strings.TrimSpace(c.UID); u != "" {
		return u
	}
	if c.SK == "" {
		return "aiwork"
	}
	sum := sha256.Sum256([]byte(c.SK))
	return hex.EncodeToString(sum[:6])
}

// DisplayName 面板显示名：nick > UID 尾段。
func (c *Cred) DisplayName() string {
	if n := strings.TrimSpace(c.Nickname); n != "" {
		return n
	}
	u := c.SafeUID()
	if len(u) > 8 {
		return "…" + u[len(u)-8:]
	}
	return u
}
