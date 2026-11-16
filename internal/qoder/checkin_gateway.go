// checkin_gateway.go Qoder 渠道签到入口：批量（定时钩子/面板全部签到）与单账号
// （面板每账号「签到」按钮）。闸门口径与 qoderwork 一致（batchgate，忙时忙态说明
// 带占用方名）；批量路径账号间 stagger.Heavy 错峰。
package qoder

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/batchgate"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
)

// CheckinResult 单账号签到结果（面板 JSON）。
type CheckinResult struct {
	UID     string       `json:"uid"`
	OK      bool         `json:"ok"`
	Msg     string       `json:"msg,omitempty"`
	Stage   CheckinStage `json:"stage,omitempty"`
	Already bool         `json:"already,omitempty"`
	NoClaim bool         `json:"no_claim,omitempty"`
	Busy    bool         `json:"busy,omitempty"`
	Reward  float64      `json:"reward,omitempty"`
	Days    float64      `json:"days,omitempty"`
	At      int64        `json:"at,omitempty"`
	Risk    string       `json:"risk_note,omitempty"`
}

// CheckinAll 全部账号签到。忙时拒绝并落日志（带正在执行的任务名）。
// 每账号签到完**立即落一行日志**（时间戳 = 真实上游调用时刻）：此前整批攒到最后
// 输出，各行带同一秒时间戳，被误读成「同秒并发签到」（2026-11-14 整改）。
func (g *Gateway) CheckinAll() []CheckinResult {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "批量签到", Checkin: true})
	if !ok {
		log.Printf("[qoder] checkin: 本次触发跳过（闸门互斥），%s", note)
		return nil
	}
	defer g.checkin.Release()
	var out []CheckinResult
	first := true
	for _, st := range g.cfg.Pool.List() {
		// 账号间随机错峰（2026-10-23 事故整改）：同渠道多账号绝不批量同刻打上游。
		if !first {
			time.Sleep(stagger.Heavy())
		}
		first = false
		res := g.checkinAccount(st.UID)
		log.Printf("[qoder] checkin %s", checkinStageLine(res))
		out = append(out, res)
	}
	return out
}

// CheckinOne 单账号立即签到（面板每账号「签到」按钮）。与批量共享闸门：
// 批量执行中返回 Busy（面板提示稍后重试）。第二个返回值 false = 池内无该 uid。
func (g *Gateway) CheckinOne(uid string) (CheckinResult, bool) {
	if g.cfg.Pool.Get(uid) == nil {
		return CheckinResult{}, false
	}
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "单账号签到", Checkin: false})
	if !ok {
		log.Printf("[qoder] checkin %s: 单账号签到跳过（闸门互斥），%s", uid, note)
		return CheckinResult{UID: uid, Busy: true, Msg: "渠道批量任务执行中（" + g.checkin.OwnerName() + "），请稍后再试"}, true
	}
	defer g.checkin.Release()
	return g.checkinAccount(uid), true
}

// checkinAccount 单账号一次签到（批量与单账号共用）：EnsureDT → sashHeaders（含
// UMID 风控头）→ CheckinV2 → 顺带回查余额。失败原因写入 LastCheckinMsg 供面板展示。
func (g *Gateway) checkinAccount(uid string) CheckinResult {
	res := CheckinResult{UID: uid, At: time.Now().Unix()}
	acct := g.cfg.Pool.Get(uid)
	if acct == nil {
		res.Msg = "no credential"
		return res
	}
	cr, ok := acct.Data.(*Cred)
	if !ok || cr == nil {
		res.Msg = "no credential"
		return res
	}
	if err := cr.EnsureDT(g.cfg.Upstream.OAuth, newHTTPClient()); err != nil {
		res.Msg = err.Error()
		res.Stage = StageTokenExpired
		if errors.Is(err, ErrReLoginRequired) {
			res.Msg = "登录凭证已过期，请重新添加账号"
		}
		cr.SetCheckin(time.Now(), res.Msg)
		return res
	}
	hdr, riskNote := g.sashHeaders(cr)
	res.Risk = riskNote
	outcome, err := g.cfg.Upstream.CheckinV2(hdr)
	if err != nil {
		res.Stage = StageOf(err)
		res.Msg = err.Error()
		cr.SetCheckin(time.Now(), res.Msg)
		return res
	}
	res.OK = outcome.OK
	res.Already = outcome.Already
	res.NoClaim = outcome.NoClaim
	res.Stage = outcome.Stage
	res.Reward = outcome.Reward
	res.Days = outcome.Days
	res.Msg = outcome.Msg
	if riskNote != "" && (res.NoClaim || res.Stage == StageNoRisk) {
		res.Msg += "；原因：" + riskNote
	}
	cr.SetCheckin(time.Now(), res.Msg)
	// 「今日已签」标记：只在真正领取成功 / 已领取幂等时打标。空列表与缺风控头
	// 不打标 —— 否则面板会显示「已签」但实际没到账，活动 midday 晚下发也看不出来。
	if res.OK || res.Already {
		g.cfg.Pool.NoteCheckinDone(uid)
	}
	// 余额回查（签到到账后同步额度；失败不影响签到结论）。
	if bal, berr := g.cfg.Upstream.FetchBalance(cr); berr == nil {
		g.applyBalance(uid, cr, bal)
	}
	return res
}

