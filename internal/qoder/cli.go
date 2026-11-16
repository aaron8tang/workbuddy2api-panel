// cli.go Qoder CLI 模型推理面（国际版真实可用端点）。
//
// 端点依据（本机 Qoder 客户端 0.5.3，agent worker：
// resources/app.asar.unpacked/node_modules/@qoder-ai/qoder-agent-sdk/dist/_worker/
// qoder-worker-runtime.obf.mjs）：
//   - 模型服务主机：JYA = js ? "gateway.qoder.com.cn" : "api2-v2.qoder.sh"
//     （js = 国内版；国际版固定 api2-v2.qoder.sh）
//   - 推理路径：POST /model/v1/chat/completions
//   - 请求头：Authorization: Bearer <device token>、Content-Type: application/json、
//     Accept: text/event-stream、X-Request-ID、X-Session-ID
//   - 响应是标准 OpenAI SSE（data: {...} + data: [DONE]），业务错误以
//     HTTP 200 + "event: error" 帧返回（如 invalid_model_error）。
//
// 与 IDE agent 端点（api2.qoder.sh /algo/api/.../agent_chat_generation）相比，
// 该端点无需 COSY 签名，账号 token 即可直接跑通。
package qoder

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
)

// CLIBaseDefault 国际版模型服务主机（客户端 worker 的 JYA 常量）。
const CLIBaseDefault = "https://api2-v2.qoder.sh"

const cliChatPath = "/model/v1/chat/completions"

// ErrInvalidModel 上游不支持该模型（不可换号重试，直接 400）。
var ErrInvalidModel = errors.New("qoder model is not supported by the CLI model server")

// CLIModelKey 把目录模型名映射到 CLI 模型服务器的 key。
//
// 依据 worker 的 mode 表（auto/ultimate/fast/performance/efficient/lite）与实测
// 2026-11-04 目录（ultimate/fast/efficient/smodel/cmodel/qmodel_38max/qfmodel/
// kmodel_latest/kmodel/gmodel/gfmodel/dmodel/dfmodel/mmodel）：模式键原样透传，
// 族键按首字母归并（qfmodel→qmodel、kmodel_latest→kmodel、smodel→smodel…）。
func CLIModelKey(m modelEntry) (string, error) {
	raw := strings.ToLower(strings.TrimSpace(m.Key))
	if raw == "" {
		raw = strings.ToLower(strings.TrimSpace(m.DisplayName))
	}
	switch raw {
	case "auto", "ultimate", "fast", "performance", "efficient", "lite":
		return raw, nil
	}
	n := strings.ToLower(strings.TrimSpace(m.Name + " " + m.DisplayName + " " + m.Key))
	switch {
	case strings.HasPrefix(raw, "q") || strings.Contains(n, "qwen"):
		return "qmodel", nil
	case strings.HasPrefix(raw, "d") || strings.Contains(n, "deepseek"):
		return "dmodel", nil
	case strings.HasPrefix(raw, "k") || strings.Contains(n, "kimi"):
		return "kmodel", nil
	case strings.HasPrefix(raw, "mmodel") || strings.Contains(n, "minimax"):
		return "mmodel", nil
	case strings.HasPrefix(raw, "g") || strings.Contains(n, "glm"):
		return "gmodel", nil
	case strings.HasPrefix(raw, "s") || strings.Contains(n, "sonus"):
		return "smodel", nil
	case strings.HasPrefix(raw, "c") || strings.Contains(n, "cantus"):
		return "cmodel", nil
	}
	return "", fmt.Errorf("%w: %q", ErrInvalidModel, firstNonEmpty(m.DisplayName, m.Key))
}

