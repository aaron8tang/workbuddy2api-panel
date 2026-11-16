// gateway_test.go 豆包网关端到端回归（httptest 假上游，2026-10-28）：
//   - 导入：裸 sessionid / 整段 Cookie / JSON 三形态，先探测后落盘；
//   - 失效 sessionid 拒绝导入（不落死号）；
//   - 非流式聚合 + 流式逐帧透传（首帧前不写头，便于换号）；
//   - 首帧即业务错误时换号重试（第一个号被禁用/冷却，第二个号成功）；
//   - 面板删除同步删凭证文件。
package doubao

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeDoubao 假上游：按 sessionid 决定行为。
type fakeDoubao struct {
	mu       sync.Mutex
	chatHits int32
	// deadSessions 这些 sessionid 在 /passport/account/info/v2 上无 user_id。
	deadSessions map[string]bool
	// failFirstChat 第一个对话请求返回业务错误帧（用于换号测试）。
	failFirstChat atomic.Bool
	deleted       atomic.Int32
}

func (f *fakeDoubao) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(AccountInfoPath, func(w http.ResponseWriter, r *http.Request) {
		sid := sessionFromCookie(r)
		if f.deadSessions[sid] {
			_, _ = w.Write([]byte(`{"code":10001,"message":"not login"}`))
			return
		}
		_, _ = w.Write([]byte(`{"user_id":"10086","name":"豆包用户"}`))
	})
	mux.HandleFunc(ChatCompletionPath, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&f.chatHits, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 && f.failFirstChat.Load() {
			_, _ = w.Write([]byte("data: {\"code\":710022002,\"error_msg\":\"会话已失效\"}\n\n"))
			return
		}
		_, _ = w.Write([]byte(`data: {"conversation_id":"conv-9","message":{"content":"你好","message_type":"text"}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"conversation_id":"conv-9","message":{"content":"世界","message_type":"text"}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"conversation_id":"conv-9","message":{"content":"","message_type":"end"}}` + "\n\n"))
	})
	mux.HandleFunc(ThreadDeletePath, func(w http.ResponseWriter, r *http.Request) {
		f.deleted.Add(1)
		_, _ = w.Write([]byte(`{"code":0}`))
	})
	return mux
}

// sessionFromCookie 从请求 Cookie 里取 sessionid（假上游只认这一字段）。
func sessionFromCookie(r *http.Request) string {
	for _, part := range strings.Split(r.Header.Get("Cookie"), ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && kv[0] == "sessionid" {
			return kv[1]
		}
	}
	return ""
}

func newTestGateway(t *testing.T, f *fakeDoubao) (*Gateway, string) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	up := &Upstream{HTTP: srv.Client(), Probe: srv.Client(), baseURL: srv.URL}
	return New(Config{Pool: NewPool(""), Upstream: up, AuthDir: dir}), dir
}

func doImport(g *Gateway, payload string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"json": payload})
	req := httptest.NewRequest(http.MethodPost, "/panel/api/doubao/accounts/import", strings.NewReader(string(body)))
	rec := httptest.NewRecorder()
	g.ImportHandler(rec, req)
	return rec
}

func TestImportAcceptsThreeForms(t *testing.T) {
	for _, payload := range []string{
		"abcdef1234567890", // 裸 sessionid
		"is_staff_user=false; sessionid=abcdef1234567890; uid_tt=1", // 整段 Cookie
		`{"session_id":"abcdef1234567890","nickname":"主号"}`,         // JSON
	} {
		f := &fakeDoubao{deadSessions: map[string]bool{}}
		g, dir := newTestGateway(t, f)
		rec := doImport(g, payload)
		if rec.Code != http.StatusOK {
			t.Fatalf("%q 导入失败: %d %s", payload, rec.Code, rec.Body.String())
		}
		if !g.HasAccounts() {
			t.Fatalf("%q 导入后池内应有账号", payload)
		}
		files, _ := filepath.Glob(filepath.Join(dir, "doubao-*.json"))
		if len(files) != 1 {
			t.Fatalf("%q 应落盘一个凭证文件，实际 %d", payload, len(files))
		}
	}
}

