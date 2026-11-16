// logging_test.go 请求级诊断噪音回归（2026-10-31）：
// 新版 WorkBuddy CLI 每个请求都带 enable_thinking，它已在出站白名单外（会被
// payload.go PrepareBody 剔除），因此诊断白名单必须放行——否则每个请求刷一条
// "unexpected body field" 噪音（实测 3 小时 177 条）。
package trae

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"strings"
	"testing"
)

// captureLog 临时把标准 log 输出改到 buffer（诊断函数用 log.Printf）。
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(orig)
	fn()
	return buf.String()
}

// TestLogUnexpectedFieldsIgnoresEnableThinking 常用字段不刷噪音。
func TestLogUnexpectedFieldsIgnoresEnableThinking(t *testing.T) {
	body := []byte(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}],
	  "stream_options":{"include_usage":true},"enable_thinking":true}`)
	got := captureLog(t, func() { logUnexpectedFields(body) })
	if strings.Contains(got, "unexpected body field") {
		t.Fatalf("enable_thinking / stream_options 不应报噪音，实际输出:\n%s", got)
	}
}

// TestLogUnexpectedFieldsStillReportsPrivateFields 真私有字段仍要报（诊断能力不丢）。
func TestLogUnexpectedFieldsStillReportsPrivateFields(t *testing.T) {
	body := []byte(`{"model":"glm-5.2","destination_addr":"127.0.0.1:7863","user":"agent-uid"}`)
	got := captureLog(t, func() { logUnexpectedFields(body) })
	for _, want := range []string{`"destination_addr"`, `"user"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("私有字段 %s 应被报出，实际输出:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"model"`) {
		t.Fatalf("白名单字段不应被报出:\n%s", got)
	}
}

// TestLogRequestBodyProfileShape 画像行格式（用于与失败时间线对齐）。
func TestLogRequestBodyProfileShape(t *testing.T) {
	body := []byte(`{"messages":[
	  {"role":"assistant","tool_calls":[{"id":"c1"}]},
	  {"role":"tool","tool_call_id":"c1","content":"ok"},
	  {"role":"user","content":"hi"}
	],"tools":[{"type":"function"}]}`)
	got := captureLog(t, func() { logRequestBodyProfile(body) })
	for _, want := range []string{"body profile", "messages=3", "tools=1", "assistant_with_tool_calls=1", "tool_results=1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("画像缺少 %q:\n%s", want, got)
		}
	}
}

// TestLogUnexpectedFieldsInvalidJSON 非法 JSON 静默返回（不 panic）。
func TestLogUnexpectedFieldsInvalidJSON(t *testing.T) {
	captureLog(t, func() { logUnexpectedFields([]byte("not-json")) })
}

// TestLogRequestBodyProfileInvalidJSON 画像解析失败有明确标记。
func TestLogRequestBodyProfileInvalidJSON(t *testing.T) {
	got := captureLog(t, func() { logRequestBodyProfile([]byte("not-json")) })
	if !strings.Contains(got, "parse=failed") {
		t.Fatalf("非法 JSON 应标 parse=failed:\n%s", got)
	}
}

// TestSoloKnownFieldsNoTypo 白名单键名必须与真实 body 字段逐字一致（防手误）。
func TestSoloKnownFieldsNoTypo(t *testing.T) {
	body := map[string]any{
		"messages": []any{}, "stream": true, "function": "solo_work_lite",
		"config_name": "glm-5.2", "model": "glm-5.2", "tools": []any{}, "tool_choice": "auto",
		"temperature": 0.7, "top_p": 1.0, "max_tokens": 100, "top_k": 1,
		"frequency_penalty": 0, "presence_penalty": 0, "stop": []any{}, "seed": 1,
		"reasoning_effort": "high", "reasoning": map[string]any{}, "thinking": map[string]any{},
		"stream_options": map[string]any{}, "enable_thinking": true,
	}
	raw, _ := json.Marshal(body)
	got := captureLog(t, func() { logUnexpectedFields(raw) })
	if strings.Contains(got, "unexpected body field") {
		t.Fatalf("白名单内的全部字段都不应报噪音:\n%s", got)
	}
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
