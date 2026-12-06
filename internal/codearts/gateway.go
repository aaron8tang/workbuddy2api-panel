// gateway.go CodeArts 渠道门面：ChatCompletions（主链路分发入口）+ 模型目录
// 缓存 + 面板管理端点。
package codearts

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/batchgate"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
)

// Config 网关配置。
type Config struct {
	Pool       *Pool
	Upstream   *Upstream
	AuthDir    string // codearts-<uid>.json 凭证目录
	MaxRotate  int    // 单请求最多换号次数；0 = 3
	CallbackPort string // Web 登录回调监听端口；空/"0" 不启动
	ErrThreshold int
	ErrCooldown  time.Duration
	QuotaCooldown time.Duration // 403 额度耗尽冷却
	RateCooldown  time.Duration // 429 限流冷却
	// StateFile 账号运行态文件（冷却/禁用/「今日已签」）；空 = 纯内存模式。
	// 相对路径相对进程工作目录。非空时池重启恢复运行态（凭证仍来自 AuthDir 扫描）。
	StateFile string
	// UserAgent 出站 User-Agent 覆盖（config codearts.user_agent）；
	// 空 = 不设 UA 头（Go 默认）。对话链头组全部参与签名，UA 在签名前注入。
	UserAgent string
}

// Gateway CodeArts 渠道门面。
type Gateway struct {
	cfg     Config
	pool    *Pool
	upstream *Upstream
	authDir string
	reg     *Registry
	rf      struct {
		mu      sync.Mutex
		flights map[string]*flight
	}
	gate *sessionGate

	loginMu sync.Mutex
	logins  map[string]*LoginTransaction

	// checkin 签到批量互斥：面板手动端点与 scheduler 定时钩子可能同时触发
	// CheckinAll，忙时 TryAcquire 失败返回（2026-10-23 事故整改第二阶段）。
	// 2026-10-26 换 batchgate：拒绝日志/面板提示带「正在执行「…」」。
	checkin batchgate.Gate

	mu             sync.Mutex
	catalog        *Catalog
	catalogErr     string
	catalogFetched time.Time

	// kaFail 保活续期失败退避：uid → 下次可重试时间。
	// 死 RT（STS5.1806）每 5 分钟重打一次上游既无意义又加风控风险，退避 1 小时。
	// 只在 KeepaliveAll 临界区内读写（checkin 闸门保证互斥），无需自带锁。
	kaFail map[string]time.Time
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
	if cfg.QuotaCooldown <= 0 {
		cfg.QuotaCooldown = 10 * time.Minute
	}
	if cfg.RateCooldown <= 0 {
		cfg.RateCooldown = 2 * time.Minute
	}
	if cfg.Upstream == nil {
		cfg.Upstream = NewUpstream()
	}
	if cfg.Pool == nil {
		cfg.Pool = NewPool(cfg.StateFile)
	}
	// 渠道级 UA 覆盖下放 Upstream（signedDo/对话头组统一注入点）。
	if cfg.UserAgent != "" {
		cfg.Upstream.UserAgent = cfg.UserAgent
	}
	g := &Gateway{
		cfg: cfg, pool: cfg.Pool, upstream: cfg.Upstream, authDir: cfg.AuthDir,
		reg: NewRegistry(), gate: &sessionGate{limit: 3, used: map[string]int{}},
		logins: map[string]*LoginTransaction{},
		kaFail: map[string]time.Time{},
	}
	g.rf.flights = map[string]*flight{}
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

// Pool 暴露账号池。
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

// ---------------------------------------------------------------------------
// 模型目录（缓存 5 分钟 / 负缓存 30 秒）
// ---------------------------------------------------------------------------

func (g *Gateway) fetchCatalog(force bool) *Catalog {
	g.mu.Lock()
	if !force && g.catalog != nil && time.Since(g.catalogFetched) < 5*time.Minute {
		out := g.catalog
		g.mu.Unlock()
		return out
	}
	neg := g.catalog == nil && g.catalogErr != "" && time.Since(g.catalogFetched) < 30*time.Second
	g.mu.Unlock()
	if neg {
		return nil
	}
	_, cred := g.pool.Pick(nil)
	if cred == nil {
		return nil
	}
	// 临期先续。
	cred, err := g.RefreshSingleFlight(cred.SafeUID(), cred, false)
	if err != nil {
		g.mu.Lock()
		g.catalogErr = err.Error()
		g.catalogFetched = time.Now()
		g.mu.Unlock()
		return nil
	}
	cat := g.upstream.Discover(cred)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.catalogFetched = time.Now()
	if len(cat.Models) == 0 {
		g.catalogErr = strings.Join(cat.Warnings, "; ")
		return nil
	}
	g.catalogErr = ""
	g.catalog = cat
	return cat
}

// ModelEntries /v1/models 与面板模型清单（id 带 "codearts:" 前缀）。
func (g *Gateway) ModelEntries() []map[string]any {
	cat := g.fetchCatalog(false)
	if cat == nil {
		return nil
	}
	out := make([]map[string]any, 0, len(cat.Models))
	for _, m := range cat.Models {
		e := map[string]any{
			"id":       "codearts:" + m.ID,
			"object":   "model",
			"created":  1753600000,
			"owned_by": "codearts",
			"source":   string(m.Source),
		}
		if m.DisplayName != "" {
			e["display_name"] = m.DisplayName
		}
		if m.ContextLength > 0 {
			e["context_length"] = m.ContextLength
		}
		if m.MaxOutputTokens > 0 {
			e["max_output_tokens"] = m.MaxOutputTokens
		}
		if m.SupportsImages {
			e["vision"] = true
		}
		if m.CreditDisplay != "" {
			e["credits"] = m.CreditDisplay
		}
		out = append(out, e)
	}
	return out
}

// benefitSource 当前目录里该模型是否福利源（决定 maas_type 头）。
func (g *Gateway) benefitSource(model string) bool {
	cat := g.fetchCatalog(false)
	if cat == nil {
		return false
	}
	if m, ok := cat.Resolve(model); ok {
		return m.Source == SourceBenefit
	}
	return false
}

// ---------------------------------------------------------------------------
// 对话入口（主链路 "codearts:" 前缀分发到这里）
// ---------------------------------------------------------------------------

// ChatCompletions 处理一次 CodeArts 渠道对话。
func (g *Gateway) ChatCompletions(w http.ResponseWriter, r *http.Request, bareModel string,
	onAccount func(uid, nick string), onOutcome reqlog.OutcomeReporter) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20+1))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	if len(body) > 8<<20 {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8MB limit")
		return
	}
	var peek struct {
		Stream bool   `json:"stream"`
		Model  string `json:"model"`
	}
	_ = json.Unmarshal(body, &peek)
	model := bareModel
	if model == "" || model == "default" {
		model = peek.Model
	}
	if strings.TrimSpace(model) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_model", "model is required")
		return
	}
	// 大小写无关解析到上游真名（客户端习惯写小写）。
	cat := g.fetchCatalog(false)
	if cat != nil {
		if m, ok := cat.Resolve(model); ok {
			model = m.ID
		}
	}
	stream := peek.Stream

	tried := map[string]bool{}
	var lastErr string
	for i := 0; i < g.cfg.MaxRotate; i++ {
		uid, cred := g.pool.Pick(tried)
		if cred == nil {
			break
		}
		tried[uid] = true
		// 临期续期（单飞 + 写回）。
		fresh, rerr := g.RefreshSingleFlight(uid, cred, false)
		if rerr != nil {
			lastErr = rerr.Error()
			g.pool.Disable(uid, "refresh failed: "+rerr.Error())
			continue
		}
		cred = fresh
		if onAccount != nil {
			onAccount(uid, cred.UserName)
		}
		// 本地会话闸 + 上游心跳会话。
		h, gerr := g.gate.acquire(BaseURL, cred.Identity())
		if gerr != nil {
			lastErr = gerr.Error()
			writeOpenAIError(w, http.StatusConflict, "session_concurrency_limit", gerr.Error())
			return
		}
		if berr := g.upstream.Heartbeat(cred, h.id, "busy"); berr != nil {
			// 首次 busy 失败也要注销刚造的 id（上游可能已占槽）。
			_ = g.upstream.Heartbeat(cred, h.id, "idle")
			h.release()
			lastErr = berr.Error()
			g.pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
			continue
		}
		rc, fault, cerr := g.chatWithAccount(body, model, stream, g.benefitSource(model), cred, h.id)
		if cerr != nil {
			_ = g.upstream.Heartbeat(cred, h.id, "idle")
			h.release()
			lastErr = cerr.Error()
			g.pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
			continue
		}
		if fault != nil {
			_ = g.upstream.Heartbeat(cred, h.id, "idle")
			h.release()
			g.applyFault(uid, fault)
			if onOutcome != nil {
				onOutcome(uid, cred.UserName, "stream_error", fault.Status)
			}
			if stream {
				writeSSEHeaders(w)
				writeSSEError(w, fault.Status, fault.Message)
				return
			}
			// 非流式可换号重试。
			lastErr = fault.Message
			continue
		}
		g.pool.NoteSuccess(uid)
		if stream {
			writeSSEHeaders(w)
			flusher, _ := w.(http.Flusher)
			buf := make([]byte, 8<<10)
			for {
				n, rerr := rc.Read(buf)
				if n > 0 {
					_, _ = w.Write(buf[:n])
					if flusher != nil {
						flusher.Flush()
					}
				}
				if rerr != nil {
					break
				}
			}
			rc.Close()
			_ = g.upstream.Heartbeat(cred, h.id, "idle")
			h.release()
			return
		}
		out, fault := Aggregate(rc, model)
		_ = g.upstream.Heartbeat(cred, h.id, "idle")
		h.release()
		if fault != nil {
			g.applyFault(uid, fault)
			if onOutcome != nil {
				onOutcome(uid, cred.UserName, "stream_error", fault.Status)
			}
			lastErr = fault.Message
			continue
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
		return
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account",
		"all codearts accounts unavailable (cooling/disabled)"+ifNotEmpty(": "+lastErr))
}

