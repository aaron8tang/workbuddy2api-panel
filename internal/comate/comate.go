// Package comate 实现百度 Comate（comate.baidu.com）渠道：license key 导入制 +
// conversation → task → execute 三连对话（SSE）。
//
// 协议证据来源（2026-11-17 逆向 VSCode 插件 comate-local 4.13.4 + 宿主机实测）：
//   - 凭证：license key（UUID 形态），长期有效；GET /api/key/valid/<key> 校验
//     （data:true）。可选换链（clientId → token → key）暂未接入（二期）。
//   - 业务 API 统一请求头：login-name / Uuap-login-name 双头带 key，X-Source:
//     COMATE，plugin-version: VsCode-4.13.4，x-skip-fcnap: yes，X-Trace-Id 每请求
//     新 uuid，execute 另带 x-query-id；User-Agent 对齐插件 axios/1.16.1。
//   - 对话链：POST conversation（{"username":<key>} → data.id）→ POST task
//     （agentId=1 → data.taskId）→ POST execute（SSE）。taskId 必填，实测空缺报
//     「参数taskId不能为空」。网关不维护上游会话状态，每请求独立三连（与 Loomy
//     单轮转发定位一致）。
//   - SSE 帧：正文增量 content.detail.delta；思维链 content.detail.reasoningDelta；
//     结束 content.detail.end=true 或流结束；EXCEPTION 帧携带 detail.exceptionMsg
//     （429 资源超限 / 401 认证失效均以此形态出现，另有 HTTP 429 形态）。
package comate

