// activity_test.go 活动福利（每日签到领积分）解析与领取状态机测试。
//
// 端点与协议来源：CodeArts Agent 桌面端 vscode-codebot 逆向 + 第三方
// codearts2api 的 checkin.go 交叉验证（2026-10-26）。
package codearts

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// activityFake 假上游：按路径返回活动列表 / claim / confirm 信封。
type activityFake struct {
	campaigns []map[string]any
	claims    []int // 收到的 campaignId 序列
	confirms  []int
	claimErr  bool
}

func (f *activityFake) RoundTrip(req *http.Request) (*http.Response, error) {
	body := func(v any) *http.Response {
		raw, _ := json.Marshal(v)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(raw))),
			Request:    req,
		}
	}
	switch {
	case strings.HasSuffix(req.URL.Path, ActivityDeliveryPath):
		if req.URL.Query().Get("channel") != ActivityChannel {
			return body(map[string]any{"code": 400, "message": "bad channel"}), nil
		}
		return body(map[string]any{"code": 0, "data": map[string]any{"items": f.campaigns}}), nil
	case strings.HasSuffix(req.URL.Path, ActivityClaimPath):
		var in struct {
			CampaignID    int    `json:"campaignId"`
			IdempotentKey string `json:"idempotentKey"`
			Channel       string `json:"channel"`
		}
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &in)
		if in.IdempotentKey == "" || in.Channel != ActivityChannel {
			return body(map[string]any{"code": 400, "message": "missing idempotentKey/channel"}), nil
		}
		f.claims = append(f.claims, in.CampaignID)
		if f.claimErr {
			return body(map[string]any{"code": 5001, "message": "claim rejected"}), nil
		}
		return body(map[string]any{"code": 0, "data": map[string]any{}}), nil
	case strings.HasSuffix(req.URL.Path, ActivityConfirmPath):
		var in struct {
			CampaignID int `json:"campaignId"`
		}
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &in)
		f.confirms = append(f.confirms, in.CampaignID)
		return body(map[string]any{"code": 0, "data": map[string]any{}}), nil
	}
	return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("nope")), Request: req}, nil
}

func newActivityTestUpstream(f *activityFake) *Upstream {
	return &Upstream{HTTP: &http.Client{Transport: f}}
}

func testCred() *Credential {
	return &Credential{AccessKeyID: "AK", SecretAccess: "SK", SecurityTok: "ST", UserID: "u1"}
}

// campaign 构造一条活动条目。
func campaign(id int, status string, claimable bool, amount float64) map[string]any {
	now := time.Now()
	return map[string]any{
		"campaignId":         id,
		"title":              "活动" + strconv.Itoa(id),
		"status":             status,
		"claimable":          claimable,
		"benefitUnit":        "CREDIT",
		"benefitAmount":      amount,
		"pendingTotalAmount": amount,
		"extra": map[string]any{
			"startTime": now.Add(-24 * time.Hour).Format(time.RFC3339Nano),
			"endTime":   now.Add(24 * time.Hour).Format(time.RFC3339Nano),
		},
	}
}

// TestFetchActivityCampaigns 活动列表解析（含 channel 校验）。
func TestFetchActivityCampaigns(t *testing.T) {
	f := &activityFake{campaigns: []map[string]any{
		campaign(1, "CONFIRMED", false, 1000),
		campaign(4, "CLAIMED", false, 4000),
	}}
	up := newActivityTestUpstream(f)
	camps, err := up.FetchActivityCampaigns(testCred())
	if err != nil {
		t.Fatalf("FetchActivityCampaigns: %v", err)
	}
	if len(camps) != 2 || camps[0].ID != 1 || camps[1].Status != "CLAIMED" {
		t.Fatalf("解析结果不符: %+v", camps)
	}
	if camps[0].BenefitUnit != "CREDIT" || camps[0].BenefitAmount != 1000 {
		t.Errorf("字段解析不符: %+v", camps[0])
	}
}

