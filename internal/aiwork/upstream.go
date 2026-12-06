// upstream.go AiWork 上游客户端：数据面（OpenAI 兼容，Bearer sk）+ 控制面
// （token 刷新 / 换 sk / 额度 / 签到）。
package aiwork

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// 生产端点。
const (
	// ProdBase 数据面根（OpenAI 兼容）。
	ProdBase = "https://aiwork-api.dtagi.cn/v1"
	// ControlBase 控制面根（无 /api/v1 后缀）。
	ControlBase = "https://aiwork.dtagi.cn"
)

// ErrAuthInvalid 凭证失效（sk 401/403 或控制面未授权）——需重新导入。
type ErrAuthInvalid struct{ Msg string }

func (e *ErrAuthInvalid) Error() string { return "auth_invalid: " + e.Msg }

// IsAuthInvalid 判断错误是否凭证失效。
func IsAuthInvalid(err error) bool {
	var pe *ErrAuthInvalid
	return errors.As(err, &pe)
}

// Client AiWork 上游客户端。
type Client struct {
	HTTP *http.Client
	// Base 数据面根（…/v1）。
	Base string
	// ControlBase 控制面根（不含 /api/v1）。
	ControlBase string
	// UserAgent 出站 UA 覆盖；空 = 渠道默认。
	UserAgent string
}

// NewClient 生产默认。
func NewClient() *Client {
	return &Client{
		HTTP:        &http.Client{Timeout: 300 * time.Second},
		Base:        ProdBase,
		ControlBase: ControlBase,
	}
}

// dataBase 返回账号数据面根（优先 cred.RouterBaseURL）。
func (c *Client) dataBase(cr *Cred) string {
	if b := strings.TrimSpace(cr.RouterBaseURL); b != "" {
		return strings.TrimRight(b, "/")
	}
	return strings.TrimRight(c.Base, "/")
}

// ModelInfo /models 列表条目（OpenAI list 形态）。
type ModelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object,omitempty"`
	OwnedBy string `json:"owned_by,omitempty"`
	Created int64  `json:"created,omitempty"`
}

// ChatForward 发一次对话；stream=true 返回原始 SSE 流（调用方 Close），
// stream=false 返回完整 JSON 响应体。失败返回 *ErrAuthInvalid 或普通 error。
func (c *Client) ChatForward(cr *Cred, model string, messages []map[string]any, tools []any, effort string, stream bool) (io.ReadCloser, error) {
	if !cr.Valid() {
		return nil, &ErrAuthInvalid{Msg: "empty sk"}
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
		body["reasoning_effort"] = effort
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, c.dataBase(cr)+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cr.SK)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if ua := strings.TrimSpace(c.UserAgent); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		resp.Body.Close()
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			return nil, &ErrAuthInvalid{Msg: fmt.Sprintf("chat http %d: %.200s", resp.StatusCode, rawBody)}
		}
		return nil, fmt.Errorf("chat http %d: %.300s", resp.StatusCode, rawBody)
	}
	return resp.Body, nil
}

// FetchModels 拉模型目录（GET /models，Bearer sk）。
func (c *Client) FetchModels(cr *Cred) ([]ModelInfo, error) {
	if !cr.Valid() {
		return nil, &ErrAuthInvalid{Msg: "empty sk"}
	}
	req, err := http.NewRequest(http.MethodGet, c.dataBase(cr)+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cr.SK)
	req.Header.Set("Accept", "application/json")
	if ua := strings.TrimSpace(c.UserAgent); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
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
	return env.Data, nil
}

// ---------------------------------------------------------------------------
// 控制面
// ---------------------------------------------------------------------------

// ctrlEnvelope 控制面统一响应包装。
type ctrlEnvelope struct {
	Success      bool            `json:"success"`
	Data         json.RawMessage `json:"data"`
	ErrorCode    string          `json:"errorCode"`
	ErrorMessage string          `json:"errorMessage"`
}