func ifNotEmpty(s string) string {
	if s == ": " || s == "" {
		return ""
	}
	return s
}

// applyFault 按错误分类冷却账号。
func (g *Gateway) applyFault(uid string, fault *Fault) {
	switch fault.Status {
	case 403:
		g.pool.Cooldown(uid, g.cfg.QuotaCooldown, fault.Message)
	case 429:
		g.pool.Cooldown(uid, g.cfg.RateCooldown, fault.Message)
	default:
		g.pool.NoteError(uid, g.cfg.ErrThreshold, g.cfg.ErrCooldown)
	}
}

// ---------------------------------------------------------------------------
// 面板管理端点
// ---------------------------------------------------------------------------

// StatusHandler GET /panel/api/codearts/status
func (g *Gateway) StatusHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": true, "servable": g.Servable(), "has_accounts": g.HasAccounts(),
	})
}

// AccountsHandler GET /panel/api/codearts/accounts
func (g *Gateway) AccountsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"accounts": g.pool.List()})
}

// ImportRequest 导入请求体。
type ImportRequest struct {
	JSON string `json:"json"`
}

// ImportHandler POST /panel/api/codearts/accounts/import
func (g *Gateway) ImportHandler(w http.ResponseWriter, r *http.Request) {
	var req ImportRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || strings.TrimSpace(req.JSON) == "" {
		raw, rerr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if rerr != nil || len(raw) == 0 {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "missing credential json")
			return
		}
		req.JSON = string(raw)
	}
	cr, err := ParseCred([]byte(req.JSON))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_credential", err.Error())
		return
	}
	g.admitCred(w, cr)
}

