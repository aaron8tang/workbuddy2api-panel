// upstream_v2_test.go 2026-11-04 Qoder 国际版补齐能力的回归：
//   - 余额解析（真实 /sash/api/v2/me/usage 样本）
//   - sash campaigns 签到幂等（可领 → 已领、409 ALREADY_CLAIMED、空活动、401 可读）
package qoder

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// realUsageSample 本机 0.5.3 客户端实测响应（personal_standard）。
const realUsageSample = `{
  "displayMode": "qoder",
  "qoderUsage": {
    "userType": "personal_standard",
    "userQuota": {"total": 0, "used": 0, "remaining": 0, "percentage": 0, "unit": "credits", "expiresAt": 253402214400000},
    "addOnQuota": {"total": 1000, "used": 414, "remaining": 586, "percentage": 0.414, "unit": "credits", "expiresAt": 253402214400000},
    "totalUsagePercentage": 0.414,
    "isQuotaExceeded": false,
    "expiresAt": 253402214400000,
    "upgradeUrl": ""
  }
}`

func TestParseBalanceRealSample(t *testing.T) {
	bal, err := parseBalance([]byte(realUsageSample))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !bal.Known {
		t.Fatal("Known must be true when remaining is present")
	}
	if bal.Credit != 586 {
		t.Errorf("Credit=%v want 586", bal.Credit)
	}
	if bal.Used != 414 {
		t.Errorf("Used=%v want 414", bal.Used)
	}
	if bal.Total != 1000 {
		t.Errorf("Total=%v want 1000", bal.Total)
	}
	if bal.Percentage != 41.4 {
		t.Errorf("Percentage=%v want 41.4", bal.Percentage)
	}
	if bal.Plan != "personal_standard" || bal.Unit != "credits" || bal.Exceeded {
		t.Errorf("meta=%+v", bal)
	}
	if bal.ExpiresAt != 0 {
		t.Errorf("sentinel expiry must be hidden, got %d", bal.ExpiresAt)
	}
	if len(bal.Buckets) != 2 {
		t.Errorf("buckets=%d want 2", len(bal.Buckets))
	}
}

func TestParseBalanceUnknown(t *testing.T) {
	bal, err := parseBalance([]byte(`{"data":{"foo":1}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if bal.Known {
		t.Errorf("must stay unknown, got %+v", bal)
	}
}

func TestFetchBalanceFallsBackToLegacyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer dt-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/sash/api/v2/me/usage":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"not found"}`)
		case "/api/v2/quota/usage":
			fmt.Fprint(w, realUsageSample)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL, UserAgent: "test"}
	bal, err := c.FetchBalance(&Cred{UID: "u1", DT: "dt-1"})
	if err != nil {
		t.Fatalf("FetchBalance: %v", err)
	}
	if bal.Credit != 586 {
		t.Errorf("credit=%v", bal.Credit)
	}
}

func TestCheckinV2ClaimsAndReportsBenefit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sash/api/v1/me/campaigns":
			fmt.Fprint(w, `{"uid":"u1","showCampaign":true,"claimable":true,"campaigns":[{"campaignId":"c1","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sash/api/v1/me/campaigns/c1/claim":
			fmt.Fprint(w, `{"status":"CLAIMED","result":"CLAIMED","benefit":{"amount":100,"validity":{"days":1}}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	out, err := c.CheckinV2(map[string]string{"Authorization": "Bearer dt"})
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if !out.OK || out.Reward != 100 || out.Days != 1 {
		t.Errorf("outcome=%+v", out)
	}
}

// sash 请求必须声明桌面客户端类型 10，否则服务端恒返回空活动列表（2026-11-06 根因）。
func TestCheckinV2ForcesDesktopClientType(t *testing.T) {
	var gotList, gotClaim string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sash/api/v1/me/campaigns":
			gotList = r.Header.Get("Cosy-ClientType")
			fmt.Fprint(w, `{"uid":"u1","showCampaign":true,"claimable":true,"campaigns":[{"campaignId":"c1","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/sash/api/v1/me/campaigns/c1/claim":
			gotClaim = r.Header.Get("Cosy-ClientType")
			fmt.Fprint(w, `{"status":"CLAIMED","result":"CLAIMED"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	out, err := c.CheckinV2(map[string]string{
		"Authorization": "Bearer dt", "Cosy-ClientType": "qoder", "Cosy-MachineToken": "tok",
	})
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if !out.OK {
		t.Errorf("outcome=%+v", out)
	}
	if gotList != sashClientType || gotClaim != sashClientType {
		t.Errorf("Cosy-ClientType list=%q claim=%q, want %q", gotList, gotClaim, sashClientType)
	}
}

func TestCheckinV2AlreadyClaimedIdempotent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			fmt.Fprint(w, `{"showCampaign":true,"claimable":true,"campaigns":[{"campaignId":"c1","claimStatus":"CLAIMABLE"}]}`)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"result":"ALREADY_CLAIMED"}`)
		}
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	out, err := c.CheckinV2(nil)
	if err != nil {
		t.Fatalf("409 ALREADY_CLAIMED must be idempotent, got %v", err)
	}
	if !out.Already {
		t.Errorf("outcome=%+v", out)
	}
}

func TestCheckinV2AlreadyClaimedInList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"showCampaign":true,"claimable":false,"campaigns":[{"campaignId":"c1","claimStatus":"CLAIMED"}]}`)
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	out, err := c.CheckinV2(nil)
	if err != nil {
		t.Fatalf("claimed list must be idempotent: %v", err)
	}
	if !out.Already || out.NoClaim {
		t.Errorf("outcome=%+v", out)
	}
}