import (
	"bytes"
	"context"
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

// 生产端点（VSCode 插件 extension.js 内置 base）。
const ProdBase = "https://comate.baidu.com"

// ErrAuthInvalid license key 失效（HTTP 401/403 或 SSE 认证类 EXCEPTION）——需重新导入有效 key。
type ErrAuthInvalid struct{ Msg string }

func (e *ErrAuthInvalid) Error() string { return "auth_invalid: " + e.Msg }

// IsAuthInvalid 判断错误是否凭证失效。
func IsAuthInvalid(err error) bool {
	var pe *ErrAuthInvalid
	return errors.As(err, &pe)
}

// ErrRateLimit 上游限流（HTTP 429 / SSE 限流类 EXCEPTION）——软冷却后可恢复。
type ErrRateLimit struct{ Msg string }

func (e *ErrRateLimit) Error() string { return "rate_limited: " + e.Msg }

// IsRateLimit 判断错误是否限流。
func IsRateLimit(err error) bool {
	var pe *ErrRateLimit
	return errors.As(err, &pe)
}

// ---------------------------------------------------------------------------
// 凭证
// ---------------------------------------------------------------------------

// Cred 一个 Comate 账号（license key + 可选元信息）。
type Cred struct {
	// Key license key（UUID 形态，即上游的 username/login-name）。
	Key string `json:"key"`
	// User 百度用户名（可选；仅用于 execute.uploadBaseInfo.username 画像字段）。
	User string `json:"user,omitempty"`
	// Nick 面板显示名（导入时可自定义；空 = User > key 尾 8 位）。
	Nick string `json:"nick,omitempty"`
	// Device clientId/machineId（可选；空 = 内置默认指纹，execute.uploadBaseInfo.device）。
	Device    string `json:"device,omitempty"`
	UpdatedAt int64  `json:"updatedAt,omitempty"`

	mu sync.Mutex
}

// DisplayName 面板显示名：nick > user > key 尾 8 位。
func (c *Cred) DisplayName() string {
	if n := strings.TrimSpace(c.Nick); n != "" {
		return n
	}
	if u := strings.TrimSpace(c.User); u != "" {
		return u
	}
	key := c.Key
	if len(key) > 8 {
		return "…" + key[len(key)-8:]
	}
	return key
}

// UID 账号 uid：key 去 hyphen 后前 8 位（license key 是 UUID，前 8 位即指纹段）。
func (c *Cred) UID() string {
	k := strings.ReplaceAll(strings.TrimSpace(c.Key), "-", "")
	if len(k) > 8 {
		return k[:8]
	}
	return k
}

// fingerprint Comate 无机器签名体系，机器指纹恒空（cosy.Pool 只用于状态记账，同 loomy）。
func (c *Cred) fingerprint() cosy.Fingerprint { return cosy.Fingerprint{} }

// ParseCred 从 JSON 解析凭证（{"key":"...","user":"...","nick":"...","device":"..."}；
// license 为 key 的字段别名）。
func ParseCred(raw []byte, src ...string) (*Cred, error) {
	where := ""
	if len(src) > 0 {
		where = src[0]
	}
	var f struct {
		Key       string `json:"key"`
		License   string `json:"license"`
		User      string `json:"user"`
		Nick      string `json:"nick"`
		Device    string `json:"device"`
		UpdatedAt int64  `json:"updatedAt"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	key := strings.TrimSpace(f.Key)
	if key == "" {
		key = strings.TrimSpace(f.License)
	}
	if key == "" {
		return nil, fmt.Errorf("missing key in %s", where)
	}
	return &Cred{
		Key:       key,
		User:      strings.TrimSpace(f.User),
		Nick:      strings.TrimSpace(f.Nick),
		Device:    strings.TrimSpace(f.Device),
		UpdatedAt: f.UpdatedAt,
	}, nil
}

// LoadFile 从磁盘加载凭证。
func LoadFile(path string) (*Cred, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseCred(raw, path)
}

// LoadDir 扫描目录下 comate-*.json，跳过解析失败的。
func LoadDir(dir string) ([]*Cred, error) {
	files, err := filepath.Glob(filepath.Join(dir, "comate-*.json"))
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
	return filepath.Join(dir, "comate-"+c.UID()+".json")
}

// Save 凭证写盘（0600：license key 即账号本体）。
func (c *Cred) Save(dir string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	c.mu.Lock()
	raw, err := json.MarshalIndent(map[string]any{
		"key":       c.Key,
		"user":      c.User,
		"nick":      c.Nick,
		"device":    c.Device,
		"updatedAt": c.UpdatedAt,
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

// Client Comate 上游客户端（conversation/task/execute 三连 + key 校验 + 模型目录）。
type Client struct {
	HTTP *http.Client
	// Base 业务 API 根（不含路径）。
	Base string
	// UserAgent 出站 UA 覆盖；空 = 渠道默认（对齐 VSCode 插件 axios 特征）。
	UserAgent string
}

// 默认 UA（插件出站特征，实测被上游接受）。
const DefaultUserAgent = "axios/1.16.1"

// uploadBaseInfo 的兜底画像值（逆向样本实测定值；Cred 未给 User/Device 时使用）。
const (
	defaultUploadUser   = "aaron"
	defaultUploadDevice = "2fd7c7a8bc32b3a9d467fea388edfb7ed39af58d899d24973ceb6b31a2e87f08"
)

// 插件版本画像（plugin-version 头与 execute body 里的 ide/ext 版本段同源）。
const (
	pluginVersion = "4.13.4"
	ideVersion    = "3.11.5"
)

// NewClient 生产默认。
func NewClient() *Client {
	return &Client{
		HTTP: &http.Client{Timeout: 300 * time.Second},
		Base: ProdBase,
	}
}

// uuid 生成 RFC 4122 v4 形态 uuid（X-Trace-Id / x-query-id 每请求新生成，
// 格式对齐插件侧 uuid v4）。
func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// headers 业务 API 统一请求头（login-name/Uuap-login-name 双头带 key）。
func (c *Client) headers(key string) map[string]string {
	ua := strings.TrimSpace(c.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent
	}
	return map[string]string{
		"login-name":      key,
		"Uuap-login-name": key,
		"X-Source":        "COMATE",
		"plugin-version":  "VsCode-" + pluginVersion,
		"x-skip-fcnap":    "yes",
		"X-Trace-Id":      uuid(),
		"User-Agent":      ua,
		"Accept":          "application/json",
		"Content-Type":    "application/json",
	}
}

// doJSON 发一次业务请求并解析信封（{"status":...,"data":...}）。HTTP >=400 按
// 状态码归类：401/403 → ErrAuthInvalid，429 → ErrRateLimit，其余普通错误（含响应片段）。
func (c *Client) doJSON(ctx context.Context, method, url string, headers map[string]string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 400 {
		return nil, classifyHTTPError(resp.StatusCode, raw)
	}
	return raw, nil
}

// classifyHTTPError 按状态码归类上游 HTTP 错误。
func classifyHTTPError(status int, raw []byte) error {
	msg := fmt.Sprintf("http %d: %.300s", status, raw)
	switch {
	case status == 401 || status == 403:
		return &ErrAuthInvalid{Msg: msg}
	case status == 429:
		return &ErrRateLimit{Msg: msg}
	}
	return errors.New(msg)
}

// envelope 业务响应统一信封（status/data 两段；data 结构随端点不同）。
type envelope struct {
	Status  string          `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// Validate 校验 license key（GET /api/key/valid/<key> → data:true）。
func (c *Client) Validate(key string) error {
	raw, err := c.doJSON(context.Background(), http.MethodGet,
		strings.TrimRight(c.Base, "/")+"/api/key/valid/"+key, c.headers(key), nil)
	if err != nil {
		return err
	}
	var env struct {
		Data bool `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("valid parse: %w", err)
	}
	if !env.Data {
		return &ErrAuthInvalid{Msg: "key invalid (data=false)"}
	}
	return nil
}

// ModelInfo 模型目录条目（/api/v2/api/models/available）。
type ModelInfo struct {
	ModelID          string  `json:"modelId"`
	DisplayName      string  `json:"displayName"`
	ModelType        string  `json:"modelType"`
	SupportImage     bool    `json:"supportImage"`
	SupportThinking  bool    `json:"supportThinking"`
	MaxContextWindow int64  `json:"maxContextWindow"`
	// Ratio 上游返回字符串形态（如 "0.3x"/"1x"），不是数字。
	Ratio           string  `json:"ratio"`
	Health          string  `json:"health"`
	Enabled         bool    `json:"enabled"`
	IsDefault       bool    `json:"isDefault"`
}

// ListModels 拉模型目录（只保留 enabled==true 的条目；部分端点用 X-Username 带 key）。
func (c *Client) ListModels(key string) ([]ModelInfo, error) {
	h := c.headers(key)
	h["X-Username"] = key
	url := strings.TrimRight(c.Base, "/") + "/api/v2/api/models/available" +
		"?key=" + key + "&type=ZULU&repoName=&loopVersion=v2&zuluVersion=" + pluginVersion +
		"&source=plugin&ideType=comate-local"
	raw, err := c.doJSON(context.Background(), http.MethodGet, url, h, nil)
	if err != nil {
		return nil, err
	}
	var env struct {
		Status string      `json:"status"`
		Data   []ModelInfo `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("models parse: %w", err)
	}
	out := make([]ModelInfo, 0, len(env.Data))
	for _, m := range env.Data {
		// 只透出 enabled 条目：上游目录含灰度/下线模型，暴露会误导客户端选号。
		if !m.Enabled {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// CreateConversation 建会话（POST conversation {"username":<key>} → data.id）。
func (c *Client) CreateConversation(ctx context.Context, key string) (int64, error) {
	body, _ := json.Marshal(map[string]any{"username": key})
	raw, err := c.doJSON(ctx, http.MethodPost,
		strings.TrimRight(c.Base, "/")+"/api/aidevops/autocomate/rest/autowork/v2/conversation",
		c.headers(key), body)
	if err != nil {
		return 0, err
	}
	var env struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0, fmt.Errorf("conversation parse: %w", err)
	}
	if env.Data.ID == 0 {
		return 0, fmt.Errorf("conversation id missing: %.200s", raw)
	}
	return env.Data.ID, nil
}

// CreateTask 建任务（POST task；taskId 是 execute 的必填参数，实测空缺报错）。
func (c *Client) CreateTask(ctx context.Context, key string, convID int64) (int64, error) {
	body, _ := json.Marshal(map[string]any{
		"username":       key,
		"conversationId": convID,
		"agentId":        1,
		"agentInfo": map[string]any{
			"agentName":       "Agent",
			"isProjectAgent":  false,
			"canInvokeAgents": true,
			"isCustomAgent":   false,
		},
	})
	raw, err := c.doJSON(ctx, http.MethodPost,
		strings.TrimRight(c.Base, "/")+"/api/aidevops/autocomate/rest/autowork/v2/task",
		c.headers(key), body)
	if err != nil {
		return 0, err
	}
	var env struct {
		Data struct {
			TaskID int64 `json:"taskId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0, fmt.Errorf("task parse: %w", err)
	}
	if env.Data.TaskID == 0 {
		return 0, fmt.Errorf("taskId missing: %.200s", raw)
	}
	return env.Data.TaskID, nil
}

// ChatOpts execute 对话参数（上游恒 SSE，Stream 无关）。
type ChatOpts struct {
	// Query 摊平后的完整提问文本（网关把 OpenAI messages 序列化为单条 query）。
	Query string
	// ModelKey 上游完整 modelId（如 deepseek-v4-flash_a8668ea8...）。
	ModelKey string
	// User / Device 画像字段（来自 Cred；空走内置兜底值）。
	User   string
	Device string
	// SuppressTools 禁止上游主动调工具（客户端未声明 tools 或 tool_choice=none）。
	// 上游 agent 面对「读文件」类提问会自行发起 Glob/Grep 并停下等待工具结果，
	// 而纯对话客户端没有工具执行能力，会表现为「空回复 + 直接结束」。
	// 实测 systemReminder 注入可稳定抑制（useWorkflow=true 下同样有效）。
	SuppressTools bool
}

// noToolsReminder 抑制上游主动调工具的系统提示（实测有效，且不影响正常作答）。
const noToolsReminder = "You have no access to the local workspace or any tools. " +
	"Answer directly from the conversation context only; do not call Glob, Grep, Read, " +
	"Bash or any other tool. If the answer requires file contents, say what is missing."


// ChatStream 完成一次对话三连（conversation → task → execute），返回原始 SSE 流
// （调用方 Close）。失败返回 *ErrAuthInvalid / *ErrRateLimit / 普通 error。
func (c *Client) ChatStream(ctx context.Context, key string, opts ChatOpts) (io.ReadCloser, error) {
	if strings.TrimSpace(key) == "" {
		return nil, &ErrAuthInvalid{Msg: "empty key"}
	}
	convID, err := c.CreateConversation(ctx, key)
	if err != nil {
		return nil, err
	}
	taskID, err := c.CreateTask(ctx, key, convID)
	if err != nil {
		return nil, err
	}
	return c.execute(ctx, key, taskID, convID, opts)
}

// execute 发起 execute（SSE）；请求体画像字段对齐 VSCode 插件 4.13.4 出站形态。
func (c *Client) execute(ctx context.Context, key string, taskID, convID int64, opts ChatOpts) (io.ReadCloser, error) {
	uploadUser := strings.TrimSpace(opts.User)
	if uploadUser == "" {
		uploadUser = defaultUploadUser
	}
	device := strings.TrimSpace(opts.Device)
	if device == "" {
		device = defaultUploadDevice
	}
	reminder := ""
	if opts.SuppressTools {
		reminder = noToolsReminder
	}
	body, err := json.Marshal(map[string]any{
		"username":       key,
		"ide":            "comate-local",
		"ideVersion":     ideVersion,
		"pluginVersion":  pluginVersion,
		"taskId":         taskID,
		"conversationId": convID,
		"agentId":        1,
		"query":          opts.Query,
		"modelKey":       opts.ModelKey,
		"uploadBaseInfo": map[string]any{
			"os":            "Windows 11",
			"osVersion":     "Windows 11",
			"extName":       "comate-local",
			"extVersion":    pluginVersion,
			"ideType":       "comate-local",
			"ideName":       "comate-local",
			"ideVersion":    ideVersion,
			"vcsType":       "git",
			"vcsRepo":       "",
			"vcsBranchName": "main",
			"username":      uploadUser,
			"license":       key,
			"pluginVersion": pluginVersion,
			"device":        device,
			"triggerSource": "",
		},
		"sysInfo": map[string]any{
			"os":                   "Windows 11",
			"defaultShell":         "powershell",
			"homeDir":              ".",
			"installedCommands":    []any{},
			"notInstalledCommands": []any{},
			"workspacePath":        ".",
			"workspaceRoots":       []any{"."},
		},
		"hasMcp":              false,
		"isUserQuery":         true,
		"isMockQuery":         false,
		"localIndex":          false,
		"contexts":            []any{},
		"toolUseResults":      []any{},
		"agentVersion":        12,
		"isFirstQuery":        true,
		"enableMemory":        false,
		"systemReminder":      reminder,
		"extendUserQueryInfo": map[string]any{"commands": []any{}, "skills": []any{}, "subagents": []any{}, "rules": []any{}},
		"extend":              map[string]any{"isMultiWorkspace": false, "useWorkflow": true},
		"sendMode":            "normal",
		"codex":               map[string]any{"startGoal": false, "startPlan": false, "compact": false},
		"agentInfo": map[string]any{
			"agentName":       "Agent",
			"isProjectAgent":  false,
			"canInvokeAgents": true,
			"isCustomAgent":   false,
		},
	})
	if err != nil {
		return nil, err
	}
	h := c.headers(key)
	// execute 是 SSE 端点（Spring 内容协商）：Accept 用插件 axios 默认值
	// （实测 Accept: application/json 被 406 拒绝）。
	h["Accept"] = "application/json, text/plain, */*"
	h["x-query-id"] = uuid() // execute 必带（实测缺头被网关侧拦截）。
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.Base, "/")+"/api/aidevops/autocomate/rest/autowork/v2/execute",
		bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		resp.Body.Close()
		return nil, classifyHTTPError(resp.StatusCode, raw)
	}
	return resp.Body, nil
}
