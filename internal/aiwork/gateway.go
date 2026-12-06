// gateway.go AiWork 渠道网关：账号池（本包 Pool 自带运行态）+ OpenAI 兼容对话
// 转发（原生 SSE 直拷，无协议转换）+ 面板管理端点。
//
// 与 loomy 的差异：
//   - 账号池用本包 Pool（带 credits / 签到标记，面板展示额度）；
//   - 凭证只有 sk 时也能对话（控制面 access/refresh token 可缺省，仅额度/签到需要）。
package aiwork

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
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
)

// Config 网关配置。
type Config struct {
	Pool      *Pool
	Upstream  *Client
	AuthDir   string // aiwork-<uid>.json 凭证目录
	StateFile string // 运行态文件（空 = 纯内存）
	MaxRotate int
	// SoftCooldown 429 限流软冷却。
	SoftCooldown time.Duration
	// ErrThreshold 连续错误熔断阈值。
	ErrThreshold int
	// ErrCooldown 错误熔断冷却。
	ErrCooldown time.Duration
	// DefaultModel model 缺省/"auto" 时的默认模型。
	DefaultModel string
	// UserAgent 出站 UA 覆盖；空 = 不设。
	UserAgent string
}

// Gateway AiWork 渠道门面。
type Gateway struct {
	cfg      Config
	pool     *Pool
	upstream *Client
	authDir  string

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
		cfg.DefaultModel = "automodel"
	}
	if cfg.Upstream == nil {
		cfg.Upstream = NewClient()
	}
	if cfg.UserAgent != "" {
		cfg.Upstream.UserAgent = cfg.UserAgent
	}
	if cfg.Pool == nil {
		cfg.Pool = NewPool(cfg.StateFile)
	}
	g := &Gateway{cfg: cfg, pool: cfg.Pool, upstream: cfg.Upstream, authDir: cfg.AuthDir}
	g.ReloadAccounts()
	return g
}

// Pool 暴露账号池。
func (g *Gateway) Pool() *Pool { return g.pool }

// ReloadAccounts 扫描 AuthDir 并与池对齐（状态保留在 state.json）。
func (g *Gateway) ReloadAccounts() {
	if g.authDir == "" || g.pool == nil {
		return
	}
	creds, err := LoadDir(g.authDir)
	if err != nil {
		return
	}
	g.pool.SyncToDir(creds)
}

// Servable 渠道是否可服务。
func (g *Gateway) Servable() bool {
	for _, st := range g.pool.List() {
		if !st.Disabled && !st.Cooling {
			return true
		}
	}
	return false
}

// HasAccounts 池内是否有账号。
func (g *Gateway) HasAccounts() bool { return len(g.pool.List()) > 0 }

// ---------------------------------------------------------------------------
// 模型目录
// ---------------------------------------------------------------------------

