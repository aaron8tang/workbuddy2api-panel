package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// usage 有 total_tokens 但缺 credit 的成功响应 → EstimateModelCost 按账本
// 实测单价估算扣内存余额（流式与非流式两路）；全池无观测时不扣（不编造）。
const sseNoCredit = "data: {\"id\":\"chatcmpl-nc\",\"object\":\"chat.completion.chunk\",\"created\":1753600000,\"model\":\"glm-5.2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"}}],\"usage\":{\"prompt_tokens\":300,\"completion_tokens\":300,\"total_tokens\":600}}\n\n" +
	"data: [DONE]\n\n"

func TestChatEstimatesBalanceWhenCreditMissing(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "sync"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			up := newFakeUpstream(t, func(string) (int, string, bool) {
				return 200, sseNoCredit, true
			})
			p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
			// 实测 per1k=2.0（note 同时实扣 2 → 998）；本次 600 tok 估算 1.2 → 再扣 1。
			p.NoteModelCost("u1", "glm-5.2", 2.0, 1000)
			h := NewHandler(Config{Pool: p, Upstream: up})
			body := `{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`
			if stream {
				body = `{"model":"glm-5.2","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
			}
			st, ok := h.cfg.Pool.Status("u1")
			if !ok {
				t.Fatal("account status missing")
			}
			if st.Credits != 997 {
				t.Fatalf("credits=%d want 997 (seed 1000 - 2 real - 1 estimated)", st.Credits)
			}
		})
	}
}

// 无观测（新模型/新号）时缺 credit 不估算不扣：账本单价是唯一折算依据，
// 编造会带偏选号权重。
func TestChatNoEstimateWithoutObservation(t *testing.T) {
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		return 200, sseNoCredit, true
	})
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	h := NewHandler(Config{Pool: p, Upstream: up})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	st, _ := h.cfg.Pool.Status("u1")
	if st.Credits != 1000 {
		t.Fatalf("credits=%d want 1000 (no observation → no estimate)", st.Credits)
	}
}
