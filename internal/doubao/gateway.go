// gateway.go 豆包渠道门面：ChatCompletions（server 分发入口）+ 面板管理端点。
package doubao

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
)

// Config 网关配置。
type Config struct {
	Pool         *Pool
	Upstream     *Upstream
	AuthDir      string // doubao-<uid>.json 凭证目录
	StateFile    string // 运行态文件（空 = 纯内存）
	MaxRotate    int    // 单请求最多换号次数；0 = 3
	ErrThreshold int    // 连败熔断阈值；0 = 3
	ErrCooldown  time.Duration
	// UserAgent 出站 UA 覆盖（config doubao.user_agent）；空 = 伪造 Chrome 131
	// 浏览器 UA（豆包 Web 端指纹）。
	UserAgent string
}

// Gateway 豆包渠道门面。
type Gateway struct {
	cfg      Config
	pool     *Pool
	upstream *Upstream
	authDir  string

	mu            sync.Mutex
	modelsFetched time.Time
	modelsErr     string
}

// New 构建网关。
func New(cfg Config) *Gateway {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.ErrThreshold <= 0 {
		cfg.ErrThreshold = 3
	}
	if cfg.ErrCooldown <= 0 {
		cfg.ErrCooldown = 5 * time.Minute
	}
	if cfg.Upstream == nil {
		cfg.Upstream = NewUpstream()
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

// ReloadAccounts 扫描 AuthDir 对齐池。
func (g *Gateway) ReloadAccounts() {
	if g.authDir == "" {
		return
	}
	creds, err := LoadDir(g.authDir)
	if err != nil {
		return
	}
	g.pool.SyncToDir(creds)
}

// PoolRef 暴露账号池（面板端点用）。
func (g *Gateway) PoolRef() *Pool { return g.pool }

// Servable 至少一个健康账号。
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

// ModelEntries /v1/models 条目（id 带 "doubao:" 前缀）。
func (g *Gateway) ModelEntries() []map[string]any {
	if !g.Servable() {
		return nil
	}
	return []map[string]any{{
		"id":       "doubao:doubao",
		"name":     "doubao:doubao",
		"owner":    "doubao",
		"object":   "model",
		"created":  0,
		"owned_by": "doubao-work",
	}}
}

// chatError 对话链路业务错误（冷却分类依据）。
type chatError struct {
	Code  int
	Msg   string
	Auth  bool // sessionid 失效 → 禁用账号
	Quota bool // 额度耗尽 → 长冷却
}

func (e *chatError) Error() string { return e.Msg }

// ChatCompletions 处理一次对话（server 分发入口；签名对齐 cosyChannelChat）。
func (g *Gateway) ChatCompletions(w http.ResponseWriter, r *http.Request, bareModel string,
	onAccount func(uid, nick string), onOutcome reqlog.OutcomeReporter) {

	raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	stream := bodyWantsStream(raw)
	prompt, err := buildPromptBytes(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	var lastErr error
	tried := map[string]bool{}
	for attempt := 0; attempt < g.cfg.MaxRotate; attempt++ {
		uid, cred := g.pool.Pick(tried)
		if cred == nil {
			break
		}
		tried[uid] = true
		if onAccount != nil {
			if cr := g.pool.Get(uid); cr != nil {
				onAccount(uid, cr.Nickname)
			}
		}
		wrote, streamErr := g.runOnce(w, r, cred, uid, prompt, stream, onOutcome)
		if wrote {
			// 已写出响应（含「头已发但流内报错」）：无法再换号，只做账号记账。
			if streamErr == nil {
				g.pool.NoteSuccess(uid)
			} else {
				log.Printf("[doubao] chat %s (stream): %v", uid, streamErr)
				g.noteFailure(uid, streamErr)
			}
			return
		}
		lastErr = streamErr
		if streamErr != nil {
			log.Printf("[doubao] chat %s: %v", uid, streamErr)
			g.noteFailure(uid, streamErr)
			continue // 请求级可恢复错误：换号重试
		}
	}
	// 全部尝试失败。
	if lastErr == nil {
		lastErr = fmt.Errorf("豆包渠道无可用账号")
	}
	if !stream {
		writeErr(w, http.StatusBadGateway, "doubao_upstream", lastErr.Error())
		return
	}
	// 流式：尚未写过任何字节时可安全写错误头。
	writeSSEError(w, lastErr.Error())
}

// noteFailure 按错误性质记账：sessionid 失效 → 禁用；额度耗尽 → 长冷却；
// 其余 → 连败计数（达阈值自动冷却）。
func (g *Gateway) noteFailure(uid string, err error) {
	var ce *chatError
	if asChatError(err, &ce) {
		switch {
		case ce.Auth:
			g.pool.Disable(uid, ce.Msg)
			return
		case ce.Quota:
			g.pool.Cooldown(uid, time.Hour, ce.Msg)
			return
		}
	}
	g.pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
}

// runOnce 在一个账号上执行一次对话。返回 (是否已写出响应, 错误)。
func (g *Gateway) runOnce(w http.ResponseWriter, r *http.Request, cred *Cred, uid, prompt string,
	stream bool, onOutcome reqlog.OutcomeReporter) (bool, error) {

	rc, err := g.upstream.ChatStream(cred, prompt)
	if err != nil {
		if strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "403") {
			return false, &chatError{Msg: err.Error(), Auth: true}
		}
		return false, err
	}

	if !stream {
		var sb strings.Builder
		var convID string
		perr := ParseSSE(rc, func(f sseFrame) error {
			if f.Err != "" {
				return &chatError{Msg: "豆包业务错误: " + f.Err}
			}
			if convID == "" {
				convID = f.ConversationID
			}
			sb.WriteString(f.Delta)
			return nil
		})
		if perr != nil {
			return false, perr
		}
		if sb.Len() == 0 {
			return false, fmt.Errorf("豆包返回空响应")
		}
		go g.upstream.DeleteThread(cred, convID)
		resp := map[string]any{
			"id":      convID,
			"model":   "doubao",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": sb.String()},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
		return true, nil
	}

	// 流式：首帧到达前不写响应头——这样首帧就是上游错误时还能换号重试。
	flusher, ok := w.(http.Flusher)
	if !ok {
		return false, fmt.Errorf("响应不支持流式")
	}
	var (
		convID  string
		started bool // 响应头已写（此后不可换号）
	)
	start := func() {
		if started {
			return
		}
		started = true
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		writeChunk(w, convID, "", "assistant") // 首帧带 role
		flusher.Flush()
	}
	perr := ParseSSE(rc, func(f sseFrame) error {
		if f.Err != "" {
			return &chatError{Msg: "豆包业务错误: " + f.Err}
		}
		if convID == "" {
			convID = f.ConversationID
		}
		if f.Delta == "" {
			return nil // 纯元数据帧：先攒着，等真正有文本再开流
		}
		start()
		writeChunk(w, convID, f.Delta, "")
		flusher.Flush()
		return nil
	})
	if perr != nil {
		if !started {
			return false, perr // 头未写：交给上层换号
		}
		writeErrFrame(w, perr.Error())
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		if onOutcome != nil {
			onOutcome(uid, cred.Nickname, reqlog.OutcomeStreamError, http.StatusBadGateway)
		}
		go g.upstream.DeleteThread(cred, convID)
		return true, perr
	}
	if !started {
		// 上游正常结束但一帧文本都没有：当作空响应，仍可换号。
		return false, fmt.Errorf("豆包返回空响应")
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
	go g.upstream.DeleteThread(cred, convID)
	return true, nil
}

func writeChunk(w io.Writer, id, delta, role string) {
	chunk := map[string]any{
		"id":      id,
		"model":   "doubao",
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         roleOrContent(role, delta),
			"finish_reason": nil,
		}},
	}
	raw, _ := json.Marshal(chunk)
	fmt.Fprintf(w, "data: %s\n\n", raw)
}

func roleOrContent(role, delta string) map[string]any {
	if role != "" {
		return map[string]any{"role": role, "content": ""}
	}
	return map[string]any{"content": delta}
}

func writeErrFrame(w io.Writer, msg string) {
	chunk := map[string]any{
		"error": map[string]any{"message": msg, "type": "api_error"},
	}
	raw, _ := json.Marshal(chunk)
	fmt.Fprintf(w, "data: %s\n\n", raw)
}

func writeSSEError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.WriteHeader(http.StatusBadGateway)
	writeErrFrame(w, msg)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func writeErr(w http.ResponseWriter, code int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": kind},
	})
}