// admitCred 落盘 + 入池。
func (g *Gateway) admitCred(w http.ResponseWriter, cr *Credential) {
	if g.authDir != "" {
		if err := cr.SaveAtomic(g.authDir); err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "save_failed", err.Error())
			return
		}
	}
	g.pool.Upsert(cr)
	logf("account added: uid=%s user=%s", cr.SafeUID(), cr.UserName)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "uid": cr.SafeUID(), "name": cr.UserName})
}

// DeleteHandler DELETE /panel/api/codearts/accounts/{uid}
func (g *Gateway) DeleteHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	g.pool.Remove(uid)
	// 凭证文件删除走 os.Remove；池对齐下次 Reload。
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// PatchRequest 账号操作。
type PatchRequest struct {
	Action string `json:"action"` // enable | disable | clear_cooldown
}

// PatchHandler PATCH /panel/api/codearts/accounts/{uid}
func (g *Gateway) PatchHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	var req PatchRequest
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

// RefreshHandler POST /panel/api/codearts/accounts/{uid}/refresh —— 强制续期。
func (g *Gateway) RefreshHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	cred := g.pool.Get(uid)
	if cred == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	fresh, err := g.RefreshSingleFlight(uid, cred, true)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "refresh_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "uid": uid,
		"expires_at": fresh.ExpiresAt,
	})
}

// JSONHandler GET /panel/api/codearts/accounts/{uid}/json
func (g *Gateway) JSONHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	cred := g.pool.Get(uid)
	if cred == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	raw, _ := json.Marshal(cred)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(raw)
}

