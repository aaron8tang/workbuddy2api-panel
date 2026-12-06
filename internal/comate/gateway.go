// gateway.go Comate 渠道网关：账号池（cosy.Pool 复用状态记账）+ OpenAI 兼容
// 对话转发（上游 conversation→task→execute 三连 SSE → 翻译成 OpenAI chunk）+
// 面板管理端点。
//
// 与 Loomy 的差异：Comate 上游是自有 SSE 协议（非 OpenAI 形态），流式必须逐帧
// 翻译成 OpenAI chunk 后写出——所以首帧前探活返回的是「已解析的首帧事件 + 剩余
// 流」而非原始前缀字节（原样回写会泄露 Comate 私有帧格式给客户端）。
package comate

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
)

// Config 网关配置。
type Config struct {
	Pool      *cosy.Pool
	Upstream  *Client
	AuthDir   string // comate-<uid>.json 凭证目录
	MaxRotate int
	// HardCooldown 预留（Comate 无积分体系，无硬冷却场景；恒走 New 默认，不参与状态机）。
	HardCooldown time.Duration
	// SoftCooldown 429 限流软冷却。
	SoftCooldown time.Duration
	// ErrThreshold 连续错误熔断阈值。
	ErrThreshold int
	// ErrCooldown 错误熔断冷却。
	ErrCooldown time.Duration
	// DefaultModel model 缺省/"auto" 时的默认模型（上游原始 modelId 或 displayName）。
	DefaultModel string
}

// Gateway Comate 渠道门面。
type Gateway struct {
	cfg Config

	mu             sync.Mutex
	dynamicModels  []ModelInfo
	dynamicFetched time.Time
}

// New 构建网关并加载 AuthDir 凭证入池。
func New(cfg Config) *Gateway {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.HardCooldown <= 0 {
		cfg.HardCooldown = 12 * time.Hour
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 2 * time.Minute
	}
	if cfg.ErrThreshold <= 0 {
		cfg.ErrThreshold = 3
	}
	if cfg.ErrCooldown <= 0 {
		cfg.ErrCooldown = 5 * time.Minute
	}
	if cfg.DefaultModel == "" {
		cfg.DefaultModel = "deepseek-v4-flash"
	}
	if cfg.Upstream == nil {
		cfg.Upstream = NewClient()
	}
	g := &Gateway{cfg: cfg}
	g.ReloadAccounts()
	return g
}

// Pool 暴露账号池。
func (g *Gateway) Pool() *cosy.Pool { return g.cfg.Pool }

// ReloadAccounts 扫描 AuthDir 并与池对齐（状态保留在 state.json）。
func (g *Gateway) ReloadAccounts() {
	if g.cfg.AuthDir == "" || g.cfg.Pool == nil {
		return
	}
	creds, err := LoadDir(g.cfg.AuthDir)
	if err != nil {
		return
	}
	accts := make([]*cosy.Account, 0, len(creds))
	for _, cr := range creds {
		accts = append(accts, cosy.NewAccount(cr.UID(), cr.DisplayName(), cr.fingerprint(), cr))
	}
	g.cfg.Pool.SyncToDir(accts)
}

// Servable 渠道是否可服务。
func (g *Gateway) Servable() bool {
	for _, st := range g.cfg.Pool.List() {
		if !st.Disabled && !st.Cooling {
			return true
		}
	}
	return false
}

// HasAccounts 池内是否有账号。
func (g *Gateway) HasAccounts() bool { return len(g.cfg.Pool.List()) > 0 }

// ---------------------------------------------------------------------------
// 模型目录
// ---------------------------------------------------------------------------

// ModelEntries /v1/models 条目（id 带 "comate:" 前缀，upstream_key 为上游原始
// modelId——displayName_hex32 形态，裸名索引靠它路由）。
func (g *Gateway) ModelEntries() []map[string]any {
	infos := g.fetchDynamic()
	out := make([]map[string]any, 0, len(infos))
	for _, m := range infos {
		e := map[string]any{
			"id":           "comate:" + m.ModelID,
			"object":       "model",
			"created":      1753600000,
			"owned_by":     "comate",
			"upstream_key": m.ModelID,
			"display_name": m.DisplayName,
		}
		if m.SupportImage {
			e["vision"] = true
		}
		if m.IsDefault {
			e["is_default"] = true
		}
		out = append(out, e)
	}
	return out
}

