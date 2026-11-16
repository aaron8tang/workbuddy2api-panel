// checkin.go Qoder 国际版签到（sash campaigns 族）。
//
// 端点依据（本机 Qoder 客户端 0.5.3 agent worker
// resources/app.asar.unpacked/node_modules/@qoder-ai/qoder-agent-sdk/dist/_worker/
// qoder-worker-runtime.obf.mjs）：
//   - 列表：GET {openapi}/sash/api/v1/me/campaigns?forceRefresh=true
//     响应 {uid, showCampaign, claimable, campaignUrl, campaigns:[{campaignId,
//     campaignKey, startAt, endAt, placements:[{type,content,commands:[{name,js}]}]}]}
//   - 领取：POST {openapi}/sash/api/v1/me/campaigns/{campaignId}/claim（body {}）
//   - 必带头：Authorization: Bearer <device token> + Accept: application/json +
//     Cosy-ClientType: 10（桌面主进程口径）；国际版还需 UMID 风控头
//     （Cosy-MachineToken/Code/Type/Id）——见 risk.go。
//
// 实测结论（2026-11-06 修订）：
//   - 2026-11-04~06 一直把 Cosy-ClientType 写成字符串名称（qoder/qoderapp/desktop…），
//     无论换 token、env3/env4 身份、Cosy-Version 还是 Origin/Referer，响应恒为
//     {showCampaign:false,claimable:false,campaigns:[]} → 曾误判为「服务端按账号+
//     时间窗下发」。
//   - 逆向桌面主进程 out/main/electronMain.js 发现 N1x() 使用
//     Cosy-ClientType = String(q5.clientType) = "10"。改用 "10" 后 showCampaign=true；
//     "10" + UMID 风控头 → claimable=true，返回 act-20261102-999
//     （CLAIM_BENEFIT / CREDITS 100 / RELATIVE_DAYS 30）等可领取行。
//     即空列表是请求口径错误，与账号、时间窗、token 类型无关。
//   - 通知状态端点：GET /sash/api/v1/me/notifications →
//     {notifications,hasClaimableCampaign,campaignPopupUrl}，与桌面卡片同源；
//     同一 clientType 口径下由 false 变 true。
package qoder

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// 签到失败阶段（面板/日志据此区分「列表请求失败 / 列表为空 / 缺风控头 /
// 领取被拒 / token 过期」，不再三种结果混成一句话）。
type CheckinStage string

const (
	StageOK            CheckinStage = "ok"
	StageAlready       CheckinStage = "already"
	StageListEmpty     CheckinStage = "list_empty"
	StageNoRisk        CheckinStage = "no_risk"
	StageTokenExpired  CheckinStage = "token_expired"
	StageRiskLimited   CheckinStage = "risk_limited"
	StageUpstreamError CheckinStage = "upstream_error"
	StageClaimRejected CheckinStage = "claim_rejected"
	StageUnknownStatus CheckinStage = "unknown_status"
)

// stageError 带阶段的 HTTP 错误（errors.As 可取出 CheckinStage）。
type stageError struct {
	Stage CheckinStage
	Err   error
}

func (e *stageError) Error() string { return e.Err.Error() }
func (e *stageError) Unwrap() error { return e.Err }

// StageOf 从错误里取签到失败阶段（非 stageError 归为列表请求失败）。
func StageOf(err error) CheckinStage {
	var se *stageError
	if errors.As(err, &se) {
		return se.Stage
	}
	return StageListEmpty
}

// CheckinOutcome 签到结果。
type CheckinOutcome struct {
	OK      bool         `json:"ok"`
	Already bool         `json:"already,omitempty"`
	NoClaim bool         `json:"no_claim,omitempty"`
	Stage   CheckinStage `json:"stage,omitempty"`
	Reward  float64      `json:"reward,omitempty"`
	Days    float64      `json:"days,omitempty"`
	Msg     string       `json:"msg,omitempty"`
}

// sashCampaign 活动行（兼容 qoderwork 的 actionType/claimStatus/benefit 字段）。
type sashCampaign struct {
	CampaignID  string  `json:"campaignId"`
	CampaignKey string  `json:"campaignKey"`
	ActionType  string  `json:"actionType"`
	ClaimStatus string  `json:"claimStatus"`
	Amount      float64 `json:"amount"`
	Days        float64 `json:"days"`
	Benefit     *struct {
		Amount   float64 `json:"amount"`
		Validity struct {
			Days float64 `json:"days"`
		} `json:"validity"`
	} `json:"benefit"`
}

