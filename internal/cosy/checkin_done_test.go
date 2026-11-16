// checkin_done_test.go cosy 池「今日已签」观测回归（2026-10-26）。
// qoder / qoderwork / qwenwork 三渠道共用本池类型，语义与主池一致：
// NoteCheckinDone 标记当日、Status.CheckinDone 跨零点自然过期、重启不丢。
package cosy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNoteCheckinDoneMarksToday(t *testing.T) {
	p := NewPool("")
	p.Add(&Account{UID: "u1"})
	p.Add(&Account{UID: "u2"})

	if st, _ := p.Status("u1"); st.CheckinDone {
		t.Fatal("未签到账号不应显示已签")
	}
	p.NoteCheckinDone("u1")
	st, ok := p.Status("u1")
	if !ok || !st.CheckinDone {
		t.Fatalf("标记后应显示已签: %+v", st)
	}
	if st, _ := p.Status("u2"); st.CheckinDone {
		t.Fatal("未标记账号不应显示已签")
	}
	p.NoteCheckinDone("no-such-uid") // 不 panic
}

func TestCheckinDonePersists(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "cosy_state.json")
	p := NewPool(fp)
	p.Add(&Account{UID: "u1"})
	p.NoteCheckinDone("u1")
	p.SaveState()

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"last_checkin_day"`) {
		t.Fatalf("state 缺少 last_checkin_day:\n%s", raw)
	}
	p2 := NewPool(fp)
	p2.Add(&Account{UID: "u1"})
	if st, _ := p2.Status("u1"); !st.CheckinDone {
		t.Fatal("重启后当日已签状态丢失")
	}
}

func TestCheckinDoneExpiredYesterday(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "cosy_state.json")
	p := NewPool(fp)
	p.Add(&Account{UID: "u1"})
	p.NoteCheckinDone("u1")
	p.SaveState()

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	raw = []byte(strings.Replace(string(raw), time.Now().Format("2006-01-02"), yesterday, 1))
	if err := os.WriteFile(fp, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p2 := NewPool(fp)
	p2.Add(&Account{UID: "u1"})
	if st, _ := p2.Status("u1"); st.CheckinDone {
		t.Fatal("昨日签到记录不应显示为今日已签")
	}
}