// fetchDynamic 拉动态模型目录（1h 缓存；任一可用账号探测，同 loomy 模式）。
func (g *Gateway) fetchDynamic() []ModelInfo {
	g.mu.Lock()
	if g.dynamicModels != nil && time.Since(g.dynamicFetched) < time.Hour {
		out := g.dynamicModels
		g.mu.Unlock()
		return out
	}
	g.mu.Unlock()

	for _, st := range g.cfg.Pool.List() {
		if st.Disabled || st.Cooling {
			continue
		}
		acct := g.cfg.Pool.Get(st.UID)
		if acct == nil {
			continue
		}
		cr, ok := acct.Data.(*Cred)
		if !ok || cr == nil {
			continue
		}
		models, err := g.cfg.Upstream.ListModels(cr.Key)
		if err != nil {
			continue
		}
		g.mu.Lock()
		g.dynamicModels = models
		g.dynamicFetched = time.Now()
		g.mu.Unlock()
		return models
	}
	return nil
}

// modelIDSuffixRe 上游完整 modelId 形态：<displayName>_<hex32>（如
// deepseek-v4-flash_a8668ea8...）。带此后缀的请求名直接透传，免查目录。
var modelIDSuffixRe = regexp.MustCompile(`_[0-9a-fA-F]{32}$`)

// resolveModel 客户端模型名 → 上游 modelId：缺省/"auto" → 默认模型；带
// displayName_hex32 后缀 → 原样透传；否则按 displayName/modelType（不区分大小写、
// 去空格）在动态目录中匹配出完整 modelId；找不到原样透传让上游报真实错误。
func (g *Gateway) resolveModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" || strings.EqualFold(model, "auto") {
		return g.cfg.DefaultModel
	}
	if modelIDSuffixRe.MatchString(model) {
		return model
	}
	norm := func(s string) string {
		return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	}
	want := norm(model)
	for _, m := range g.fetchDynamic() {
		if norm(m.DisplayName) == want || norm(m.ModelType) == want {
			return m.ModelID
		}
	}
	return model
}

// ---------------------------------------------------------------------------
// messages → query 摊平
// ---------------------------------------------------------------------------

// toolChoiceNone tool_choice 是否显式要求不调工具（"none" 或 {"type":"none"}）。
func toolChoiceNone(v any) bool {
	switch t := v.(type) {
	case string:
		return strings.EqualFold(strings.TrimSpace(t), "none")
	case map[string]any:
		s, _ := t["type"].(string)
		return strings.EqualFold(strings.TrimSpace(s), "none")
	}
	return false
}

// messagesToQuery 把 OpenAI messages 序列化为 execute 的单条 query：system 消息
// 置于最前（原样），其余按出现顺序 "user:"/"assistant:" 前缀逐条换行拼接，最后
// 一条 user 消息不加前缀原样放末尾（Comate execute 只收一段纯文本 query，
// 无结构化多轮形态）。
//
// 工具轮次也摊平成文本：assistant 的 tool_calls 渲染成「调用 <name>(<args>)」，
// tool 消息渲染成「<name> 返回: <content>」。上游每次请求都是全新会话（网关不
// 维护 conversation 状态），工具结果只能靠 query 文本回灌，模型才能续着推理。
func messagesToQuery(messages []map[string]any) string {
	var sys []string
	type turn struct{ role, text string }
	var turns []turn
	for _, m := range messages {
		role, _ := m["role"].(string)
		text := contentText(m["content"])
		if strings.EqualFold(role, "tool") {
			name, _ := m["name"].(string)
			if text == "" {
				continue
			}
			if name == "" {
				name = "tool"
			}
			turns = append(turns, turn{"tool", name + " 返回: " + text})
			continue
		}
		if calls := toolCallsText(m["tool_calls"]); calls != "" {
			if text != "" {
				text += "\n"
			}
			text += calls
		}
		if text == "" {
			continue
		}
		if strings.EqualFold(role, "system") || strings.EqualFold(role, "developer") {
			sys = append(sys, text)
			continue
		}
		turns = append(turns, turn{strings.ToLower(role), text})
	}
	var sb strings.Builder
	for _, s := range sys {
		sb.WriteString(s)
		sb.WriteString("\n")
	}
	lastUser := -1
	for i, t := range turns {
		if t.role == "user" {
			lastUser = i
		}
	}
	for i, t := range turns {
		if i == lastUser {
			continue // 最后一条 user 挪到末尾原样放（当前问题收尾）
		}
		if t.role == "assistant" {
			sb.WriteString("assistant:" + t.text)
		} else {
			sb.WriteString("user:" + t.text)
		}
		sb.WriteString("\n")
	}
	if lastUser >= 0 {
		sb.WriteString(turns[lastUser].text)
		sb.WriteString("\n")
	}
	return strings.TrimSpace(sb.String())
}

