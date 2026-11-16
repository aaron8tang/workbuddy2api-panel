// Package doubao 豆包工作渠道：把豆包（www.doubao.com）账号变成 OpenAI 兼容
// 上游。协议来自 LLM-Red-Team/doubao-free-api 逆向（sessionid cookie 长期凭证 +
// POST /samantha/chat/completion SSE），端点与本地 DoubaoWork 客户端
// （User Data/ahanet/server.json 的 /chat/completion 分发规则）交叉印证。
//
// 包结构对齐 qoder/codearts 系：pool 轮转 + upstream 客户端 + gateway 门面。
package doubao

import (
	"crypto/sha256"
	"encoding/hex"
)

// Cred 单账号凭证：sessionid cookie 值（www.doubao.com 登录态）。
//
// 豆包的 sessionid 是长期凭证（无官方刷新接口；doubao-free-api 注释「目前
// doubao 的 access_token 是固定的，暂无刷新功能」）。过期后需重新从浏览器
// DevTools 复制导入。
type Cred struct {
	// SessionID www.doubao.com 的 sessionid cookie 值（32 hex 左右）。
	SessionID string `json:"session_id"`
	// Nickname 账号备注（导入时用户填写，面板展示用；可空）。
	Nickname string `json:"nickname,omitempty"`
	// FilePath 落盘路径（LoadDir/SaveAtomic 维护）。
	FilePath string `json:"-"`
}

// Valid sessionid 非空即可用。
func (c *Cred) Valid() bool { return c.SessionID != "" }

// SafeUID 账号标识：sessionid 的 SHA-256 前 12 位十六进制。
//
// 不直接截取 sessionid 前缀——UID 会出现在文件名、state.json 与面板表格里，
// 截取真前缀等于把长期凭证的一半散落到多处；哈希后不可逆推。
func (c *Cred) SafeUID() string {
	if c.SessionID == "" {
		return "doubao"
	}
	sum := sha256.Sum256([]byte(c.SessionID))
	return hex.EncodeToString(sum[:6])
}