// BalanceHandler POST /panel/api/codearts/accounts/{uid}/balance —— 余额两本账。
func (g *Gateway) BalanceHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	cred := g.pool.Get(uid)
	if cred == nil {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	fresh, err := g.RefreshSingleFlight(uid, cred, false)
	if err != nil {
		fresh = cred
	}
	stats, statErr := g.upstream.FetchStatistics(fresh)
	benefit, benErr := g.upstream.FetchBenefitBalance(fresh)
	// benefit 档案缺失自动注册一次（幂等），再重查。
	if benErr == nil && benefit == nil {
		if _, cerr := g.upstream.ClaimBenefit(fresh); cerr == nil {
			benefit, benErr = g.upstream.FetchBenefitBalance(fresh)
		}
	}
	out := map[string]any{"ok": statErr == nil || benErr == nil, "uid": uid}
	if stats != nil {
		out["statistics"] = stats
	}
	if statErr != nil {
		out["statistics_error"] = statErr.Error()
	}
	if benefit != nil {
		out["benefit"] = benefit
	} else if benErr == nil {
		out["benefit_absent"] = true
	}
	if benErr != nil {
		out["benefit_error"] = benErr.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

// CheckinResult 单账号每日动作结果。
//
// 两套动作（2026-10-26 补齐）：活动福利领取（真实「每日签到领积分」，桌面端
// 「活动福利」页同源）+ 福利池档案注册（benefit，缺失时幂等补注册）。前者是
// 用户看到的「今日已领/立即领取」，后者是限时免费模型的日池额度。
type CheckinResult struct {
	UID string `json:"uid"`
	OK  bool   `json:"ok"`
	Msg string `json:"msg,omitempty"`
	// Credits 本次活动领取的积分合计（不是账号余额）。
	Credits float64 `json:"credits,omitempty"`
	// Already 全部可领活动都已领取（面板显示「今天已签到」）。
	Already bool `json:"already,omitempty"`
	// Campaigns 逐活动明细（面板/日志排障用）。
	Campaigns []ActivityClaimResult `json:"campaigns,omitempty"`
}

// checkinResultLine 单账号签到结果 → 日志行（uid: 状态（msg））。批量与手动路径
// 共用同一份状态文案。
func checkinResultLine(r CheckinResult) string {
	status := "失败"
	if r.OK {
		status = "OK"
	}
	line := r.UID + ": " + status
	if r.Msg != "" {
		line += "（" + r.Msg + "）"
	}
	return line
}

// CheckinAll 全部账号执行每日福利动作：查福利池 → 缺失则幂等注册 → 重查。
// 面板端点与 scheduler 自动签到共用同一份逻辑。
// 忙时拒绝并落日志（带正在执行的任务名）。每账号完成**立即落一行日志**
//（时间戳 = 真实上游调用时刻）：此前整批攒到最后输出，各行带同一秒时间戳，
// 被误读成「同秒并发签到」（2026-11-14 整改）。
func (g *Gateway) CheckinAll() []CheckinResult {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "批量福利动作", Checkin: true})
	if !ok {
		log.Printf("[codearts] checkin: 本次触发跳过（闸门互斥），%s", note)
		return nil
	}
	defer g.checkin.Release()
	var out []CheckinResult
	first := true
	for _, uid := range g.pool.UIDs() {
		cred := g.pool.Get(uid)
		if cred == nil || !cred.Valid() {
			continue
		}
		// 账号间随机错峰（2026-10-23 事故整改）：同渠道多账号绝不批量同刻打上游。
		if !first {
			time.Sleep(stagger.Heavy())
		}
		first = false
		res := g.checkinOneLocked(uid)
		log.Printf("[codearts] checkin %s", checkinResultLine(res))
		out = append(out, res)
	}
	return out
}

// checkinOneLocked 单账号每日动作本体（批量与单账号共用；批量路径已持
// checkin 闸门，单账号路径由 CheckinOne 自行取闸门后调用）。
//
// 两段（任一失败不影响另一段）：
//  1. 活动福利领取——真实「每日签到领积分」：拉活动列表 → 逐条 claim + confirm。
//     领取量以本次成功入账的积分合计为准。
//  2. 福利池档案注册——benefit 缺失时幂等补一次（老行为，保留）。
func (g *Gateway) checkinOneLocked(uid string) CheckinResult {
	res := CheckinResult{UID: uid}
	cred := g.pool.Get(uid)
	if cred == nil || !cred.Valid() {
		res.Msg = "no credential"
		return res
	}
	fresh, err := g.RefreshSingleFlight(uid, cred, false)
	if err != nil {
		res.Msg = err.Error()
		return res
	}

	// ---- 1. 活动福利（每日签到领积分）----
	activityOK, activityMsg, credits, already, campaigns := g.claimActivities(fresh)
	res.Campaigns = campaigns
	res.Credits = credits
	res.Already = already

	// ---- 2. 福利池档案注册（幂等兜底，失败只记消息不影响签到结论）----
	benefitMsg := ""
	if benefit, benErr := g.upstream.FetchBenefitBalance(fresh); benErr != nil {
		benefitMsg = benErr.Error()
	} else if benefit == nil {
		if _, cerr := g.upstream.ClaimBenefit(fresh); cerr == nil {
			if benefit, benErr = g.upstream.FetchBenefitBalance(fresh); benErr != nil {
				benefitMsg = benErr.Error()
			} else if benefit != nil {
				benefitMsg = "福利池已注册"
			}
		} else {
			benefitMsg = cerr.Error()
		}
	}

	switch {
	case activityOK && res.Credits > 0:
		res.OK = true
		res.Msg = activityMsg
	case activityOK && res.Already:
		res.OK = true
		res.Msg = "今日已领取"
	case activityOK:
		res.OK = true
		res.Msg = activityMsg
	case already:
		res.OK = true
		res.Msg = "今日已领取"
	default:
		// 活动段失败：若福利池段有结果，把它作为可读消息带出去。
		res.Msg = activityMsg
		if res.Msg == "" {
			res.Msg = benefitMsg
		}
	}
	// 「今日已签」标记：活动段整体成功（有入账或全部已领）即算——面板账号行
	// 「已签」按钮数据源（与主池同口径）。
	if res.OK && (res.Credits > 0 || res.Already) {
		g.pool.NoteCheckinDone(uid)
	}
	if benefitMsg != "" && res.Msg != "" && benefitMsg != res.Msg {
		res.Msg += "；" + benefitMsg
	}
	return res
}