func TestImportRejectsDeadSession(t *testing.T) {
	f := &fakeDoubao{deadSessions: map[string]bool{"deaddeaddead": true}}
	g, dir := newTestGateway(t, f)
	rec := doImport(g, "deaddeaddead")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("失效 sessionid 应拒绝: %d %s", rec.Code, rec.Body.String())
	}
	if g.HasAccounts() {
		t.Fatal("失效 sessionid 不应入池")
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "doubao-*.json")); len(files) != 0 {
		t.Fatalf("失效 sessionid 不应落盘: %v", files)
	}
}

func TestImportRejectsEmpty(t *testing.T) {
	g, _ := newTestGateway(t, &fakeDoubao{deadSessions: map[string]bool{}})
	if rec := doImport(g, "   "); rec.Code != http.StatusBadRequest {
		t.Fatalf("空内容应 400: %d", rec.Code)
	}
}

func chatReq(stream bool) *http.Request {
	body := `{"model":"doubao:doubao","messages":[{"role":"user","content":"hi"}],"stream":` +
		map[bool]string{true: "true", false: "false"}[stream] + `}`
	return httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
}

func TestChatNonStream(t *testing.T) {
	f := &fakeDoubao{deadSessions: map[string]bool{}}
	g, _ := newTestGateway(t, f)
	doImport(g, "sess-aaaa")

	rec := httptest.NewRecorder()
	g.ChatCompletions(rec, chatReq(false), "doubao", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("非流式应 200: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message.Content != "你好世界" {
		t.Fatalf("聚合内容错误: %+v", resp)
	}
}

func TestChatStream(t *testing.T) {
	f := &fakeDoubao{deadSessions: map[string]bool{}}
	g, _ := newTestGateway(t, f)
	doImport(g, "sess-aaaa")

	rec := httptest.NewRecorder()
	g.ChatCompletions(rec, chatReq(true), "doubao", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("流式应 200: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("缺少 SSE Content-Type: %q", ct)
	}
	if !strings.Contains(body, `"content":"你好"`) || !strings.Contains(body, `"content":"世界"`) {
		t.Fatalf("流式帧内容缺失:\n%s", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("流式应以 [DONE] 收尾:\n%s", body)
	}
}

// 首帧即业务错误：头未写 → 换号重试成功（不是直接吐错误帧）。
func TestChatFailoverOnFirstFrameError(t *testing.T) {
	f := &fakeDoubao{deadSessions: map[string]bool{}}
	f.failFirstChat.Store(true)
	g, _ := newTestGateway(t, f)
	doImport(g, "sess-aaaa")
	doImport(g, "sess-bbbb")

	rec := httptest.NewRecorder()
	g.ChatCompletions(rec, chatReq(false), "doubao", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("换号后应成功: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "你好世界") {
		t.Fatalf("应拿到第二个号的完整内容:\n%s", rec.Body.String())
	}
}

// 全部账号失败：非流式返回 502 业务错误体。
func TestChatAllFail(t *testing.T) {
	f := &fakeDoubao{deadSessions: map[string]bool{}}
	f.failFirstChat.Store(true)
	g, _ := newTestGateway(t, f)
	doImport(g, "sess-aaaa")

	rec := httptest.NewRecorder()
	g.ChatCompletions(rec, chatReq(false), "doubao", nil, nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("全部失败应 502: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "会话已失效") {
		t.Fatalf("错误体应带上游原因:\n%s", rec.Body.String())
	}
}

func TestChatNoAccounts(t *testing.T) {
	g, _ := newTestGateway(t, &fakeDoubao{deadSessions: map[string]bool{}})
	rec := httptest.NewRecorder()
	g.ChatCompletions(rec, chatReq(false), "doubao", nil, nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("无账号应 502: %d", rec.Code)
	}
}

func TestDeleteRemovesCredentialFile(t *testing.T) {
	g, dir := newTestGateway(t, &fakeDoubao{deadSessions: map[string]bool{}})
	doImport(g, "abcdef1234567890")
	uid := g.pool.UIDs()[0]

	req := httptest.NewRequest(http.MethodDelete, "/panel/api/doubao/accounts/"+uid, nil)
	req.SetPathValue("uid", uid)
	rec := httptest.NewRecorder()
	g.DeleteHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除应 200: %d", rec.Code)
	}
	if g.HasAccounts() {
		t.Fatal("删除后池内应为空")
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "doubao-*.json")); len(files) != 0 {
		t.Fatalf("凭证文件应同步删除: %v", files)
	}
}

func TestPatchDisableThenRefreshProbe(t *testing.T) {
	f := &fakeDoubao{deadSessions: map[string]bool{}}
	g, _ := newTestGateway(t, f)
	doImport(g, "abcdef1234567890")
	uid := g.pool.UIDs()[0]

	patch := func(action string) int {
		req := httptest.NewRequest(http.MethodPatch, "/x", strings.NewReader(`{"action":"`+action+`"}`))
		req.SetPathValue("uid", uid)
		rec := httptest.NewRecorder()
		g.PatchHandler(rec, req)
		return rec.Code
	}
	if patch("disable") != http.StatusOK {
		t.Fatal("禁用应 200")
	}
	if st := findStatus(g.pool, uid); !st.Disabled {
		t.Fatalf("禁用未生效: %+v", st)
	}
	if patch("enable") != http.StatusOK {
		t.Fatal("启用应 200")
	}
	if st := findStatus(g.pool, uid); st.Disabled {
		t.Fatalf("启用未生效: %+v", st)
	}
	if patch("nope") != http.StatusBadRequest {
		t.Fatal("未知动作应 400")
	}

	// 面板「检测」：sessionid 有效 → ok=true。
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.SetPathValue("uid", uid)
	rec := httptest.NewRecorder()
	g.RefreshHandler(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("检测应报有效: %d %s", rec.Code, rec.Body.String())
	}
}

func TestStatusAndModelEntries(t *testing.T) {
	f := &fakeDoubao{deadSessions: map[string]bool{}}
	g, _ := newTestGateway(t, f)

	rec := httptest.NewRecorder()
	g.StatusHandler(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if !strings.Contains(rec.Body.String(), `"has_accounts":false`) {
		t.Fatalf("空池状态错误: %s", rec.Body.String())
	}
	if len(g.ModelEntries()) != 0 {
		t.Fatal("空池不应透出模型")
	}

	doImport(g, "abcdef1234567890")
	if !g.Servable() || len(g.ModelEntries()) != 1 {
		t.Fatal("有账号后应可服务并透出一个模型")
	}
	if g.ModelEntries()[0]["id"] != "doubao:doubao" {
		t.Fatalf("模型 id 应为 doubao:doubao: %v", g.ModelEntries()[0])
	}
}

// 冷却到期的账号应自动回到可服务（不必手动清）。
func TestCooldownExpires(t *testing.T) {
	g, _ := newTestGateway(t, &fakeDoubao{deadSessions: map[string]bool{}})
	doImport(g, "abcdef1234567890")
	uid := g.pool.UIDs()[0]
	g.pool.Cooldown(uid, 30*time.Millisecond, "quota")
	if g.Servable() {
		t.Fatal("冷却中不应可服务")
	}
	time.Sleep(50 * time.Millisecond)
	if !g.Servable() {
		t.Fatal("冷却到期后应自动可服务")
	}
}

func TestDeleteUnknownUIDNoPanic(t *testing.T) {
	g, _ := newTestGateway(t, &fakeDoubao{deadSessions: map[string]bool{}})
	req := httptest.NewRequest(http.MethodDelete, "/x", nil)
	req.SetPathValue("uid", "nope")
	rec := httptest.NewRecorder()
	g.DeleteHandler(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除未知 uid 应幂等 200: %d", rec.Code)
	}
}