type cliChatRequest struct {
	Model             string           `json:"model"`
	Messages          []map[string]any `json:"messages"`
	Stream            bool             `json:"stream"`
	Tools             []any            `json:"tools,omitempty"`
	ToolChoice        any              `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool            `json:"parallel_tool_calls,omitempty"`
	Temperature       *float64         `json:"temperature,omitempty"`
	TopP              *float64         `json:"top_p,omitempty"`
	MaxTokens         int              `json:"max_tokens,omitempty"`
	Stop              []string         `json:"stop,omitempty"`
	ResponseFormat    map[string]any   `json:"response_format,omitempty"`
	ReasoningEffort   string           `json:"reasoning_effort,omitempty"`
}

// ChatForwardCLI 发送一次 CLI 推理请求（恒用上游 SSE，便于在写响应头之前识别
// 流内业务错误并换号）。返回值 Reader 已回填首帧探测读走的字节。
func (c *Client) ChatForwardCLI(ctx context.Context, cr *Cred, opts ChatOptions) (io.ReadCloser, error) {
	if strings.TrimSpace(cr.DT) == "" {
		return nil, &cosy.Error{Kind: cosy.ErrTokenExpired, Msg: "no access token"}
	}
	key, err := CLIModelKey(opts.Model)
	if err != nil {
		return nil, err
	}
	if opts.RequestID == "" {
		opts.RequestID = cosy.UUID()
	}
	if opts.SessionID == "" {
		opts.SessionID = conversationSessionID(cr.UID, opts.RequestID)
	}
	body, err := json.Marshal(cliChatRequest{
		Model:             key,
		Messages:          opts.Messages,
		Stream:            true,
		Tools:             opts.Tools,
		ToolChoice:        opts.ToolChoice,
		ParallelToolCalls: opts.ParallelToolCalls,
		Temperature:       opts.Temperature,
		TopP:              opts.TopP,
		MaxTokens:         opts.MaxTokens,
		Stop:              opts.Stop,
		ResponseFormat:    opts.ResponseFormat,
		ReasoningEffort:   opts.ReasoningEffort,
	})
	if err != nil {
		return nil, err
	}
	base := firstNonEmpty(c.CLIBase, CLIBaseDefault)
	rawURL := strings.TrimRight(base, "/") + cliChatPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cr.DT)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-Request-ID", opts.RequestID)
	req.Header.Set("X-Session-ID", opts.SessionID)
	req.Header.Set("User-Agent", firstNonEmpty(c.UserAgent, "Qoder"))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		resp.Body.Close()
		return nil, classifyQoder(resp.StatusCode, raw)
	}

	// 首帧门：读到第一个完整事件块（空行结束）前不写客户端响应头；业务错误帧
	// 在此命中并换号。上游对超长帧会硬换行（换行可能落在 JSON 字符串内部），
	// 因此按「空行分块」而不是「首个 data: 行」判定边界。
	br := bufio.NewReader(resp.Body)
	var pre bytes.Buffer
	for pre.Len() < 64<<10 {
		line, rerr := br.ReadString('\n')
		if line != "" {
			pre.WriteString(line)
		}
		if rerr != nil {
			break
		}
		if strings.TrimRight(line, "\r\n") == "" {
			break
		}
	}
	if err := cliPayloadError(pre.Bytes()); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return &joinedReadCloser{
		Reader: io.MultiReader(bytes.NewReader(pre.Bytes()), br),
		Closer: resp.Body,
	}, nil
}

// joinedReadCloser 前缀回填 + 关闭底层 body。
type joinedReadCloser struct {
	io.Reader
	io.Closer
}

// cliPayloadError 识别 200 响应里的业务错误（event: error / JSON error 包）。
// 输入可以是第一个事件块（含被硬换行拆开的续行）。
func cliPayloadError(raw []byte) error {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
		return cliJSONError([]byte(s))
	}
	event, data := firstSSEEvent(s)
	if strings.Contains(strings.ToLower(event), "error") {
		if data == "" {
			return &cosy.Error{Kind: cosy.ErrClient, Msg: firstLine(s)}
		}
		if e := cliJSONError([]byte(data)); e != nil {
			return e
		}
		return nil
	}
	if data == "" {
		return &cosy.Error{Kind: cosy.ErrClient, Msg: "unexpected non-JSON upstream response: " + firstLine(s)}
	}
	return nil // 正常 token 帧
}

// firstSSEEvent 解析第一个事件块：空行分隔；data: 后去一个前导空格，非字段行
// 视为续行直接拼接（上游把超长 JSON 帧硬换行时，换行会落在字符串内部）。
func firstSSEEvent(s string) (event, data string) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if i := strings.Index(s, "\n\n"); i >= 0 {
		s = s[:i]
	}
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		switch {
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			b.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		default:
			if b.Len() > 0 {
				b.WriteString(line)
			}
		}
	}
	return event, b.String()
}

// walkSSE 逐事件回调（空行分块，续行拼接还原）。
func walkSSE(r io.Reader, fn func(event, data string) error) error {
	br := bufio.NewReader(r)
	var event string
	var data strings.Builder
	flush := func() error {
		if event == "" && data.Len() == 0 {
			return nil
		}
		e, d := event, data.String()
		event, data = "", strings.Builder{}
		return fn(e, d)
	}
	for {
		line, err := br.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case trimmed == "":
			if ferr := flush(); ferr != nil {
				return ferr
			}
		case strings.HasPrefix(trimmed, "data:"):
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(trimmed, "data:"), " "))
		case strings.HasPrefix(trimmed, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
		default:
			// 续行（非字段行）：直接拼接，不保留上游插入的换行
			data.WriteString(trimmed)
		}
		if err != nil {
			if err == io.EOF {
				return flush()
			}
			return err
		}
	}
}

// cliJSONError 解析 {"error":{...}} 或 {"code":...,"message":...}。
func cliJSONError(raw []byte) error {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return &cosy.Error{Kind: cosy.ErrClient, Msg: firstLine(string(raw))}
	}
	if e, ok := m["error"].(map[string]any); ok {
		return classifyCLIError(fmt.Sprint(e["code"]), fmt.Sprint(e["message"]))
	}
	if code, ok := m["code"]; ok && code != nil {
		return classifyCLIError(fmt.Sprint(code), fmt.Sprint(m["message"]))
	}
	return nil
}

// classifyCLIError 业务错误码 → 渠道状态机语义。
func classifyCLIError(code, msg string) error {
	c := strings.ToLower(code)
	m := firstLine(msg)
	switch {
	case strings.Contains(c, "invalid_model") || strings.Contains(c, "unsupported_model"):
		return fmt.Errorf("%w: %s", ErrInvalidModel, m)
	case strings.Contains(c, "token") || strings.Contains(c, "unauthorized") || strings.Contains(c, "auth"):
		return &cosy.Error{Kind: cosy.ErrTokenExpired, Msg: m}
	case strings.Contains(c, "daily"):
		return fmt.Errorf("%w: %s", ErrDailyCountExceeded, m)
	case strings.Contains(c, "quota") || strings.Contains(c, "credit") || strings.Contains(c, "balance") || strings.Contains(c, "limit"):
		return &cosy.Error{Kind: cosy.ErrHardCredit, Msg: m}
	case strings.Contains(c, "rate"):
		return &cosy.Error{Kind: cosy.ErrSoftRate, Msg: m}
	case strings.Contains(c, "busy") || strings.Contains(c, "resource") || strings.Contains(c, "queue"):
		return &cosy.Error{Kind: cosy.ErrBusy, Msg: m}
	default:
		return &cosy.Error{Kind: cosy.ErrClient, Msg: firstNonEmpty(m, code)}
	}
}

// StreamCLI 把上游 SSE 规范化后透传给客户端（每个事件重写为单行 data 帧；
// 上游硬换行拆开的帧在 walkSSE 里已拼回）。遇到流内错误码返回分类错误。
func StreamCLI(w io.Writer, rc io.ReadCloser, flush func()) error {
	return walkSSE(rc, func(event, data string) error {
		if strings.Contains(strings.ToLower(event), "error") {
			if e := cliJSONError([]byte(data)); e != nil {
				return e
			}
			return nil
		}
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			_, err := io.WriteString(w, "data: [DONE]\n\n")
			flush()
			return err
		}
		if e := cliJSONError([]byte(data)); e != nil {
			return e
		}
		_, err := io.WriteString(w, "data: "+data+"\n\n")
		flush()
		return err
	})
}

// AggregateCLI 把 SSE 聚合为标准 chat.completion（非流式请求用）。
func AggregateCLI(rc io.ReadCloser, displayName string) (map[string]any, error) {
	var content, reasoning strings.Builder
	var role, finish, id string
	toolCalls := map[int]map[string]any{}
	var usage map[string]any
	var created float64
	err := walkSSE(rc, func(event, data string) error {
		if strings.Contains(strings.ToLower(event), "error") {
			if e := cliJSONError([]byte(data)); e != nil {
				return e
			}
			return nil
		}
		if data == "" || data == "[DONE]" {
			return nil
		}
		var m map[string]any
		if jerr := json.Unmarshal([]byte(data), &m); jerr != nil {
			return &cosy.Error{Kind: cosy.ErrClient, Msg: "non-JSON stream frame: " + firstLine(data)}
		}
		if e := cliJSONError([]byte(data)); e != nil {
			return e
		}
		if v := fmt.Sprint(m["id"]); v != "" && v != "<nil>" {
			id = v
		}
		if v, ok := m["created"].(float64); ok {
			created = v
		}
		if v, ok := m["usage"].(map[string]any); ok && v != nil {
			usage = v
		}
		if v, ok := m["raw_usage"].(map[string]any); ok && v != nil && usage == nil {
			// 上游实际把用量放在 raw_usage（data. 子对象），兼容透出。
			if inner, ok := v["data"].(map[string]any); ok {
				usage = inner
			}
		}
		chs, ok := m["choices"].([]any)
		if !ok || len(chs) == 0 {
			return nil
		}
		ch, ok := chs[0].(map[string]any)
		if !ok {
			return nil
		}
		if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
			finish = fr
		}
		d, ok := ch["delta"].(map[string]any)
		if !ok {
			return nil
		}
		if v, ok := d["role"].(string); ok && v != "" {
			role = v
		}
		if v, ok := d["content"].(string); ok {
			content.WriteString(v)
		}
		if v, ok := d["reasoning_content"].(string); ok {
			reasoning.WriteString(v)
		}
		for _, tc := range asSlice(d["tool_calls"]) {
			mergeToolCall(toolCalls, tc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	msg := map[string]any{"role": firstNonEmpty(role, "assistant"), "content": content.String()}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	if len(toolCalls) > 0 {
		idx := make([]int, 0, len(toolCalls))
		for i := range toolCalls {
			idx = append(idx, i)
		}
		sort.Ints(idx)
		list := make([]any, 0, len(idx))
		for _, i := range idx {
			list = append(list, toolCalls[i])
		}
		msg["tool_calls"] = list
	}
	resp := map[string]any{
		"id":      firstNonEmpty(id, "chatcmpl-qoder"),
		"object":  "chat.completion",
		"created": int64(created),
		"model":   displayName,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       msg,
			"finish_reason": firstNonEmpty(finish, "stop"),
		}},
	}
	if usage != nil {
		resp["usage"] = usage
	}
	return resp, nil
}

func mergeToolCall(dst map[int]map[string]any, raw any) {
	tc, ok := raw.(map[string]any)
	if !ok {
		return
	}
	idx := 0
	if v, ok := tc["index"].(float64); ok {
		idx = int(v)
	}
	cur, ok := dst[idx]
	if !ok {
		cur = map[string]any{"index": idx, "type": "function", "function": map[string]any{"name": "", "arguments": ""}}
		dst[idx] = cur
	}
	if v, ok := tc["id"].(string); ok && v != "" {
		cur["id"] = v
	}
	if v, ok := tc["type"].(string); ok && v != "" {
		cur["type"] = v
	}
	curFn := cur["function"].(map[string]any)
	if fn, ok := tc["function"].(map[string]any); ok {
		if v, ok := fn["name"].(string); ok && v != "" {
			curFn["name"] = curFn["name"].(string) + v
		}
		if v, ok := fn["arguments"].(string); ok {
			curFn["arguments"] = curFn["arguments"].(string) + v
		}
	}
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return nil
}
