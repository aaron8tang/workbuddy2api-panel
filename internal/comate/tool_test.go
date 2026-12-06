package comate

import (
	"encoding/json"
	"testing"
)

// TestParseComateSSELineToolFrames 工具帧必须被识别为有意义帧（历史缺陷：
// 只有 delta 非空才算有意义，FUNCTION_CALL_* 被整帧丢弃，客户端收到空内容 +
// stop 后误以为对话结束）。
func TestParseComateSSELineToolFrames(t *testing.T) {
	lines := []string{
		`data: {"sessionId":1,"content":{"type":"FUNCTION_CALL_START","detail":{"toolUse":[{"input":{},"name":"Glob","id":"call_1","type":"tool_use","version":12}]}}}`,
		`data: {"sessionId":1,"content":{"type":"FUNCTION_CALL_PARAMS_APPEND","detail":{"toolUse":[{"input":{"pattern":"ze"},"name":"Glob","id":"call_1","type":"tool_use"}]}}}`,
		`data: {"sessionId":1,"content":{"type":"FUNCTION_CALL_END","detail":{"toolUse":[{"input":{"pattern":"ro"},"name":"Glob","id":"call_1","type":"tool_use"}]}}}`,
	}
	for i, line := range lines {
		ev, ok := parseComateSSELine(line)
		if !ok {
			t.Fatalf("frame %d dropped (should be meaningful)", i)
		}
		if ev.ToolType == "" || len(ev.ToolUse) == 0 {
			t.Fatalf("frame %d tool fields not parsed: %+v", i, ev)
		}
		if ev.ToolUse[0].Name != "Glob" || ev.ToolUse[0].ID != "call_1" {
			t.Fatalf("frame %d tool identity wrong: %+v", i, ev.ToolUse[0])
		}
	}
}

// TestToolAccumulatorSplicesFragments 上游 input 是字段级增量分片：同名字段
// 逐帧拼接，不同字段按出现顺序保留。
func TestToolAccumulatorSplicesFragments(t *testing.T) {
	var set toolCallSet
	for _, raw := range []string{
		`{"input":{},"name":"Glob","id":"call_1"}`,
		`{"input":{"pattern":"ze"},"name":"Glob","id":"call_1"}`,
		`{"input":{"pattern":"bra"},"name":"Glob","id":"call_1"}`,
		`{"input":{"path":"/tmp"},"name":"Glob","id":"call_1"}`,
		`{"input":{"pattern":"_lookup"},"name":"Glob","id":"call_1"}`,
	} {
		var ev toolUseEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		set.add(ev)
	}
	list := set.list()
	if len(list) != 1 {
		t.Fatalf("want 1 tool call, got %d", len(list))
	}
	call := list[0].(map[string]any)
	fn := call["function"].(map[string]any)
	if fn["name"] != "Glob" {
		t.Fatalf("name = %v", fn["name"])
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(fn["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments not valid JSON: %v (%s)", err, fn["arguments"])
	}
	if args["pattern"] != "zebra_lookup" {
		t.Fatalf("pattern = %q, want zebra_lookup", args["pattern"])
	}
	if args["path"] != "/tmp" {
		t.Fatalf("path = %q, want /tmp", args["path"])
	}
	if call["index"] != 0 || call["id"] != "call_1" || call["type"] != "function" {
		t.Fatalf("tool_call envelope wrong: %+v", call)
	}
}

// TestToolAccumulatorKeepsNonStringValues 非字符串参数（数字/布尔/嵌套）按整块
// 保留，不参与字符串拼接。
func TestToolAccumulatorKeepsNonStringValues(t *testing.T) {
	var set toolCallSet
	for _, raw := range []string{
		`{"input":{"pattern":"foo"},"name":"Grep","id":"call_9"}`,
		`{"input":{"head_limit":50},"name":"Grep","id":"call_9"}`,
		`{"input":{"case_sensitive":false},"name":"Grep","id":"call_9"}`,
	} {
		var ev toolUseEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		set.add(ev)
	}
	call := set.list()[0].(map[string]any)
	fn := call["function"].(map[string]any)
	var args map[string]any
	if err := json.Unmarshal([]byte(fn["arguments"].(string)), &args); err != nil {
		t.Fatalf("arguments not valid JSON: %v", err)
	}
	if args["pattern"] != "foo" {
		t.Fatalf("pattern = %v", args["pattern"])
	}
	if args["head_limit"] != float64(50) {
		t.Fatalf("head_limit = %v, want 50", args["head_limit"])
	}
	if args["case_sensitive"] != false {
		t.Fatalf("case_sensitive = %v, want false", args["case_sensitive"])
	}
}

// TestMessagesToQueryFlattensToolTurns 工具轮次摊平成文本，保证多轮工具调用
// 时上游能从 query 里看到「调了什么、拿到什么」。
func TestMessagesToQueryFlattensToolTurns(t *testing.T) {
	msgs := []map[string]any{
		{"role": "system", "content": "be brief"},
		{"role": "user", "content": "read go.mod"},
		{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{
				"id":   "call_1",
				"type": "function",
				"function": map[string]any{
					"name":      "Read",
					"arguments": `{"path":"go.mod"}`,
				},
			},
		}},
		{"role": "tool", "name": "Read", "content": "module example.com/x"},
		{"role": "user", "content": "what is the module name?"},
	}
	got := messagesToQuery(msgs)
	for _, want := range []string{
		"be brief",
		"user:read go.mod",
		`调用 Read({"path":"go.mod"})`,
		"Read 返回: module example.com/x",
	} {
		if !containsStr(got, want) {
			t.Fatalf("query missing %q:\n%s", want, got)
		}
	}
	if last := got[len(got)-len("what is the module name?"):]; last != "what is the module name?" {
		t.Fatalf("last user turn should be trailing bare text, got tail %q", last)
	}
}

func containsStr(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexStr(s, sub) >= 0)
}

func indexStr(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// TestToolChoiceNone 覆盖 "none" / {"type":"none"} 两种形态。
func TestToolChoiceNone(t *testing.T) {
	cases := []struct {
		in   any
		want bool
	}{
		{"none", true},
		{"NONE", true},
		{"auto", false},
		{map[string]any{"type": "none"}, true},
		{map[string]any{"type": "function"}, false},
		{nil, false},
	}
	for _, c := range cases {
		if got := toolChoiceNone(c.in); got != c.want {
			t.Fatalf("toolChoiceNone(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}
