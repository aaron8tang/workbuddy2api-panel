package scheduler

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
	"github.com/linguo2625469/workbuddy2api-panel/internal/trae/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/trae/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/trae/upstream"
)

// TestMain 关闭账号间错峰等待：单测多账号用例吃不起 3s+ 的真实延迟。
func TestMain(m *testing.M) {
	stagger.SetTestFactor(0)
	os.Exit(m.Run())
}

// fakeHost 假 upstream 的占位 host：RoundTrip 不真正发网络请求，URL 仅用于路由。
const fakeHost = "http://fake.trae.test"

func TestNextFire(t *testing.T) {
	loc := time.Local
	now := time.Date(2026, 7, 27, 10, 0, 0, 0, loc)
	next := nextFire(now, []int{9, 21})
	if next.Hour() != 21 || next.Day() != 27 {
		t.Errorf("next=%v want 21:00 same day", next)
	}
	now = time.Date(2026, 7, 27, 22, 0, 0, 0, loc)
	next = nextFire(now, []int{9, 21})
	if next.Hour() != 9 || next.Day() != 28 {
		t.Errorf("next=%v want 09:00 next day", next)
	}
	now = time.Date(2026, 7, 27, 9, 0, 0, 0, loc)
	next = nextFire(now, []int{9})
	if next.Day() != 28 {
		t.Errorf("exact match should roll to next day: %v", next)
	}
}

func TestNextFireMergesSchedules(t *testing.T) {
	now := time.Date(2026, 7, 27, 20, 0, 0, 0, time.Local)
	next := nextFire(now, []int{9, 21, 22})
	if next.Hour() != 21 {
		t.Errorf("next=%v want 21 (earliest of 21/22)", next)
	}
}

// fakeUpstream 同时模拟 checkin/ent_usage/refresh。
// 用自定义 RoundTripper 在内存内应答，不绑定任何真实端口
// （本沙箱对绑 listener 的 httptest.Server.Close 会挂死）。
type fakeUpstream struct {
	checkinCalls   atomic.Int32
	claimCalls     atomic.Int32
	refreshCalls   atomic.Int32
	resourceRemain int64

	// 非空时按调用序覆盖默认响应；返回 false 回落默认行为。
	onStatus  func(call int32, w http.ResponseWriter) bool
	onClaim   func(call int32, w http.ResponseWriter) bool
	onRefresh func(call int32, w http.ResponseWriter) bool
}

func (f *fakeUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	switch {
	case strings.HasSuffix(req.URL.Path, "/checkin_credits/status"):
		call := f.checkinCalls.Add(1)
		if f.onStatus == nil || !f.onStatus(call, rec) {
			rec.WriteString(`{"checked_in":false,"credits":200,"enable":true}`)
		}
	case strings.HasSuffix(req.URL.Path, "/checkin_credits/claim"):
		call := f.claimCalls.Add(1)
		if f.onClaim == nil || !f.onClaim(call, rec) {
			rec.WriteString(`{"code":0,"message":"success"}`)
		}
	case strings.HasSuffix(req.URL.Path, "/ide_user_ent_usage"):
		rec.WriteString(`{"is_credits_billing":true,"user_entitlement_pack_list":[{"entitlement_base_info":{"quota":{"credits_limit":` +
			jsonI64(f.resourceRemain) + `}}}]}`)
	case strings.HasSuffix(req.URL.Path, "/ExchangeToken"):
		call := f.refreshCalls.Add(1)
		if f.onRefresh == nil || !f.onRefresh(call, rec) {
			rec.WriteString(`{"Result":{"Token":"newat","RefreshToken":"newrt","TokenExpireAt":1999999999,"TokenExpireDuration":1209600}}`)
		}
	default:
		rec.Code = http.StatusNotFound
		rec.WriteString("not found: " + req.URL.Path)
	}
	return &http.Response{
		StatusCode: rec.Code,
		Status:     http.StatusText(rec.Code),
		Header:     rec.Header(),
		Body:       io.NopCloser(bytes.NewReader(rec.Body.Bytes())),
		Request:    req,
	}, nil
}

func jsonI64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// client 构造指向 fake 的 upstream 客户端（无真实网络）。
func (f *fakeUpstream) client() *upstream.Client {
	return &upstream.Client{
		HTTP:      &http.Client{Transport: f},
		AgentHost: fakeHost,
		UgHost:    fakeHost,
		OAuthHost: fakeHost,
		ClientID:  upstream.ClientID,
	}
}

func newTestScheduler(f *fakeUpstream, p *pool.Pool) *Scheduler {
	return New(Config{
		Pool:         p,
		Upstream:     f.client(),
		CheckinHour:  9,
		RefreshHours: []int{3},
		RefreshSkew:  time.Hour,
	})
}