// ---------------------------------------------------------------------------
// 面板管理端点
// ---------------------------------------------------------------------------

// AccountsHandler GET /panel/api/doubao/accounts
func (g *Gateway) AccountsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"accounts": g.pool.List()})
}

// ImportRequest 面板导入请求体。
type ImportRequest struct {
	JSON string `json:"json"` // sessionid 或 {"session_id":"...","nickname":"..."}
}

// ImportHandler POST /panel/api/doubao/accounts/import
func (g *Gateway) ImportHandler(w http.ResponseWriter, r *http.Request) {
	var req ImportRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	raw := strings.TrimSpace(req.JSON)
	// 三种粘贴形态都收：裸 sessionid、完整 Cookie 头（取 sessionid 段）、
	// JSON（{"session_id","nickname"} 或 {"auth":{...}}）。
	cr := &Cred{}
	if strings.HasPrefix(raw, "{") {
		var err error
		cr, err = ParseCred([]byte(raw))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_credential", err.Error())
			return
		}
	} else {
		cr.SessionID = extractSessionID(raw)
	}
	if cr.SessionID == "" {
		writeErr(w, http.StatusBadRequest, "invalid_credential", "session_id 为空")
		return
	}
	// 落盘前先探测：明确失效（无 user_id）的 sessionid 直接拒绝，避免池里堆死号；
	// 网络/上游故障不拦导入（离线可用性优先）。
	if ok, perr := g.upstream.CheckToken(cr); perr == nil && !ok {
		writeErr(w, http.StatusBadRequest, "invalid_credential", "sessionid 已失效（上游无 user_id），请重新从浏览器复制")
		return
	}
	if g.authDir != "" {
		if err := cr.SaveAtomic(g.authDir); err != nil {
			writeErr(w, http.StatusInternalServerError, "save_failed", err.Error())
			return
		}
	}
	g.pool.Upsert(cr)
	log.Printf("[doubao] account added: uid=%s nick=%s", cr.SafeUID(), cr.Nickname)
	writeJSON(w, map[string]any{"ok": true, "uid": cr.SafeUID()})
}

