// pool.go AiWork 账号池：轮转选号 + 错误冷却 + 运行态持久化（state.json）。
// 结构对齐 doubao/pool.go，额外带 credits / 签到标记供面板展示。
package aiwork

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// entry 池内一条。
type entry struct {
	cred     *Cred
	cooling  bool
	until    time.Time
	reason   string
	disabled bool
	errCount int
	// credits 剩余额度（usage-summary remainingCredits；-1 = 未知）。
	credits int64
	// checkinDone 今日已签到。
	checkinDone bool
}

// Status 单账号对外视图。
type Status struct {
	UID         string `json:"uid"`
	Nickname    string `json:"nickname,omitempty"`
	Cooling     bool   `json:"cooling"`
	Until       string `json:"until,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Disabled    bool   `json:"disabled"`
	ErrCount    int    `json:"err_count,omitempty"`
	Credits     int64  `json:"credits"`
	CheckinDone bool   `json:"checkin_done,omitempty"`
}

// Pool 账号池；stateFp 非空时运行态持久化（原子写），空 = 纯内存模式。
type Pool struct {
	mu      sync.Mutex
	byUID   map[string]*entry
	stateFp string
}

// stateEntry state 文件单账号条目（只存运行态；凭证本体在 auths/aiwork-*.json）。
type stateEntry struct {
	Until       *time.Time `json:"until,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	Disabled    bool       `json:"disabled,omitempty"`
	ErrCount    int        `json:"err_count,omitempty"`
	Credits     int64      `json:"credits,omitempty"`
	CheckinDone bool       `json:"checkin_done,omitempty"`
}

type stateFile struct {
	Accounts map[string]stateEntry `json:"accounts"`
}

// NewPool 构建账号池；stateFp 非空时尝试加载历史运行态。
func NewPool(stateFp string) *Pool {
	p := &Pool{byUID: map[string]*entry{}, stateFp: stateFp}
	if stateFp != "" {
		p.load()
	}
	return p
}

func (p *Pool) load() {
	raw, err := os.ReadFile(p.stateFp)
	if err != nil {
		return
	}
	var sf stateFile
	if json.Unmarshal(raw, &sf) != nil {
		return
	}
	for uid, s := range sf.Accounts {
		var until time.Time
		if s.Until != nil {
			until = *s.Until
		}
		p.byUID[uid] = &entry{
			cred:        &Cred{}, // placeholder；SyncToDir 对齐真实凭证
			until:       until,
			reason:      s.Reason,
			disabled:    s.Disabled,
			errCount:    s.ErrCount,
			credits:     s.Credits,
			checkinDone: s.CheckinDone,
		}
	}
}

// saveLocked 原子写 state 文件（调用方必须已持 p.mu）。
func (p *Pool) saveLocked() {
	if p.stateFp == "" {
		return
	}
	sf := stateFile{Accounts: make(map[string]stateEntry, len(p.byUID))}
	for uid, e := range p.byUID {
		se := stateEntry{
			Reason:      e.reason,
			Disabled:    e.disabled,
			ErrCount:    e.errCount,
			Credits:     e.credits,
			CheckinDone: e.checkinDone,
		}
		if !e.until.IsZero() {
			u := e.until
			se.Until = &u
		}
		sf.Accounts[uid] = se
	}
	raw, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(p.stateFp); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	tmp := p.stateFp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, p.stateFp)
}

// SyncToDir 对齐目录：新账号加入、消失的剔除（运行态按 UID 保留）。
func (p *Pool) SyncToDir(creds []*Cred) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]bool{}
	for _, cr := range creds {
		uid := cr.SafeUID()
		seen[uid] = true
		if e, ok := p.byUID[uid]; ok {
			e.cred = cr
			continue
		}
		p.byUID[uid] = &entry{cred: cr, credits: -1}
	}
	for uid := range p.byUID {
		if !seen[uid] {
			delete(p.byUID, uid)
		}
	}
	p.saveLocked()
}