// claimActivities 拉活动列表并逐条领取可领项，返回汇总。
//
// 状态机（对齐桌面端）：CONFIRMED/CONSUMED = 已领取跳过；CLAIMED = 只补 confirm
//（已扣未入账，重复 claim 会被上游拒）；ELIGIBLE 且 claimable = claim + confirm；
// 其他/空 = 未获资格。只处理积分活动（benefitUnit 空或 CREDIT）。
func (g *Gateway) claimActivities(cred *Credential) (ok bool, msg string, credits float64, already bool, results []ActivityClaimResult) {
	campaigns, err := g.upstream.FetchActivityCampaigns(cred)
	if err != nil {
		return false, "活动列表获取失败: " + err.Error(), 0, false, nil
	}
	now := time.Now()
	anyClaimable := false
	for _, c := range campaigns {
		// 只处理积分类活动（非积分单位如实物/权益卡跳过）。
		if c.BenefitUnit != "" && c.BenefitUnit != "CREDIT" {
			continue
		}
		r := ActivityClaimResult{CampaignID: c.ID, Title: c.Title, OK: true, Status: c.Status}
		if r.Title == "" {
			r.Title = fmt.Sprintf("活动 %d", c.ID)
		}
		if end, perr := time.Parse(time.RFC3339Nano, c.Extra.EndTime); perr == nil && !now.Before(end) {
			r.Msg = "活动已结束"
			results = append(results, r)
			continue
		}
		if start, perr := time.Parse(time.RFC3339Nano, c.Extra.StartTime); perr == nil && now.Before(start) {
			r.Msg = "活动尚未开始"
			results = append(results, r)
			continue
		}
		switch c.Status {
		case "CONFIRMED", "CONSUMED":
			r.Msg = "已领取"
			results = append(results, r)
			continue
		case "CLAIMED":
			// 已领取但未确认：补确认即可，绝不重复 claim。
		case "ELIGIBLE":
			if !c.Claimable {
				anyClaimable = true
				r.OK, r.Msg = false, "暂不可领取"
				results = append(results, r)
				continue
			}
			anyClaimable = true
			key := fmt.Sprintf("claim_%d_%d", c.ID, now.UnixMilli())
			if cerr := g.upstream.ClaimActivity(cred, c.ID, key); cerr != nil {
				r.OK, r.Msg = false, "领取失败: "+cerr.Error()
				results = append(results, r)
				continue
			}
			r.Status = "CLAIMED"
			r.Credits = c.PendingTotalAmount
			if r.Credits <= 0 {
				r.Credits = c.BenefitAmount
			}
		default:
			r.OK, r.Msg = false, "未获得活动资格"
			results = append(results, r)
			continue
		}
		// claim 成功或已是 CLAIMED：确认到账。
		if cerr := g.upstream.ConfirmActivity(cred, c.ID); cerr != nil {
			r.OK, r.Msg = false, "已领取，确认失败: "+cerr.Error()
			results = append(results, r)
			continue
		}
		r.Status = "CONFIRMED"
		if r.Credits > 0 {
			r.Msg = fmt.Sprintf("领取成功（%g 积分）", r.Credits)
			credits += r.Credits
		} else {
			r.Msg = "确认到账"
		}
		results = append(results, r)
	}
	// 汇总文案。
	parts := make([]string, 0, len(results))
	for _, r := range results {
		if r.Msg != "" {
			parts = append(parts, r.Title+": "+r.Msg)
		}
	}
	msg = strings.Join(parts, "；")
	if len(results) == 0 {
		msg = "无可参与的活动"
	} else if !anyClaimable && credits == 0 {
		// 没有 ELIGIBLE 项 → 今天已经领过了。
		already = true
	}
	return true, msg, credits, already, results
}

// CheckinOne 单账号立即执行每日福利动作（面板每账号「签到」按钮）。与批量共享
// checkin 闸门：批量执行中返回 Busy（面板提示稍后重试）。
// 第二个返回值 false = 池内无该 uid。
func (g *Gateway) CheckinOne(uid string) (CheckinResult, bool) {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "单账号福利动作", Checkin: false})
	if !ok {
		log.Printf("[codearts] checkin %s: 单账号跳过（闸门互斥），%s", uid, note)
		return CheckinResult{UID: uid, Msg: "渠道批量任务执行中（" + g.checkin.OwnerName() + "），请稍后再试"}, true
	}
	defer g.checkin.Release()
	res := g.checkinOneLocked(uid)
	return res, true
}

// CheckinLogLines 全部账号执行每日福利动作并返回单行摘要。逐账号明细已由
// CheckinAll 实时落日志（时间戳 = 真实调用时刻），本函数只给 scheduler 钩子一个
// 完成信号，不再逐行重复输出。nil = 渠道忙（已自行落日志）或无账号。
func (g *Gateway) CheckinLogLines() []string {
	results := g.CheckinAll()
	if len(results) == 0 {
		return nil
	}
	var okN, failN int
	for _, r := range results {
		if r.OK {
			okN++
		} else {
			failN++
		}
	}
	return []string{fmt.Sprintf("完成 %d 账号：OK %d / 失败 %d", len(results), okN, failN)}
}

// ---------------------------------------------------------------------------
// 凭证保活（独立高频巡检）
// ---------------------------------------------------------------------------