// ModelEntries /v1/models 条目（id 带 "aiwork:" 前缀）。
func (g *Gateway) ModelEntries() []map[string]any {
	infos := g.fetchDynamic()
	out := make([]map[string]any, 0, len(infos))
	for _, m := range infos {
		out = append(out, map[string]any{
			"id":           "aiwork:" + m.ID,
			"object":       "model",
			"created":      1753600000,
			"owned_by":     "aiwork",
			"upstream_key": m.ID,
		})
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

	tried := map[string]bool{}
	for i := 0; i < g.cfg.MaxRotate; i++ {
		_, cr := g.pool.Pick(tried)
		if cr == nil {
			break
		}
		tried[cr.SafeUID()] = true
		models, err := g.upstream.FetchModels(cr)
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

// resolveModel 客户端模型名 → 上游 key（未知模型原样透传，让上游报真实错误）。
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

// ChatCompletions 处理一次 AiWork 渠道对话（已由主路由剥 "aiwork:" 前缀）。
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
		uid, cr := g.pool.Pick(tried)
		if cr == nil {
			break
		}
		tried[uid] = true
		if onAccount != nil {
			onAccount(uid, cr.Nickname)
		}

		rc, err := g.upstream.ChatForward(cr, model, req.Messages, req.Tools, effort, req.Stream)
		if err != nil {
			lastErr = err
			if IsAuthInvalid(err) {
				g.pool.Disable(uid, "auth invalid (re-import sk from AiWork)")
			} else {
				g.pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
			}
			continue
		}
		g.pool.NoteSuccess(uid)
		if req.Stream {
			// 原生 OpenAI SSE：首帧前探活（4xx/流内 error 事件 → 换号），200 后直拷。
			verdict, pre, rest, _, herr := prefetchOpenAISSE(rc)
			if verdict != sseAnswered {
				rc.Close()
				if herr != nil {
					lastErr = herr
					g.pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
					continue
				}
				lastErr = fmt.Errorf("upstream stream ended with no content")
				g.pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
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
			g.pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
			continue
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	msg := "all aiwork accounts unavailable (cooling/disabled)"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account", msg)
}

// ---------------------------------------------------------------------------
// 原生 OpenAI SSE 首帧门（与 loomy 同语义）
// ---------------------------------------------------------------------------

const (
	sseAnswered = iota // 首个内容帧已到（choices/delta）
	sseEnded           // 流结束但无内容
)

// prefetchOpenAISSE 读取到首个含 choices 的 data 帧为止。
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
// 控制面辅助：access token 自动续期
// ---------------------------------------------------------------------------

// ensureAccess 返回可用 access token；过期且有 refresh token 时自动刷新并落盘
//（RT 轮换必须持久化，否则下次刷新失败）。
func (g *Gateway) ensureAccess(cr *Cred) (string, error) {
	if cr == nil {
		return "", &ErrAuthInvalid{Msg: "no credential"}
	}
	if cr.AccessToken != "" && (cr.ExpiresAt == 0 || time.Now().Unix() < cr.ExpiresAt-60) {
		return cr.AccessToken, nil
	}
	if cr.RefreshToken == "" {
		if cr.AccessToken != "" {
			return cr.AccessToken, nil // 无过期信息/无法续期：直接用现有 token 试
		}
		return "", &ErrAuthInvalid{Msg: "no access/refresh token (import .env or sk only)"}
	}
	res, err := g.upstream.RefreshToken(cr.RefreshToken)
	if err != nil {
		return "", err
	}
	cr.AccessToken = res.AccessToken
	if res.RefreshToken != "" {
		cr.RefreshToken = res.RefreshToken
	}
	if res.ExpiresIn > 0 {
		cr.ExpiresAt = time.Now().Unix() + res.ExpiresIn
	}
	if g.authDir != "" {
		_ = cr.SaveAtomic(g.authDir)
	}
	return cr.AccessToken, nil
}

// fetchUsage 查额度（自动续期 access token）。
func (g *Gateway) fetchUsage(cr *Cred) (*Usage, error) {
	tok, err := g.ensureAccess(cr)
	if err != nil {
		return nil, err
	}
	return g.upstream.FetchUsage(tok)
}

// applyUsage 额度快照落到池（剩余 > 0 时解除冷却）。
func (g *Gateway) applyUsage(uid string, u *Usage) {
	if u == nil {
		return
	}
	remaining := int64(u.RemainingCredits)
	g.pool.SetCredits(uid, remaining)
	if remaining > 0 {
		g.pool.ClearCooldown(uid)
	}
}

// ---------------------------------------------------------------------------
// 面板管理端点
// ---------------------------------------------------------------------------

// AccountsHandler GET /panel/api/aiwork/accounts
func (g *Gateway) AccountsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"accounts": g.pool.List()})
}

// ImportHandler POST /panel/api/aiwork/accounts/import —— 接受 .env 文本或 JSON。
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
	if g.authDir != "" {
		if err := cr.SaveAtomic(g.authDir); err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "save_failed", err.Error())
			return
		}
	}
	g.pool.Upsert(cr)
	log.Printf("[aiwork] account imported: uid=%s nick=%s", cr.SafeUID(), cr.DisplayName())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": cr.SafeUID()})
}

// DeleteHandler DELETE /panel/api/aiwork/accounts/{uid}
func (g *Gateway) DeleteHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if uid == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "missing uid")
		return
	}
	if cr := g.pool.Get(uid); cr != nil && cr.FilePath != "" {
		_ = os.Remove(cr.FilePath)
	} else if g.authDir != "" {
		_ = os.Remove(filepath.Join(g.authDir, "aiwork-"+uid+".json"))
	}
	g.pool.Remove(uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// PatchHandler PATCH /panel/api/aiwork/accounts/{uid}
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
		g.pool.Enable(uid)
	case "disable":
		g.pool.Disable(uid, "manual disable")
	case "clear_cooldown":
		g.pool.ClearCooldown(uid)
	default:
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "unknown action "+req.Action)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// RefreshHandler POST /panel/api/aiwork/accounts/{uid}/refresh —— 探活 + 额度回写。
func (g *Gateway) RefreshHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	cr := g.pool.Get(uid)
	if cr == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	if _, err := g.upstream.FetchModels(cr); err != nil {
		if IsAuthInvalid(err) {
			g.pool.Disable(uid, "auth invalid (re-import sk from AiWork)")
			writeOpenAIError(w, http.StatusConflict, "auth_invalid", err.Error())
		} else {
			writeOpenAIError(w, http.StatusBadGateway, "check_failed", err.Error())
		}
		return
	}
	// sk 有效；有控制面凭证则顺带刷额度（失败不影响探活结论）。
	if u, err := g.fetchUsage(cr); err == nil {
		g.applyUsage(uid, u)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": uid})
}

