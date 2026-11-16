package server

import (
	"encoding/json"
	"testing"
)

// developer 角色全局归一化：多个渠道上游对 messages role 做白名单校验，
// developer 不在内（trae 4027 / cn 11-128 实测）。在 server 分发层统一兜底，
// 覆盖 qodercn/qwenwork/codearts/officeace/autoclaw 等子网关透传路径。
func TestNormalizeDeveloperRoles(t *testing.T) {
	// 基本归一：首条 developer → system，其余原样。
	in := []byte(`{"model":"m","messages":[` +
		`{"role":"developer","content":"sys"},` +
		`{"role":"user","content":"hi"}]}`)
	out := normalizeDeveloperRoles(in)
	if out == nil {
		t.Fatalf("expected rewrite, got nil")
	}
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj["messages"].([]any)
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("role = %v, want system", msgs[0].(map[string]any)["role"])
	}
	if msgs[1].(map[string]any)["role"] != "user" {
		t.Fatalf("user message must be untouched")
	}

	// 变体：大小写/空白归一；developerx、非字符串 role 不误伤。
	out2 := normalizeDeveloperRoles([]byte(
		`{"messages":[{"role":" DEVELOPER ","content":1},{"role":"developerx"},{"role":42}]}`))
	if out2 == nil {
		t.Fatalf("variant developer should be rewritten")
	}
	var obj2 map[string]any
	_ = json.Unmarshal(out2, &obj2)
	m2 := obj2["messages"].([]any)
	if m2[0].(map[string]any)["role"] != "system" {
		t.Fatalf("variant role = %v", m2[0].(map[string]any)["role"])
	}
	if m2[1].(map[string]any)["role"] != "developerx" {
		t.Fatalf("developerx must not be touched: %v", m2[1])
	}
	if m2[2].(map[string]any)["role"] != float64(42) {
		t.Fatalf("non-string role must be untouched: %v", m2[2])
	}

	// 无需改写：无 developer / 无 messages / 坏 JSON → nil（原样透传）。
	for _, body := range []string{
		`{"messages":[{"role":"system","content":"x"}]}`,
		`{"model":"m"}`,
		`not json`,
	} {
		if got := normalizeDeveloperRoles([]byte(body)); got != nil {
			t.Fatalf("input %q: want nil, got %s", body, got)
		}
	}
}
