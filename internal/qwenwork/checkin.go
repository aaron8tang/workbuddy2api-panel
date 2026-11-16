// checkin.go 千问办公渠道每日签到：sash campaigns 列表 → CLAIM_BENEFIT → 领取。
// openapi 与 qoderwork 同主机（openapi.qoder.com.cn，CN CLI 复用 qoder CN 开放接口），
// 同一 sash 接口族；请求头按 Bearer JWT 口径（无 cosy-clienttype 门控需求——
// 那是 qoderwork 抓包专用值，先按最小头试，门控差异由运行日志暴露）。
package qwenwork

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// CheckinOutcome 签到结果（与 qoderwork.CheckinOutcome 字段同口径）。
type CheckinOutcome struct {
	OK      bool    `json:"ok"`
	Already bool    `json:"already,omitempty"`
	NoClaim bool    `json:"no_claim,omitempty"`
	Reward  float64 `json:"reward,omitempty"`
	Days    float64 `json:"days,omitempty"`
	Msg     string  `json:"msg,omitempty"`
}

// sashCampaign / campaignsResp 上游活动列表响应（对齐 qoderwork）。
type sashCampaign struct {
	CampaignID  string  `json:"campaignId"`
	ActionType  string  `json:"actionType"`
	ClaimStatus string  `json:"claimStatus"`
	Amount      float64 `json:"amount"`
	Days        float64 `json:"days"`
}

type campaignsResp struct {
	Campaigns []sashCampaign `json:"campaigns"`
}

// sashDo 发一次 sash 活动/签到请求（GET；POST 带 {} 体）。token 为账号 JWT。
func (c *Client) sashDo(method, path, token string, post bool) ([]byte, int, error) {
	req, err := http.NewRequest(method, c.OpenAPI+path, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "Qoder")
	if post {
		req.Header.Set("Content-Type", "application/json")
		req.Body = io.NopCloser(strings.NewReader("{}"))
		req.ContentLength = 2
	}
	resp, err := c.HTTP.Do(req)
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

// CheckinV2 campaigns 签到：列表 → 筛 CLAIM_BENEFIT → 领（对齐 qoderwork.CheckinV2
// 的判定链：409/ALREADY_CLAIMED/replayed 均视为已领）。
func (c *Client) CheckinV2(token string) (*CheckinOutcome, error) {
	raw, code, err := c.sashDo(http.MethodGet, "/sash/api/v1/me/campaigns?forceRefresh=true", token, false)
	if err != nil {
		return nil, err
	}
	if code >= 400 {
		return nil, fmt.Errorf("campaigns http %d: %.200s", code, raw)
	}
	var list campaignsResp
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("campaigns parse: %w", err)
	}
	// 顶层的 claimable 标志不能当判据（领完仍可能 true——同账号还有可领促销）。
	var target string
	claimed := false
	for _, row := range list.Campaigns {
		if row.ActionType != "CLAIM_BENEFIT" {
			continue
		}
		switch row.ClaimStatus {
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
			return &CheckinOutcome{Already: true, Msg: "今日已领取"}, nil
		}
		return &CheckinOutcome{NoClaim: true, Msg: "暂无可领取活动"}, nil
	}
	craw, ccode, cerr := c.sashDo(http.MethodPost, "/sash/api/v1/me/campaigns/"+target+"/claim", token, true)
	if cerr != nil {
		return nil, cerr
	}
	var body map[string]any
	_ = json.Unmarshal(craw, &body)
	result, _ := body["result"].(string)
	if ccode == http.StatusConflict || result == "ALREADY_CLAIMED" {
		return &CheckinOutcome{Already: true, Msg: "今日已领取"}, nil
	}
	if ccode >= 400 {
		return nil, fmt.Errorf("claim http %d: %.200s", ccode, craw)
	}
	status, _ := body["status"].(string)
	if status != "CLAIMED" {
		return &CheckinOutcome{Msg: fmt.Sprintf("签到未完成（上游状态 %s）", status)}, nil
	}
	if replayed, _ := body["replayed"].(bool); replayed {
		return &CheckinOutcome{Already: true, Msg: "今日已领取"}, nil
	}
	out := &CheckinOutcome{OK: true, Reward: 100}
	if benefit, ok := body["benefit"].(map[string]any); ok {
		if amount, ok := benefit["amount"].(json.Number); ok {
			if f, e := amount.Float64(); e == nil && f > 0 {
				out.Reward = f
			}
		}
		if validity, ok := benefit["validity"].(map[string]any); ok {
			if days, ok := validity["days"].(json.Number); ok {
				if f, e := days.Float64(); e == nil {
					out.Days = f
				}
			}
		}
	}
	if out.Days > 0 {
		out.Msg = fmt.Sprintf("获得 %g credits，%g 天有效", out.Reward, out.Days)
	} else {
		out.Msg = fmt.Sprintf("获得 %g credits", out.Reward)
	}
	return out, nil
}
