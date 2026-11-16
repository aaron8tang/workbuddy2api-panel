// Package loomy 实现讯飞 Loomy 桌面端渠道（D:\devhome\Loomy，Electron 0.9.x）。
//
// 协议证据来源（2026-11-15 逆向 app.asar.unpacked 明文源码 + 宿主机实测）：
//   - 对话：POST https://loomyad.xunfei.cn/api/v1/chat/completions（OpenAI 兼容），
//     Bearer <session> + token: <session> 双头（agent-composition-coordinator.js
//     injectSessionAuthToProviders：options.apiKey = session；llm-completion.js
//     再补 headers.token）。可选 traceparent（00-<32hex>-<16hex>-01）。
//   - 积分：GET https://loomyad.xunfei.cn/api/v1/points/records（headers token），
//     {"code":"000000","data":{"balance":5500,"dailyBalance":4999,...}}。
//     100002 = 登录失效（points-service.js 特殊处理口径）。
//   - 模型目录：GET /api/v1/models（OpenAI list 形态 + reasoning_efforts 扩展），
//     /chat/completions 与 /models 同源。
//   - 登录态：C:\Users\Public\Loomy\<sha256(username)[:12]>\userData\auth-session.json
//     （config-path.js getConfigRoot；session/userid/phone/updatedAt 四字段）。
//     session 有效期约 14 天（account-service.js expire=14*24*3600），失效需重新
//     从桌面端登录后导出——无客户端 refresh 端点。
//   - 敏感响应：响应 usage.points_consumed 是本次扣减积分数（透出给面板记账）。
package loomy

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
)

// cryptoRead crypto/rand.Read 的短别名（traceparent 生成用）。
func cryptoRead(b []byte) (int, error) { return rand.Read(b) }

// 生产端点（web-api-config.js PROD_BASE_URL + bundled-resources.js pointsBaseUrl）。
const (
	ProdBase       = "https://loomyad.xunfei.cn/api/v1"
	PointsInfoBase = "https://loomyad.xunfei.cn"
)

// ErrAuthInvalid 登录态失效（100002）——需重新从桌面端登录后导出。
type ErrAuthInvalid struct{ Msg string }

func (e *ErrAuthInvalid) Error() string { return "auth_invalid: " + e.Msg }

// IsAuthInvalid 判断错误是否登录态失效。
func IsAuthInvalid(err error) bool {
	var pe *ErrAuthInvalid
	return errors.As(err, &pe)
}

// Cred 一个 Loomy 账号（auth-session.json 形态）。
type Cred struct {
	UID       string `json:"userid"`
	Session   string `json:"session"`
	Phone     string `json:"phone,omitempty"`
	UpdatedAt int64  `json:"updatedAt,omitempty"`
	// Nick 面板显示名（导入时可自定义；空 = 手机号尾 4 位）。
	Nick string `json:"nick,omitempty"`

	mu sync.Mutex
}

// DisplayName 面板显示名：nick > phone > userid 尾段。
func (c *Cred) DisplayName() string {
	if n := strings.TrimSpace(c.Nick); n != "" {
		return n
	}
	if p := strings.TrimSpace(c.Phone); p != "" {
		return p
	}
	if len(c.UID) > 8 {
		return "…" + c.UID[len(c.UID)-8:]
	}
	return c.UID
}

// fingerprint Loomy 无机器签名体系，机器指纹恒空（cosy.Pool 只用于状态记账）。
func (c *Cred) fingerprint() cosy.Fingerprint { return cosy.Fingerprint{} }