// toolCallsText 把 assistant.tool_calls 渲染成一行行「调用 name(args)」。
func toolCallsText(raw any) string {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return ""
	}
	var parts []string
	for _, c := range list {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		fn, _ := cm["function"].(map[string]any)
		if fn == nil {
			continue
		}
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		parts = append(parts, "调用 "+name+"("+args+")")
	}
	return strings.Join(parts, "\n")
}

// contentText 从 OpenAI content（string 或 blocks 数组）提取纯文本。
func contentText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, b := range v {
			bm, ok := b.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := bm["type"].(string); t == "text" {
				if txt, _ := bm["text"].(string); txt != "" {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// ---------------------------------------------------------------------------
// 对话入口
// ---------------------------------------------------------------------------

// maxBodyBytes 请求体上限。
const maxBodyBytes = 8 << 20

// ChatCompletions 处理一次 Comate 渠道对话（已由主路由剥 "comate:" 前缀）。
func (g *Gateway) ChatCompletions(w http.ResponseWriter, r *http.Request, bareModel string,
	onAccount func(uid, nick string), onOutcome reqlog.OutcomeReporter) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	if len(body) > maxBodyBytes {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8MB limit")
		return
	}
	var req struct {
		Model      string           `json:"model"`
		Stream     bool             `json:"stream"`
		Messages   []map[string]any `json:"messages"`
		Tools      []any            `json:"tools"`
		ToolChoice any              `json:"tool_choice"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "messages is required")
		return
	}
	query := messagesToQuery(req.Messages)
	if query == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "messages have no text content")
		return
	}

	// 模型归一（对照 loomy：裸名/"auto" 用 body.model 兜底；"model|effort" 后缀剥除，
	// Comate 无 reasoning_effort 概念，档位段直接丢弃）。
	origModel := bareModel
	if bareModel == "" || strings.EqualFold(bareModel, "auto") {
		origModel = req.Model
	}
	if i := strings.LastIndex(origModel, "|"); i >= 0 {
		origModel = strings.TrimSpace(origModel[:i])
	}
	modelKey := g.resolveModel(bareModel)
	if bareModel == "" || strings.EqualFold(bareModel, "auto") {
		modelKey = g.resolveModel(req.Model)
	}

	tried := map[string]bool{}
	var lastErr error
	for i := 0; i < g.cfg.MaxRotate; i++ {
		acct := g.cfg.Pool.PickExcluding(tried)
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		cr, ok := acct.Data.(*Cred)
		if !ok || cr == nil {
			continue
		}
		if onAccount != nil {
			onAccount(acct.UID, acct.Nickname)
		}

		rc, err := g.cfg.Upstream.ChatStream(r.Context(), cr.Key, ChatOpts{
			Query:    query,
			ModelKey: modelKey,
			User:     cr.User,
			Device:   cr.Device,
			// 客户端没声明 tools（或 tool_choice=none）时抑制上游自作主张的工具调用：
			// 这类客户端没有工具执行能力，上游调完工具会停下等待结果，表现为
			// 「一次调用不报错就结束」。
			SuppressTools: len(req.Tools) == 0 || toolChoiceNone(req.ToolChoice),
		})
		if err != nil {
			lastErr = err
			if IsAuthInvalid(err) {
				g.cfg.Pool.Disable(acct.UID, "auth invalid (re-import license key)")
			} else {
				g.cfg.Pool.NoteError(acct.UID, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
			}
			continue
		}
		g.cfg.Pool.NoteSuccess(acct.UID)
		if req.Stream {
			// 上游恒 SSE：首帧前探活（EXCEPTION/流空 → 记账换号），确认有效后
			// 写 200 头并逐帧翻译为 OpenAI chunk（SSE 已 200 后不再换号）。
			verdict, first, rest, herr := prefetchComateSSE(rc)
			if herr != nil {
				rc.Close()
				lastErr = herr
				noteStreamErr(g, acct.UID, herr)
				continue
			}
			if verdict != sseAnswered {
				rc.Close()
				lastErr = fmt.Errorf("upstream stream ended with no content")
				g.cfg.Pool.NoteError(acct.UID, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
				continue
			}
			writeSSEHeaders(w)
			g.streamOpenAI(w, rc, first, rest, origModel, acct, onOutcome)
			return
		}
		if herr := g.aggregateJSON(w, rc, origModel); herr != nil {
			rc.Close()
			lastErr = herr
			if IsAuthInvalid(herr) {
				g.cfg.Pool.Disable(acct.UID, "auth invalid (re-import license key)")
			} else {
				g.cfg.Pool.NoteError(acct.UID, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
			}
			continue
		}
		return
	}
	msg := "all comate accounts unavailable (cooling/disabled)"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
}

// streamOpenAI 流式路径：逐帧翻译为 OpenAI chunk 写出（调用方已探活成功并写出
// 200 头，本函数不再换号）。流内 EXCEPTION：写 OpenAI 错误帧收口，语义状态经
// onOutcome 如实回传面板（stream_error），账号侧照常记账。收口后关闭上游流。
func (g *Gateway) streamOpenAI(w http.ResponseWriter, rc io.ReadCloser, first *streamEvent,
	rest io.Reader, origModel string, acct *cosy.Account, onOutcome reqlog.OutcomeReporter) {
	defer rc.Close()
	fl, _ := w.(http.Flusher)
	flush := func() {
		if fl != nil {
			fl.Flush()
		}
	}
	chunkID := "chatcmpl-comate-" + randToken()
	created := time.Now().Unix()
	emit := func(delta, reasoning string, finish any) {
		deltaMap := map[string]any{"role": "assistant"}
		if delta != "" {
			deltaMap["content"] = delta
		}
		if reasoning != "" {
			deltaMap["reasoning_content"] = reasoning
		}
		chunk := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   origModel,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         deltaMap,
				"finish_reason": finish,
			}},
		}
		raw, _ := json.Marshal(chunk)
		w.Write([]byte("data: " + string(raw) + "\n\n"))
		flush()
	}
	// emitTools 一次性写出累积完成的工具调用（OpenAI 流式约定：首个 delta 带
	// id/type/name + 完整 arguments，finish_reason 由收口帧给 tool_calls）。
	// 上游工具参数是字段级分片且时序不定，逐片转写会产出非法 JSON 片段，
	// 故收口时整块下发（客户端按 OpenAI 语义同样能正确解析）。
	emitTools := func(calls []any) {
		chunk := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   origModel,
			"choices": []map[string]any{{
				"index": 0,
				"delta": map[string]any{"role": "assistant", "tool_calls": calls},
			}},
		}
		raw, _ := json.Marshal(chunk)
		w.Write([]byte("data: " + string(raw) + "\n\n"))
		flush()
	}
	var tools toolCallSet
	feed := func(ev *streamEvent) {
		for _, tu := range ev.ToolUse {
			tools.add(tu)
		}
	}

	// 首帧（已解析）作为第一个 OpenAI chunk 写出——上游帧格式是 Comate 私有形态，
	// 必须翻译而非原样回写。
	feed(first)
	if first.Delta != "" || first.Reasoning != "" {
		emit(first.Delta, first.Reasoning, nil)
	}
	if first.End {
		writeStreamTail(w, &tools, emitTools, emit)
		return
	}
	br := rest.(*bufio.Reader)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			break // 流结束（无 end 帧也按完成收口）
		}
		ev, ok := parseComateSSELine(line)
		if !ok {
			continue
		}
		if ev.Exception != "" {
			// SSE 已 200 无法换号：流内写 OpenAI 错误帧收口，语义状态经 onOutcome
			// 如实回传面板（stream_error / 502），账号侧照常记账。
			serr := classifyStreamError(ev.Exception)
			noteStreamErr(g, acct.UID, serr)
			if onOutcome != nil {
				outcome := reqlog.OutcomeStreamError
				status := http.StatusBadGateway
				if IsRateLimit(serr) {
					status = http.StatusTooManyRequests
				}
				onOutcome(acct.UID, acct.Nickname, outcome, status)
			}
			raw, _ := json.Marshal(map[string]any{
				"error": map[string]any{"message": serr.Error(), "type": "upstream_exception", "code": "upstream_exception"},
			})
			w.Write([]byte("data: " + string(raw) + "\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
			flush()
			return
		}
		feed(&ev)
		if ev.Delta != "" || ev.Reasoning != "" {
			emit(ev.Delta, ev.Reasoning, nil)
		}
		if ev.End {
			break
		}
	}
	writeStreamTail(w, &tools, emitTools, emit)
}

// writeStreamTail 流收口：有工具调用时先整块下发 tool_calls 再以
// finish_reason=tool_calls 收尾，否则按普通文本 stop 收尾。
func writeStreamTail(w http.ResponseWriter, tools *toolCallSet, emitTools func([]any), emit func(string, string, any)) {
	calls := tools.list()
	if len(calls) > 0 {
		emitTools(calls)
		emit("", "", "tool_calls")
	} else {
		emit("", "", "stop")
	}
	w.Write([]byte("data: [DONE]\n\n"))
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

// aggregateJSON 非流式路径：聚合全部 delta/reasoningDelta 返回标准 chat.completion
// JSON。返回错误 = 流内业务异常（调用方换号重试；响应未写出）。
func (g *Gateway) aggregateJSON(w http.ResponseWriter, rc io.ReadCloser, origModel string) error {
	var content, reasoning strings.Builder
	var tools toolCallSet
	br := bufio.NewReaderSize(rc, 32<<10)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			break
		}
		ev, ok := parseComateSSELine(line)
		if !ok {
			continue
		}
		if ev.Exception != "" {
			return classifyStreamError(ev.Exception)
		}
		for _, tu := range ev.ToolUse {
			tools.add(tu)
		}
		content.WriteString(ev.Delta)
		reasoning.WriteString(ev.Reasoning)
		if ev.End {
			break
		}
	}
	msg := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	finish := "stop"
	if calls := tools.list(); len(calls) > 0 {
		// OpenAI 约定：带 tool_calls 时 content 可为空串，finish_reason=tool_calls。
		for _, c := range calls {
			if m, ok := c.(map[string]any); ok {
				delete(m, "index") // 非流式 message.tool_calls 不含 index
			}
		}
		msg["tool_calls"] = calls
		finish = "tool_calls"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-comate-" + randToken(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   origModel,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finish,
		}},
	})
	return nil
}

// noteStreamErr 流内/聚合错误的账号侧记账（auth → 禁用；其余 → 错误计数）。
func noteStreamErr(g *Gateway, uid string, err error) {
	if IsAuthInvalid(err) {
		g.cfg.Pool.Disable(uid, "auth invalid (re-import license key)")
	} else {
		g.cfg.Pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
	}
}

// ---------------------------------------------------------------------------
// 上游 Comate SSE 首帧门（语义同 loomy prefetchOpenAISSE，但帧格式是 Comate：
// 有 :heartbeat 注释行与空 delta 帧，首帧翻译后写出而非原样透传）
// ---------------------------------------------------------------------------

const (
	sseAnswered = iota // 首个有意义帧已到（delta/reasoning/end）
	sseEnded           // 流结束/EXCEPTION，无可用内容
)

// streamEvent 单帧解析结果。
type streamEvent struct {
	Delta     string
	Reasoning string
	End       bool
	Exception string
	// ToolType 工具调用帧类型（FUNCTION_CALL_START / _PARAMS_APPEND / _END）。
	// 上游 GLM-5.4 等模型在 agent 场景下只产工具帧、正文 delta 恒空，若丢弃
	// 客户端会收到「空内容 + stop」而误以为对话结束（一次就停）。
	ToolType string
	// ToolUse 工具调用列表（input 为字段级增量分片，累积见 toolAccumulator）。
	ToolUse []toolUseEvent
}

// toolUseEvent 上游 content.detail.toolUse[] 元素。
type toolUseEvent struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Type  string          `json:"type"`
	Input json.RawMessage `json:"input"`
}

// toolAccumulator 把上游逐帧的工具参数分片拼成一份完整 arguments。
//
// 实测（2026-11-24，GLM-5.4 agent 场景）：input 是**字段级增量分片**而非快照——
// FUNCTION_CALL_START 给 {}，随后每帧只带「本帧新增的字段片段」，如
// {"pattern":"ze"} / {"pattern":"bra"} / {"pattern":"_lookup"} 依次拼成
// zebra_lookup；空 {} 帧是心跳。故按 key 拼接字符串、按出现顺序保留字段，
// 最终序列化成 JSON 作为 OpenAI function.arguments。
type toolAccumulator struct {
	order  []string
	id     string
	name   string
	fields map[string]string
	// raw 非字符串参数的原始 JSON（数字/布尔/嵌套对象整块给，不参与分片拼接）。
	raw map[string]string
}

func (a *toolAccumulator) add(ev toolUseEvent) {
	if a.id == "" {
		a.id = ev.ID
	}
	if a.name == "" {
		a.name = ev.Name
	}
	if len(ev.Input) == 0 {
		return
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(ev.Input, &m) != nil {
		return
	}
	if a.fields == nil {
		a.fields = map[string]string{}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		var s string
		if json.Unmarshal(m[k], &s) == nil {
			if _, seen := a.fields[k]; !seen {
				a.order = append(a.order, k)
			}
			a.fields[k] += s
			continue
		}
		// 非字符串值（数字/布尔/嵌套对象）：上游整块给，只记首次，避免重复。
		if a.raw == nil {
			a.raw = map[string]string{}
		}
		if _, seen := a.raw[k]; !seen {
			a.raw[k] = string(m[k])
			if _, str := a.fields[k]; !str {
				a.order = append(a.order, k)
			}
		}
	}
}

// arguments 返回 OpenAI tool_call.function.arguments（JSON 文本）。
func (a *toolAccumulator) arguments() string {
	if len(a.order) == 0 {
		return "{}"
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range a.order {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		buf.Write(kb)
		buf.WriteByte(':')
		if v, ok := a.raw[k]; ok {
			buf.WriteString(v)
			continue
		}
		vb, _ := json.Marshal(a.fields[k])
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.String()
}

// toolCalls OpenAI 形态的 tool_calls 数组元素。
func (a *toolAccumulator) toolCall(index int) map[string]any {
	return map[string]any{
		"index": index,
		"id":    a.id,
		"type":  "function",
		"function": map[string]any{
			"name":      a.name,
			"arguments": a.arguments(),
		},
	}
}

// toolCallSet 一次对话内的全部工具调用（按出现顺序）。
type toolCallSet struct {
	order []string
	byID  map[string]*toolAccumulator
}

func (s *toolCallSet) add(ev toolUseEvent) {
	key := ev.ID
	if key == "" {
		key = ev.Name
	}
	if key == "" {
		return
	}
	if s.byID == nil {
		s.byID = map[string]*toolAccumulator{}
	}
	a := s.byID[key]
	if a == nil {
		a = &toolAccumulator{}
		s.byID[key] = a
		s.order = append(s.order, key)
	}
	a.add(ev)
}

// list 返回非空工具调用（OpenAI tool_calls 数组）。
func (s *toolCallSet) list() []any {
	if s == nil || len(s.order) == 0 {
		return nil
	}
	out := make([]any, 0, len(s.order))
	for _, k := range s.order {
		a := s.byID[k]
		if a == nil || a.name == "" {
			continue
		}
		out = append(out, a.toolCall(len(out)))
	}
	return out
}

// empty 是否没有可用的工具调用。
func (s *toolCallSet) empty() bool { return s == nil || len(s.order) == 0 }

// comateFrame 上游 SSE data 帧（正文增量在 content.detail.delta，思维链在
// content.detail.reasoningDelta，结束 content.detail.end=true 或 EXCEPTION 帧，
// 工具调用在 content.detail.toolUse）。
type comateFrame struct {
	Content *struct {
		Type   string `json:"type"`
		Detail *struct {
			Delta          string         `json:"delta"`
			ReasoningDelta string         `json:"reasoningDelta"`
			End            bool           `json:"end"`
			ExceptionMsg   string         `json:"exceptionMsg"`
			ToolUse        []toolUseEvent `json:"toolUse"`
		} `json:"detail"`
		End bool `json:"end"`
	} `json:"content"`
	Cancelled bool `json:"cancelled"`
}

// parseComateSSELine 解析一行 SSE；返回 (事件, 是否有意义帧)。心跳注释行、
// 非 data 行与空 delta 帧（无增量无结束无工具）不算有意义。
func parseComateSSELine(line string) (streamEvent, bool) {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "data:") {
		return streamEvent{}, false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(t, "data:"))
	if payload == "" || payload == "[DONE]" {
		return streamEvent{End: payload == "[DONE]"}, payload == "[DONE]"
	}
	var f comateFrame
	if json.Unmarshal([]byte(payload), &f) != nil || f.Content == nil {
		return streamEvent{}, false
	}
	ev := streamEvent{}
	if d := f.Content.Detail; d != nil {
		ev.Delta = d.Delta
		ev.Reasoning = d.ReasoningDelta
		ev.End = d.End
		ev.Exception = d.ExceptionMsg
		ev.ToolUse = d.ToolUse
	}
	ev.End = ev.End || f.Content.End
	if f.Content.Type == "EXCEPTION" && ev.Exception == "" {
		ev.Exception = f.Content.Type
	}
	if strings.HasPrefix(f.Content.Type, "FUNCTION_CALL_") && len(ev.ToolUse) > 0 {
		ev.ToolType = f.Content.Type
	}
	meaningful := ev.Delta != "" || ev.Reasoning != "" || ev.End || ev.Exception != "" || ev.ToolType != ""
	return ev, meaningful
}

// classifyStreamError SSE EXCEPTION → 渠道错误归类（exceptionMsg 关键词口径，
// 实测 429 资源超限与 401 认证失效均以此形态出现）。
func classifyStreamError(exceptionMsg string) error {
	msg := strings.TrimSpace(exceptionMsg)
	switch {
	case strings.Contains(msg, "限流"), strings.Contains(msg, "频繁"), strings.Contains(msg, "429"):
		return &ErrRateLimit{Msg: "stream exception: " + msg}
	case strings.Contains(msg, "登录"), strings.Contains(msg, "认证"):
		return &ErrAuthInvalid{Msg: "stream exception: " + msg}
	}
	return fmt.Errorf("stream exception: %s", msg)
}

// prefetchComateSSE 读到首个有意义 data 帧为止（跳过 :heartbeat 注释行与空 delta
// 帧）。返回 (verdict, 已解析首帧, 剩余流, 错误)。首帧以解析结果交付而非原始字节
// ——Comate 帧是私有格式，流式出口必须翻译成 OpenAI chunk（与 loomy 原样透传的
// 差异点）。EXCEPTION 在首帧位置出现时按 sseEnded 带错误返回，调用方换号。
func prefetchComateSSE(rc io.ReadCloser) (int, *streamEvent, io.Reader, error) {
	br := bufio.NewReaderSize(rc, 32<<10)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return sseEnded, nil, nil, nil
		}
		ev, ok := parseComateSSELine(line)
		if !ok {
			continue
		}
		if ev.Exception != "" {
			return sseEnded, nil, nil, classifyStreamError(ev.Exception)
		}
		return sseAnswered, &ev, br, nil
	}
}

// randToken chunk id 随机段（12 hex）。
func randToken() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x", b[:])
}

// ---------------------------------------------------------------------------
// 面板管理端点
// ---------------------------------------------------------------------------

// AccountSummary 单账号面板视图（Comate 无积分端点，不透出余额字段）。
type AccountSummary struct {
	cosy.Status
	KeyTail   string `json:"key_tail,omitempty"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
}

func (g *Gateway) accountSummaries() []AccountSummary {
	list := g.cfg.Pool.List()
	out := make([]AccountSummary, 0, len(list))
	for _, st := range list {
		s := AccountSummary{Status: st}
		if acct := g.cfg.Pool.Get(st.UID); acct != nil {
			if cr, ok := acct.Data.(*Cred); ok && cr != nil {
				cr.mu.Lock()
				s.UpdatedAt = cr.UpdatedAt
				if len(cr.Key) > 8 {
					s.KeyTail = "…" + cr.Key[len(cr.Key)-6:]
				}
				cr.mu.Unlock()
			}
		}
		out = append(out, s)
	}
	return out
}

// AccountsHandler GET /panel/api/comate/accounts
func (g *Gateway) AccountsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"accounts": g.accountSummaries()})
}

