// doubao_test.go 豆包渠道回归（2026-10-28）：
//   - cookie 合成：sessionid 三处同值、9 字段齐全、msToken 长度合规；
//   - SSE 解析：message.content 增量、event_data.message 兜底、conversation_id、业务错误；
//   - 池：轮转跳过 tried / 冷却 / 禁用，连败达阈值自动冷却；
//   - state.json：冷却与禁用往返不丢，凭证不落 state，placeholder 不可被选号；
//   - 请求摊平：system/assistant/user 标记与 blocks 数组文本提取。
package doubao

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testSession 测试用 sessionid；账号 UID 由其哈希派生（SafeUID）。
const testSession = "aaaa1111bbbb2222"

var testUID = (&Cred{SessionID: testSession}).SafeUID()

func TestGenerateCookieFields(t *testing.T) {
	c := generateCookie("abcd1234sessionid")
	for _, want := range []string{
		"sessionid=abcd1234sessionid", "sessionid_ss=abcd1234sessionid", "sid_tt=abcd1234sessionid",
		"sid_guard=", "uid_tt=", "uid_tt_ss=", "msToken=",
		"is_staff_user=false", "store-region=cn-gd", "store-region-src=uid",
	} {
		if !strings.Contains(c, want) {
			t.Fatalf("cookie 缺少 %q:\n%s", want, c)
		}
	}
	if strings.Count(c, "msToken=") != 1 {
		t.Fatalf("msToken 应只出现一次:\n%s", c)
	}
}

func TestFakeMsTokenShape(t *testing.T) {
	m := fakeMsToken()
	if len(m) < 100 {
		t.Fatalf("msToken 长度过短: %d", len(m))
	}
	if strings.ContainsAny(m, "+/=") {
		t.Fatalf("msToken 应为 base64url 无填充: %s", m)
	}
	if a, b := fakeABogus(), fakeABogus(); !strings.HasPrefix(a, "mf-") || a == b {
		t.Fatalf("a_bogus 形态异常: %q / %q", a, b)
	}
}

// 渠道 UA 配置：空 = Chrome 131 伪造指纹；非空 = 整体覆盖（含 Sec-Ch-Ua 不变）。
func TestUpstreamHeadersUAOverride(t *testing.T) {
	u := &Upstream{}
	var gotUA string
	for _, kv := range u.headers() {
		if kv[0] == "User-Agent" {
			gotUA = kv[1]
		}
	}
	if gotUA != chromeUA {
		t.Fatalf("默认 UA 应为 Chrome 指纹: %q", gotUA)
	}
	u2 := &Upstream{UserAgent: "DoubaoClient/9.9"}
	gotUA2 := ""
	hasSecUA := false
	for _, kv := range u2.headers() {
		if kv[0] == "User-Agent" {
			gotUA2 = kv[1]
		}
		if kv[0] == "Sec-Ch-Ua" {
			hasSecUA = true
		}
	}
	if gotUA2 != "DoubaoClient/9.9" {
		t.Fatalf("配置 UA 应覆盖: %q", gotUA2)
	}
	if !hasSecUA {
		t.Fatal("其余浏览器指纹头应保留")
	}
}

// sseFixture 覆盖三种帧：message 增量 / event_data 兜底 / 业务错误。
const sseFixture = `event: message
data: {"conversation_id":"conv-1","message":{"content":"你好","message_type":"text"}}

event: message
data: {"conversation_id":"conv-1","event_data":{"message":{"content":"，世界","message_type":"text"}}}

event: message
data: {"conversation_id":"conv-1","message":{"content":"","message_type":"end"}}

`

