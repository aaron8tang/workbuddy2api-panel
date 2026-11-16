// checkin_gateway.go 千问办公渠道签到入口：批量（定时钩子/面板全部签到）与单账号
// （面板每账号「签到」按钮）。闸门口径与 qoderwork 一致（batchgate，忙时说明带
// 占用方名）；批量路径账号间 stagger.Heavy 错峰；签到成功回查余额驱动解冻。
package qwenwork

import (
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/batchgate"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
)

// CheckinResult 单账号签到结果（面板 JSON）。
type CheckinResult struct {
	UID     string `json:"uid"`
	OK      bool   `json:"ok"`
	Msg     string `json:"msg,omitempty"`
	Already bool   `json:"already,omitempty"`
	NoClaim bool   `json:"no_claim,omitempty"`
	Busy    bool   `json:"busy,omitempty"`
}

// checkinResultLine 单账号签到结果 → 日志行（uid: 状态（msg））。批量与手动路径
// 共用同一份状态文案。
func checkinResultLine(r CheckinResult) string {
	status := "成功"
	switch {
	case r.Already:
		status = "已领过"
	case r.NoClaim:
		status = "无活动"
	case !r.OK:
		status = "失败"
	}
	line := r.UID + ": " + status
	if r.Msg != "" {
		line += "（" + r.Msg + "）"
	}
	return line
}

// CheckinAll 全部账号签到。忙时拒绝并落日志（带正在执行的任务名）。
// 每账号签到完**立即落一行日志**（时间戳 = 真实上游调用时刻）：此前整批攒到最后
// 输出，各行带同一秒时间戳，被误读成「同秒并发签到」（2026-11-14 整改）。
func (g *Gateway) CheckinAll() []CheckinResult {
	ok, note := g.checkin.TryAcquire(batchgate.Hold{Name: "批量签到", Checkin: true})
	if !ok {
		log.Printf("[qwenwork] checkin: 本次触发跳过（闸门互斥），%s", note)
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
		log.Printf("[qwenwork] checkin %s", checkinResultLine(res))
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
		log.Printf("[qwenwork] checkin %s: 单账号签到跳过（闸门互斥），%s", uid, note)
		return CheckinResult{UID: uid, Busy: true, Msg: "渠道批量任务执行中（" + g.checkin.OwnerName() + "），请稍后再试"}, true
	}
	defer g.checkin.Release()
	return g.checkinAccount(uid), true
}

// checkinAccount 单账号一次签到（批量与单账号共用）：EnsureDT → CheckinV2 →
// 成功后回查余额驱动解冻（qwenwork 有 QuotaUsage，与 RefreshHandler 同口径）。
func (g *Gateway) checkinAccount(uid string) CheckinResult {
	res := CheckinResult{UID: uid}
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
	if err := cr.EnsureDT(g.cfg.Upstream.OpenAPI); err != nil {
		res.Msg = err.Error()
		return res
	}
	if g.cfg.AuthDir != "" {
		_ = cr.Save(g.cfg.AuthDir) // EnsureDT 可能轮换了 JWT，落盘保新
	}
	outcome, err := g.cfg.Upstream.CheckinV2(cr.Token)
	if err != nil {
		res.Msg = err.Error()
		return res
	}
	res.OK = outcome.OK
	res.Already = outcome.Already
	res.NoClaim = outcome.NoClaim
	res.Msg = outcome.Msg
	// 「今日已签」标记（与主池同口径）：领取成功 / 已领取幂等 / 暂无可领均算。
	if res.OK || res.Already || res.NoClaim {
		g.cfg.Pool.NoteCheckinDone(uid)
	}
	if outcome.OK {
		if remain, known, qerr := g.cfg.Upstream.QuotaUsage(cr.Token); qerr == nil && known {
			g.cfg.Pool.ReenableIfCredits(uid, remain)
		}
	}
	return res
}

// CheckinLogLines 全部账号签到并返回单行摘要。逐账号明细已由 CheckinAll 实时落
// 日志（时间戳 = 真实调用时刻），本函数只给 scheduler 钩子一个完成信号，不再
// 逐行重复输出。nil = 渠道忙（已自行落日志）或无账号。
func (g *Gateway) CheckinLogLines() []string {
	results := g.CheckinAll()
	if len(results) == 0 {
		return nil
	}
	var okN, alreadyN, noClaimN, failN int
	for _, r := range results {
		switch {
		case r.OK:
			okN++
		case r.Already:
			alreadyN++
		case r.NoClaim:
			noClaimN++
		default:
			failN++
		}
	}
	return []string{fmt.Sprintf("完成 %d 账号：成功 %d / 已领过 %d / 无活动 %d / 失败 %d",
		len(results), okN, alreadyN, noClaimN, failN)}
}

// CheckinOneHandler POST /panel/api/qwenwork/accounts/{uid}/checkin：单账号立即签到。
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

// CheckinHandler POST /panel/api/qwenwork/checkin —— 全部账号签到（后台执行，
// 结果逐行落运行日志）。忙时 409 回显占用方与签到覆盖结论（与 qoderwork 同口径）。
func (g *Gateway) CheckinHandler(w http.ResponseWriter, r *http.Request) {
	if busy, note := g.checkin.CheckinBusyNote(); busy {
		log.Printf("[qwenwork] panel: 手动全量签到跳过：批量任务执行中")
		writeOpenAIError(w, http.StatusConflict, "busy", "签到未发起（闸门互斥）："+note)
		return
	}
	go func() {
		lines := g.CheckinLogLines()
		if len(lines) == 0 {
			log.Printf("[qwenwork] checkin: 无账号或渠道忙")
			return
		}
		for _, line := range lines {
			log.Printf("[qwenwork] checkin 摘要 %s", line)
		}
	}()
	writeJSON(w, http.StatusOK, map[string]any{"started": true})
}
