package upstream

import (
	"encoding/json"
	"testing"
)

// developer 角色归一化：SOLO 上游 role 白名单不含 developer（2026-11-09 实测
// stream error code=4027），与主池 internal/upstream 同语义，改写为 system。
func TestPrepareBodyNormalizeDeveloperRole(t *testing.T) {
	in := `{"model":"glm-5.3-flash","messages":[` +
		`{"role":"developer","content":"You are a helpful agent"},` +
		`{"role":"user","content":"hi"}]}`
	out := PrepareBody([]byte(in))
	var obj map[string]any
	if err := json.Unmarshal(out, &obj); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs := obj["messages"].([]any)
	first := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Fatalf("role = %v, want system", first["role"])
	}
	// content 已按 SOLO 形态改写为数组，其余不变
	c := first["content"].([]any)
	if len(c) != 1 || c[0].(map[string]any)["text"] != "You are a helpful agent" {
		t.Fatalf("content = %v", c)
	}
	if msgs[1].(map[string]any)["role"] != "user" {
		t.Fatalf("user message should be untouched")
	}
}

// 大小写/空白容忍（EqualFold+TrimSpace），且不误伤其他未知 role。
func TestPrepareNormalizeRolesEdgeCases(t *testing.T) {
	obj := map[string]any{
		"messages": []any{
			map[string]any{"role": " Developer ", "content": "a"},
			map[string]any{"role": "DEVELOPER", "content": "b"},
			map[string]any{"role": "developerx", "content": "c"},
			map[string]any{"role": 42, "content": "d"},
		},
	}
	normalizeRoles(obj)
	msgs := obj["messages"].([]any)
	if msgs[0].(map[string]any)["role"] != "system" || msgs[1].(map[string]any)["role"] != "system" {
		t.Fatalf("developer variants must normalize: %v", msgs)
	}
	if msgs[2].(map[string]any)["role"] != "developerx" {
		t.Fatalf("non-exact role must be untouched: %v", msgs[2])
	}
	if msgs[3].(map[string]any)["role"] != 42 {
		t.Fatalf("non-string role must be untouched: %v", msgs[3])
	}
}