func TestParseSSEStream(t *testing.T) {
	var deltas []string
	var convID string
	var done bool
	err := ParseSSE(io.NopCloser(strings.NewReader(sseFixture)), func(f sseFrame) error {
		if f.Err != "" {
			t.Fatalf("不应有错误帧: %s", f.Err)
		}
		if convID == "" {
			convID = f.ConversationID
		}
		deltas = append(deltas, f.Delta)
		if f.Done {
			done = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if convID != "conv-1" {
		t.Fatalf("conversation_id 解析错误: %q", convID)
	}
	if got := strings.Join(deltas, ""); got != "你好，世界" {
		t.Fatalf("增量拼接错误: %q", got)
	}
	if !done {
		t.Fatal("message_type=end 应标记 Done")
	}
}

func TestParseSSEBusinessError(t *testing.T) {
	const fx = "data: {\"code\":710022002,\"error_msg\":\"会话已失效\"}\n\n"
	var gotErr string
	err := ParseSSE(io.NopCloser(strings.NewReader(fx)), func(f sseFrame) error {
		gotErr = f.Err
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotErr != "会话已失效" {
		t.Fatalf("业务错误未解析: %q", gotErr)
	}
}

func TestParseSSEIgnoresHeartbeat(t *testing.T) {
	const fx = "event: ping\ndata: not-json\n\ndata: [DONE]\n\n"
	calls := 0
	if err := ParseSSE(io.NopCloser(strings.NewReader(fx)), func(sseFrame) error {
		calls++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("心跳/[DONE] 不应产生帧: %d", calls)
	}
}

func TestBuildPromptFlattens(t *testing.T) {
	body := []byte(`{"messages":[
		{"role":"system","content":"你是助手"},
		{"role":"user","content":[{"type":"text","text":"第一段"},{"type":"image","text":"忽略"}]},
		{"role":"assistant","content":"收到"},
		{"role":"user","content":"继续"}
	]}`)
	got, err := buildPromptBytes(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[系统指令]\n你是助手", "[用户]\n第一段", "[助手]\n收到", "[用户]\n继续"} {
		if !strings.Contains(got, want) {
			t.Fatalf("摊平缺少 %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "忽略") {
		t.Fatalf("非 text block 不应进入提示词:\n%s", got)
	}
}

func TestBodyWantsStream(t *testing.T) {
	if !bodyWantsStream([]byte(`{"stream":true}`)) {
		t.Fatal("stream=true 应判定为流式")
	}
	if bodyWantsStream([]byte(`{"stream":false}`)) || bodyWantsStream([]byte(`{}`)) {
		t.Fatal("非 true 应判定为非流式")
	}
}

func TestPoolRotationSkipsTried(t *testing.T) {
	p := NewPool("")
	p.Upsert(&Cred{SessionID: "aaaa1111bbbb2222"})
	p.Upsert(&Cred{SessionID: "cccc3333dddd4444"})

	first, cr := p.Pick(nil)
	if first == "" || cr == nil {
		t.Fatal("应能选出账号")
	}
	second, _ := p.Pick(map[string]bool{first: true})
	if second == "" || second == first {
		t.Fatalf("tried 内的账号不应被重选: first=%q second=%q", first, second)
	}
	if uid, _ := p.Pick(map[string]bool{first: true, second: true}); uid != "" {
		t.Fatalf("全部 tried 后应返回空: %q", uid)
	}
}

func TestPoolCooldownAndDisable(t *testing.T) {
	p := NewPool("")
	p.Upsert(&Cred{SessionID: "aaaa1111bbbb2222"})

	p.Cooldown(testUID, time.Hour, "quota")
	if uid, _ := p.Pick(nil); uid != "" {
		t.Fatalf("冷却中不应可选: %q", uid)
	}
	p.ClearCooldown(testUID)
	if uid, _ := p.Pick(nil); uid == "" {
		t.Fatal("清冷却后应可选")
	}

	p.Disable(testUID, "session dead")
	if uid, _ := p.Pick(nil); uid != "" {
		t.Fatalf("禁用后不应可选: %q", uid)
	}
	p.Enable(testUID)
	if uid, _ := p.Pick(nil); uid == "" {
		t.Fatal("解禁后应可选")
	}
}

func TestPoolConsecutiveErrorsCooldown(t *testing.T) {
	p := NewPool("")
	p.Upsert(&Cred{SessionID: "aaaa1111bbbb2222"})
	for i := 0; i < 3; i++ {
		p.NoteError(testUID, 3, time.Minute)
	}
	if st := findStatus(p, testUID); !st.Cooling {
		t.Fatalf("连败达阈值应冷却: %+v", st)
	}
	p.NoteSuccess(testUID)
	if st := findStatus(p, testUID); st.ErrCount != 0 {
		t.Fatalf("成功后连败应清零: %+v", st)
	}
}

func TestStatePersistsAndRestores(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "doubao_state.json")

	p := NewPool(fp)
	p.Upsert(&Cred{SessionID: "aaaa1111bbbb2222"})
	p.Cooldown(testUID, time.Hour, "quota")

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"until"`) || !strings.Contains(s, `"reason"`) {
		t.Fatalf("state 缺少运行态字段:\n%s", s)
	}
	if strings.Contains(s, "aaaa1111bbbb2222") || strings.Contains(s, "session_id") {
		t.Fatalf("state 不应包含凭证本体:\n%s", s)
	}

	// 重启：加载 state（placeholder 凭证），对齐磁盘凭证后仍应保持冷却。
	p2 := NewPool(fp)
	if uid, cr := p2.Pick(nil); uid != "" || cr != nil {
		t.Fatalf("placeholder 凭证不应可选: uid=%q cr=%v", uid, cr)
	}
	p2.SyncToDir([]*Cred{{SessionID: "aaaa1111bbbb2222"}})
	if st := findStatus(p2, testUID); !st.Cooling {
		t.Fatalf("恢复后冷却丢失: %+v", st)
	}
	p2.ClearCooldown(testUID)
	if uid, cr := p2.Pick(nil); uid == "" || cr == nil || !cr.Valid() {
		t.Fatalf("清冷却后应可选: uid=%q cr=%v", uid, cr)
	}
}

func TestStateDisabledSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "doubao_state.json")

	p := NewPool(fp)
	p.Upsert(&Cred{SessionID: "aaaa1111bbbb2222"})
	p.Disable(testUID, "session dead")

	p2 := NewPool(fp)
	p2.SyncToDir([]*Cred{{SessionID: "aaaa1111bbbb2222"}})
	if uid, _ := p2.Pick(nil); uid != "" {
		t.Fatalf("禁用状态应跨重启保留: %q", uid)
	}
}

func TestNoStateFileMemoryOnly(t *testing.T) {
	p := NewPool("")
	p.Upsert(&Cred{SessionID: "aaaa1111bbbb2222"})
	p.Disable(testUID, "x")
	if st := findStatus(p, testUID); !st.Disabled {
		t.Fatal("内存模式下禁用应生效")
	}
}

func TestParseCredWrappedAndFlat(t *testing.T) {
	cr, err := ParseCred([]byte(`{"auth":{"session_id":"s1","nickname":"主号"}}`))
	if err != nil || cr.SessionID != "s1" || cr.Nickname != "主号" {
		t.Fatalf("嵌套形态解析错误: %+v err=%v", cr, err)
	}
	cr, err = ParseCred([]byte(`{"session_id":"s2"}`))
	if err != nil || cr.SessionID != "s2" {
		t.Fatalf("平铺形态解析错误: %+v err=%v", cr, err)
	}
	if _, err := ParseCred([]byte(`not json`)); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}

func TestSaveAtomicRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cr := &Cred{SessionID: "aaaa1111bbbb2222", Nickname: "测试"}
	if err := cr.SaveAtomic(dir); err != nil {
		t.Fatal(err)
	}
	list, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].SessionID != cr.SessionID || list[0].Nickname != "测试" {
		t.Fatalf("落盘往返失败: %+v", list)
	}
	if list[0].FilePath == "" {
		t.Fatal("LoadDir 应回填 FilePath")
	}
}

func TestExtractSessionID(t *testing.T) {
	cases := map[string]string{
		"abc123":                              "abc123",
		"  abc123  ":                          "abc123",
		"is_staff_user=false; sessionid=xyz;": "xyz",
		"sessionid=abc; uid_tt=1":             "abc",
		"foo=bar":                             "foo=bar", // 无 sessionid 段：原样返回，交由上层校验
	}
	for in, want := range cases {
		if got := extractSessionID(in); got != want {
			t.Fatalf("extractSessionID(%q) = %q, want %q", in, got, want)
		}
	}
}

// findStatus 从 List() 取指定 uid 状态（面板 AccountsHandler 的数据源）。
func findStatus(p *Pool, uid string) Status {
	for _, st := range p.List() {
		if st.UID == uid {
			return st
		}
	}
	return Status{}
}
