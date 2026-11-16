// Package batchgate 批量任务全局闸门：TryLock 忙拒 + 持有者名透出。
//
// 背景（2026-10-26）：闸门忙时的拒绝日志只写「被拒方」，从不写「谁在占用」——
// 用户看到「批量任务执行中，trae 手动签到 本轮跳过（闸门互斥）」完全不知道
// 正在跑的是什么批量、结束后要不要重新手动触发。sync.Mutex 本身无持有者信息，
// 这里在锁外补一份持有者描述（TryAcquire 写入 / Release 清空），拒绝日志与
// 面板 409 提示据此带上「正在执行「…」」与签到覆盖结论。
package batchgate

import (
	"sync"
	"sync/atomic"
)

// Hold 一次批量持有的描述：闸门占用期间可被读取（拒绝日志 / 面板提示）。
type Hold struct {
	// Name 展示名，如「手动签到」「定时批量/签到」「trae 签到重试」。
	Name string
	// Checkin 该批次是否覆盖「全量签到」语义：签到本体、含签到族的定时批量、
	// 签到重试（受限账号由重试闭环自愈）均为 true；单账号签到只覆盖一个号，
	// 不算覆盖。决定被拒的全量签到「结束后要不要重新手动触发」的结论。
	Checkin bool
}

// Gate 批量闸门。零值可用（测试直接字面构造宿主结构体）。
type Gate struct {
	mu   sync.Mutex
	hold atomic.Pointer[Hold]
}

// TryAcquire 尝试独占：成功返回 (true, "")，调用方负责在批次结束后 Release；
// 忙时返回 (false, note)，note 为面向被拒方的完整说明（谁在跑 + 签到覆盖结论），
// 取自拒绝瞬间的持有者快照（持有者恰在此时释放则兜底「未知任务」）。
func (g *Gate) TryAcquire(h Hold) (bool, string) {
	if g.mu.TryLock() {
		g.hold.Store(&h)
		return true, ""
	}
	return false, g.note(h.Checkin)
}

// Rename 更新当前批次描述（持有者内部推进时用，如主池定时批量逐族执行时
// 把占用名细化到「定时批量/签到」）。仅持有者可调用；未持锁时 no-op。
func (g *Gate) Rename(h Hold) {
	if g.hold.Load() != nil {
		g.hold.Store(&h)
	}
}

// Release 释放闸门并清持有者（仅 Acquire 成功的调用方调用）。
func (g *Gate) Release() {
	g.hold.Store(nil)
	g.mu.Unlock()
}

// OwnerName 当前持有者展示名；空闲或竞态窗口内已释放时返回 "未知任务"。
func (g *Gate) OwnerName() string {
	if h := g.hold.Load(); h != nil {
		return h.Name
	}
	return "未知任务"
}

// CheckinBusyNote 全量签到入口的忙态探测（面板 409 提示用）：
// 空闲返回 (false, "")；占用返回 (true, 提示)。
func (g *Gate) CheckinBusyNote() (bool, string) {
	if g.hold.Load() == nil {
		return false, ""
	}
	return true, g.note(true)
}

// note 忙时说明：谁在跑 + 被拒的是全量签到请求时，结束后要不要重新手动触发。
// 竞态窗口内持有者已释放时显示「未知任务」。
func (g *Gate) note(checkin bool) string {
	name := "未知任务"
	covers := false
	if h := g.hold.Load(); h != nil {
		name, covers = h.Name, h.Checkin
	}
	note := "批量任务执行中（正在执行「" + name + "」）"
	if !checkin {
		return note
	}
	if covers {
		return note + "——全量签到已由它覆盖，结束后无需重新触发"
	}
	return note + "——它不覆盖全量签到，结束后需要的话请重新手动触发"
}