func TestRunCheckinReenablesCoolingAccount(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999}
	p.Add(a)
	p.Cooldown("u1", pool.CoolPlan, time.Hour, "plan limit")

	s := newTestScheduler(f, p)
	s.RunCheckinNow()
	if f.checkinCalls.Load() != 1 {
		t.Errorf("checkin status calls=%d", f.checkinCalls.Load())
	}
	if f.claimCalls.Load() != 1 {
		t.Errorf("claim calls=%d", f.claimCalls.Load())
	}
	st, _ := p.Status("u1")
	if st.Cooling {
		t.Errorf("account should be reenabled after checkin with credits: %+v", st)
	}
	if st.Credits != 500 {
		t.Errorf("credits=%d want 500", st.Credits)
	}
}

func TestRunCheckinSkipsDisabled(t *testing.T) {
	f := &fakeUpstream{}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.Disable("u1", "session dead")

	s := newTestScheduler(f, p)
	s.RunCheckinNow()
	if f.checkinCalls.Load() != 0 {
		t.Errorf("disabled account should be skipped, calls=%d", f.checkinCalls.Load())
	}
}

func TestRunRefreshRefreshesTokens(t *testing.T) {
	f := &fakeUpstream{}

	p := pool.New("")
	a := &auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 1, ApiHost: fakeHost}
	p.Add(a)

	s := newTestScheduler(f, p)
	s.RunRefreshNow()
	if f.refreshCalls.Load() != 1 {
		t.Errorf("refresh calls=%d", f.refreshCalls.Load())
	}
	if a.AccessToken != "newat" {
		t.Errorf("token not updated: %s", a.AccessToken)
	}
}

func TestRunRefreshSkipsFreshToken(t *testing.T) {
	f := &fakeUpstream{}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "fresh", RefreshToken: "rt", ExpiresAt: 9999999999, ApiHost: fakeHost})

	s := newTestScheduler(f, p)
	s.RunRefreshNow()
	if f.refreshCalls.Load() != 0 {
		t.Errorf("fresh token should not refresh, calls=%d", f.refreshCalls.Load())
	}
}

// TestRunCreditsProactivelyRefreshesExpiringToken 覆盖积分环的主动续期
// （2026-10-26 jinkun 实案收口）：token 落在 RefreshSkew 窗口内的账号，走积分
// 刷新（手动/定时/签到后共用 refreshCredits）时直接预续期，不再等 3 点唯一
// 预刷新 slot；窗口外的账号不受影响。
func TestRunCreditsProactivelyRefreshesExpiringToken(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}

	p := pool.New("")
	// u1：30 分钟后过期，落在 newTestScheduler 的 RefreshSkew（1h）窗口内 → 预续期。
	a1 := &auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: time.Now().Add(30 * time.Minute).Unix(), ApiHost: fakeHost}
	p.Add(a1)
	// u2：远未过期 → 不触发。
	a2 := &auth.Auth{UID: "u2", AccessToken: "fresh", RefreshToken: "rt", ExpiresAt: 9999999999, ApiHost: fakeHost}
	p.Add(a2)

	s := newTestScheduler(f, p)
	s.RunCreditsNow()
	if f.refreshCalls.Load() != 1 {
		t.Errorf("只有窗口内账号应预续期一次，calls=%d", f.refreshCalls.Load())
	}
	if a1.AccessToken != "newat" {
		t.Errorf("u1 token 未续期: %s", a1.AccessToken)
	}
	if a2.AccessToken != "fresh" {
		t.Errorf("u2 token 不应被动: %s", a2.AccessToken)
	}
	// 预续期后 EntPacks 照常拉明细并驱动解冻/校准。
	st, _ := p.Status("u1")
	if st.Credits != 500 {
		t.Errorf("u1 credits=%d want 500", st.Credits)
	}
}

func TestRunRefreshSessionDeadDisables(t *testing.T) {
	f := &fakeUpstream{
		onRefresh: func(call int32, w http.ResponseWriter) bool {
			w.WriteHeader(401)
			w.Write([]byte(`{"code":20101,"msg":"login required"}`))
			return true
		},
	}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 1, ApiHost: fakeHost})

	s := New(Config{Pool: p, Upstream: f.client()})
	s.RunRefreshNow()
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Errorf("should disable session-dead account: %+v", st)
	}
}

func TestRunCheckinRotatesDeviceOnRateLimit(t *testing.T) {
	f := &fakeUpstream{
		resourceRemain: 500,
		onClaim: func(call int32, w http.ResponseWriter) bool {
			w.Write([]byte(`{"code":9074,"message":"too many users"}`))
			return true
		},
	}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := newTestScheduler(f, p)
	s.RunCheckinNow()
	if f.claimCalls.Load() != 1 {
		t.Fatalf("claim calls=%d want exactly 1 (no immediate retry on 9074)", f.claimCalls.Load())
	}
	if g := p.CheckinGeneration("u1"); g != 1 {
		t.Errorf("generation=%d want 1 after 9074 rotation", g)
	}
}

