// checkin_done_test.go 三渠道「今日已签」观测回归（2026-10-26）：
// trae / cosy（qoder·qoderwork·qwenwork 共用池）/ codearts 的 NoteCheckinDone
// 与 Status.CheckinDone 语义必须与主池一致——面板账号行「已签」按钮的数据源。
package codearts

import (
	"testing"
)

func TestNoteCheckinDoneMarksToday(t *testing.T) {
	p := NewPool("")
	p.Upsert(&Credential{UserID: "u1", UserName: "u1"})
	p.Upsert(&Credential{UserID: "u2", UserName: "u2"})

	if st := findStatus(p, "u1"); st.CheckinDone {
		t.Fatal("未签到账号不应显示已签")
	}
	p.NoteCheckinDone("u1")
	if st := findStatus(p, "u1"); !st.CheckinDone {
		t.Fatal("标记后应显示已签")
	}
	if st := findStatus(p, "u2"); st.CheckinDone {
		t.Fatal("未标记账号不应显示已签")
	}
	// 未知 uid 不 panic。
	p.NoteCheckinDone("no-such-uid")
}

// findStatus 从 List() 里取指定 uid 的状态（List 是面板 AccountsHandler 的数据源）。
func findStatus(p *Pool, uid string) Status {
	for _, st := range p.List() {
		if st.UID == uid {
			return st
		}
	}
	return Status{}
}