// ParseCred 从 JSON 解析凭证（auth-session.json 原样或网关落盘形态）。
func ParseCred(raw []byte, src ...string) (*Cred, error) {
	where := ""
	if len(src) > 0 {
		where = src[0]
	}
	var f struct {
		Session   string `json:"session"`
		UserID    string `json:"userid"`
		UID       string `json:"uid"`
		Phone     string `json:"phone"`
		Nick      string `json:"nick"`
		UpdatedAt int64  `json:"updatedAt"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	c := &Cred{Session: strings.TrimSpace(f.Session), UID: strings.TrimSpace(f.UserID), Phone: f.Phone, Nick: f.Nick, UpdatedAt: f.UpdatedAt}
	if c.UID == "" {
		c.UID = f.UID
	}
	if c.Session == "" {
		return nil, fmt.Errorf("missing session in %s", where)
	}
	if c.UID == "" {
		return nil, fmt.Errorf("missing userid in %s", where)
	}
	return c, nil
}

// LoadFile 从磁盘加载凭证。
func LoadFile(path string) (*Cred, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseCred(raw, path)
}

// LoadDir 扫描目录下 loomy-*.json，跳过解析失败的。
func LoadDir(dir string) ([]*Cred, error) {
	files, err := filepath.Glob(filepath.Join(dir, "loomy-*.json"))
	if err != nil {
		return nil, err
	}
	var out []*Cred
	for _, f := range files {
		c, err := LoadFile(f)
		if err != nil {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

// FilePath 凭证落盘路径。
func (c *Cred) FilePath(dir string) string {
	return filepath.Join(dir, "loomy-"+c.UID+".json")
}

// Save 凭证写盘。
func (c *Cred) Save(dir string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	c.mu.Lock()
	raw, err := json.MarshalIndent(map[string]any{
		"session":    c.Session,
		"userid":     c.UID,
		"phone":      c.Phone,
		"nick":       c.Nick,
		"updatedAt":  c.UpdatedAt,
	}, "", "  ")
	c.mu.Unlock()
	if err != nil {
		return err
	}
	return os.WriteFile(c.FilePath(dir), raw, 0o600)
}

// ---------------------------------------------------------------------------
// 上游客户端
// ---------------------------------------------------------------------------

// Client Loomy 上游客户端（纯 OpenAI 兼容 + token 头，无签名体系）。
type Client struct {
	HTTP *http.Client
	// Base 对话/模型目录根（…/api/v1）。
	Base string
	// PointsBase 积分控制面根（不含 /api/v1；points-service 用 headers token）。
	PointsBase string
	// UserAgent 出站 UA 覆盖；空 = 渠道默认（对齐 Loomy 桌面 Electron fetch）。
	UserAgent string
}

// NewClient 生产默认。
func NewClient() *Client {
	return &Client{
		HTTP:       &http.Client{Timeout: 300 * time.Second},
		Base:       ProdBase,
		PointsBase: PointsInfoBase,
	}
}

// traceparent 生成 W3C traceparent 形态头（llm-completion.js：缺失时 chat 会挂死，
// 实测带头后稳定 200）。
func traceparent() string {
	b := make([]byte, 12)
	_, _ = cryptoRead(b)
	return fmt.Sprintf("00-%x-%x-01", b[:8], b[8:])
}

// headersChat 对话/模型目录请求头（Authorization + token 双头）。
func (c *Client) headersChat(session string) map[string]string {
	h := map[string]string{
		"Authorization": "Bearer " + session,
		"token":         session,
		"traceparent":   traceparent(),
		"Accept":        "application/json",
	}
	if ua := strings.TrimSpace(c.UserAgent); ua != "" {
		h["User-Agent"] = ua
	}
	return h
}

// ChatForward 发一次对话；stream=true 返回原始 SSE 流（调用方 Close），
// stream=false 返回完整 JSON 响应体。失败返回 *ErrAuthInvalid 或普通 error。
func (c *Client) ChatForward(session, model string, messages []map[string]any, tools []any, effort string, stream bool) (io.ReadCloser, error) {
	if strings.TrimSpace(session) == "" {
		return nil, &ErrAuthInvalid{Msg: "empty session"}
	}
	body := map[string]any{
		"model":    model,
		"messages": messages,
		"stream":   stream,
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if effort != "" {
		// OpenAI 兼容 reasoning_effort（上游 reasoning_efforts: none/low/medium/high/xhigh）。
		body["reasoning_effort"] = effort
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(c.Base, "/")+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	for k, v := range c.headersChat(session) {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		resp.Body.Close()
		if resp.StatusCode == 401 || resp.StatusCode == 403 || bytes.Contains(rawBody, []byte("100002")) {
			return nil, &ErrAuthInvalid{Msg: fmt.Sprintf("chat http %d: %.200s", resp.StatusCode, rawBody)}
		}
		return nil, fmt.Errorf("chat http %d: %.300s", resp.StatusCode, rawBody)
	}
	return resp.Body, nil
}

// ModelInfo /models 列表条目。
type ModelInfo struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	ContextLength    int64    `json:"context_length"`
	MaxOutputTokens  int64    `json:"max_output_tokens"`
	IsDefault        bool     `json:"is_default_model"`
	IsDefaultSmall   bool     `json:"is_default_small_model"`
	ReasoningEfforts []string `json:"reasoning_efforts"`
	InputModalities  []string `json:"input_modalities"`
	Protocol         string   `json:"protocol"`
}

// FetchModels 拉模型目录（OpenAI list 形态）。
func (c *Client) FetchModels(session string) ([]ModelInfo, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(c.Base, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	for k, v := range c.headersChat(session) {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		if resp.StatusCode == 401 || bytes.Contains(raw, []byte("100002")) {
			return nil, &ErrAuthInvalid{Msg: fmt.Sprintf("models http %d", resp.StatusCode)}
		}
		return nil, fmt.Errorf("models http %d: %.300s", resp.StatusCode, raw)
	}
	var env struct {
		Data []ModelInfo `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("models parse: %w", err)
	}
	out := make([]ModelInfo, 0, len(env.Data))
	for _, m := range env.Data {
		// 只暴露 chat 协议文本模型；图像模型（Hy-Image/doubao-seedream）不出现在
		// /v1/models——OpenAI chat/completions 路径不支持，暴露反而误导客户端。
		if m.Protocol != "" && m.Protocol != "openai_chat" {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// PointsResult 积分快照。
type PointsResult struct {
	Balance          float64 `json:"balance"`
	DailyBalance     float64 `json:"dailyBalance"`
	AvailableBalance float64 `json:"availableBalance"`
}

// FetchPoints 查积分（GET /api/v1/points/records，headers token）。
func (c *Client) FetchPoints(session string) (*PointsResult, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(c.PointsBase, "/")+"/api/v1/points/records", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("token", session)
	req.Header.Set("Accept", "application/json")
	if ua := strings.TrimSpace(c.UserAgent); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("points http %d: %.200s", resp.StatusCode, raw)
	}
	var env struct {
		Code string `json:"code"`
		Desc string `json:"desc"`
		Data *struct {
			Balance          float64 `json:"balance"`
			DailyBalance     float64 `json:"dailyBalance"`
			AvailableBalance float64 `json:"availableBalance"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("points parse: %w", err)
	}
	if env.Code != "000000" {
		if env.Code == "100002" {
			return nil, &ErrAuthInvalid{Msg: "points " + env.Desc}
		}
		return nil, fmt.Errorf("points %s: %s", env.Code, env.Desc)
	}
	if env.Data == nil {
		return nil, fmt.Errorf("points data missing")
	}
	return &PointsResult{Balance: env.Data.Balance, DailyBalance: env.Data.DailyBalance, AvailableBalance: env.Data.AvailableBalance}, nil
}