func TestRunCheckinKeepsGenerationWhenCheckedIn(t *testing.T) {
	f := &fakeUpstream{
		onStatus: func(call int32, w http.ResponseWriter) bool {
			w.Write([]byte(`{"checked_in":true,"credits":200,"enable":true}`))
			return true
		},
	}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	p.BumpCheckinGeneration("u1")
	p.BumpCheckinGeneration("u1")
	s := newTestScheduler(f, p)
	s.RunCheckinNow()
	if g := p.CheckinGeneration("u1"); g != 2 {
		t.Errorf("generation=%d want 2 (upstream keeps generation, only backoff retires)", g)
	}
	if f.claimCalls.Load() != 0 {
		t.Errorf("claim calls=%d want 0 when already checked in", f.claimCalls.Load())
	}
}

func TestRunCheckinStatusRateLimitedRotates(t *testing.T) {
	f := &fakeUpstream{
		onStatus: func(call int32, w http.ResponseWriter) bool {
			if call == 1 {
				w.Write([]byte(`{"code":9074,"message":"too many users"}`))
				return true
			}
			return false // 第二次走默认：checked_in:false → 继续领
		},
	}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := New(Config{Pool: p, Upstream: f.client(), CheckinHour: 9, RefreshHours: []int{3}, RefreshSkew: time.Hour})
	s.RunCheckinNow()
	if g := p.CheckinGeneration("u1"); g != 1 {
		t.Errorf("generation=%d want 1 after status-9074 rotation", g)
	}
	if f.claimCalls.Load() != 1 {
		t.Errorf("claim calls=%d want 1 (retry with rotated id)", f.claimCalls.Load())
	}
}

func TestRunCheckinRetriesDueAccount(t *testing.T) {
	f := &fakeUpstream{resourceRemain: 500}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := newTestScheduler(f, p)
	s.RunCheckinRetries()
	if f.claimCalls.Load() != 0 {
		t.Fatalf("no due retry must not claim, calls=%d", f.claimCalls.Load())
	}
	p.NoteCheckinRateLimited("u1")
	// 人为将退避截止提前到过去，模拟到达重试时间（避免测试 sleep）。
	p.SetCheckinRetryAfterForTest("u1", time.Now().Add(-time.Second))
	s.RunCheckinRetries()
	if f.claimCalls.Load() != 1 {
		t.Fatalf("due retry must claim once, calls=%d", f.claimCalls.Load())
	}
	if p.CheckinRetryDue("u1") {
		t.Fatal("successful retry must clear backoff")
	}
}

func TestRunCheckinRefreshesRevokedTokenOnce(t *testing.T) {
	f := &fakeUpstream{
		onStatus: func(call int32, w http.ResponseWriter) bool {
			if call == 1 {
				w.WriteHeader(401)
				w.Write([]byte(`{"code":1001,"message":"login required"}`))
				return true
			}
			w.Write([]byte(`{"checked_in":true,"credits":200,"enable":true}`))
			return true
		},
	}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "old", RefreshToken: "rt", ExpiresAt: 9999999999, ApiHost: fakeHost})
	s := New(Config{Pool: p, Upstream: f.client(), CheckinHour: 9, RefreshHours: []int{3}, RefreshSkew: time.Hour})
	s.RunCheckinNow()
	if f.refreshCalls.Load() != 1 {
		t.Errorf("refresh calls=%d want exactly 1", f.refreshCalls.Load())
	}
	if f.checkinCalls.Load() != 2 {
		t.Errorf("status calls=%d want 2 (fail + retry)", f.checkinCalls.Load())
	}
	if st, _ := p.Status("u1"); st.Disabled {
		t.Errorf("revoked-but-refreshable account must not be disabled: %+v", st)
	}
}

func TestRunCheckinPinnedDeviceNeverRotates(t *testing.T) {
	t.Setenv("TRAE_CHECKIN_DEVICE_ID", "pinned-device-1")
	f := &fakeUpstream{
		resourceRemain: 500,
		onClaim: func(call int32, w http.ResponseWriter) bool {
			w.Write([]byte(`{"code":9074,"message":"too many users"}`))
			return true
		},
	}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	s := newTestScheduler(f, p)
	s.RunCheckinNow()
	if g := p.CheckinGeneration("u1"); g != 0 {
		t.Errorf("generation=%d want 0 (pinned device must not rotate)", g)
	}
}
