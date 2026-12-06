// keepalive_gateway.go Qoder 渠道保活：每个账号每天发一次完整真实对话，累加服务端
// 「连续活跃天数」，并在面板/运行日志里回读活跃天数快照供长期观测。
//
// 机制依据（2026-11-06 逆向 + 实测）：
//   - 官方活动规则：成功发送 task request 或 conversation message 才算一次使用；
//     仅登录或创建空会话不算；同一天多次使用不重复计天。
//   - Qoder 控制面不存在「活跃上报」写端点：/sash/api/v1/ai-conversations/ 下只有
//     seat-activity / credits-summary / credits-heatmap 三个只读 GET。桌面端对该族
//     端点只做 account.getProfileMetric 查询（source:"seat-activity"）。
//   - 因此唯一可模拟的活跃行为是走 CLI 推理面 POST /model/v1/chat/completions
//     发一条真实对话，并且必须把 SSE 流完整读到 [DONE]，中途断开上游可能不记账。
//   - seat-activity 与 credits-heatmap 都是按日离线结算：当天回读不会变（实测发完
//     完整对话后两项都保持原值），所以它只作只读观测 oracle，不用于当日幂等判定。
//   - CLI 模型目录会变：2026-11-06 实测 fast / auto / efficient 已被上游拒绝
//     （invalid_model_error / All models failed），ultimate / qmodel / gmodel /
//     dmodel / kmodel 可用。故采用候选列表逐个回退，不依赖单一模型名。
package qoder

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/batchgate"
	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
)

const seatActivityPath = "/sash/api/v1/ai-conversations/seat-activity"

// keepaliveModels CLI 模型服务器的候选 key，按 2026-11-06 实测可用顺序排列。
// 目录变更后新 key 可追加；全失败会明确报错，不会静默跳过保活。
var keepaliveModels = []string{"ultimate", "qmodel", "gmodel", "dmodel", "kmodel", "efficient", "fast"}

// seatActivity 服务端活跃天数真值（GET seat-activity 的响应）。
type seatActivity struct {
	CumulativeActiveDays   int    `json:"cumulativeActiveDays"`
	CurrentConsecutiveDays int    `json:"currentConsecutiveDays"`
	MaxConsecutiveDays     int    `json:"maxConsecutiveDays"`
	LastActiveDate         string `json:"lastActiveDate"`
}

// KeepaliveResult 单账号保活结果（面板 JSON / 日志行）。
type KeepaliveResult struct {
	UID                string `json:"uid"`
	OK                 bool   `json:"ok"`
	Already            bool   `json:"already,omitempty"`
	Busy               bool   `json:"busy,omitempty"`
	Msg                string `json:"msg,omitempty"`
	Model              string `json:"model,omitempty"`
	ActiveDays         int    `json:"active_days,omitempty"`
	ConsecutiveDays    int    `json:"consecutive_days,omitempty"`
	MaxConsecutiveDays int    `json:"max_consecutive_days,omitempty"`
	LastActiveDate     string `json:"last_active_date,omitempty"`
	At                 int64  `json:"at,omitempty"`
}

// keepaliveDayState 按自然日幂等的记账（持久化到 data/qoder_keepalive.json）。
type keepaliveDayState struct {
	UID                string `json:"uid"`
	Day                string `json:"day"`
	At                 int64  `json:"at"`
	OK                 bool   `json:"ok"`
	Msg                string `json:"msg,omitempty"`
	Model              string `json:"model,omitempty"`
	ActiveDays         int    `json:"active_days,omitempty"`
	ConsecutiveDays    int    `json:"consecutive_days,omitempty"`
	MaxConsecutiveDays int    `json:"max_consecutive_days,omitempty"`
	LastActiveDate     string `json:"last_active_date,omitempty"`
}