// DeleteHandler DELETE /panel/api/doubao/accounts/{uid}
func (g *Gateway) DeleteHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	// 同步删除凭证文件（Pick 已跳过失效凭证，但留着文件会在重启后被 SyncToDir 拉回来）。
	if cr := g.pool.Get(uid); cr != nil && cr.FilePath != "" {
		_ = osRemove(cr.FilePath)
	}
	g.pool.Remove(uid)
	writeJSON(w, map[string]any{"ok": true})
}

// PatchRequest 账号操作。
type PatchRequest struct {
	Action string `json:"action"` // enable | disable | clear_cooldown
}

// PatchHandler PATCH /panel/api/doubao/accounts/{uid}
func (g *Gateway) PatchHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	var req PatchRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", "parse body: "+err.Error())
		return
	}
	switch req.Action {
	case "enable":
		g.pool.Enable(uid)
	case "disable":
		g.pool.Disable(uid, "panel disabled")
	case "clear_cooldown":
		g.pool.ClearCooldown(uid)
	default:
		writeErr(w, http.StatusBadRequest, "invalid_action", "unknown action "+req.Action)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// RefreshHandler POST /panel/api/doubao/accounts/{uid}/refresh —— 探测 sessionid
// 有效性（≥10min/次，面板按钮手动触发）。
func (g *Gateway) RefreshHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	cr := g.pool.Get(uid)
	if cr == nil {
		writeErr(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	ok, err := g.upstream.CheckToken(cr)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "check_failed", err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": ok})
}

// StatusHandler GET /panel/api/doubao/status
func (g *Gateway) StatusHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"enabled":      true,
		"has_accounts": g.HasAccounts(),
		"servable":     g.Servable(),
	})
}

// ModelsRefreshHandler POST /panel/api/doubao/models/refresh（豆包模型目录静态，仅回 200）。
func (g *Gateway) ModelsRefreshHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"ok": true, "count": 1})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// osRemove 测试注入点（避免 os 直依赖难以测试）。
var osRemove = os.Remove
