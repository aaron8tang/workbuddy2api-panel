package qodercn

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/batchgate"
	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
)

// checkinTestServer 模拟 sash campaigns：列表返回 CLAIMABLE，claim 返回 CLAIMED。
func checkinTestServer(t *testing.T, calls *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch {
		case strings.Contains(r.URL.Path, "/deviceToken/refresh"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"dt-new","refresh_token":"drt-new","expires_in":3600000}`))
		case strings.Contains(r.URL.Path, "/me/campaigns") && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"uid":"u1","campaigns":[{"campaignId":"c1","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE"}]}`))
		case strings.Contains(r.URL.Path, "/claim") && r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"CLAIMED","benefit":{"amount":100}}`))
		case strings.Contains(r.URL.Path, "/quota"):
			_, _ = w.Write([]byte(`{"data":{"total":1000,"used":100}}`))
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestCheckinAllLogsPerAccountAndSummary 契约：CheckinAll 批内逐账号实时落一行
// 明细日志（时间戳 = 真实调用时刻），CheckinLogLines 只返回单行摘要——
// 2026-11-14 整改「整批攒最后输出，同秒时间戳被误读成并发签到」。
func TestCheckinAllLogsPerAccountAndSummary(t *testing.T) {
	stagger.SetTestFactor(0)
	defer stagger.SetTestFactor(1)
	var calls atomic.Int64
	srv := checkinTestServer(t, &calls)
	defer srv.Close()

	uids := []string{"uid-qa", "uid-qb", "uid-qc"}
	accts := make([]*cosy.Account, 0, len(uids))
	for _, uid := range uids {
		cr := &Cred{UID: uid, Nickname: uid, DT: "dt-x", DRT: "drt-x", DTExpiresAt: time.Now().Add(time.Hour).Unix()}
		accts = append(accts, cosy.NewAccount(uid, uid, cosy.Fingerprint{}, cr))
	}
	p := cosy.NewPool("")
	p.SyncToDir(accts)
	g := &Gateway{cfg: Config{Pool: p, Upstream: &Client{Base: srv.URL, HTTP: srv.Client()}}}

	results := g.CheckinAll()
	if len(results) != len(uids) {
		t.Fatalf("results = %d, want %d", len(results), len(uids))
	}
	for _, r := range results {
		if !r.OK {
			t.Fatalf("account %s not OK: %+v", r.UID, r)
		}
	}
	// 摘要契约：单行、含完成数与计数。
	lines := checkinSummaryLines(results)
	if len(lines) != 1 || !strings.Contains(lines[0], "完成 3 账号：成功 3") {
		t.Fatalf("summary = %v", lines)
	}
}

// TestCheckinAllBusySkips 渠道闸门被占时整批跳过（nil），不发起任何上游调用。
func TestCheckinAllBusySkips(t *testing.T) {
	stagger.SetTestFactor(0)
	defer stagger.SetTestFactor(1)
	var calls atomic.Int64
	srv := checkinTestServer(t, &calls)
	defer srv.Close()

	p := cosy.NewPool("")
	cr := &Cred{UID: "uid-busy", Nickname: "b", DT: "dt-x", DRT: "drt-x", DTExpiresAt: time.Now().Add(time.Hour).Unix()}
	p.SyncToDir([]*cosy.Account{cosy.NewAccount(cr.UID, cr.Nickname, cosy.Fingerprint{}, cr)})
	g := &Gateway{cfg: Config{Pool: p, Upstream: &Client{Base: srv.URL, HTTP: srv.Client()}}}

	// 占住闸门模拟「另一批在跑」。
	ok, _ := g.checkin.TryAcquire(batchgate.Hold{Name: "test-busy", Checkin: true})
	if !ok {
		t.Fatal("failed to hold gate in test")
	}
	defer g.checkin.Release()
	if res := g.CheckinAll(); res != nil {
		t.Fatalf("busy run should return nil, got %v", res)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0", got)
	}
}
