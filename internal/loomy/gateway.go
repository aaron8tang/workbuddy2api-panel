// gateway.go Loomy 渠道网关：账号池（cosy.Pool 复用状态记账）+ OpenAI 兼容
// 对话转发（原生 OpenAI SSE，无需协议转换）+ 面板管理端点。
//
// 与 COSY 三渠道的差异：Loomy 上游就是 OpenAI 兼容协议（无签名/无嵌套 SSE），
// 所以对话转发是「透传改 model」：流式直拷 SSE 帧，非流式原样回 JSON。
package loomy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/batchgate"
	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
)

// Config 网关配置。
type Config struct {
	Pool      *cosy.Pool
	Upstream  *Client
	AuthDir   string // loomy-<uid>.json 凭证目录
	MaxRotate int
	// HardCooldown 积分耗尽硬冷却。
	HardCooldown time.Duration
	// SoftCooldown 429 限流软冷却。
	SoftCooldown time.Duration
	// ErrThreshold 连续错误熔断阈值。
	ErrThreshold int
	// ErrCooldown 错误熔断冷却。
	ErrCooldown time.Duration
	// DefaultModel model 缺省/"auto" 时的默认模型。
	DefaultModel string
}

// Gateway Loomy 渠道门面。
type Gateway struct {
	cfg Config

	// checkin 批量互斥（对齐 COSY 渠道口径：余额刷新 × 手动/定时互斥）。
	checkin batchgate.Gate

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
		cfg.DefaultModel = "spark-x2.6" // /models 实测 is_default_model=true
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
		accts = append(accts, cosy.NewAccount(cr.UID, cr.DisplayName(), cr.fingerprint(), cr))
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

// ModelEntries /v1/models 条目（id 带 "loomy:" 前缀）。
func (g *Gateway) ModelEntries() []map[string]any {
	infos := g.fetchDynamic()
	out := make([]map[string]any, 0, len(infos))
	for _, m := range infos {
		e := map[string]any{
			"id":         "loomy:" + m.ID,
			"object":     "model",
			"created":    1753600000,
			"owned_by":   "loomy",
			"upstream_key": m.ID,
			"reasoning":  len(m.ReasoningEfforts) > 0,
		}
		if m.ContextLength > 0 {
			e["context_length"] = m.ContextLength
		}
		if m.MaxOutputTokens > 0 {
			e["max_output_tokens"] = m.MaxOutputTokens
		}
		if len(m.InputModalities) > 1 || (len(m.InputModalities) == 1 && m.InputModalities[0] != "text") {
			e["vision"] = true
		}
		if m.IsDefault {
			e["is_default"] = true
		}
		out = append(out, e)
	}
	return out
}

// fetchDynamic 拉动态模型目录（1h 缓存；任一可用账号探测）。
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
		models, err := g.cfg.Upstream.FetchModels(cr.Session)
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

// resolveModel 客户端模型名 → 上游 key（精确 id 匹配；未知模型原样透传给上游
// 让它报真实错误，与 OpenAI 兼容渠道语义一致）。
func (g *Gateway) resolveModel(model string) string {
	model = strings.TrimSpace(model)
	if model == "" || strings.EqualFold(model, "auto") {
		return g.cfg.DefaultModel
	}
	return model
}

// ---------------------------------------------------------------------------
// 对话入口
// ---------------------------------------------------------------------------

// maxBodyBytes 请求体上限。
const maxBodyBytes = 8 << 20

// ChatCompletions 处理一次 Loomy 渠道对话（已由主路由剥 "loomy:" 前缀）。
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
		Model           string           `json:"model"`
		Stream          bool             `json:"stream"`
		Messages        []map[string]any `json:"messages"`
		Tools           []any            `json:"tools"`
		ReasoningEffort string           `json:"reasoning_effort"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	if len(req.Messages) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "messages is required")
		return
	}

	effort := strings.TrimSpace(req.ReasoningEffort)
	model := g.resolveModel(bareModel)
	if bareModel == "" || strings.EqualFold(bareModel, "auto") {
		model = g.resolveModel(req.Model)
	}
	if i := strings.LastIndex(model, "|"); i >= 0 {
		if e := strings.TrimSpace(model[i+1:]); e != "" {
			effort = e
		}
		model = strings.TrimSpace(model[:i])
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

		rc, err := g.cfg.Upstream.ChatForward(cr.Session, model, req.Messages, req.Tools, effort, req.Stream)
		if err != nil {
			lastErr = err
			if IsAuthInvalid(err) {
				g.cfg.Pool.Disable(acct.UID, "auth invalid (re-import from Loomy desktop)")
			} else {
				g.cfg.Pool.NoteError(acct.UID, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
			}
			continue
		}
		g.cfg.Pool.NoteSuccess(acct.UID)
		if req.Stream {
			// 原生 OpenAI SSE：首帧前探活（4xx/流内 error 事件 → 换号），200 后直拷。
			verdict, pre, rest, _, herr := prefetchOpenAISSE(rc)
			if verdict != sseAnswered {
				rc.Close()
				if herr != nil {
					lastErr = herr
					g.cfg.Pool.NoteError(acct.UID, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
					continue
				}
				lastErr = fmt.Errorf("upstream stream ended with no content")
				g.cfg.Pool.NoteError(acct.UID, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
				continue
			}
			writeSSEHeaders(w)
			fl, _ := w.(http.Flusher)
			flush := func() {
				if fl != nil {
					fl.Flush()
				}
			}
			w.Write(pre)
			flush()
			_, _ = io.Copy(w, rest)
			flush()
			rc.Close()
			return
		}
		raw, aerr := io.ReadAll(io.LimitReader(rc, 16<<20))
		rc.Close()
		if aerr != nil {
			lastErr = aerr
			g.cfg.Pool.NoteError(acct.UID, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
			continue
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	msg := "all loomy accounts unavailable (cooling/disabled)"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
}

// ---------------------------------------------------------------------------
// 原生 OpenAI SSE 首帧门（与 cosy.PrefetchNestedSSE 同语义，但帧格式是 OpenAI）
// ---------------------------------------------------------------------------

const (
	sseAnswered = iota // 首个内容帧已到（choices/delta）
	sseEnded           // 流结束但无内容
)

// prefetchOpenAISSE 读取到首个含 choices 的 data 帧为止；返回 (verdict, 已读字节, 剩余流, 错误帧, 传输错误)。
func prefetchOpenAISSE(rc io.ReadCloser) (int, []byte, io.Reader, error, error) {
	br := bufio.NewReaderSize(rc, 32<<10)
	var pre []byte
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if len(pre) > 0 {
				return sseAnswered, pre, br, nil, nil
			}
			return sseEnded, nil, nil, nil, nil
		}
		pre = append(pre, line...)
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(t, "data:"))
			if payload == "[DONE]" {
				return sseAnswered, pre, br, nil, nil
			}
			var probe struct {
				Choices []any `json:"choices"`
				Error   *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(payload), &probe) == nil {
				if probe.Error != nil {
					return sseEnded, nil, nil, fmt.Errorf("stream error: %s", probe.Error.Message), nil
				}
				if len(probe.Choices) > 0 {
					return sseAnswered, pre, br, nil, nil
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 面板管理端点
// ---------------------------------------------------------------------------

// AccountSummary 单账号面板视图。
type AccountSummary struct {
	cosy.Status
	Points        float64 `json:"points,omitempty"`
	DailyPoints   float64 `json:"daily_points,omitempty"`
	SessionTail   string  `json:"session_tail,omitempty"`
	UpdatedAt     int64   `json:"updated_at,omitempty"`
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
				if len(cr.Session) > 8 {
					s.SessionTail = "…" + cr.Session[len(cr.Session)-6:]
				}
				cr.mu.Unlock()
			}
		}
		out = append(out, s)
	}
	return out
}

// AccountsHandler GET /panel/api/loomy/accounts
func (g *Gateway) AccountsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"accounts": g.accountSummaries()})
}

// ImportHandler POST /panel/api/loomy/accounts/import —— 导入 auth-session.json
// 形态 JSON（session/userid/phone，可加 nick）。
func (g *Gateway) ImportHandler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req struct {
		JSON string `json:"json"`
	}
	if err := json.Unmarshal(raw, &req); err == nil && strings.TrimSpace(req.JSON) != "" {
		raw = []byte(req.JSON)
	}
	cr, err := ParseCred(raw)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_credential", err.Error())
		return
	}
	if g.cfg.AuthDir != "" {
		if err := cr.Save(g.cfg.AuthDir); err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "save_failed", err.Error())
			return
		}
	}
	g.cfg.Pool.Add(cosy.NewAccount(cr.UID, cr.DisplayName(), cr.fingerprint(), cr))
	log.Printf("[loomy] account imported: uid=%s nick=%s", cr.UID, cr.DisplayName())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": cr.UID})
}

// DeleteHandler DELETE /panel/api/loomy/accounts/{uid}
func (g *Gateway) DeleteHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if uid == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "missing uid")
		return
	}
	if g.cfg.AuthDir != "" {
		_ = os.Remove(filepath.Join(g.cfg.AuthDir, "loomy-"+uid+".json"))
	}
	g.cfg.Pool.Remove(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// PatchHandler PATCH /panel/api/loomy/accounts/{uid}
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

// RefreshHandler POST /panel/api/loomy/accounts/{uid}/refresh —— 探活 + 积分回写。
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
	pts, err := g.cfg.Upstream.FetchPoints(cr.Session)
	if err != nil {
		if IsAuthInvalid(err) {
			g.cfg.Pool.Disable(uid, "auth invalid (re-import from Loomy desktop)")
			writeOpenAIError(w, http.StatusConflict, "auth_invalid", err.Error())
		} else {
			writeOpenAIError(w, http.StatusBadGateway, "points_failed", err.Error())
		}
		return
	}
	g.applyPoints(uid, pts)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
}

// applyPoints 积分快照落到池（可用余额 > 0 时解除冷却）。
func (g *Gateway) applyPoints(uid string, pts *PointsResult) {
	if pts == nil {
		return
	}
	avail := int64(pts.AvailableBalance)
	if avail <= 0 {
		avail = int64(pts.Balance)
	}
	g.cfg.Pool.SetCredits(uid, avail)
	if avail > 0 {
		g.cfg.Pool.ReenableIfCredits(uid, avail)
	}
}

// CreditsHandler POST /panel/api/loomy/accounts/{uid}/credits —— 查询积分余额。
func (g *Gateway) CreditsHandler(w http.ResponseWriter, r *http.Request) {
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
	pts, err := g.cfg.Upstream.FetchPoints(cr.Session)
	if err != nil {
		if IsAuthInvalid(err) {
			g.cfg.Pool.Disable(uid, "auth invalid (re-import from Loomy desktop)")
			writeOpenAIError(w, http.StatusConflict, "auth_invalid", err.Error())
		} else {
			writeOpenAIError(w, http.StatusBadGateway, "points_failed", err.Error())
		}
		return
	}
	g.applyPoints(uid, pts)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "known": true, "credit": int64(pts.AvailableBalance),
		"exceeded": pts.AvailableBalance <= 0,
		"buckets": []map[string]any{
			{"name": "累计积分", "remain": pts.Balance},
			{"name": "今日积分", "remain": pts.DailyBalance},
			{"name": "可用合计", "remain": pts.AvailableBalance},
		},
	})
}

// RefreshBalances 全部账号回查积分（scheduler 余额刷新钩子口径，串行 + Light 错峰）。
func (g *Gateway) RefreshBalances() []string {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "余额刷新"})
	if !ok {
		log.Printf("[loomy] balance: 本次触发跳过（闸门互斥），%s", note)
		return nil
	}
	defer g.checkin.Release()
	var out []string
	first := true
	for _, st := range g.cfg.Pool.List() {
		if !first {
			time.Sleep(stagger.Light())
		}
		first = false
		acct := g.cfg.Pool.Get(st.UID)
		if acct == nil {
			continue
		}
		cr, ok := acct.Data.(*Cred)
		if !ok || cr == nil {
			continue
		}
		pts, err := g.cfg.Upstream.FetchPoints(cr.Session)
		if err != nil {
			out = append(out, st.UID+": 失败（"+err.Error()+"）")
			if IsAuthInvalid(err) {
				g.cfg.Pool.Disable(st.UID, "auth invalid (re-import from Loomy desktop)")
			}
			continue
		}
		g.applyPoints(st.UID, pts)
		out = append(out, fmt.Sprintf("%s: 可用 %g（累计 %g / 今日 %g）",
			st.UID, pts.AvailableBalance, pts.Balance, pts.DailyBalance))
	}
	return out
}

// ModelsRefreshHandler POST /panel/api/loomy/models/refresh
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

// JSONHandler GET /panel/api/loomy/accounts/{uid}/json —— 原始凭证 JSON。
func (g *Gateway) JSONHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if g.cfg.AuthDir != "" {
		raw, err := os.ReadFile(filepath.Join(g.cfg.AuthDir, "loomy-"+uid+".json"))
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
// HTTP 小工具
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
