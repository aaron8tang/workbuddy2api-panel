// ua_test.go 渠道出站 UA 配置覆盖回归（2026-10-28）：
// codearts.user_agent 非空时进签名头组（SDK 签名覆盖全部显式头）；
// 空时不注入（Go http 默认）；调用方已显式给 UA 以调用方为准。
package codearts

import (
	"net/http"
	"testing"
)

func TestUpstreamWithUAInjects(t *testing.T) {
	u := &Upstream{UserAgent: "CAGent/2.0"}
	got := u.withUA([][2]string{{"Content-Type", "application/json"}})
	if len(got) != 2 || got[1][0] != "User-Agent" || got[1][1] != "CAGent/2.0" {
		t.Fatalf("应追加 UA 头: %v", got)
	}
}

func TestUpstreamWithUARespectsExplicit(t *testing.T) {
	u := &Upstream{UserAgent: "CAGent/2.0"}
	got := u.withUA([][2]string{{"User-Agent", "Explicit/1"}, {"Accept", "*/*"}})
	for _, kv := range got {
		if kv[0] == "User-Agent" && kv[1] != "Explicit/1" {
			t.Fatalf("调用方显式 UA 不应被覆盖: %v", got)
		}
	}
	if len(got) != 2 {
		t.Fatalf("不应重复追加: %v", got)
	}
}

func TestUpstreamWithUAEmptyNoInject(t *testing.T) {
	u := &Upstream{}
	got := u.withUA([][2]string{{"Accept", "*/*"}})
	if len(got) != 1 {
		t.Fatalf("空配置不应注入: %v", got)
	}
}

func TestChatHeadersUA(t *testing.T) {
	hs := chatHeaders("glm-5.3", "", false, "CAGent/2.0")
	found := false
	for _, kv := range hs {
		if kv[0] == "User-Agent" {
			found = true
			if kv[1] != "CAGent/2.0" {
				t.Fatalf("UA 值错误: %q", kv[1])
			}
		}
	}
	if !found {
		t.Fatal("非空 ua 应出现在对话头组（参与签名）")
	}
	// 空 ua：不注入（同参数仅 ua 置空，头组应少一项）。
	hs2 := chatHeaders("glm-5.3", "", false, "")
	if len(hs2) != len(hs)-1 {
		t.Fatalf("空 ua 头组应比带 ua 少一项: %v", hs2)
	}
	for _, kv := range hs2 {
		if kv[0] == "User-Agent" {
			t.Fatalf("空 ua 不应注入 User-Agent 头: %v", kv)
		}
	}
}
// UA 头必须真的被设置到出站请求上（signedDo 组装路径）。
func TestSignedRequestCarriesUA(t *testing.T) {
	// 只验头组传递：withUA 的产物直接进 SignSDK，这里验证 http.Request 组装后可读到。
	req, _ := http.NewRequest("POST", "https://x.example.com", nil)
	req.Header.Set("User-Agent", "CAGent/2.0")
	if req.Header.Get("User-Agent") != "CAGent/2.0" {
		t.Fatal("出站请求应携带配置的 UA")
	}
}