const (
	// keepaliveEvery 保活巡检间隔。要小于「上游可能签发的 RT 最短寿命」——实测
	// 最坏 13 分钟（aaron8tang），5 分钟一轮 + 触发抖动（0~5min）仍能在它死前
	// 抢到一次续期。健康账号 RT 有 7~14 天，STS 24h，一天也就续一次。
	keepaliveEvery = 5 * time.Minute
	// refreshTokenLead refresh token 剩余寿命低于此值就提前轮换。
	// 上游偶尔会签发寿命极短的 refresh token（实测 13 分钟），只靠「每日签到
	// 顺带续期」必然漏掉——RT 在两次签到之间就死了，之后每次续期都撞
	// STS5.1806 refresh code has expired（aaron8tang 实案）。
	refreshTokenLead = 20 * time.Minute
	// keepaliveFailBackoff 续期失败后的退避。死 RT（STS5.1806）无法自愈，
	// 每轮重打只会白白增加上游风控面；临时故障（网络/5xx）则要快重试，否则
	// 短寿命 RT 账号会在退避窗口里彻底过期。
	keepaliveFailBackoff = time.Hour
	keepaliveRetryAfter  = 10 * time.Minute
)

// kaBackoffFor 按错误类型选退避时长：RT 已死 → 长退避；其余 → 快重试。
func kaBackoffFor(err error) time.Duration {
	if err == nil {
		return keepaliveRetryAfter
	}
	msg := err.Error()
	if strings.Contains(msg, "STS5.1806") || strings.Contains(msg, "refresh code has expired") {
		return keepaliveFailBackoff
	}
	return keepaliveRetryAfter
}

// KeepaliveAll 巡检全部账号，把临期凭证续掉并返回逐账号摘要行。
//
// 判定条件（满足其一即续）：
//  1. access token 进入 RefreshLead（15 分钟）窗口——正常账号每天一次；
//  2. refresh token 剩余寿命不足 refreshTokenLead（20 分钟）——短寿命 RT 专用。
//
// 与签到共用 checkin 闸门：两个批量动作绝不同时打上游。
func (g *Gateway) KeepaliveAll() []string {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "凭证保活", Checkin: false})
	if !ok {
		log.Printf("[codearts] keepalive: 本次触发跳过（闸门互斥），%s", note)
		return nil
	}
	defer g.checkin.Release()
	now := time.Now()
	var out []string
	first := true
	for _, uid := range g.pool.UIDs() {
		cred := g.pool.Get(uid)
		if cred == nil || !cred.Valid() {
			continue
		}
		stsDue := cred.NeedsRefresh(RefreshLead, now)
		rtDue := cred.RefreshTokenExpiring(refreshTokenLead, now)
		if !stsDue && !rtDue {
			continue
		}
		// 失败退避中：跳过（死 RT 重打上游无收益）。
		if g.kaBackedOff(uid, now) {
			continue
		}
		// 已无法自愈（缺 RT / OAuth 上下文，或 RT 已过期 → 上游 STS5.1806）：
		// 再打上游只会放大风控，按长退避每小时提示一次「需重新登录」即可。
		if need, reason := cred.NeedsRelogin(now); need {
			out = append(out, uid+": "+reason)
			g.kaFailAt(uid, now.Add(keepaliveFailBackoff))
			continue
		}
		// 账号间错峰。这里用秒级档：本动作只有一个 token 请求，且短寿命 RT
		// 场景下必须尽快轮到下一个账号（分钟级错峰会把 RT 熬死）。
		if !first {
			time.Sleep(stagger.Quick())
		}
		first = false
		oldRT := cred.RefreshToken
		// stsDue 走常规判据（force=false）；只有「STS 还新鲜但 RT 快死」才强刷。
		fresh, err := g.RefreshSingleFlight(uid, cred, rtDue && !stsDue)
		if err != nil {
			out = append(out, uid+": 续期失败 "+err.Error())
			g.kaFailAt(uid, now.Add(kaBackoffFor(err)))
			continue
		}
		// RefreshSingleFlight 在「提前续期失败但旧凭据未过期」时返回旧凭据 + nil，
		// 不能当成续期成功（否则短寿命 RT 会一直被记成健康）。
		if fresh.RefreshToken == oldRT {
			out = append(out, uid+": 续期未生效（上游拒绝，旧凭据仍在用）")
			g.kaFailAt(uid, now.Add(keepaliveRetryAfter))
			continue
		}
		g.kaClear(uid)
		if rtExp, ok := fresh.RefreshTokenExpiry(); ok {
			left := time.Until(rtExp)
			out = append(out, fmt.Sprintf("%s: 续期成功（refresh token 剩余 %s）", uid, left.Round(time.Minute)))
			if left < time.Hour {
				log.Printf("[codearts] keepalive %s: 上游只签发了 %s 寿命的 refresh token（短寿命，下一轮继续续期）",
					uid, left.Round(time.Second))
			}
		} else {
			out = append(out, uid+": 续期成功")
		}
	}
	return out
}

