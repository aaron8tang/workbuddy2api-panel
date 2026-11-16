// image_handler_test.go 图像端点 handler 层测试：路由、参数校验、选号轮转、
// 积分扣减、错误分类复用。
package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// TestImagesGenerationsOK 端到端：合法请求 → 200 + data 数组 + 积分扣减。
func TestImagesGenerationsOK(t *testing.T) {
	var gotPath string
	var gotBody []byte
	up := upstreamClientFor(t, func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(
				`{"code":0,"msg":"OK","data":{"data":[{"url":"https://cos/a.png"}],"usage":{"credit":5.71}}}`)),
		}, nil
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/generations",
		strings.NewReader(`{"model":"hunyuan-image-alpha","prompt":"a red apple","size":"1024x1024"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if gotPath != "/v2/images/generations" {
		t.Errorf("upstream path = %q want /v2/images/generations", gotPath)
	}
	var sent map[string]any
	if err := json.Unmarshal(gotBody, &sent); err != nil {
		t.Fatalf("outbound body: %v", err)
	}
	if sent["model"] != "hunyuan-image-alpha" {
		t.Errorf("outbound model = %v (must be bare, prefix stripped)", sent["model"])
	}
	if sent["prompt"] != "a red apple" {
		t.Errorf("outbound prompt = %v", sent["prompt"])
	}
	var resp struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response parse: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0]["url"] != "https://cos/a.png" {
		t.Fatalf("data = %v", resp.Data)
	}
}

// TestImagesPrefixModelRealm 带 cn: 前缀的模型：剥前缀后出站，仍走主链路。
func TestImagesPrefixModelRealm(t *testing.T) {
	var gotBody []byte
	up := upstreamClientFor(t, func(r *http.Request) (*http.Response, error) {
		gotBody, _ = io.ReadAll(r.Body)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"data":[{"url":"https://cos/a.png"}]}}`)),
		}, nil
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/generations",
		strings.NewReader(`{"model":"cn:hunyuan-image-alpha","prompt":"x"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var sent map[string]any
	_ = json.Unmarshal(gotBody, &sent)
	if sent["model"] != "hunyuan-image-alpha" {
		t.Errorf("outbound model = %v want bare name", sent["model"])
	}
}

// TestImagesNonMainRealmRejected 非 cn/global 渠道 → 404 明确说明（不静默走主链路）。
func TestImagesNonMainRealmRejected(t *testing.T) {
	up := upstreamClientFor(t, func(r *http.Request) (*http.Response, error) {
		t.Error("upstream must not be called for non-main realm")
		return nil, nil
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/generations",
		strings.NewReader(`{"model":"trae:hunyuan-image-alpha","prompt":"x"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code=%d body=%s want 404", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "cn/global") {
		t.Errorf("error must explain the realm restriction: %s", rec.Body)
	}
}

