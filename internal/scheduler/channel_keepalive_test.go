package scheduler

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/batchgate"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
)

// TestRunKeepaliveNowRunsChannelKeepaliveHooks 系统保活时点（含面板手动「全部保活」
// 之外的主池保活入口）必须把渠道账号一起带上；钩子在 doKeepalive 末尾执行，
// 定时与手动两条入口都覆盖。
func TestRunKeepaliveNowRunsChannelKeepaliveHooks(t *testing.T) {
	var called atomic.Int64
	s := New(Config{
		Pool:           pool.New(""),
		KeepaliveHours: []int{22},
	})
	s.SetChannelKeepaliveHooks([]ChannelCheckinHook{{
		Name: "qoder",
		Run: func() []string {
			called.Add(1)
			return []string{"u1: 保活成功"}
		},
	}})
	s.RunKeepaliveNow()
	if got := called.Load(); got != 1 {
		t.Fatalf("channel keepalive hook called %d times, want 1", got)
	}
}

// TestRunKeepaliveNowWithoutHooks 未挂载渠道钩子（渠道关闭）时主池保活照常跑通，
// 钩子机制对既有行为零回归。
func TestRunKeepaliveNowWithoutHooks(t *testing.T) {
	s := New(Config{Pool: pool.New(""), KeepaliveHours: []int{22}})
	s.RunKeepaliveNow()
}

// TestChannelKeepaliveHookPanicIsolated 单个渠道 panic 不能带走保活流程。
func TestChannelKeepaliveHookPanicIsolated(t *testing.T) {
	var called atomic.Int64
	s := New(Config{Pool: pool.New(""), KeepaliveHours: []int{22}})
	s.SetChannelKeepaliveHooks([]ChannelCheckinHook{
		{Name: "broken", Run: func() []string { panic("boom") }},
		{Name: "qoder", Run: func() []string { called.Add(1); return []string{"u1: 保活成功"} }},
	})
	s.RunKeepaliveNow()
	if got := called.Load(); got != 1 {
		t.Fatalf("healthy hook called %d times, want 1", got)
	}
}

// TestRunKeepaliveNowAsyncBusyReturnsFalse 面板手动入口：闸门被占用时必须同步
// 返回 false（面板据此回 409），而不是先回 started=true 再静默跳过。
func TestRunKeepaliveNowAsyncBusyReturnsFalse(t *testing.T) {
	var called atomic.Int64
	s := New(Config{Pool: pool.New(""), KeepaliveHours: []int{22}})
	s.SetChannelKeepaliveHooks([]ChannelCheckinHook{{
		Name: "qoder",
		Run:  func() []string { called.Add(1); return nil },
	}})
	// 模拟别的批量任务占着闸门。
	if ok, _ := s.batch.TryAcquire(batchgate.Hold{Name: "手动签到", Checkin: true}); !ok {
		t.Fatal("闸门应空闲")
	}
	if ok, note := s.RunKeepaliveNowAsync(); ok {
		t.Fatal("闸门忙时应返回 false")
	} else if note == "" {
		t.Fatal("闸门忙时应返回占用方说明")
	}
	s.batch.Release()
	if got := called.Load(); got != 0 {
		t.Fatalf("闸门忙时不应执行任何保活，got %d", got)
	}
}

// TestRunKeepaliveNowAsyncRunsInBackground 抢到闸门时返回 true 并在后台跑完。
func TestRunKeepaliveNowAsyncRunsInBackground(t *testing.T) {
	done := make(chan struct{})
	s := New(Config{Pool: pool.New(""), KeepaliveHours: []int{22}})
	s.SetChannelKeepaliveHooks([]ChannelCheckinHook{{
		Name: "qoder",
		Run:  func() []string { close(done); return nil },
	}})
	if ok, _ := s.RunKeepaliveNowAsync(); !ok {
		t.Fatal("闸门空闲时应返回 true")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("后台保活未执行")
	}
	// 闸门必须在后台任务结束后释放，否则后续批量全被拒。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := s.batch.TryAcquire(batchgate.Hold{Name: "probe"}); ok {
			s.batch.Release()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("后台任务结束后闸门未释放")
}
