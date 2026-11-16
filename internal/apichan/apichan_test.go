package apichan

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func mkChan(id, name, model string, enabled bool) Channel {
	c := Channel{ID: id, Name: name, BaseURL: "http://127.0.0.1:1", Model: model}
	if !enabled {
		c.Enabled = &enabled
	}
	return c
}

func TestValidate(t *testing.T) {
	ok := []Channel{
		{ID: "a", Name: "one", BaseURL: "https://api.x.com/v1/", Model: "m1"},
		{Name: "two", BaseURL: "http://api.y.com", APIKey: " sk-1 ", Model: " m2 "},
	}
	if err := Validate(ok); err != nil {
		t.Fatalf("valid list rejected: %v", err)
	}
	if ok[0].BaseURL != "https://api.x.com/v1" || ok[1].APIKey != "sk-1" || ok[1].ID == "" {
		t.Fatalf("Normalize/NewID not applied: %+v %+v", ok[0], ok[1])
	}
	bad := [][]Channel{
		{{Name: "one", BaseURL: "https://x.com", Model: "m"}, {ID: "b", Name: "one", BaseURL: "https://y.com", Model: "m"}},
		{{Name: "one", Model: "m"}},
		{{Name: "one", BaseURL: "ftp://x.com", Model: "m"}},
		{{Name: "one", BaseURL: "https://x.com"}},
	}
	for i, b := range bad {
		if err := Validate(b); err == nil {
			t.Fatalf("case %d expected error", i)
		}
	}
}

func TestCandidatesRotationAndCooldown(t *testing.T) {
	r := NewRegistry([]Channel{
		mkChan("a", "A", "m", true),
		mkChan("b", "B", "m", true),
		mkChan("c", "C", "m", false), // 停用
		mkChan("d", "D", "other", true),
	})
	// 轮转：两次取候选，起点应错开（a,b / b,a）。
	c1 := r.candidates("m")
	c2 := r.candidates("m")
	if len(c1) != 2 || len(c2) != 2 {
		t.Fatalf("want 2 candidates each, got %d/%d", len(c1), len(c2))
	}
	if c1[0].ID == c2[0].ID && c1[1].ID == c2[1].ID {
		t.Fatalf("round-robin cursor not rotating: %v / %v", ids(c1), ids(c2))
	}
	// 冷却：fail A 后 A 垫底（B 在前）。
	r.markFail("a")
	c3 := r.candidates("m")
	if c3[0].ID != "b" || c3[len(c3)-1].ID != "a" {
		t.Fatalf("cooling channel should be last, got %v", ids(c3))
	}
	// 兜底：冷却渠道仍在候选里（fresh 全挂后兜底一试）。
	if len(c3) != 2 {
		t.Fatalf("cooling channel dropped from candidates: %v", ids(c3))
	}
	// 成功清零。
	r.markSuccess("a")
	if st := r.cool["a"]; st != nil {
		t.Fatalf("markSuccess should clear cooldown, got %+v", st)
	}
	// 指数退避封顶。
	r.markFail("a")
	r.markFail("a")
	r.markFail("a")
	d := r.markFail("a")
	if d != cooldownBase<<3 {
		t.Fatalf("4th failure backoff = %v, want %v", d, cooldownBase<<3)
	}
	for i := 0; i < 20; i++ {
		if got := r.markFail("a"); got > cooldownMax {
			t.Fatalf("backoff exceeded cap: %v", got)
		}
	}
	// Replace：删除的渠道冷却状态被清理，仍存在的保留。
	r.Replace([]Channel{mkChan("a", "A", "m", true)})
	if _, ok := r.cool["a"]; !ok {
		t.Fatal("cooldown for surviving ID should be kept")
	}
	r.Replace([]Channel{mkChan("b", "B", "m", true)})
	if _, ok := r.cool["a"]; ok {
		t.Fatal("cooldown for removed channel should be dropped")
	}
}