// ctrlRequest 发一次控制面请求（Bearer access token）。
func (c *Client) ctrlRequest(method, path, accessToken string, body any) (json.RawMessage, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, strings.TrimRight(c.ControlBase, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if ua := strings.TrimSpace(c.UserAgent); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return nil, &ErrAuthInvalid{Msg: fmt.Sprintf("%s http %d: %.200s", path, resp.StatusCode, raw)}
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("%s http %d: %.300s", path, resp.StatusCode, raw)
	}
	var env ctrlEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("%s parse: %w", path, err)
	}
	if !env.Success {
		msg := env.ErrorMessage
		if msg == "" {
			msg = env.ErrorCode
		}
		if msg == "" {
			msg = "upstream error"
		}
		return nil, fmt.Errorf("%s: %s", path, msg)
	}
	return env.Data, nil
}

// RefreshResult token 刷新结果（RT 轮换后必须落盘）。
type RefreshResult struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int64  `json:"expiresIn"`
}

// RefreshToken 刷新 access token（POST /api/v1/token/refresh，body 驼峰 refreshToken）。
func (c *Client) RefreshToken(refreshToken string) (*RefreshResult, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, &ErrAuthInvalid{Msg: "empty refresh token"}
	}
	data, err := c.ctrlRequest(http.MethodPost, "/api/v1/token/refresh", "", map[string]any{
		"refreshToken": refreshToken,
	})
	if err != nil {
		return nil, err
	}
	var out RefreshResult
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("refresh parse: %w", err)
	}
	if out.AccessToken == "" {
		return nil, fmt.Errorf("refresh: empty access token")
	}
	return &out, nil
}

// ExchangeResult sk 交换结果。
type ExchangeResult struct {
	SK              string   `json:"sk"`
	RouterBaseURL   string   `json:"routerBaseUrl"`
	AvailableModels []string `json:"availableModels"`
}

// ExchangeSK 用 access token 换数据面 sk（POST /api/v1/router/apikey/exchange）。
func (c *Client) ExchangeSK(accessToken string) (*ExchangeResult, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, &ErrAuthInvalid{Msg: "empty access token"}
	}
	data, err := c.ctrlRequest(http.MethodPost, "/api/v1/router/apikey/exchange", accessToken, map[string]any{
		"provider_id": "aiwork-router",
	})
	if err != nil {
		return nil, err
	}
	var out ExchangeResult
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("exchange parse: %w", err)
	}
	if out.SK == "" {
		return nil, fmt.Errorf("exchange: empty sk")
	}
	return &out, nil
}

// Usage 额度快照（usage-summary）。
type Usage struct {
	TotalCredits     float64 `json:"totalCredits"`
	UsedCredits      float64 `json:"usedCredits"`
	RemainingCredits float64 `json:"remainingCredits"`
	UsedPercent      float64 `json:"usedPercent"`
	TodayCredits     float64 `json:"todayCredits"`
	TodayRequests    int64   `json:"todayRequests"`
	PlanName         string  `json:"planName"`
	PriceText        string  `json:"priceText"`
}

// FetchUsage 查额度（GET /api/v1/user/usage-summary）。
func (c *Client) FetchUsage(accessToken string) (*Usage, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, &ErrAuthInvalid{Msg: "empty access token"}
	}
	data, err := c.ctrlRequest(http.MethodGet, "/api/v1/user/usage-summary", accessToken, nil)
	if err != nil {
		return nil, err
	}
	var out Usage
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("usage parse: %w", err)
	}
	return &out, nil
}

// SigninResult 签到结果。
type SigninResult struct {
	SignSuccess    bool    `json:"signSuccess"`
	SignCode       string  `json:"signCode"`
	AwardedCredits float64 `json:"awardedCredits"`
}

// Signin 每日签到（POST /api/v1/activity/signin，body {}）。
func (c *Client) Signin(accessToken string) (*SigninResult, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, &ErrAuthInvalid{Msg: "empty access token"}
	}
	data, err := c.ctrlRequest(http.MethodPost, "/api/v1/activity/signin", accessToken, map[string]any{})
	if err != nil {
		return nil, err
	}
	var out SigninResult
	if len(data) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	return &out, nil
}
