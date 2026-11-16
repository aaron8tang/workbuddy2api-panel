// state_persist_test.go CodeArts 池 state.json 持久化回归（2026-10-27）：
// 冷却/禁用/「今日已签」运行态写盘往返不丢；凭证不落 state（本体在 auths/）；
// 恢复后 placeholder 凭证被 Pick 跳过、SyncToDir 对齐后可用。
package codearts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatePersistsAndRestores(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "codearts_state.json")

	p := NewPool(fp)
	p.SyncToDir([]*Credential{{UserID: "u1", UserName: "u1"}})
	p.NoteCheckinDone("u1")
	p.Cooldown("u1", time.Hour, "quota exhausted")

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"last_checkin_day"`) {
		t.Fatalf("state 缺少运行态字段:\n%s", s)
	}
	if strings.Contains(s, "AKIDexample") || strings.Contains(s, `"secret_access_key"`) {
		t.Fatal("state 不应包含凭证字段（本体在 auths/）")
	}

	// 重启：新池加载 state，再对齐磁盘凭证。
	p2 := NewPool(fp)
	p2.SyncToDir([]*Credential{{UserID: "u1", UserName: "u1", AccessKeyID: "AK", SecretAccess: "SK"}})
	st := findStatus(p2, "u1")
	if !st.CheckinDone || st.Until == "" {
		t.Fatalf("恢复后运行态丢失: %+v", st)
	}
	// 冷却中的账号不可被 Pick（健康口径）。
	if uid, _ := p2.Pick(nil); uid != "" {
		t.Fatalf("冷却账号恢复后不应可被选号: %q", uid)
	}
	// 清冷却后可用（凭证已对齐）。
	p2.ClearCooldown("u1")
	uid, cr := p2.Pick(nil)
	if uid == "" || cr == nil || !cr.Valid() {
		t.Fatalf("清冷却后 Pick 应可用: uid=%q cr=%v", uid, cr)
	}
}

func TestStateDisabledAccountNotPickable(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "codearts_state.json")

	p := NewPool(fp)
	p.SyncToDir([]*Credential{{UserID: "u1", UserName: "u1"}})
	p.Disable("u1", "session dead")

	// 重启后：状态恢复（禁用），即使凭证对齐也不可被 Pick。
	p2 := NewPool(fp)
	p2.SyncToDir([]*Credential{{UserID: "u1", UserName: "u1", AccessKeyID: "AK", SecretAccess: "SK"}})
	if uid, _ := p2.Pick(nil); uid != "" {
		t.Fatalf("禁用账号恢复后不应可被选号: %q", uid)
	}
}

func TestStatePlaceholderNotPickable(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "codearts_state.json")

	p := NewPool(fp)
	p.SyncToDir([]*Credential{{UserID: "u1", UserName: "u1"}})
	p.NoteCheckinDone("u1")

	// 重启但磁盘凭证丢失：placeholder 空凭证必须被 Pick 跳过。
	p2 := NewPool(fp)
	if uid, cr := p2.Pick(nil); uid != "" || cr != nil {
		t.Fatalf("placeholder 凭证不应可被选号: uid=%q cr=%v", uid, cr)
	}
}

func TestNoStateFileMemoryOnly(t *testing.T) {
	// stateFp 空 = 纯内存模式：不写盘、行为不变（老配置零回归）。
	p := NewPool("")
	p.Upsert(&Credential{UserID: "u1", UserName: "u1"})
	p.NoteCheckinDone("u1")
	if st := findStatus(p, "u1"); !st.CheckinDone {
		t.Fatal("内存模式下标记应生效")
	}
}

func TestStateCorruptFileIgnored(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "codearts_state.json")
	if err := os.WriteFile(fp, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 损坏文件静默忽略（回落内存模式），不 panic 不 fail fast。
	p := NewPool(fp)
	p.Upsert(&Credential{UserID: "u1", UserName: "u1"})
	if st := findStatus(p, "u1"); st.CheckinDone {
		t.Fatal("损坏 state 不应误恢复状态")
	}
}