func ids(cs []Channel) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.ID
	}
	return out
}

// TestChatCompletionsFailover 端到端：首个渠道 500 → 冷却并切第二个 → 200 透传。
func TestChatCompletionsFailover(t *testing.T) {
	var firstHits int
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstHits++
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// 校验出站形态：Bearer + 改写后的 model。
		if got := req.Header.Get("Authorization"); got != "Bearer sk-good" {
			t.Errorf("outbound Authorization = %q", got)
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		if body.Model != "m1" {
			t.Errorf("outbound model = %q, want m1", body.Model)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer good.Close()

	r := NewRegistry([]Channel{
		{ID: "a", Name: "bad", BaseURL: bad.URL, APIKey: "sk-bad", Model: "m1"},
		{ID: "b", Name: "good", BaseURL: good.URL, APIKey: "sk-good", Model: "m1"},
	})
	w := httptest.NewRecorder()
	body := strings.NewReader(`{"model":"api:m1","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	var accounts []string
	r.ChatCompletions(w, req, "m1", func(uid, nick string) { accounts = append(accounts, nick) }, nil)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if firstHits != 1 {
		t.Fatalf("bad channel hit %d times, want 1", firstHits)
	}
	if len(accounts) != 2 || accounts[0] != "bad" || accounts[1] != "good" {
		t.Fatalf("onAccount sequence = %v", accounts)
	}
	// bad 已进冷却：下一次请求只剩 good（无切换日志也应有 200 且 bad 不再被击中）。
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"api:m1","messages":[{"role":"user","content":"hi"}]}`))
	r.ChatCompletions(w2, req2, "m1", nil, nil)
	if w2.Code != http.StatusOK || firstHits != 1 {
		t.Fatalf("cooldown not honored: status=%d hits=%d", w2.Code, firstHits)
	}
	// 未知模型 404。
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"api:nope","messages":[]}`))
	r.ChatCompletions(w3, req3, "nope", nil, nil)
	if w3.Code != http.StatusNotFound {
		t.Fatalf("unknown model status = %d", w3.Code)
	}
}

func TestMaskKey(t *testing.T) {
	cases := map[string]string{
		"":            "",
		"short":       "****",
		"12345678":    "****",
		"sk-abcdef12": "sk-a****ef12",
	}
	for in, want := range cases {
		if got := MaskKey(in); got != want {
			t.Errorf("MaskKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestTierOf 档位解析：按模型名词元命中 lite/flash/pro/max，取最大档；未知命名
// 归基座档；"|effort" 后缀属思考强度、不参与档位。
func TestTierOf(t *testing.T) {
	cases := map[string]int{
		"glm-5.3-lite":   TierLite,
		"glm-5.3-flash":  TierFlash,
		"glm-5.3":        TierBase,
		"glm-5.3-pro":    TierPro,
		"glm-5.3-max":    TierMax,
		"GLM-5.3-MAX":    TierMax,
		"qwen_lite_2":    TierLite,
		"hy4-preview":    TierBase, // 未知关键字（preview）归基座，不冒充高档
		"gpt-4o-mini":    TierBase,
		"glm-5.3|max":    TierBase, // effort 后缀不是价格档位
		"xxx-flash-max":  TierMax,  // 多关键字取最大档
		"xxx-lite-flash": TierFlash,
		"":               TierBase,
	}
	for in, want := range cases {
		if got := TierOf(in); got != want {
			t.Errorf("TierOf(%q) = %d, want %d", in, got, want)
		}
	}
	for tier, want := range map[int]string{
		TierLite: "lite", TierFlash: "flash", TierBase: "base", TierPro: "pro", TierMax: "max",
	} {
		if got := TierName(tier); got != want {
			t.Errorf("TierName(%d) = %q, want %q", tier, got, want)
		}
	}
}

// TestChatCompletionsAutoEscalation 档位升档链：
//  1. lite 全部候选 500 → 自动升到 flash（200 透传）；
//  2. 显式点名 lite（单模型）不升档：冷却兜底仍试 lite 一次，返回错误，flash 不被击中；
//  3. 整链全失败 → 502，且各档都被尝试。
func TestChatCompletionsAutoEscalation(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	mkSrv := func(tag string, code int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			mu.Lock()
			hits[tag]++
			mu.Unlock()
			if code >= 400 {
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
		}))
	}
	badLite := mkSrv("lite", 500)
	defer badLite.Close()
	goodFlash := mkSrv("flash", 200)
	defer goodFlash.Close()
	badA := mkSrv("a", 500)
	defer badA.Close()
	badB := mkSrv("b", 500)
	defer badB.Close()

	hitCount := func(tag string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[tag]
	}
	req := func(model string) *http.Request {
		return httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	}

	r := NewRegistry([]Channel{
		{ID: "l", Name: "lite", BaseURL: badLite.URL, Model: "m-lite"},
		{ID: "f", Name: "flash", BaseURL: goodFlash.URL, Model: "m-flash"},
	})
	// 1) 升档。
	w := httptest.NewRecorder()
	r.ChatCompletionsAuto(w, req("m-lite"), []string{"m-lite", "m-flash"}, nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("escalate: status = %d, body=%s", w.Code, w.Body.String())
	}
	if hitCount("lite") != 1 || hitCount("flash") != 1 {
		t.Fatalf("hits lite=%d flash=%d, want 1/1", hitCount("lite"), hitCount("flash"))
	}
	// 2) 显式点名 lite：不升档（flash 不被击中）。
	w2 := httptest.NewRecorder()
	r.ChatCompletions(w2, req("m-lite"), "m-lite", nil, nil)
	if w2.Code != http.StatusInternalServerError {
		t.Fatalf("explicit lite: status = %d, want 500 (body=%s)", w2.Code, w2.Body.String())
	}
	if hitCount("flash") != 1 {
		t.Fatalf("explicit model escalated to flash: hits=%d", hitCount("flash"))
	}
	// 3) 全链失败 → 502。
	r2 := NewRegistry([]Channel{
		{ID: "a", Name: "a", BaseURL: badA.URL, Model: "m-a"},
		{ID: "b", Name: "b", BaseURL: badB.URL, Model: "m-b"},
	})
	w3 := httptest.NewRecorder()
	r2.ChatCompletionsAuto(w3, req("m-a"), []string{"m-a", "m-b"}, nil, nil)
	if w3.Code != http.StatusInternalServerError {
		t.Fatalf("all fail: status = %d, body=%s", w3.Code, w3.Body.String())
	}
	if hitCount("a") != 1 || hitCount("b") != 1 {
		t.Fatalf("all-fail hits a=%d b=%d, want 1/1", hitCount("a"), hitCount("b"))
	}
}
func TestModelsAndServable(t *testing.T) {
	r := NewRegistry([]Channel{
		mkChan("a", "A", "m1", true),
		mkChan("b", "B", "m1", true),  // 同模型去重
		mkChan("c", "C", "m2", false), // 停用不计
	})
	if got := r.Models(); len(got) != 1 || got[0] != "m1" {
		t.Fatalf("Models = %v", got)
	}
	if !r.Servable() || !r.HasModel("m1") || r.HasModel("m2") {
		t.Fatal("Servable/HasModel wrong")
	}
	entries := r.ModelEntries()
	if len(entries) != 1 || entries[0]["id"] != "api:m1" {
		t.Fatalf("ModelEntries = %v", entries)
	}
	// 全停用 → 不可服务。
	r.Replace([]Channel{mkChan("a", "A", "m1", false)})
	if r.Servable() || r.HasModel("m1") {
		t.Fatal("disabled-only registry should not be servable")
	}
	_ = time.Now
}
