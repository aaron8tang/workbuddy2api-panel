// ua_test.go 渠道出站 UA 配置覆盖回归（2026-10-28）：autoclaw.user_agent
// 非空时对话/userapi 链统一注入；空不注入；显式 UA 不被覆盖。
package autoclaw

import "testing"

func TestUAHeaderInjects(t *testing.T) {
	u := &Upstream{UserAgent: "ZAgent/1.0"}
	got := u.uaHeader([][2]string{{"Content-Type", "application/json"}})
	if len(got) != 1 || got[0][0] != "User-Agent" || got[0][1] != "ZAgent/1.0" {
		t.Fatalf("应返回 UA 追加项: %v", got)
	}
}

func TestUAHeaderEmpty(t *testing.T) {
	u := &Upstream{}
	if got := u.uaHeader([][2]string{{"Accept", "*/*"}}); got != nil {
		t.Fatalf("空配置不应注入: %v", got)
	}
}

func TestUAHeaderRespectsExplicit(t *testing.T) {
	u := &Upstream{UserAgent: "ZAgent/1.0"}
	if got := u.uaHeader([][2]string{{"User-Agent", "Mine/1"}}); got != nil {
		t.Fatalf("调用方显式 UA 不应再追加: %v", got)
	}
}
