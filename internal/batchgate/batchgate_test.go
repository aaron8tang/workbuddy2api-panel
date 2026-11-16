package batchgate

import "testing"

func TestTryAcquireBusyNoteAndRelease(t *testing.T) {
	var g Gate
	ok, note := g.TryAcquire(Hold{Name: "定时批量/签到", Checkin: true})
	if !ok || note != "" {
		t.Fatalf("first acquire: ok=%v note=%q", ok, note)
	}
	ok, note = g.TryAcquire(Hold{Name: "手动签到", Checkin: true})
	if ok {
		t.Fatal("second acquire should fail while held")
	}
	want := "批量任务执行中（正在执行「定时批量/签到」）——全量签到已由它覆盖，结束后无需重新触发"
	if note != want {
		t.Errorf("note=%q want %q", note, want)
	}

	g.Rename(Hold{Name: "余额刷新", Checkin: false})
	_, note = g.TryAcquire(Hold{Name: "手动签到", Checkin: true})
	want = "批量任务执行中（正在执行「余额刷新」）——它不覆盖全量签到，结束后需要的话请重新手动触发"
	if note != want {
		t.Errorf("note after rename=%q want %q", note, want)
	}

	g.Release()
	if _, note := g.CheckinBusyNote(); note != "" {
		t.Errorf("after release CheckinBusyNote=%q want empty", note)
	}
	if ok, _ := g.TryAcquire(Hold{Name: "手动签到", Checkin: true}); !ok {
		t.Fatal("reacquire after release should succeed")
	}
	g.Release()
}

func TestRenameWithoutHoldIsNoop(t *testing.T) {
	var g Gate
	g.Rename(Hold{Name: "幽灵"})
	if _, note := g.CheckinBusyNote(); note != "" {
		t.Fatal("rename on idle gate must not set hold")
	}
}

func TestNoteUnknownOwner(t *testing.T) {
	var g Gate
	// 「未知任务」兜底只发生在 TryAcquire 拿到 mu 与写入 hold 之间的竞态窗口
	// （hold 为 nil 但锁已占）。窗口极窄无法确定性构造，直接测未导出的 note。
	want := "批量任务执行中（正在执行「未知任务」）——它不覆盖全量签到，结束后需要的话请重新手动触发"
	if got := g.note(true); got != want {
		t.Errorf("note=%q want %q", got, want)
	}
	want = "批量任务执行中（正在执行「未知任务」）"
	if got := g.note(false); got != want {
		t.Errorf("note(non-checkin)=%q want %q", got, want)
	}
}