// applyBalance 余额快照落到账号与池（credits>0 时解除 exhaustion 标记）。
func (g *Gateway) applyBalance(uid string, cr *Cred, bal *Balance) {
	cr.SetBalance(bal)
	if bal == nil || !bal.Known {
		return
	}
	credits := int64(bal.Credit)
	g.cfg.Pool.SetCredits(uid, credits)
	if credits > 0 {
		g.cfg.Pool.ReenableIfCredits(uid, credits)
	}
}

// RefreshBalances 全部账号回查余额（scheduler 余额刷新钩子/面板批量用）。
// 只读查询走 Light 档（1~3min）：与主池余额刷新同档，缩短全局闸门占用时间
//（此前误用 Heavy 档，3 账号要多占 10~20 分钟）。
func (g *Gateway) RefreshBalances() []string {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "余额刷新"})
	if !ok {
		log.Printf("[qoder] balance: 本次触发跳过（闸门互斥），%s", note)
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
		if err := cr.EnsureDT(g.cfg.Upstream.OAuth, newHTTPClient()); err != nil {
			out = append(out, st.UID+": 失败（"+err.Error()+"）")
			continue
		}
		bal, err := g.cfg.Upstream.FetchBalance(cr)
		if err != nil {
			out = append(out, st.UID+": 失败（"+err.Error()+"）")
			continue
		}
		g.applyBalance(st.UID, cr, bal)
		out = append(out, st.UID+": "+bal.SummaryLine())
	}
	return out
}

// CreditsHandler POST /panel/api/qoder/accounts/{uid}/credits：查询余额并回写池。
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
	if err := cr.EnsureDT(g.cfg.Upstream.OAuth, newHTTPClient()); err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "token_refresh_failed", err.Error())
		return
	}
	bal, err := g.cfg.Upstream.FetchBalance(cr)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "balance_failed", err.Error())
		return
	}
	g.applyBalance(uid, cr, bal)
	writeJSON(w, http.StatusOK, bal)
}

// checkinStageLine 单账号签到结果 → 日志行（uid: 阶段（msg））。批量实时落日志
// 与面板展示共用同一份状态文案。
func checkinStageLine(r CheckinResult) string {
	line := r.UID + ": " + checkinStageLabel(r)
	if r.Msg != "" {
		line += "（" + r.Msg + "）"
	}
	return line
}

// CheckinLogLines 全部账号签到并返回单行摘要。逐账号明细已由 CheckinAll 实时落
// 日志（时间戳 = 真实调用时刻），本函数只给 scheduler 钩子一个完成信号，不再
// 逐行重复输出。nil = 渠道忙（已自行落日志）或无账号。
func (g *Gateway) CheckinLogLines() []string {
	results := g.CheckinAll()
	if len(results) == 0 {
		return nil
	}
	var okN, alreadyN, otherN, failN int
	for _, r := range results {
		switch {
		case r.OK:
			okN++
		case r.Already:
			alreadyN++
		case r.NoClaim:
			otherN++
		default:
			failN++
		}
	}
	return []string{fmt.Sprintf("完成 %d 账号：成功 %d / 已领过 %d / 无活动 %d / 失败 %d",
		len(results), okN, alreadyN, otherN, failN)}
}

// checkinStageLabel 面板/日志阶段名（区分列表失败、空列表、缺风控头、领取被拒）。
func checkinStageLabel(r CheckinResult) string {
	if r.OK {
		return "成功"
	}
	switch r.Stage {
	case StageAlready:
		return "已领过"
	case StageNoRisk:
		return "缺风控头"
	case StageListEmpty:
		return "列表为空"
	case StageClaimRejected:
		return "领取被拒"
	case StageTokenExpired:
		return "凭证过期"
	case StageRiskLimited:
		return "风控限制"
	case StageUpstreamError:
		return "上游异常"
	case StageUnknownStatus:
		return "状态未知"
	}
	if r.NoClaim {
		return "无活动"
	}
	return "失败"
}

// CheckinOneHandler POST /panel/api/qoder/accounts/{uid}/checkin：单账号立即签到。
func (g *Gateway) CheckinOneHandler(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	res, ok := g.CheckinOne(uid)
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

// CheckinHandler POST /panel/api/qoder/checkin —— 全部账号签到（后台执行，
// 结果逐行落运行日志）。忙时 409 回显占用方与签到覆盖结论（与 qoderwork 同口径）。
func (g *Gateway) CheckinHandler(w http.ResponseWriter, r *http.Request) {
	if busy, note := g.checkin.CheckinBusyNote(); busy {
		log.Printf("[qoder] panel: 手动全量签到跳过：批量任务执行中")
		writeOpenAIError(w, http.StatusConflict, "busy", "签到未发起（闸门互斥）："+note)
		return
	}
	go func() {
		lines := g.CheckinLogLines()
		if len(lines) == 0 {
			log.Printf("[qoder] checkin: 无账号或渠道忙")
			return
		}
		for _, line := range lines {
			log.Printf("[qoder] checkin 摘要 %s", line)
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}