func TestCheckinV2NoCampaign(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"showCampaign":false,"claimable":false,"campaigns":[]}`)
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	out, err := c.CheckinV2(nil)
	if err != nil {
		t.Fatalf("no campaign must not error: %v", err)
	}
	if !out.NoClaim || out.OK {
		t.Errorf("outcome=%+v", out)
	}
}

func TestCheckinV2UnauthorizedReadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"message":"TOKEN_EXPIRED"}`)
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	_, err := c.CheckinV2(nil)
	if err == nil || !strings.Contains(err.Error(), "凭证已过期") {
		t.Fatalf("401 must be readable, got %v", err)
	}
}

func TestCheckinV2RateLimitedReadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	_, err := c.CheckinV2(nil)
	if err == nil || !strings.Contains(err.Error(), "风控") {
		t.Fatalf("429 must be readable, got %v", err)
	}
}

// 列表为空要按「是否携带风控头」区分阶段：缺头 → no_risk，带头 → list_empty。
func TestCheckinV2EmptyListStageByRiskHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"uid":"u1","showCampaign":false,"claimable":false,"campaignUrl":"","campaigns":[]}`)
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	out, err := c.CheckinV2(nil)
	if err != nil {
		t.Fatalf("empty list must not error: %v", err)
	}
	if out.Stage != StageNoRisk || !strings.Contains(out.Msg, "风控") {
		t.Errorf("missing risk header must be StageNoRisk, got %+v", out)
	}

	out2, err := c.CheckinV2(map[string]string{"Authorization": "Bearer dt", "Cosy-MachineToken": "tok"})
	if err != nil {
		t.Fatalf("empty list must not error: %v", err)
	}
	if out2.Stage != StageListEmpty {
		t.Errorf("with risk header must be StageListEmpty, got %+v", out2)
	}
}

// 服务端通知标记「有可领活动」但列表为空时，文案要能看出来这是服务端不下发，
// 而不是本机缺头/已领取（2026-11-06 桌面与面板口径对照的结论）。
func TestCheckinV2EmptyListWithClaimableNotice(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "notifications") {
			fmt.Fprint(w, `{"notifications":[],"hasClaimableCampaign":true,"campaignPopupUrl":"https://openapi.qoder.sh/growth-page/activity-iframe"}`)
			return
		}
		fmt.Fprint(w, `{"uid":"u1","showCampaign":false,"claimable":false,"campaigns":[]}`)
	}))
	defer srv.Close()

	c := &Client{OpenAPI: srv.URL}
	out, err := c.CheckinV2(map[string]string{"Authorization": "Bearer dt", "Cosy-MachineToken": "tok"})
	if err != nil {
		t.Fatalf("empty list must not error: %v", err)
	}
	if out.Stage != StageListEmpty || !strings.Contains(out.Msg, "hasClaimableCampaign") {
		t.Errorf("claimable notice must be surfaced, got %+v", out)
	}
}

// HTTP 失败要带阶段：401 → token_expired，429 → risk_limited。
func TestCheckinHTTPErrorStages(t *testing.T) {
	if got := StageOf(checkinHTTPError("list", 401, nil)); got != StageTokenExpired {
		t.Errorf("401 stage=%v", got)
	}
	if got := StageOf(checkinHTTPError("list", 429, nil)); got != StageRiskLimited {
		t.Errorf("429 stage=%v", got)
	}
	if got := StageOf(checkinHTTPError("list", 502, nil)); got != StageUpstreamError {
		t.Errorf("502 stage=%v", got)
	}
}

// 宿主机生成的 identity JSON 可直接被容器读取（不执行 runtime-info）。
func TestLoadIdentityFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "umid.json")
	raw := `{"machineToken":"tok-1","machineCode":"code-1","machineType":"t-1","machineId":"mid-1","expiresAt":4102444800}`
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	id, ok := loadIdentityFile(p)
	if !ok || id.MachineToken != "tok-1" || id.MachineID != "mid-1" {
		t.Fatalf("loadIdentityFile = %+v, %v", id, ok)
	}
	if _, ok := loadIdentityFile(dir); ok {
		t.Errorf("directory must not be treated as identity file")
	}
}
