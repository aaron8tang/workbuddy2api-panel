// comate_test.go 渠道单测：凭证解析 / 模型名解析 / messages 摊平。
package comate

import (
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
)

func TestParseCred(t *testing.T) {
	cr, err := ParseCred([]byte(`{"key":"07523be7-8390-402e-840c-adfbbd1a8ed7","user":"alice","nick":"主号","device":"dev1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if cr.Key != "07523be7-8390-402e-840c-adfbbd1a8ed7" || cr.User != "alice" || cr.Nick != "主号" || cr.Device != "dev1" {
		t.Fatalf("字段解析不符: %+v", cr)
	}
	if cr.UID() != "07523be7" {
		t.Fatalf("UID 应为 key 去 hyphen 前 8 位: %q", cr.UID())
	}
	if cr.DisplayName() != "主号" {
		t.Fatalf("DisplayName 应优先 nick: %q", cr.DisplayName())
	}
	// license 字段别名。
	cr2, err := ParseCred([]byte(`{"license":"abcdefgh-1234"}`))
	if err != nil {
		t.Fatal(err)
	}
	if cr2.Key != "abcdefgh-1234" || cr2.UID() != "abcdefgh" {
		t.Fatalf("license 别名未生效: %+v uid=%q", cr2, cr2.UID())
	}
	// 缺 key 报错。
	if _, err := ParseCred([]byte(`{"user":"x"}`)); err == nil {
		t.Fatal("缺 key 应报错")
	}
}

func TestResolveModel(t *testing.T) {
	g := New(Config{Pool: cosy.NewPool(t.TempDir() + "/state.json"), AuthDir: t.TempDir()})
	g.dynamicModels = []ModelInfo{
		{ModelID: "deepseek-v4-flash_a8668ea86c3d40e7ad1f8ee45715d447", DisplayName: "DeepSeek V4 Flash", ModelType: "deepseek-v4-flash", Enabled: true, IsDefault: true},
		{ModelID: "glm-5.3_0123456789abcdef0123456789abcdef", DisplayName: "GLM 5.3", ModelType: "glm-5.3", Enabled: true},
	}
	g.dynamicFetched = time.Now()

	if got := g.resolveModel(""); got != g.cfg.DefaultModel {
		t.Fatalf("空模型名应回落默认: %q", got)
	}
	if got := g.resolveModel("AUTO"); got != g.cfg.DefaultModel {
		t.Fatalf("auto 应回落默认: %q", got)
	}
	full := "deepseek-v4-flash_a8668ea86c3d40e7ad1f8ee45715d447"
	if got := g.resolveModel(full); got != full {
		t.Fatalf("完整 modelId 应原样透传: %q", got)
	}
	if got := g.resolveModel("deepseek-v4-flash"); got != full {
		t.Fatalf("modelType 应匹配出完整 modelId: %q", got)
	}
	if got := g.resolveModel("DeepSeek V4 Flash"); got != full {
		t.Fatalf("displayName 应大小写/空格不敏感匹配: %q", got)
	}
	if got := g.resolveModel("nonexistent-model"); got != "nonexistent-model" {
		t.Fatalf("未知模型应原样透传: %q", got)
	}
}

func TestMessagesToQuery(t *testing.T) {
	msgs := []map[string]any{
		{"role": "system", "content": "你是助手"},
		{"role": "user", "content": "第一问"},
		{"role": "assistant", "content": "答一"},
		{"role": "user", "content": []any{map[string]any{"type": "text", "text": "第二问"}}},
	}
	got := messagesToQuery(msgs)
	want := "你是助手\nuser:第一问\nassistant:答一\n第二问"
	if got != want {
		t.Fatalf("摊平结果不符:\n got=%q\nwant=%q", got, want)
	}
	// 无 system、无末位 user：最后一条 user 挪到末尾原样放。
	got = messagesToQuery([]map[string]any{
		{"role": "user", "content": "问"},
		{"role": "assistant", "content": "答"},
	})
	if got != "assistant:答\n问" {
		t.Fatalf("末位 user 应挪到末尾原样放: %q", got)
	}
	// 全空内容：空 query。
	if got := messagesToQuery([]map[string]any{{"role": "user", "content": ""}}); got != "" {
		t.Fatalf("空内容应得空 query: %q", got)
	}
}

func TestClassifyStreamError(t *testing.T) {
	if !IsRateLimit(classifyStreamError("请求过于频繁，请稍后再试")) {
		t.Fatal("「频繁」应判为限流")
	}
	if !IsRateLimit(classifyStreamError("触发限流")) {
		t.Fatal("「限流」应判为限流")
	}
	if !IsAuthInvalid(classifyStreamError("请重新登录后再试")) {
		t.Fatal("「登录」应判为凭证失效")
	}
	if err := classifyStreamError("内部错误"); IsRateLimit(err) || IsAuthInvalid(err) {
		t.Fatalf("普通异常不应误判: %v", err)
	}
}

func TestParseComateSSELine(t *testing.T) {
	// 心跳注释行不算有意义帧。
	if _, ok := parseComateSSELine(":heartbeat\n"); ok {
		t.Fatal("心跳行不应产生事件")
	}
	// 正文增量帧。
	ev, ok := parseComateSSELine(`data: {"sessionId":1,"content":{"type":"ANSWER","detail":{"delta":"好的","reasoningDelta":"","end":false}},"end":false}` + "\n")
	if !ok || ev.Delta != "好的" || ev.End {
		t.Fatalf("增量帧解析不符: %+v ok=%v", ev, ok)
	}
	// 结束帧。
	ev, ok = parseComateSSELine(`data: {"content":{"type":"ANSWER","detail":{"delta":"","end":true}}}` + "\n")
	if !ok || !ev.End {
		t.Fatalf("结束帧解析不符: %+v ok=%v", ev, ok)
	}
	// EXCEPTION 帧。
	ev, ok = parseComateSSELine(`data: {"content":{"type":"EXCEPTION","detail":{"exceptionMsg":"请求过于频繁"}}}` + "\n")
	if !ok || ev.Exception == "" {
		t.Fatalf("EXCEPTION 帧解析不符: %+v ok=%v", ev, ok)
	}
	// 空 delta 帧不算有意义。
	if _, ok := parseComateSSELine(`data: {"content":{"type":"ANSWER","detail":{"delta":"","reasoningDelta":"","end":false}}}` + "\n"); ok {
		t.Fatal("空 delta 帧不应算有意义")
	}
}