// KeepaliveStateFile 为空时只做进程内记账（重启当天会重跑一次，无害）。
func (g *Gateway) keepaliveLoad() {
	g.keepaliveMu.Lock()
	defer g.keepaliveMu.Unlock()
	if g.keepaliveStates == nil {
		g.keepaliveStates = make(map[string]keepaliveDayState)
	}
	path := g.cfg.KeepaliveStateFile
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var env struct {
		Accounts map[string]keepaliveDayState `json:"accounts"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Accounts == nil {
		return
	}
	for uid, st := range env.Accounts {
		g.keepaliveStates[uid] = st
	}
}

func (g *Gateway) keepaliveSaveState(st keepaliveDayState) {
	g.keepaliveMu.Lock()
	if g.keepaliveStates == nil {
		g.keepaliveStates = make(map[string]keepaliveDayState)
	}
	g.keepaliveStates[st.UID] = st
	snapshot := make(map[string]keepaliveDayState, len(g.keepaliveStates))
	for k, v := range g.keepaliveStates {
		snapshot[k] = v
	}
	path := g.cfg.KeepaliveStateFile
	g.keepaliveMu.Unlock()
	if path == "" {
		return
	}
	raw, err := json.MarshalIndent(struct {
		Accounts map[string]keepaliveDayState `json:"accounts"`
	}{snapshot}, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Printf("[qoder] keepalive state mkdir: %v", err)
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("[qoder] keepalive state rename: %v", err)
	}
}

// KeepaliveStates 返回当前记账快照（面板只读展示，不发起任何上游请求）。
func (g *Gateway) KeepaliveStates() map[string]keepaliveDayState {
	g.keepaliveMu.Lock()
	defer g.keepaliveMu.Unlock()
	out := make(map[string]keepaliveDayState, len(g.keepaliveStates))
	for k, v := range g.keepaliveStates {
		out[k] = v
	}
	return out
}

func keepaliveDay(now time.Time) string { return now.Format("2006-01-02") }

func (g *Gateway) keepaliveDoneToday(uid string, now time.Time) bool {
	g.keepaliveMu.Lock()
	defer g.keepaliveMu.Unlock()
	st, ok := g.keepaliveStates[uid]
	return ok && st.Day == keepaliveDay(now) && st.OK
}

// KeepaliveAll 全部账号保活。与签到共享渠道级闸门（同渠道多账号绝不并发），
// 账号间 stagger.Heavy 随机错峰；逐账号实时落日志，便于面板观察进度。
func (g *Gateway) KeepaliveAll() []KeepaliveResult {
	if g.cfg.Pool == nil {
		return nil
	}
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "批量保活"})
	if !ok {
		log.Printf("[qoder] keepalive: 本次触发跳过（闸门互斥），%s", note)
		return nil
	}
	defer g.checkin.Release()
	var out []KeepaliveResult
	first := true
	for _, st := range g.cfg.Pool.List() {
		// 2026-10-23 事故整改：同渠道多账号绝不批量同刻打上游。
		if !first {
			time.Sleep(stagger.Heavy())
		}
		first = false
		res := g.keepaliveAccount(st.UID)
		out = append(out, res)
		log.Printf("[qoder] keepalive %s", keepaliveResultLine(res))
	}
	return out
}

// credentialWatchEvery 凭证巡检间隔。dt 寿命约 30d、RefreshLead=1min，正常
// 账号每轮 EnsureDT 都是零上游请求（惰性判据），30min 一次足够在到期前续上。
const credentialWatchEvery = 30 * time.Minute

// RefreshCredentials 只刷新凭证（不发对话）：独立巡检用，避免高频跑完整保活
// 对话压上游。与 KeepaliveAll 共享渠道闸门，忙则本轮跳过（下轮再试）。
func (g *Gateway) RefreshCredentials() []string {
	if g.cfg.Pool == nil {
		return nil
	}
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "凭证巡检"})
	if !ok {
		log.Printf("[qoder] 凭证巡检: 本次触发跳过（闸门互斥），%s", note)
		return nil
	}
	defer g.checkin.Release()
	var out []string
	for _, st := range g.cfg.Pool.List() {
		acct := g.cfg.Pool.Get(st.UID)
		if acct == nil {
			continue
		}
		cr, _ := acct.Data.(*Cred)
		if cr == nil {
			continue
		}
		// 刷新成功时 Cred.Refresh 已自行落盘（persistRotated），此处无需再 Save。
		if err := cr.EnsureDT(g.cfg.Upstream.OAuth, newHTTPClient()); err != nil {
			out = append(out, st.UID+": 续期失败 "+err.Error())
			log.Printf("[qoder] 凭证巡检 %s 续期失败: %v", st.UID, err)
		}
	}
	return out
}

// StartCredentialWatch 独立凭证巡检循环。每日保活只有一个时点（默认 22:00），
// 进程重启跨过该时点、或闸门被其他批量任务长占，都会让当天保活整体丢失；
// refresh token 一次性轮换且寿命有限，漏一天就可能判死。这里按分钟级兜底，
// 健康账号零额外请求。
func (g *Gateway) StartCredentialWatch(stop <-chan struct{}) {
	go func() {
		timer := time.NewTimer(credentialWatchEvery + stagger.FireJitter())
		defer timer.Stop()
		for {
			select {
			case <-stop:
				return
			case <-timer.C:
				g.RefreshCredentials()
				timer.Reset(credentialWatchEvery + stagger.FireJitter())
			}
		}
	}()
}

// KeepaliveOne 单账号立即保活（面板每账号按钮）。与批量共享闸门。
func (g *Gateway) KeepaliveOne(uid string) (KeepaliveResult, bool) {
	if g.cfg.Pool == nil || g.cfg.Pool.Get(uid) == nil {
		return KeepaliveResult{}, false
	}
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "单账号保活"})
	if !ok {
		log.Printf("[qoder] keepalive %s: 单账号保活跳过（闸门互斥），%s", uid, note)
		return KeepaliveResult{UID: uid, Busy: true, Msg: "渠道批量任务执行中（" + g.checkin.OwnerName() + "），请稍后再试"}, true
	}
	defer g.checkin.Release()
	return g.keepaliveAccount(uid), true
}

// keepaliveAccount 单账号一次保活：按天幂等 → 刷新 token → 读活跃快照 →
// 发完整真实对话 → 回读活跃快照 → 落盘记账。探测失败不改池状态（不影响正常选号）。
func (g *Gateway) keepaliveAccount(uid string) KeepaliveResult {
	now := time.Now()
	res := KeepaliveResult{UID: uid, At: now.Unix()}
	if g.keepaliveDoneToday(uid, now) {
		res.OK = true
		res.Already = true
		res.Msg = "今日已保活"
		g.keepaliveFillSnapshot(&res)
		return res
	}
	acct := g.cfg.Pool.Get(uid)
	if acct == nil {
		res.Msg = "no credential"
		return res
	}
	cr, valid := acct.Data.(*Cred)
	if !valid || cr == nil {
		res.Msg = "invalid credential"
		return res
	}
	if err := cr.EnsureDT(g.cfg.Upstream.OAuth, newHTTPClient()); err != nil {
		res.Msg = "凭证刷新失败：" + err.Error()
		g.keepalivePersist(res, now)
		return res
	}
	before, beforeErr := g.fetchSeatActivity(cr)
	model, err := g.keepaliveChat(acct, cr)
	res.Model = model
	if err != nil {
		res.Msg = "对话失败：" + err.Error()
	} else {
		res.OK = true
		res.Msg = "已完成一次真实对话"
	}
	// 服务端按日离线结算，当天通常不变；仍回读一次留下最新快照与对比线索。
	after, afterErr := g.fetchSeatActivity(cr)
	if after != nil {
		res.ActiveDays = after.CumulativeActiveDays
		res.ConsecutiveDays = after.CurrentConsecutiveDays
		res.MaxConsecutiveDays = after.MaxConsecutiveDays
		res.LastActiveDate = after.LastActiveDate
	} else if before != nil {
		res.ActiveDays = before.CumulativeActiveDays
		res.ConsecutiveDays = before.CurrentConsecutiveDays
		res.MaxConsecutiveDays = before.MaxConsecutiveDays
		res.LastActiveDate = before.LastActiveDate
	}
	if afterErr != nil && beforeErr != nil {
		res.Msg += "（活跃天数回读失败）"
	}
	g.keepalivePersist(res, now)
	return res
}

func (g *Gateway) keepaliveFillSnapshot(res *KeepaliveResult) {
	g.keepaliveMu.Lock()
	st, ok := g.keepaliveStates[res.UID]
	g.keepaliveMu.Unlock()
	if !ok {
		return
	}
	res.Model = st.Model
	res.ActiveDays = st.ActiveDays
	res.ConsecutiveDays = st.ConsecutiveDays
	res.MaxConsecutiveDays = st.MaxConsecutiveDays
	res.LastActiveDate = st.LastActiveDate
	res.At = st.At
}

func (g *Gateway) keepalivePersist(res KeepaliveResult, now time.Time) {
	g.keepaliveSaveState(keepaliveDayState{
		UID:                res.UID,
		Day:                keepaliveDay(now),
		At:                 res.At,
		OK:                 res.OK,
		Msg:                res.Msg,
		Model:              res.Model,
		ActiveDays:         res.ActiveDays,
		ConsecutiveDays:    res.ConsecutiveDays,
		MaxConsecutiveDays: res.MaxConsecutiveDays,
		LastActiveDate:     res.LastActiveDate,
	})
}

// fetchSeatActivity 只读回查服务端活跃天数（失败返回 nil，不阻断保活）。
func (g *Gateway) fetchSeatActivity(cr *Cred) (*seatActivity, error) {
	if g.cfg.Upstream == nil {
		return nil, fmt.Errorf("no upstream client")
	}
	hdr, _ := g.sashHeaders(cr)
	raw, code, err := g.cfg.Upstream.sashDo(http.MethodGet, seatActivityPath, hdr, false)
	if err != nil {
		return nil, err
	}
	if code >= 400 {
		return nil, fmt.Errorf("seat-activity http %d: %s", code, truncateForLog(raw))
	}
	var sa seatActivity
	if err := json.Unmarshal(raw, &sa); err != nil {
		return nil, err
	}
	return &sa, nil
}

// keepaliveChat 发一次完整的真实对话（IDE agent 推理面，COSY 签名）。
// 逐个尝试模型候选，把 SSE 流完整读到结束才算成功；返回实际命中的模型 key。
//
// 2026-11-23 起 CLI 模型面主机 api2-v2.qoder.sh 已被上游下线（NXDOMAIN），
// 保活与聊天统一走 api2.qoder.sh 的 agent_chat_generation。
func (g *Gateway) keepaliveChat(acct *cosy.Account, cr *Cred) (string, error) {
	if g.cfg.Upstream == nil {
		return "", fmt.Errorf("no upstream client")
	}
	var lastErr error
	for _, key := range g.keepaliveModelKeys() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		opts := ChatOptions{
			Messages:  []map[string]any{{"role": "user", "content": "hi"}},
			MaxTokens: 16,
			Model:     modelEntry{Key: key, DisplayName: key},
		}
		rc, err := g.cfg.Upstream.ChatForward(ctx, acct, cr, opts)
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("model %s: %w", key, err)
			continue
		}
		// 必须读完整流：上游在流未走完时可能不记一次完整使用。
		// 流内错误帧（invalid_model_error 等）不代表成功，需换下一个候选。
		got := false
		var streamErr *cosy.InStreamError
		perr := cosy.ParseNestedSSE(rc, func(chunk map[string]any) error {
			if ie, ok := cosy.ErrFrameOf(chunk); ok {
				if streamErr == nil {
					streamErr = ie
				}
				return nil
			}
			got = true
			return nil
		}, nil)
		rc.Close()
		cancel()
		if perr != nil {
			lastErr = fmt.Errorf("model %s: read stream: %w", key, perr)
			continue
		}
		if streamErr != nil {
			lastErr = fmt.Errorf("model %s: %w", key, streamErr)
			continue
		}
		if !got {
			lastErr = fmt.Errorf("model %s: no content frame in stream", key)
			continue
		}
		return key, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("no model candidate configured")
}

// keepaliveModelKeys 默认模型映射结果优先，其后是实测可用的候选 key（去重）。
func (g *Gateway) keepaliveModelKeys() []string {
	out := make([]string, 0, len(keepaliveModels)+1)
	seen := make(map[string]bool)
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}
	if m, ok := g.resolveModelEntry(g.cfg.DefaultModel); ok {
		add(m.Key)
	}
	for _, k := range keepaliveModels {
		add(k)
	}
	return out
}

// KeepaliveLogLines 全部账号保活并返回单行摘要（scheduler 钩子契约）。逐账号
// 结果已由 KeepaliveAll 实时落日志（时间戳 = 真实调用时刻），本函数只给钩子一个
// 完成信号，不再逐行重复输出。nil = 渠道忙或无账号。
func (g *Gateway) KeepaliveLogLines() []string {
	results := g.KeepaliveAll()
	if len(results) == 0 {
		return nil
	}
	var okN, alreadyN, failN int
	for _, r := range results {
		switch {
		case r.OK && r.Already:
			alreadyN++
		case r.OK:
			okN++
		default:
			failN++
		}
	}
	return []string{fmt.Sprintf("完成 %d 账号：保活 %d / 今日已保活 %d / 失败 %d",
		len(results), okN, alreadyN, failN)}
}

func keepaliveResultLine(r KeepaliveResult) string {
	status := "失败"
	switch {
	case r.Busy:
		status = "渠道忙"
	case r.Already:
		status = "今日已保活"
	case r.OK:
		status = "保活成功"
	}
	line := r.UID + ": " + status
	if r.Model != "" {
		line += "（模型 " + r.Model + "）"
	}
	if r.ActiveDays > 0 || r.LastActiveDate != "" {
		line += fmt.Sprintf(" 活跃累计 %d 天 / 当前连续 %d 天 / 最长 %d 天 / 最近 %s",
			r.ActiveDays, r.ConsecutiveDays, r.MaxConsecutiveDays, r.LastActiveDate)
	}
	if r.Msg != "" && !r.OK {
		line += " - " + r.Msg
	}
	return line
}

// KeepaliveOneHandler POST /panel/api/qoder/accounts/{uid}/keepalive：单账号立即保活。
func (g *Gateway) KeepaliveOneHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	res, ok := g.KeepaliveOne(uid)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown account "+uid)
		return
	}
	if res.Busy {
		writeOpenAIError(w, http.StatusConflict, "busy", res.Msg)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// KeepaliveHandler POST /panel/api/qoder/keepalive —— 全部账号保活（后台执行，
// 逐账号实时落运行日志）。忙时 409 回显占用方；同渠道不并发是事故整改铁律。
func (g *Gateway) KeepaliveHandler(w http.ResponseWriter, r *http.Request) {
	if busy, note := g.checkin.CheckinBusyNote(); busy {
		log.Printf("[qoder] panel: 手动全量保活跳过：批量任务执行中")
		writeOpenAIError(w, http.StatusConflict, "busy", "保活未发起（闸门互斥）："+note)
		return
	}
	go func() {
		defer func() {
			if v := recover(); v != nil {
				log.Printf("[qoder] keepalive panic: %v", v)
			}
		}()
		lines := g.KeepaliveLogLines()
		if len(lines) == 0 {
			log.Printf("[qoder] keepalive: 无账号或渠道忙（结果见上方逐账号日志）")
			return
		}
		log.Printf("[qoder] keepalive: 完成 %d 个账号", len(lines))
	}()
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}

// ActivityHandler GET /panel/api/qoder/activity —— 返回保活记账与活跃天数快照
// （纯内存/本地状态文件，不发起任何上游请求，前端 5s 轮询可安全调用）。
func (g *Gateway) ActivityHandler(w http.ResponseWriter, r *http.Request) {
	states := g.KeepaliveStates()
	today := keepaliveDay(time.Now())
	items := make([]map[string]any, 0, len(states))
	for uid, st := range states {
		items = append(items, map[string]any{
			"uid":                  uid,
			"day":                  st.Day,
			"keepalive_today":      st.Day == today && st.OK,
			"last_keepalive_at":    st.At,
			"last_keepalive_ok":    st.OK,
			"last_keepalive_msg":   st.Msg,
			"model":                st.Model,
			"active_days":          st.ActiveDays,
			"consecutive_days":     st.ConsecutiveDays,
			"max_consecutive_days": st.MaxConsecutiveDays,
			"last_active_date":     st.LastActiveDate,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"today": today, "accounts": items})
}