// kaBackedOff 该账号是否仍在续期失败退避期内（调用方必须持有 checkin 闸门）。
func (g *Gateway) kaBackedOff(uid string, now time.Time) bool {
	until, ok := g.kaFail[uid]
	return ok && now.Before(until)
}

// kaFailAt 记录续期失败退避截止时间（调用方必须持有 checkin 闸门）。
func (g *Gateway) kaFailAt(uid string, until time.Time) { g.kaFail[uid] = until }

// kaClear 续期成功后清掉退避记录（调用方必须持有 checkin 闸门）。
func (g *Gateway) kaClear(uid string) { delete(g.kaFail, uid) }

// KeepaliveLogLines scheduler 渠道保活钩子入口（每日保活时点顺带巡检一次）。
func (g *Gateway) KeepaliveLogLines() []string { return g.KeepaliveAll() }

// StartKeepalive 独立保活循环：进程生命周期内每 keepaliveEvery 巡检一次。
// 存在意义是覆盖「refresh token 寿命短于签到周期」的场景——每日签到只有
// 一两个时点，撑不住 13 分钟寿命的 RT。
//
// 首轮不等待：启动即巡检一遍（重启后凭证可能已经临期，先补上再进循环）。
func (g *Gateway) StartKeepalive(stop <-chan struct{}) {
	go func() {
		for _, line := range g.KeepaliveAll() {
			log.Printf("[codearts] keepalive %s", line)
		}
		timer := time.NewTimer(keepaliveEvery + stagger.FireJitter())
		defer timer.Stop()
		for {
			select {
			case <-stop:
				return
			case <-timer.C:
				for _, line := range g.KeepaliveAll() {
					log.Printf("[codearts] keepalive %s", line)
				}
				timer.Reset(keepaliveEvery + stagger.FireJitter())
			}
		}
	}()
}