// ImportHandler POST /panel/api/comate/accounts/import —— 接受 {"key":...} JSON
// 或直接粘贴 key 纯文本（license key 即账号本体，trim 后非空即合法；上游用到时
// 才会拒绝无效 key）。
func (g *Gateway) ImportHandler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	text := strings.TrimSpace(string(raw))
	var wrapper struct {
		JSON string `json:"json"`
	}
	if json.Unmarshal(raw, &wrapper) == nil && strings.TrimSpace(wrapper.JSON) != "" {
		text = strings.TrimSpace(wrapper.JSON)
	}
	var cr *Cred
	var err error
	if strings.HasPrefix(text, "{") {
		cr, err = ParseCred([]byte(text))
	} else if text != "" {
		cr, err = &Cred{Key: text}, nil
	} else {
		err = fmt.Errorf("missing key")
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_credential", err.Error())
		return
	}
	if cr.UpdatedAt == 0 {
		cr.UpdatedAt = time.Now().Unix()
	}
	if g.cfg.AuthDir != "" {
		if err := cr.Save(g.cfg.AuthDir); err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "save_failed", err.Error())
			return
		}
	}
	g.cfg.Pool.Add(cosy.NewAccount(cr.UID(), cr.DisplayName(), cr.fingerprint(), cr))
	log.Printf("[comate] account imported: uid=%s nick=%s", cr.UID(), cr.DisplayName())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": cr.UID()})
}