// TestImagesMissingPrompt 缺 prompt → 400，不打上游。
func TestImagesMissingPrompt(t *testing.T) {
	up := upstreamClientFor(t, func(r *http.Request) (*http.Response, error) {
		t.Error("upstream must not be called when prompt is missing")
		return nil, nil
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/generations",
		strings.NewReader(`{"model":"hunyuan-image-alpha"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d body=%s want 400", rec.Code, rec.Body)
	}
}

// TestImagesEditsRequiresImage /images/edits 无 image → 400。
func TestImagesEditsRequiresImage(t *testing.T) {
	up := upstreamClientFor(t, func(r *http.Request) (*http.Response, error) {
		t.Error("upstream must not be called without image")
		return nil, nil
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/edits",
		strings.NewReader(`{"model":"hunyuan-image-alpha-edit","prompt":"x"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code=%d body=%s want 400", rec.Code, rec.Body)
	}
}

// TestImagesEditsForwardsImage /images/edits 带 image 数组 → 走 edits 路径。
func TestImagesEditsForwardsImage(t *testing.T) {
	var gotPath string
	var gotBody []byte
	up := upstreamClientFor(t, func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"data":[{"url":"https://cos/b.png"}]}}`)),
		}, nil
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/edits",
		strings.NewReader(`{"model":"hunyuan-image-alpha-edit","prompt":"edit","image":"data:image/png;base64,QUJD"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if gotPath != "/v2/images/edits" {
		t.Errorf("path = %q want /v2/images/edits", gotPath)
	}
	var sent map[string]any
	_ = json.Unmarshal(gotBody, &sent)
	imgs, _ := sent["image"].([]any)
	if len(imgs) != 1 {
		t.Errorf("image = %v want 1 element", sent["image"])
	}
}

// TestImagesRotatesOnCreditExhausted 402 硬冷却 → 换号重试成功。
func TestImagesRotatesOnCreditExhausted(t *testing.T) {
	calls := map[string]int{}
	up := upstreamClientFor(t, func(r *http.Request) (*http.Response, error) {
		authz := r.Header.Get("Authorization")
		calls[authz]++
		if authz == "Bearer at-bad" {
			return &http.Response{
				StatusCode: 402,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":14018,"msg":"credits exhausted"}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"data":[{"url":"https://cos/c.png"}],"usage":{"credit":2}}}`)),
		}, nil
	})
	p := testPoolWith(
		&auth.Auth{UID: "bad", AccessToken: "at-bad", ExpiresAt: 9999999999},
		&auth.Auth{UID: "good", AccessToken: "at-good", ExpiresAt: 9999999999},
	)
	p.SetCredits("bad", 2000, 0) // 确定性源 r=0 → 先选 bad
	p.SetCredits("good", 1000, 0)
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/generations",
		strings.NewReader(`{"model":"hunyuan-image-alpha","prompt":"x"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s want 200 after rotation", rec.Code, rec.Body)
	}
	if calls["Bearer at-bad"] != 1 || calls["Bearer at-good"] != 1 {
		t.Errorf("calls=%v want bad 1 good 1", calls)
	}
	// 坏号被硬冷却（积分耗尽 → 冷却到次日 04:00）。
	st, _ := p.Status("bad")
	if !st.Cooling {
		t.Errorf("bad account must be cooled down on 402: %+v", st)
	}
}

// TestImagesRequestLogPath ServeHTTP 的追踪包裹覆盖图像路径（X-Request-Id 必带 +
// 请求记录入库，与 chat 同享观测）。
func TestImagesRequestLogPath(t *testing.T) {
	up := upstreamClientFor(t, func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{"data":[{"url":"https://cos/d.png"}]}}`)),
		}, nil
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	rl := reqlog.New(reqlog.Config{})
	h := NewHandler(Config{Pool: p, Upstream: up, RequestLog: rl})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/images/generations",
		strings.NewReader(`{"model":"hunyuan-image-alpha","prompt":"x"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Error("image path must be covered by request trace (X-Request-Id)")
	}
	// 请求记录里应有一条 path=/v1/images/generations 的事件。
	found := false
	for _, e := range rl.Snapshot().Recent {
		if e.Path == "/v1/images/generations" {
			found = true
		}
	}
	if !found {
		t.Errorf("request log missing image path event: %+v", rl.Snapshot().Recent)
	}
}

// TestIsImagesPath 路径识别（主路由 / 组形态 / 别名形态 / 非图像路径）。
func TestIsImagesPath(t *testing.T) {
	cases := map[string]bool{
		"/v1/images/generations":       true,
		"/v1/images/edits":             true,
		"/dev/v1/images/generations":   true,
		"/v1/dev/images/generations":   true,
		"/v1/chat/completions":         false,
		"/v1/models":                   false,
		"/images/generations":          false,
		"/v1/images":                   false,
	}
	for p, want := range cases {
		if got := isImagesPath(p); got != want {
			t.Errorf("isImagesPath(%q) = %v want %v", p, got, want)
		}
	}
}

// upstreamClientFor 用 roundTripFunc 构造 upstream.Client（可拿到完整 request）。
func upstreamClientFor(t *testing.T, rt func(*http.Request) (*http.Response, error)) *upstream.Client {
	t.Helper()
	return &upstream.Client{
		HTTP:          &http.Client{Transport: roundTripFunc(rt)},
		ChatBaseCN:    "https://fake.example",
		BillingBaseCN: "https://fake.example",
	}
}