type campaignsResp struct {
	UID          string         `json:"uid"`
	ShowCampaign bool           `json:"showCampaign"`
	Claimable    bool           `json:"claimable"`
	CampaignURL  string         `json:"campaignUrl"`
	Campaigns    []sashCampaign `json:"campaigns"`
}

// campaignNotice 活动通知状态（桌面客户端「每天领 100 Credits」卡片与
// GET /sash/api/v1/me/notifications 的 hasClaimableCampaign 同源）。
type campaignNotice struct {
	HasClaimableCampaign bool   `json:"hasClaimableCampaign"`
	CampaignPopupURL     string `json:"campaignPopupUrl"`
}

// fetchCampaignNotice 查一次通知状态；失败返回 nil（只作诊断，不影响签到结论）。
func (c *Client) fetchCampaignNotice(hdr map[string]string) *campaignNotice {
	raw, code, err := c.sashDo(http.MethodGet, "/sash/api/v1/me/notifications", hdr, false)
	if err != nil || code >= 400 {
		return nil
	}
	var n campaignNotice
	if json.Unmarshal(raw, &n) != nil {
		return nil
	}
	return &n
}

// sashDo 发一次 sash 请求（控制面短超时，避免签到卡死）。
func (c *Client) sashDo(method, path string, hdr map[string]string, post bool) ([]byte, int, error) {
	var body io.Reader
	if post {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequest(method, c.OpenAPI+path, body)
	if err != nil {
		return nil, 0, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	// 服务端只给声明为桌面客户端（数值 10）的请求下发每日 campaign。
	// 在这里兜底覆盖，避免调用方传入字符串名称导致整个活动列表恒为空。
	req.Header.Set("Cosy-ClientType", sashClientType)
	if post {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := controlClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

// CheckinV2 campaigns 签到：列表 → 可领取行 → 领取（409/ALREADY_CLAIMED 视为已领）。
func (c *Client) CheckinV2(hdr map[string]string) (*CheckinOutcome, error) {
	raw, code, err := c.sashDo(http.MethodGet, "/sash/api/v1/me/campaigns?forceRefresh=true", hdr, false)
	if err != nil {
		return nil, err
	}
	if code >= 400 {
		return nil, checkinHTTPError("campaigns", code, raw)
	}
	var list campaignsResp
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("campaigns parse: %w", err)
	}

	var target string
	claimed := false
	for _, row := range list.Campaigns {
		// 旧版 actionType 过滤；新版行可能没有该字段
		if row.ActionType != "" && row.ActionType != "CLAIM_BENEFIT" {
			continue
		}
		switch strings.ToUpper(row.ClaimStatus) {
		case "CLAIMABLE":
			if target == "" {
				target = row.CampaignID
			}
		case "CLAIMED":
			claimed = true
		}
	}
	if target == "" {
		if claimed {
			return &CheckinOutcome{Already: true, Stage: StageAlready, Msg: "今日已签到/已领取"}, nil
		}
		// 空列表时顺带查一次通知状态：桌面「每天领 100 Credits」卡片的判定与
		// /sash/api/v1/me/notifications 的 hasClaimableCampaign 同源，便于区分
		// 「服务端没下发」与「本机缺风控头」两件事。
		notice := c.fetchCampaignNotice(hdr)
		// 无风控头 → 阶段「缺风控头」，给一条可直接复制的最小命令。
		if strings.TrimSpace(hdr["Cosy-MachineToken"]) == "" {
			msg := "未携带设备风控头（UMID identity 缺失或已过期）。请先在宿主机执行：go run ./cmd/umidgen -all -out auths/umid"
			if notice != nil && notice.HasClaimableCampaign {
				msg += "；服务端标记有可领活动，补上风控头后重试"
			}
			return &CheckinOutcome{NoClaim: true, Stage: StageNoRisk, Msg: msg}, nil
		}
		// 有风控头仍空：区分「服务端确实没下发」与「已有可领但列表没返回」。
		if notice != nil && notice.HasClaimableCampaign {
			return &CheckinOutcome{
				NoClaim: true, Stage: StageListEmpty,
				Msg: "服务端标记有可领活动（hasClaimableCampaign=true），但活动列表未下发；稍后重试，或先用桌面端领取",
			}, nil
		}
		msg := "服务端未下发活动（showCampaign=false）：今日已领取，或当前账号不在活动名单"
		if list.ShowCampaign {
			msg = "活动展示中，但当前账号无「可领取」记录（多为今日已领取）"
		}
		return &CheckinOutcome{NoClaim: true, Stage: StageListEmpty, Msg: msg}, nil
	}

	craw, ccode, cerr := c.sashDo(http.MethodPost, "/sash/api/v1/me/campaigns/"+target+"/claim", hdr, true)
	if cerr != nil {
		return nil, cerr
	}
	var body struct {
		Status   string `json:"status"`
		Result   string `json:"result"`
		Replayed bool   `json:"replayed"`
		Benefit  *struct {
			Amount   float64 `json:"amount"`
			Validity struct {
				Days float64 `json:"days"`
			} `json:"validity"`
		} `json:"benefit"`
	}
	_ = json.Unmarshal(craw, &body)
	result := strings.ToUpper(body.Result)
	status := strings.ToUpper(body.Status)

	if ccode == http.StatusConflict || result == "ALREADY_CLAIMED" || result == "ALREADYCLAIMED" || body.Replayed {
		return &CheckinOutcome{Already: true, Stage: StageAlready, Msg: "今日已签到/已领取"}, nil
	}
	if ccode >= 400 {
		return nil, checkinHTTPError("claim", ccode, craw)
	}
	switch result {
	case "NO_CAMPAIGN", "NOCAMPAIGN":
		return &CheckinOutcome{NoClaim: true, Stage: StageListEmpty, Msg: "今日无可领取的签到活动"}, nil
	case "INELIGIBLE":
		return &CheckinOutcome{NoClaim: true, Stage: StageClaimRejected, Msg: "当前账号不符合活动条件（INELIGIBLE）"}, nil
	case "SERVICE_ERROR", "SERVICEERROR":
		return nil, &stageError{Stage: StageUpstreamError, Err: fmt.Errorf("上游签到服务异常：%s", truncateForLog(craw))}
	}
	if status != "CLAIMED" && result != "CLAIMED" && result != "CLAIMEDWITHBALANCE" {
		return &CheckinOutcome{Stage: StageUnknownStatus, Msg: fmt.Sprintf("签到未完成（上游状态 %s）", firstNonEmpty(status, result))}, nil
	}

	out := &CheckinOutcome{OK: true, Stage: StageOK, Reward: 100}
	if body.Benefit != nil {
		if body.Benefit.Amount > 0 {
			out.Reward = body.Benefit.Amount
		}
		if body.Benefit.Validity.Days > 0 {
			out.Days = body.Benefit.Validity.Days
		}
	}
	if out.Days > 0 {
		out.Msg = fmt.Sprintf("获得 %g credits，%g 天有效", out.Reward, out.Days)
	} else {
		out.Msg = fmt.Sprintf("获得 %g credits", out.Reward)
	}
	return out, nil
}

// checkinHTTPError 把 HTTP 失败翻译成可读原因（token/风控/服务），并带失败阶段。
func checkinHTTPError(step string, code int, raw []byte) error {
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return &stageError{Stage: StageTokenExpired, Err: fmt.Errorf("凭证已过期或无权访问签到接口（请重新登录账号；http %d）", code)}
	case code == http.StatusTooManyRequests:
		return &stageError{Stage: StageRiskLimited, Err: fmt.Errorf("触发风控/频率限制，请稍后重试（http 429）")}
	case code >= 500:
		return &stageError{Stage: StageUpstreamError, Err: fmt.Errorf("上游签到服务异常（http %d）：%s", code, truncateForLog(raw))}
	default:
		return &stageError{Stage: StageListEmpty, Err: fmt.Errorf("%s http %d: %s", step, code, truncateForLog(raw))}
	}
}

// truncateForLog 日志用 body 截断（200 字符）。
func truncateForLog(b []byte) string {
	if len(b) > 200 {
		return string(b[:200])
	}
	return string(b)
}
