package server

// route_bare_test.go 裸模型名跨渠道路由测试：
//   - 裸名索引条目提取（id 剥前缀 + upstream_key）
//   - /v1 主路径：裸名非 cn 模型且有渠道提供 → 直接派发该渠道（cn 零出站）
//   - /v1 主路径：全渠道都无此模型 → 落 cn 主池拿上游原始错误（零回归）
//   - 渠道全停用 → 派发落空回 cn
//   - 组内多渠道同名裸名 → 按 groupModelPriority 择优（api 已知倍率 0 排在
//     cn 未知倍率之前）；无候选可服务回落 CanonicalOf；显式前缀点名严格命中

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/apichan"
	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/modelgroup"
)

func TestBareNamesOfEntry(t *testing.T) {
	got := bareNamesOfEntry("qoder", map[string]any{
		"id": "qoder:GLM-5.3-Flash", "upstream_key": "glm-5.3-flash",
	})
	if len(got) != 2 || got[0] != "GLM-5.3-Flash" || got[1] != "glm-5.3-flash" {
		t.Fatalf("bareNamesOfEntry = %v", got)
	}
	// 无 upstream_key 的渠道（如 doubao）只出 id 剥前缀一个名字。
	got2 := bareNamesOfEntry("doubao", map[string]any{"id": "doubao:doubao"})
	if len(got2) != 1 || got2[0] != "doubao" {
		t.Fatalf("bareNamesOfEntry doubao = %v", got2)
	}
}

// TestBareRouteToApichan 裸名非 cn 模型 → 派发到提供它的 api 渠道；cn 主链路零出站。
func TestBareRouteToApichan(t *testing.T) {
	var gotModel string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var peek struct {
			Model string `json:"model"`
		}
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &peek)
		}
		gotModel = peek.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer apiSrv.Close()

	up := newRecordUpstream(t)
	reg := apichan.NewRegistry([]apichan.Channel{{
		ID: "c1", Name: "third", BaseURL: apiSrv.URL, Model: "test-bare-model",
	}})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up.up,
		APIChan:  reg,
	})

	rec := postChat(h, "/v1/chat/completions", `{"model":"test-bare-model","messages":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("bare route: got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hi") {
		t.Fatalf("响应体缺失渠道回包: %s", rec.Body.String())
	}
	if gotModel != "test-bare-model" {
		t.Fatalf("api 渠道收到的模型 = %q", gotModel)
	}
	// cn 主链路零出站：裸名路由必须发生在主池选号之前。
	if _, models, _ := up.snapshot(); len(models) != 0 {
		t.Fatalf("cn 主链路不应有出站，实际 %v", models)
	}
}

// TestBareRouteFallsToCN 全渠道都无此模型（索引未命中）→ 落 cn 主池出站，拿上游原始行为。
func TestBareRouteFallsToCN(t *testing.T) {
	up := newRecordUpstream(t)
	reg := apichan.NewRegistry([]apichan.Channel{{
		ID: "c1", Name: "third", BaseURL: "https://fake.example", Model: "test-bare-model",
	}})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up.up,
		APIChan:  reg,
	})
	rec := postChat(h, "/v1/chat/completions", `{"model":"glm-5.2","messages":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("cn 老路径: got %d body=%s", rec.Code, rec.Body.String())
	}
	_, models, _ := up.snapshot()
	if len(models) == 0 || models[0] != "glm-5.2" {
		t.Fatalf("cn 主链路应收到 glm-5.2 出站，实际 %v", models)
	}
}

// TestBareRouteDisabledChannel 渠道全停用 → 派发落空（servable 门控），回落 cn。
func TestBareRouteDisabledChannel(t *testing.T) {
	up := newRecordUpstream(t)
	off := false
	reg := apichan.NewRegistry([]apichan.Channel{{
		ID: "c1", Name: "third", BaseURL: "https://fake.example",
		Model: "test-bare-model", Enabled: &off,
	}})
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up.up,
		APIChan:  reg,
	})
	rec := postChat(h, "/v1/chat/completions", `{"model":"test-bare-model","messages":[]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("回落 cn: got %d body=%s", rec.Code, rec.Body.String())
	}
	_, models, _ := up.snapshot()
	if len(models) == 0 || models[0] != "test-bare-model" {
		t.Fatalf("cn 主链路应收到 test-bare-model 出站，实际 %v", models)
	}
}

// TestGroupCanonicalByPriority 组内多渠道同名裸名的优先级择优与回落。
func TestGroupCanonicalByPriority(t *testing.T) {
	reg := apichan.NewRegistry([]apichan.Channel{{
		ID: "c1", Name: "third", BaseURL: "https://fake.example", Model: "shared-m",
	}})
	g := &modelgroup.Group{Name: "dev", Models: []string{"cn:shared-m", "api:shared-m"}}

	// api 条目合成倍率 0（已知）排在 cn 未知倍率之前，且 api 渠道可服务 → api 胜出。
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		APIChan:  reg,
		Upstream: newRecordUpstream(t).up,
	})
	if canon := h.groupCanonicalByPriority(g, "shared-m", "shared-m"); canon != "api:shared-m" {
		t.Fatalf("裸名择优 = %q, want api:shared-m", canon)
	}
	// 显式带前缀点名：严格按名命中，绝不改道。
	if canon := h.groupCanonicalByPriority(g, "shared-m", "cn:shared-m"); canon != "cn:shared-m" {
		t.Fatalf("显式点名 = %q, want cn:shared-m", canon)
	}

	// api 渠道未装配：api 条目不可服务跳过 → cn 条目（域健康）胜出。
	h2 := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: newRecordUpstream(t).up,
	})
	if canon := h2.groupCanonicalByPriority(g, "shared-m", "shared-m"); canon != "cn:shared-m" {
		t.Fatalf("api 缺席时 = %q, want cn:shared-m", canon)
	}

	// 全部候选不可服务（无池、无 api 渠道）→ 回落 CanonicalOf 书写序首匹配。
	h3 := NewHandler(Config{})
	if canon := h3.groupCanonicalByPriority(g, "shared-m", "shared-m"); canon != "cn:shared-m" {
		t.Fatalf("回落 = %q, want cn:shared-m", canon)
	}
}
