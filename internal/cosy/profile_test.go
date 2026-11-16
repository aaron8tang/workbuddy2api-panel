// profile_test.go 渠道出站 UA 配置覆盖回归（2026-10-28）：
// config <channel>.user_agent 非空覆盖对话 UA；空保持渠道内置默认。
package cosy

import "testing"

func TestWithUserAgentOverride(t *testing.T) {
	// 非空：整体替换对话 UA。
	p := ProfileQoderCN().WithUserAgent("MyAgent/1.0")
	if p.UserAgent != "MyAgent/1.0" {
		t.Fatalf("UserAgent = %q want MyAgent/1.0", p.UserAgent)
	}
	// 空：保持渠道默认（qoderwork "Go-http-client/2.0"）。
	p2 := ProfileQoderCN().WithUserAgent("")
	if p2.UserAgent != "Go-http-client/2.0" {
		t.Fatalf("空覆盖应保留默认: %q", p2.UserAgent)
	}
	// qoder 的品牌控制面 UA（ControlUA）不受对话 UA 覆盖影响。
	p3 := ProfileQoder().WithUserAgent("MyAgent/1.0")
	if p3.ControlUserAgent() != "qoder/1.0.45" {
		t.Fatalf("ControlUA 应保持渠道默认: %q", p3.ControlUserAgent())
	}
	// qwenwork 默认 "undici"。
	if p4 := ProfileQwenWork().WithUserAgent(""); p4.UserAgent != "undici" {
		t.Fatalf("qwenwork 默认 UA = %q want undici", p4.UserAgent)
	}
}