// Upsert 新增或更新单个账号（只增不删，其余账号原样保留）。
func (p *Pool) Upsert(cr *Cred) {
	p.mu.Lock()
	defer p.mu.Unlock()
	uid := cr.SafeUID()
	if e, ok := p.byUID[uid]; ok {
		e.cred = cr
		p.saveLocked()
		return
	}
	p.byUID[uid] = &entry{cred: cr, credits: -1}
	p.saveLocked()
}

// Remove 移除账号。
func (p *Pool) Remove(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.byUID[uid]; ok {
		delete(p.byUID, uid)
		p.saveLocked()
	}
}

// Get 取账号凭据（未找到 nil）。
func (p *Pool) Get(uid string) *Cred {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		return e.cred
	}
	return nil
}

// UIDs 全部账号（排序稳定）。
func (p *Pool) UIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.byUID))
	for uid := range p.byUID {
		out = append(out, uid)
	}
	sort.Strings(out)
	return out
}

// healthy 未禁用且未冷却。
func (e *entry) healthy(now time.Time) bool {
	return !e.disabled && (e.until.IsZero() || now.After(e.until))
}

// Pick 取一个健康账号（跳过 tried；连败计数低者优先）。
func (p *Pool) Pick(tried map[string]bool) (string, *Cred) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var bestUID string
	var best *entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !e.healthy(now) || !e.cred.Valid() {
			continue
		}
		if best == nil || e.errCount < best.errCount {
			bestUID, best = uid, e
		}
	}
	if best == nil {
		return "", nil
	}
	return bestUID, best.cred
}

// Cooldown 冷却。
func (p *Pool) Cooldown(uid string, d time.Duration, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.until = time.Now().Add(d)
		e.reason = reason
		e.errCount = 0
		p.saveLocked()
	}
}

// Disable 永久禁用（sk/凭证失效时由 gateway 调用）。
func (p *Pool) Disable(uid, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.disabled = true
		e.reason = reason
		p.saveLocked()
	}
}

// Enable 解禁。
func (p *Pool) Enable(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.disabled = false
		e.reason = ""
		e.errCount = 0
		e.until = time.Time{}
		p.saveLocked()
	}
}

// ClearCooldown 清冷却。
func (p *Pool) ClearCooldown(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.until = time.Time{}
		e.reason = ""
		e.errCount = 0
		p.saveLocked()
	}
}

// NoteError 连败计数；达阈值自动冷却。
func (p *Pool) NoteError(uid string, threshold int, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.errCount++
		if threshold > 0 && e.errCount >= threshold {
			e.until = time.Now().Add(d)
			e.reason = "consecutive errors"
			e.errCount = 0
		}
		p.saveLocked()
	}
}

// NoteSuccess 清零连败。
func (p *Pool) NoteSuccess(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		if e.errCount != 0 {
			e.errCount = 0
			p.saveLocked()
		}
	}
}

// SetCredits 记录剩余额度（-1 = 未知）。
func (p *Pool) SetCredits(uid string, credits int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.credits = credits
		p.saveLocked()
	}
}

// NoteCheckinDone 标记今日已签到。
func (p *Pool) NoteCheckinDone(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e, ok := p.byUID[uid]; ok {
		e.checkinDone = true
		p.saveLocked()
	}
}

// List 全部账号状态。
func (p *Pool) List() []Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	uids := make([]string, 0, len(p.byUID))
	for uid := range p.byUID {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	out := make([]Status, 0, len(uids))
	for _, uid := range uids {
		e := p.byUID[uid]
		st := Status{
			UID:         uid,
			Nickname:    e.cred.Nickname,
			Cooling:     !e.until.IsZero() && now.Before(e.until),
			Reason:      e.reason,
			Disabled:    e.disabled,
			ErrCount:    e.errCount,
			Credits:     e.credits,
			CheckinDone: e.checkinDone,
		}
		if !e.until.IsZero() {
			st.Until = e.until.Format(time.RFC3339)
		}
		out = append(out, st)
	}
	return out
}