// TestFetchActivityCampaignsMissingItems data.items 缺失应报错（区分「空列表」）。
func TestFetchActivityCampaignsMissingItems(t *testing.T) {
	up := &Upstream{HTTP: &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{}}`)),
			Request:    req,
		}, nil
	})}}
	if _, err := up.FetchActivityCampaigns(testCred()); err == nil {
		t.Error("缺少 data.items 应报错")
	}
}

// rtFunc 适配单函数 RoundTripper。
type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestClaimActivityStatusMachine 领取状态机（对齐桌面端）：
// CONFIRMED/CONSUMED 跳过；CLAIMED 只补 confirm 不重复 claim；ELIGIBLE+claimable
// 走 claim+confirm；ELIGIBLE 但不可领不调用上游。
func TestClaimActivityStatusMachine(t *testing.T) {
	f := &activityFake{campaigns: []map[string]any{
		campaign(1, "ELIGIBLE", true, 1000),  // 应 claim+confirm
		campaign(4, "CLAIMED", false, 4000),  // 应只 confirm
		campaign(3, "CONFIRMED", false, 1000), // 应完全跳过
		campaign(2, "ELIGIBLE", false, 4000), // 不可领，不调上游
		campaign(9, "", false, 0),            // 无资格
	}}
	g := &Gateway{upstream: newActivityTestUpstream(f)}
	ok, msg, credits, already, results := g.claimActivities(testCred())

	if !ok {
		t.Fatalf("应成功: %s", msg)
	}
	if len(f.claims) != 1 || f.claims[0] != 1 {
		t.Errorf("只应对 id=1 claim 一次，实得 %v", f.claims)
	}
	if len(f.confirms) != 2 {
		t.Errorf("应确认 id=1 与 id=4 共两次，实得 %v", f.confirms)
	}
	// 只有 id=1 产生新入账积分（id=4 是补确认，pending=0 时按 benefitAmount 计
	// 也计入 credits——它确实入账了）。
	if credits <= 0 {
		t.Errorf("应有入账积分，实得 %g", credits)
	}
	if already {
		t.Error("存在可领项时不应标记为「今日已领」")
	}
	if len(results) != 5 {
		t.Errorf("应保留全部 5 条明细，实得 %d", len(results))
	}
}

// TestClaimActivitiesAllDone 全部已领取 → already=true、零上游写调用。
func TestClaimActivitiesAllDone(t *testing.T) {
	f := &activityFake{campaigns: []map[string]any{
		campaign(1, "CONFIRMED", false, 1000),
		campaign(3, "CONSUMED", false, 1000),
	}}
	g := &Gateway{upstream: newActivityTestUpstream(f)}
	ok, _, credits, already, _ := g.claimActivities(testCred())
	if !ok || credits != 0 || !already {
		t.Errorf("全已领应 already=true：ok=%v credits=%g already=%v", ok, credits, already)
	}
	if len(f.claims) != 0 || len(f.confirms) != 0 {
		t.Errorf("全已领不应有任何写调用: claims=%v confirms=%v", f.claims, f.confirms)
	}
}

// TestClaimActivitiesSkipsNonCredit 非积分活动（实物/权益卡）不处理。
func TestClaimActivitiesSkipsNonCredit(t *testing.T) {
	c := campaign(7, "ELIGIBLE", true, 1)
	c["benefitUnit"] = "PHYSICAL"
	f := &activityFake{campaigns: []map[string]any{c}}
	g := &Gateway{upstream: newActivityTestUpstream(f)}
	ok, _, _, _, results := g.claimActivities(testCred())
	if !ok {
		t.Error("应成功返回")
	}
	if len(f.claims) != 0 {
		t.Errorf("非积分活动不应 claim: %v", f.claims)
	}
	if len(results) != 0 {
		t.Errorf("非积分活动不应出现在明细里: %+v", results)
	}
}

// TestClaimActivitiesExpired 已过期的活动跳过领取。
func TestClaimActivitiesExpired(t *testing.T) {
	c := campaign(1, "ELIGIBLE", true, 1000)
	c["extra"] = map[string]any{
		"startTime": time.Now().Add(-48 * time.Hour).Format(time.RFC3339Nano),
		"endTime":   time.Now().Add(-24 * time.Hour).Format(time.RFC3339Nano),
	}
	f := &activityFake{campaigns: []map[string]any{c}}
	g := &Gateway{upstream: newActivityTestUpstream(f)}
	_, _, _, _, results := g.claimActivities(testCred())
	if len(f.claims) != 0 {
		t.Errorf("过期活动不应 claim: %v", f.claims)
	}
	if len(results) != 1 || results[0].Msg != "活动已结束" {
		t.Errorf("应标记活动已结束: %+v", results)
	}
}

// TestClaimActivitiesUpstreamError 上游 claim 报错时该条失败但整体仍返回。
func TestClaimActivitiesUpstreamError(t *testing.T) {
	f := &activityFake{
		campaigns: []map[string]any{campaign(1, "ELIGIBLE", true, 1000)},
		claimErr:  true,
	}
	g := &Gateway{upstream: newActivityTestUpstream(f)}
	ok, msg, credits, _, results := g.claimActivities(testCred())
	if !ok {
		t.Errorf("列表成功即整体 ok（单条失败不算整体失败）: %s", msg)
	}
	if credits != 0 {
		t.Errorf("领取失败不应计入积分: %g", credits)
	}
	if len(results) != 1 || results[0].OK {
		t.Errorf("该条应标记失败: %+v", results)
	}
	if len(f.confirms) != 0 {
		t.Errorf("claim 失败不应 confirm: %v", f.confirms)
	}
}

// TestClaimActivitiesListError 列表失败 → ok=false 且消息可读。
func TestClaimActivitiesListError(t *testing.T) {
	up := &Upstream{HTTP: &http.Client{Transport: rtFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 403,
			Body:       io.NopCloser(strings.NewReader(`{"error":"forbidden"}`)),
			Request:    req,
		}, nil
	})}}
	g := &Gateway{upstream: up}
	ok, msg, _, _, _ := g.claimActivities(testCred())
	if ok {
		t.Error("列表失败应 ok=false")
	}
	if !strings.Contains(msg, "活动列表获取失败") {
		t.Errorf("消息应说明列表失败: %s", msg)
	}
}