// DeleteHandler DELETE /panel/api/comate/accounts/{uid}
func (g *Gateway) DeleteHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if uid == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "missing uid")
		return
	}
	if g.cfg.AuthDir != "" {
		_ = os.Remove(filepath.Join(g.cfg.AuthDir, "comate-"+uid+".json"))
	}
	g.cfg.Pool.Remove(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// PatchHandler PATCH /panel/api/comate/accounts/{uid}
func (g *Gateway) PatchHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	switch req.Action {
	case "enable":
		g.cfg.Pool.Enable(uid)
	case "disable":
		g.cfg.Pool.Disable(uid, "manual disable")
	case "clear_cooldown":
		g.cfg.Pool.ClearCooldown(uid)
	default:
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "unknown action "+req.Action)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// RefreshHandler POST /panel/api/comate/accounts/{uid}/refresh —— 探活（key 校验）。
// Comate 无积分端点，不做余额回写；探活成功仅记账 NoteSuccess，不解除禁用
// （禁用是管理级状态，由面板「启用」显式恢复）。
func (g *Gateway) RefreshHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	acct := g.cfg.Pool.Get(uid)
	if acct == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	cr, ok := acct.Data.(*Cred)
	if !ok || cr == nil {
		writeOpenAIError(w, http.StatusConflict, "no_credential", "account has no credential loaded")
		return
	}
	if err := g.cfg.Upstream.Validate(cr.Key); err != nil {
		if IsAuthInvalid(err) {
			g.cfg.Pool.Disable(uid, "auth invalid (re-import license key)")
			writeOpenAIError(w, http.StatusConflict, "auth_invalid", err.Error())
		} else {
			writeOpenAIError(w, http.StatusBadGateway, "validate_failed", err.Error())
		}
		return
	}
	g.cfg.Pool.NoteSuccess(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "valid": true})
}

// ModelsRefreshHandler POST /panel/api/comate/models/refresh
func (g *Gateway) ModelsRefreshHandler(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.dynamicModels = nil
	g.dynamicFetched = time.Time{}
	g.mu.Unlock()
	models := g.fetchDynamic()
	if len(models) == 0 {
		writeOpenAIError(w, http.StatusBadGateway, "fetch_failed", "no model catalog available (check accounts)")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(models)})
}

// JSONHandler GET /panel/api/comate/accounts/{uid}/json —— 原始凭证 JSON。
func (g *Gateway) JSONHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if g.cfg.AuthDir != "" {
		raw, err := os.ReadFile(filepath.Join(g.cfg.AuthDir, "comate-"+uid+".json"))
		if err == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}
	if acct := g.cfg.Pool.Get(uid); acct != nil {
		if cr, ok := acct.Data.(*Cred); ok && cr != nil {
			writeJSON(w, http.StatusOK, cr)
			return
		}
	}
	writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
}

// ---------------------------------------------------------------------------
// HTTP 小工具（loomy 是私有函数，不跨包引用，包内自实现）
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    code,
			"code":    code,
		},
	})
}