// CreditsHandler POST /panel/api/aiwork/accounts/{uid}/credits —— 查额度。
func (g *Gateway) CreditsHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	cr := g.pool.Get(uid)
	if cr == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	u, err := g.fetchUsage(cr)
	if err != nil {
		if IsAuthInvalid(err) {
			writeOpenAIError(w, http.StatusConflict, "auth_invalid", err.Error())
		} else {
			writeOpenAIError(w, http.StatusBadGateway, "credits_failed", err.Error())
		}
		return
	}
	g.applyUsage(uid, u)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"known":    true,
		"credit":   int64(u.RemainingCredits),
		"exceeded": u.RemainingCredits <= 0,
		"buckets": []map[string]any{
			{"name": "总额度", "remain": u.TotalCredits},
			{"name": "已用", "remain": u.UsedCredits},
			{"name": "剩余", "remain": u.RemainingCredits},
			{"name": "今日消耗", "remain": u.TodayCredits},
		},
	})
}

// JSONHandler GET /panel/api/aiwork/accounts/{uid}/json —— 原始凭证 JSON。
func (g *Gateway) JSONHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	if g.authDir != "" {
		raw, err := os.ReadFile(filepath.Join(g.authDir, "aiwork-"+uid+".json"))
		if err == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}
	if cr := g.pool.Get(uid); cr != nil {
		writeJSON(w, http.StatusOK, cr)
		return
	}
	writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
}

// StatusHandler GET /panel/api/aiwork/status
func (g *Gateway) StatusHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":      true,
		"has_accounts": g.HasAccounts(),
		"servable":     g.Servable(),
	})
}

// ModelsRefreshHandler POST /panel/api/aiwork/models/refresh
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

// ---------------------------------------------------------------------------
// 签到 / 余额刷新（面板 + 调度器共用）
// ---------------------------------------------------------------------------

// CheckinOne 单账号签到；返回面向日志的一行结果。
func (g *Gateway) CheckinOne(uid string) string {
	cr := g.pool.Get(uid)
	if cr == nil {
		return uid + ": 账号不存在"
	}
	tok, err := g.ensureAccess(cr)
	if err != nil {
		if IsAuthInvalid(err) {
			return uid + ": 无控制面凭证（仅 sk 账号不支持签到）"
		}
		return uid + ": 刷新 token 失败（" + err.Error() + "）"
	}
	res, err := g.upstream.Signin(tok)
	if err != nil {
		if IsAuthInvalid(err) {
			return uid + ": 签到失败（凭证失效，需重新导入）"
		}
		return uid + ": 签到失败（" + err.Error() + "）"
	}
	g.pool.NoteCheckinDone(uid)
	if res.AwardedCredits > 0 {
		return fmt.Sprintf("%s: 签到成功，获得 %g 额度", uid, res.AwardedCredits)
	}
	return uid + ": 签到成功"
}

// CheckinHandler POST /panel/api/aiwork/checkin —— 全部账号签到。
func (g *Gateway) CheckinHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lines": g.CheckinLogLines()})
}

// CheckinOneHandler POST /panel/api/aiwork/accounts/{uid}/checkin
func (g *Gateway) CheckinOneHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "line": g.CheckinOne(uid)})
}

// CheckinLogLines 全部账号签到（调度器渠道签到钩子口径，串行 + 错峰）。
func (g *Gateway) CheckinLogLines() []string {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "aiwork 签到", Checkin: true})
	if !ok {
		log.Printf("[aiwork] checkin: 本次触发跳过（闸门互斥），%s", note)
		return nil
	}
	defer g.checkin.Release()
	var out []string
	first := true
	for _, st := range g.pool.List() {
		if !first {
			time.Sleep(stagger.Light())
		}
		first = false
		out = append(out, g.CheckinOne(st.UID))
	}
	return out
}

// RefreshBalances 全部账号回查额度（scheduler 余额刷新钩子口径）。
func (g *Gateway) RefreshBalances() []string {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "余额刷新"})
	if !ok {
		log.Printf("[aiwork] balance: 本次触发跳过（闸门互斥），%s", note)
		return nil
	}
	defer g.checkin.Release()
	var out []string
	first := true
	for _, st := range g.pool.List() {
		if !first {
			time.Sleep(stagger.Light())
		}
		first = false
		cr := g.pool.Get(st.UID)
		if cr == nil {
			continue
		}
		u, err := g.fetchUsage(cr)
		if err != nil {
			out = append(out, st.UID+": 失败（"+err.Error()+"）")
			continue
		}
		g.applyUsage(st.UID, u)
		out = append(out, fmt.Sprintf("%s: 剩余 %g（总额 %g / 已用 %g）",
			st.UID, u.RemainingCredits, u.TotalCredits, u.UsedCredits))
	}
	return out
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
