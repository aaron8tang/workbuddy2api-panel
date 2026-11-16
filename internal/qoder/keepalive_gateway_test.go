package qoder

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
)

const keepaliveSSE = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n" +
	"data: [DONE]\n\n"

const keepaliveInvalidModelSSE = "event: error\n" +
	"data: {\"code\":\"invalid_model_error\",\"message\":\"Unsupported model\",\"type\":\"invalid_model_error\"}\n\n"

// newKeepaliveTestGateway 构造一个完全指向 httptest 的网关（不触碰真实上游）。
// UmidPath 指向空目录，避免 riskIdentity 去执行宿主机真实的 runtime-info.exe。
func newKeepaliveTestGateway(t *testing.T, srv *httptest.Server, uid string) *Gateway {
	t.Helper()
	dir := t.TempDir()
	cr := &Cred{UID: uid, Name: "keepalive-test", DT: "dt-test"}
	p := cosy.NewPool(filepath.Join(dir, "pool_state.json"))
	p.SyncToDir([]*cosy.Account{cosy.NewAccount(uid, "keepalive-test", cr.fingerprint(), cr)})
	return &Gateway{
		cfg: Config{
			Pool:               p,
			Upstream:           &Client{HTTP: srv.Client(), CLIBase: srv.URL, OpenAPI: srv.URL, UserAgent: "test"},
			UmidPath:           dir,
			KeepaliveStateFile: filepath.Join(dir, "qoder_keepalive.json"),
		},
		keepaliveStates: map[string]keepaliveDayState{},
	}
}

