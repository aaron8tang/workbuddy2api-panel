package scheduler

import (
	"sync/atomic"
	"testing"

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
