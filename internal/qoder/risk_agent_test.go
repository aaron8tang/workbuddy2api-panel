package qoder

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRiskIdentityMintsViaAgent(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mint" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("X-Umid-Token"); got != "test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		atomic.AddInt32(&calls, 1)
		var req struct {
			Account string `json:"account"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"machineCode": "mc-agent", "machineToken": "mt-agent", "machineType": "desktop",
			"account": req.Account, "expiresAt": time.Now().Add(time.Hour).Unix(),
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	uid := "agent-uid-1"
	riskCache.Delete(uid)
	g := &Gateway{cfg: Config{UmidPath: dir, UmidAgentURL: srv.URL, UmidAgentToken: "test-token"}}

	id, note := g.riskIdentity(uid)
	if note != "" {
		t.Fatalf("note = %q, want empty", note)
	}
	if id.MachineCode != "mc-agent" || id.MachineToken != "mt-agent" {
		t.Fatalf("identity = %+v", id)
	}
	// 回写文件，供容器重启后直接复用。
	raw, err := os.ReadFile(filepath.Join(dir, uid+".json"))
	if err != nil {
		t.Fatalf("identity file not written: %v", err)
	}
	var saved RiskIdentity
	if err := json.Unmarshal(raw, &saved); err != nil || saved.MachineToken != "mt-agent" {
		t.Fatalf("saved identity = %+v err=%v", saved, err)
	}
	// 第二次应命中内存缓存，不再打代理。
	if _, _ = g.riskIdentity(uid); atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("agent calls = %d, want 1 (cache miss)", calls)
	}
	riskCache.Delete(uid)
}

func TestRiskIdentityRefreshesExpiredFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"machineCode": "mc-new", "machineToken": "mt-new", "machineType": "desktop",
			"expiresAt": time.Now().Add(time.Hour).Unix(),
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	uid := "agent-uid-expired"
	riskCache.Delete(uid)
	old := `{"machineCode":"mc-old","machineToken":"mt-old","expiresAt":` +
		strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10) + `}`
	if err := os.WriteFile(filepath.Join(dir, uid+".json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{cfg: Config{UmidPath: dir, UmidAgentURL: srv.URL}}
	id, note := g.riskIdentity(uid)
	if note != "" || id.MachineToken != "mt-new" {
		t.Fatalf("id=%+v note=%q", id, note)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, uid+".json"))
	if !strings.Contains(string(raw), "mt-new") {
		t.Fatalf("file not refreshed: %s", raw)
	}
	riskCache.Delete(uid)
}

func TestRiskIdentityExpiredWithoutAgent(t *testing.T) {
	dir := t.TempDir()
	uid := "agent-uid-no-agent"
	riskCache.Delete(uid)
	old := `{"machineCode":"mc-old","machineToken":"mt-old","expiresAt":` +
		strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10) + `}`
	if err := os.WriteFile(filepath.Join(dir, uid+".json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{cfg: Config{UmidPath: dir}}
	_, note := g.riskIdentity(uid)
	if !strings.Contains(note, "已过期") || !strings.Contains(note, "umid_agent_url") {
		t.Fatalf("note = %q", note)
	}
}