func keepaliveTestServer(t *testing.T, chat func(model string, w http.ResponseWriter)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var chatCalls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/model/v1/chat/completions":
			chatCalls.Add(1)
			var body struct {
				Model     string           `json:"model"`
				Messages  []map[string]any `json:"messages"`
				Stream    bool             `json:"stream"`
				MaxTokens int              `json:"max_tokens"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode chat body: %v", err)
			}
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			if r.Header.Get("Authorization") != "Bearer dt-test" {
				t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
			}
			if r.Header.Get("X-Request-ID") == "" || r.Header.Get("X-Session-ID") == "" {
				t.Error("missing X-Request-ID / X-Session-ID")
			}
			if !body.Stream || body.MaxTokens != 1 || len(body.Messages) != 1 {
				t.Errorf("probe shape: stream=%v max_tokens=%d messages=%d", body.Stream, body.MaxTokens, len(body.Messages))
			}
			if len(body.Messages) == 1 && body.Messages[0]["content"] != "hi" {
				t.Errorf("probe content = %v", body.Messages[0]["content"])
			}
			w.Header().Set("Content-Type", "text/event-stream")
			chat(body.Model, w)
		case "/sash/api/v1/ai-conversations/seat-activity":
			if r.Header.Get("Cosy-ClientType") != sashClientType {
				t.Errorf("seat-activity Cosy-ClientType = %q, want %q", r.Header.Get("Cosy-ClientType"), sashClientType)
			}
			fmt.Fprint(w, `{"cumulativeActiveDays":7,"currentConsecutiveDays":3,"maxConsecutiveDays":5,"lastActiveDate":"2026-11-05"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &chatCalls
}

// TestKeepaliveChatMinimalConversation 断言保活发的是一次完整真实对话，
// 且读完整 SSE 流到 [DONE] 才算成功。
func TestKeepaliveChatMinimalConversation(t *testing.T) {
	srv, calls := keepaliveTestServer(t, func(model string, w http.ResponseWriter) {
		fmt.Fprint(w, keepaliveSSE)
	})
	g := newKeepaliveTestGateway(t, srv, "uid-keepalive-1")
	cr := &Cred{UID: "uid-keepalive-1", DT: "dt-test"}
	model, err := g.keepaliveChat(cr)
	if err != nil {
		t.Fatalf("keepaliveChat: %v", err)
	}
	if model != "ultimate" {
		t.Fatalf("first usable model = %q, want ultimate", model)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("chat calls = %d, want 1", got)
	}
}

// TestKeepaliveChatFallsBackWhenModelRejected 上游模型目录变更后（fast 已失效），
// 候选列表必须自动回退到下一个可用 key。
func TestKeepaliveChatFallsBackWhenModelRejected(t *testing.T) {
	var mu sync.Mutex
	var tried []string
	srv, calls := keepaliveTestServer(t, func(model string, w http.ResponseWriter) {
		mu.Lock()
		tried = append(tried, model)
		mu.Unlock()
		if model == "ultimate" {
			fmt.Fprint(w, keepaliveInvalidModelSSE)
			return
		}
		fmt.Fprint(w, keepaliveSSE)
	})
	g := newKeepaliveTestGateway(t, srv, "uid-keepalive-2")
	model, err := g.keepaliveChat(&Cred{UID: "uid-keepalive-2", DT: "dt-test"})
	if err != nil {
		t.Fatalf("keepaliveChat: %v", err)
	}
	if model != "qmodel" {
		t.Fatalf("fallback model = %q, want qmodel", model)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("chat calls = %d, want 2", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(tried) < 2 || tried[0] != "ultimate" || tried[1] != "qmodel" {
		t.Fatalf("model order = %v", tried)
	}
}

// TestKeepaliveChatFailsWhenAllModelsRejected 全部候选失败时明确报错，不静默成功。
func TestKeepaliveChatFailsWhenAllModelsRejected(t *testing.T) {
	srv, _ := keepaliveTestServer(t, func(model string, w http.ResponseWriter) {
		fmt.Fprint(w, keepaliveInvalidModelSSE)
	})
	g := newKeepaliveTestGateway(t, srv, "uid-keepalive-3")
	_, err := g.keepaliveChat(&Cred{UID: "uid-keepalive-3", DT: "dt-test"})
	if err == nil {
		t.Fatal("want error when every model candidate is rejected")
	}
}

// TestKeepaliveOneIdempotentPerDay 同一自然日重复触发只发一次对话（服务端活跃度
// 是 T+1 离线结算，不能用 lastActiveDate 判幂等，必须靠本地记账）。
func TestKeepaliveOneIdempotentPerDay(t *testing.T) {
	stagger.SetTestFactor(0)
	defer stagger.SetTestFactor(1)
	srv, calls := keepaliveTestServer(t, func(model string, w http.ResponseWriter) {
		fmt.Fprint(w, keepaliveSSE)
	})
	uid := "uid-keepalive-idem"
	g := newKeepaliveTestGateway(t, srv, uid)

	first, ok := g.KeepaliveOne(uid)
	if !ok || !first.OK || first.Already {
		t.Fatalf("first = %+v ok=%v, want successful fresh keepalive", first, ok)
	}
	if first.ActiveDays != 7 || first.ConsecutiveDays != 3 || first.LastActiveDate != "2026-11-05" {
		t.Fatalf("seat snapshot = %+v", first)
	}
	second, ok := g.KeepaliveOne(uid)
	if !ok || !second.OK || !second.Already {
		t.Fatalf("second = %+v ok=%v, want already", second, ok)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("chat calls = %d, want 1 (same-day idempotent)", got)
	}
	if line := keepaliveResultLine(first); !strings.Contains(line, "活跃累计 7 天") {
		t.Fatalf("result line missing activity: %s", line)
	}
}

// TestKeepaliveStatePersistsAcrossRestart 记账落盘后，新 Gateway 加载状态仍认为今日已完成。
func TestKeepaliveStatePersistsAcrossRestart(t *testing.T) {
	stagger.SetTestFactor(0)
	defer stagger.SetTestFactor(1)
	srv, calls := keepaliveTestServer(t, func(model string, w http.ResponseWriter) {
		fmt.Fprint(w, keepaliveSSE)
	})
	uid := "uid-keepalive-restart"
	g1 := newKeepaliveTestGateway(t, srv, uid)
	if _, ok := g1.KeepaliveOne(uid); !ok {
		t.Fatal("first keepalive failed")
	}
	// 同一个状态文件重新构造网关（模拟容器重建）。
	dir := filepath.Dir(g1.cfg.KeepaliveStateFile)
	cr := &Cred{UID: uid, Name: "keepalive-test", DT: "dt-test"}
	p := cosy.NewPool(filepath.Join(dir, "pool_state.json"))
	p.SyncToDir([]*cosy.Account{cosy.NewAccount(uid, "keepalive-test", cr.fingerprint(), cr)})
	g2 := &Gateway{
		cfg: Config{
			Pool: p, Upstream: g1.cfg.Upstream, UmidPath: g1.cfg.UmidPath,
			KeepaliveStateFile: g1.cfg.KeepaliveStateFile,
		},
	}
	g2.keepaliveLoad()
	res, ok := g2.KeepaliveOne(uid)
	if !ok || !res.Already {
		t.Fatalf("after restart = %+v ok=%v, want already", res, ok)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("chat calls = %d, want 1", got)
	}
}

// TestKeepaliveAllSerializesAllAccounts 批量覆盖池内全部账号，结果逐账号一行。
func TestKeepaliveAllSerializesAllAccounts(t *testing.T) {
	stagger.SetTestFactor(0)
	defer stagger.SetTestFactor(1)
	srv, calls := keepaliveTestServer(t, func(model string, w http.ResponseWriter) {
		fmt.Fprint(w, keepaliveSSE)
	})
	dir := t.TempDir()
	uids := []string{"uid-ka-a", "uid-ka-b", "uid-ka-c"}
	accts := make([]*cosy.Account, 0, len(uids))
	for _, uid := range uids {
		cr := &Cred{UID: uid, Name: uid, DT: "dt-test"}
		accts = append(accts, cosy.NewAccount(uid, uid, cr.fingerprint(), cr))
	}
	p := cosy.NewPool(filepath.Join(dir, "pool_state.json"))
	p.SyncToDir(accts)
	g := &Gateway{
		cfg: Config{
			Pool: p, Upstream: &Client{HTTP: srv.Client(), CLIBase: srv.URL, OpenAPI: srv.URL, UserAgent: "test"},
			UmidPath: dir, KeepaliveStateFile: filepath.Join(dir, "keepalive.json"),
		},
		keepaliveStates: map[string]keepaliveDayState{},
	}
	lines := g.KeepaliveLogLines()
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1 (summary contract): %v", len(lines), lines)
	}
	if got := calls.Load(); got != int64(len(uids)) {
		t.Fatalf("chat calls = %d, want %d", got, len(uids))
	}
	if !strings.Contains(lines[0], fmt.Sprintf("完成 %d 账号：保活 %d", len(uids), len(uids))) {
		t.Fatalf("unexpected summary line: %s", lines[0])
	}
	// 一天内再次批量执行：全部命中幂等，不再打上游。
	again := g.KeepaliveLogLines()
	if got := calls.Load(); got != int64(len(uids)) {
		t.Fatalf("chat calls after re-run = %d, want %d", got, len(uids))
	}
	if len(again) != 1 || !strings.Contains(again[0], "今日已保活 "+fmt.Sprint(len(uids))) {
		t.Fatalf("expected already summary, got: %v", again)
	}
}

// TestKeepaliveActivityHandlerIsReadOnly 面板活跃快照接口只读本地状态，不触发上游。
func TestKeepaliveActivityHandlerIsReadOnly(t *testing.T) {
	stagger.SetTestFactor(0)
	defer stagger.SetTestFactor(1)
	srv, calls := keepaliveTestServer(t, func(model string, w http.ResponseWriter) {
		fmt.Fprint(w, keepaliveSSE)
	})
	g := newKeepaliveTestGateway(t, srv, "uid-keepalive-view")
	w := httptest.NewRecorder()
	g.ActivityHandler(w, httptest.NewRequest(http.MethodGet, "/panel/api/qoder/activity", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("activity handler made %d chat calls, want 0", got)
	}
	if _, ok := g.KeepaliveOne("uid-keepalive-view"); !ok {
		t.Fatal("keepalive failed")
	}
	w = httptest.NewRecorder()
	g.ActivityHandler(w, httptest.NewRequest(http.MethodGet, "/panel/api/qoder/activity", nil))
	var env struct {
		Today    string `json:"today"`
		Accounts []struct {
			UID           string `json:"uid"`
			KeepaliveToday bool  `json:"keepalive_today"`
			ActiveDays    int    `json:"active_days"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if len(env.Accounts) != 1 || !env.Accounts[0].KeepaliveToday || env.Accounts[0].ActiveDays != 7 {
		t.Fatalf("activity payload = %+v", env)
	}
}