// CheckinOneHandler POST /panel/api/codearts/accounts/{uid}/checkin：单账号每日福利动作。
func (g *Gateway) CheckinOneHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	res, ok := g.CheckinOne(uid)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	if res.Msg != "" && strings.Contains(res.Msg, "渠道批量任务执行中") {
		writeOpenAIError(w, http.StatusConflict, "busy", res.Msg)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// CheckinHandler POST /panel/api/codearts/checkin —— 全部账号每日福利动作。
// 2026-10-25 后台化：账号间分钟级错峰（stagger.Heavy）后同步等待会把浏览器
// fetch 挂死数分钟——后台执行、立即返回，结果逐行落运行日志（前端轮询日志区）。
// 2026-10-26 忙时改 409 回显（与 qoderwork 同口径）。
func (g *Gateway) CheckinHandler(w http.ResponseWriter, r *http.Request) {
	if busy, note := g.checkin.CheckinBusyNote(); busy {
		log.Printf("[codearts] panel: 手动全量签到跳过：批量任务执行中")
		writeOpenAIError(w, http.StatusConflict, "busy", "签到未发起（闸门互斥）："+note)
		return
	}
	go func() {
		lines := g.CheckinLogLines()
		if len(lines) == 0 {
			log.Printf("[codearts] checkin: 无账号或渠道忙")
			return
		}
		for _, line := range lines {
			log.Printf("[codearts] checkin 摘要 %s", line)
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}

// ModelsRefreshHandler POST /panel/api/codearts/models/refresh
func (g *Gateway) ModelsRefreshHandler(w http.ResponseWriter, r *http.Request) {
	cat := g.fetchCatalog(true)
	if cat == nil {
		writeOpenAIError(w, http.StatusBadGateway, "fetch_failed", "catalog unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(cat.Models)})
}

// LoginStartHandler POST /panel/api/codearts/login
func (g *Gateway) LoginStartHandler(w http.ResponseWriter, r *http.Request) {
	port := g.cfg.CallbackPort
	if port == "" || port == "0" {
		writeOpenAIError(w, http.StatusConflict, "callback_disabled",
			"Web 登录回调未启用（codearts.callback_port 未配置）")
		return
	}
	tx, err := StartLogin(port)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "login_start_failed", err.Error())
		return
	}
	g.reg.Add(tx)
	g.loginMu.Lock()
	g.logins[tx.TicketID] = tx
	g.loginMu.Unlock()
	time.AfterFunc(LoginTTL, func() {
		g.reg.Drop(tx.TicketID)
		g.loginMu.Lock()
		delete(g.logins, tx.TicketID)
		g.loginMu.Unlock()
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"verify_url": AuthorizeURL(tx.Ctx, tx.CallbackURL, tx.TicketID),
		"nonce":      tx.TicketID,
		"expires_at": tx.CreatedAt.Add(LoginTTL).Unix(),
	})
}

// LoginResultHandler GET /panel/api/codearts/login/result?nonce=
func (g *Gateway) LoginResultHandler(w http.ResponseWriter, r *http.Request) {
	nonce := r.URL.Query().Get("nonce")
	g.loginMu.Lock()
	tx := g.logins[nonce]
	g.loginMu.Unlock()
	if tx == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"status": "expired"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "pending"})
}

// LoginCancelHandler POST /panel/api/codearts/login/cancel
func (g *Gateway) LoginCancelHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Nonce string `json:"nonce"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req)
	g.reg.Drop(req.Nonce)
	g.loginMu.Lock()
	delete(g.logins, req.Nonce)
	g.loginMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleCallback GET /oauth/callback —— portal 回调（免鉴权，对齐 agent2api）。
// 第一趟带 secret+redirect（307 跳回 portal 给的 redirect，host 白名单校验），
// 第二趟带 code（按 ticket/候选逐个试 verifier 换码）。
func (g *Gateway) HandleCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	code, secret, redirect, ticket := ParseCallback(q)
	logf("callback: has_code=%v has_secret=%v ticket=%s", code != "", secret != "", ifStr(ticket))
	if code != "" {
		g.settleByCode(w, ticket, code)
		return
	}
	if secret != "" {
		if redirect != "" {
			if !trustedRedirect(redirect) {
				writeOpenAIError(w, http.StatusBadRequest, "bad_redirect",
					"回调要求跳转到的地址不是华为云站点，已拒绝")
				return
			}
			http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "secret_received"})
		return
	}
	writeOpenAIError(w, http.StatusBadRequest, "invalid_callback",
		"回调里没有授权码也没有 secret：请把浏览器地址栏里那条回调地址完整粘贴过来")
}

func ifStr(s string) string {
	if s == "" {
		return "—"
	}
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// trustedRedirect 只认华为云自己的站点（解析 host，防 open redirect）。
func trustedRedirect(raw string) bool {
	u, err := parseURLHost(raw)
	if err != nil {
		return false
	}
	return u == "huaweicloud.com" || strings.HasSuffix(u, ".huaweicloud.com")
}

func parseURLHost(raw string) (string, error) {
	rest, ok := strings.CutPrefix(raw, "https://")
	if !ok {
		rest, ok = strings.CutPrefix(raw, "http://")
		if !ok {
			return "", fmt.Errorf("bad scheme")
		}
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	// 去 userinfo。
	if i := strings.LastIndex(rest, "@"); i >= 0 {
		rest = rest[i+1:]
	}
	host := strings.ToLower(rest)
	if h, _, ok := strings.Cut(host, ":"); ok {
		host = h
	}
	if host == "" {
		return "", fmt.Errorf("no host")
	}
	return host, nil
}

// settleByCode 授权码通道：先按 ticket 精确试，再按「最近发起」逐个试。
func (g *Gateway) settleByCode(w http.ResponseWriter, ticket, code string) {
	var ordered []*LoginTransaction
	if ticket != "" {
		if tx := g.reg.Peek(ticket); tx != nil {
			ordered = append(ordered, tx)
		}
	}
	for _, tx := range g.reg.Candidates() {
		if tx.TicketID != ticket {
			ordered = append(ordered, tx)
		}
	}
	if len(ordered) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"status": "error",
			"error": "这一轮登录已作废（超过 10 分钟或已被取消），请回到面板重新发起"})
		return
	}
	var last string
	for _, tx := range ordered {
		cred, err := ExchangeCode(code, tx.CallbackURL, tx.Ctx)
		if err != nil {
			logf("换码候选 %s 未通过: %v", ifStr(tx.TicketID), err)
			last = err.Error()
			continue
		}
		// 成功才取走（授权码与 verifier 都是一次性的）。
		g.reg.Take(tx.TicketID)
		g.loginMu.Lock()
		delete(g.logins, tx.TicketID)
		g.loginMu.Unlock()
		writeHTML(w, "登录成功，账号已加入列表，可以关闭此页面。")
		go func(cr *Credential) {
			if g.authDir != "" {
				_ = cr.SaveAtomic(g.authDir)
			}
			g.pool.Upsert(cr)
			log.Printf("[codearts] account added via web-login: uid=%s user=%s", cr.SafeUID(), cr.UserName)
		}(cred)
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"status": "error",
		"error": "授权码换取凭证失败: " + last})
}

// StartCallbackServer 独立监听回调端口（全网卡，容器端口映射依赖；对齐 trae）。
func (g *Gateway) StartCallbackServer(port string) {
	if port == "" || port == "0" {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/callback", g.HandleCallback)
	srv := &http.Server{Addr: ":" + port, Handler: mux, ReadHeaderTimeout: 15 * time.Second}
	go func() {
		logf("callback listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logf("callback server: %v", err)
		}
	}()
}

// ---------------------------------------------------------------------------
// HTTP 小工具
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeHTML(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("<!doctype html><meta charset=utf-8><title>CodeArts 登录</title><p>" + msg + "</p>"))
}

func writeSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

// writeSSEError 以 SSE data 帧形态输出错误（流式已 200 后的失败上报）。
func writeSSEError(w http.ResponseWriter, status int, msg string) {
	code := classifyFaultCode(status, msg)
	payload := map[string]any{"error": map[string]any{
		"message": msg, "type": code, "code": code,
	}}
	raw, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": code, "code": code},
	})
}
