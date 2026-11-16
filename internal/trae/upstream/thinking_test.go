// thinking_test.go enable_thinking 出站剔除回归（2026-10-31）：
// 调用方（WorkBuddy CLI 新版）会在 body 顶层带 enable_thinking，SOLO 上游
// Go struct 不认该字段。出站白名单必须剔除（诊断白名单同时放行，避免每个请求
// 刷一条 "unexpected body field" 噪音）。
package upstream

import (
	"encoding/json"
	"testing"
)

func TestPrepareBodyStripsEnableThinking(t *testing.T) {
	for _, src := range []string{
		`{"model":"glm-5.2","enable_thinking":true,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"glm-5.2","enable_thinking":false,"messages":[{"role":"user","content":"hi"}]}`,
	} {
		out := PrepareBody([]byte(src))
		var obj map[string]any
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, has := obj["enable_thinking"]; has {
			t.Fatalf("enable_thinking must be stripped outbound: %s", out)
		}
		// 其余白名单字段不受影响。
		if _, has := obj["messages"]; !has {
			t.Fatal("messages must be kept")
		}
		if obj["function"] != Function {
			t.Fatalf("function = %v want %s", obj["function"], Function)
		}
	}
}
