// taskcenter.go 面板「任务中心」：全账号任务扫描 + 执行队列（可配并发）+
// 成长任务队列。
//
// 语义：
//   - 扫描（scan_all）：并发拉取每账号的成长任务列表（默认+小程序口径），
//     汇总出"未完成且可自动化"的待办清单（只读，不执行）。
//   - 执行队列（run_queue + queue）：把待办项按账号分组排队执行——账号内
//     串行（复用 per-account 锁，与单任务/一键完成互斥），账号间并发
//     （concurrency 信号量限制，默认 1）。队列状态可轮询。
package panel

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/stagger"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// ---------------------------------------------------------------------------
// 扫描（只读）
// ---------------------------------------------------------------------------

// scanAccountItem 单账号扫描结果。
type scanAccountItem struct {
	UID       string          `json:"uid"`
	Nickname  string          `json:"nickname"`
	Growth    []upstream.Task `json:"growth,omitempty"`
	GrowthErr string          `json:"growth_error,omitempty"`
}

// growthPending 任务是否"未完成且可自动化"。
func growthPending(t upstream.Task) bool {
	if t.Claimed {
		return false
	}
	// 上游锁定的任务不出待办：Sequential 族每日零点解锁一环，刚做完上一环时
	// 下一环以下发但 locked 形态出现在列表里——扫进队列只会 accept 不落账报
	// 失败（每日锁定窗口），零点解锁后自然回到待办。其余 locked（上游未开放）
	// 同语义：不该被自动化尝试。
	if t.Locked {
		return false
	}
	if t.Target > 0 && t.Current >= t.Target {
		// 达标未领：也入队（队列执行后会自动领）——但仅限有自动化动作的任务，
		// 否则队列执行时会因 autoActionFor 为 nil 直接报错。
		return autoActionFor(t.TaskCode) != nil
	}
	return autoActionFor(t.TaskCode) != nil
}

// tasksScanAll 扫描全部账号：成长任务（未完成+可自动化，含 mp 口径合并）。
// 2026-10-25 改两段式：POST 无参=触发后台扫描（立即返回 started）；带
// collect=1 表示取结果。只读操作，串行 + 账号间随机分钟级错峰（2026-10-23
// 事故整改：并发扇出是机器人指纹）。
func (p *Panel) tasksScanAll(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("collect") == "" {
		if !p.bgStart("scan", p.collectScanAll) {
			writeErr(w, http.StatusConflict, "已有后台任务在执行，请稍后再试")
			return
		}
		log.Printf("panel: 任务扫描已触发（后台执行）")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
		return
	}
	bg := p.bgSnapshot()
	if bg.Kind != "scan" || bg.Running || !bg.Done {
		writeErr(w, http.StatusConflict, "任务扫描尚未完成")
		return
	}
	v, ok := scanData.Load().(map[string]any)
	if !ok {
		writeErr(w, http.StatusNotFound, "暂无扫描结果")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// scanData 最近一次扫描结果（bgStart 单槽保证只有扫描者写）。
var scanData atomic.Value

// collectScanAll 逐号扫任务并缓存（tasksScanAll 后台段）。
func (p *Panel) collectScanAll(done func(err string)) {
	states := p.cfg.Pool.List()
	items := make([]scanAccountItem, len(states))
	first := true
	for i, st := range states {
		if st.Disabled {
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		it := &items[i]
		it.UID, it.Nickname = st.UID, a.Nickname
		// D4 门控：global 账号无 CN 成长任务体系，不发起任何上游调用。
		if a.IsGlobal() {
			continue
		}
		// 企业版门控：同上——企业版无个人成长体系（GET /v2/activity/growth/tasks
		// 上游 403「growth system is only available for personal users」）。
		if a.IsEnterprise() {
			continue
		}
		// 账号间随机错峰（轻查询档）。
		if !first {
			time.Sleep(stagger.Light())
		}
		first = false
		if tasks, err := p.cfg.Upstream.ListTasks(a); err != nil {
			it.GrowthErr = err.Error()
		} else {
			for _, t := range tasks {
				if growthPending(t) {
					it.Growth = append(it.Growth, t)
				}
			}
		}
		// 小程序口径任务（school_season 校园日 / Sequential_Tasks_1 小程序首对话）
		// 仅在 mp 头列表下发，与默认口径不重叠——合并进待办列表；mp 列表失败
		// 静默（无 mp 任务的部署/活动结束时零影响）。
		if mpTasks, err := p.cfg.Upstream.ListTasksMP(a); err == nil {
			seen := map[string]bool{}
			for _, t := range it.Growth {
				seen[t.TaskCode] = true
			}
			for _, t := range mpTasks {
				if growthPending(t) && !seen[t.TaskCode] {
					it.Growth = append(it.Growth, t)
				}
			}
		}
	}
	pending := 0
	for _, it := range items {
		pending += len(it.Growth)
	}
	log.Printf("panel: 队列扫描完成：全部账号待办 %d 项", pending)
	scanData.Store(map[string]any{"ok": true, "accounts": items, "pending_count": pending})
}

// ---------------------------------------------------------------------------
// 执行队列
// ---------------------------------------------------------------------------

// queueItem 队列执行单元。
type queueItem struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname"`
	Kind     string `json:"kind"` // growth
	Code     string `json:"code"`
	Status   string `json:"status"` // pending | running | done | skipped | error
	Message  string `json:"message,omitempty"`
}

// queueState 队列运行状态。Seq 每次启动 +1——前端只渲染"自己启动的那一轮"，
// 执行结束后的残留 items 不会覆盖后续的扫描结果视图。
type queueState struct {
	mu        sync.Mutex
	running   bool
	startedAt time.Time
	items     []queueItem
	conc      int
	seq       int
}

// Panel 队列字段在 Panel 结构体上（panel.go）由 initQueue 惰性初始化；
// 这里集中访问器，避免改动 New 构造链。
func (p *Panel) queue() *queueState {
	p.queueOnce.Do(func() { p.q = &queueState{} })
	return p.q
}

// tasksRunQueue 启动执行队列：{concurrency:1-4, growth:bool}。
// 2026-10-25 改后台执行：扫描段逐号分钟级错峰，同步等待会把浏览器 fetch 挂死
// 数分钟——整个「扫描+执行」移入后台 goroutine，立即返回 started，前端经
// tasks/queue 轮询接管进度（含「无可执行待办」也由队列状态透出）。
func (p *Panel) tasksRunQueue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Concurrency int  `json:"concurrency"`
		Growth      bool `json:"growth"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if !body.Growth {
		body.Growth = true
	}
	if body.Concurrency < 1 {
		body.Concurrency = 1
	}
	if body.Concurrency > 4 {
		body.Concurrency = 4
	}
	started, seq, msg := p.startGrowthQueue(body.Concurrency, body.Growth)
	switch {
	case seq == -1:
		writeErr(w, http.StatusConflict, msg)
	case !started:
		writeErr(w, http.StatusConflict, msg)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true, "seq": seq})
	}
}

// startGrowthQueue 扫描全部账号待办并启动队列（HTTP「执行全部待办」与调度器
// growth 时点共用核心）。占位 q.running 后立即返回——扫描+执行全在后台
// goroutine 里：扫描段逐号分钟级错峰（数分钟），同步跑会同时挂死 HTTP 与
// 调度循环（2026-10-25）。返回 (started, seq, msg)：seq==-1 表示队列已在执行
// （冲突）；started=false 时 msg 为无可执行待办的说明。并发夹取 [1,4]；
// growth 开关同 HTTP 入参语义。
func (p *Panel) startGrowthQueue(concurrency int, growth bool) (started bool, seq int, msg string) {
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > 4 {
		concurrency = 4
	}
	q := p.queue()
	q.mu.Lock()
	if q.running {
		q.mu.Unlock()
		return false, -1, "队列正在执行中（可在任务中心查看进度）"
	}
	// 先占位：扫描（分钟级网络耗时）期间若并发再次触发，直接命中上面的 running
	// 判拒，避免两个 goroutine 同时启动互相覆盖 q.items/q.seq。无待办时回滚。
	q.running = true
	q.startedAt = time.Now()
	q.mu.Unlock()

	go func() {
		p.growQueueScanAndRun(concurrency, growth)
	}()
	return true, 0, ""
}

// growQueueScanAndRun 队列后台段：扫描待办 → 组装队列 → 执行（或无待办回滚占位）。
func (p *Panel) growQueueScanAndRun(concurrency int, growth bool) {
	q := p.queue()

	// 扫描待办（复用扫描逻辑的拉取部分）。串行 + 账号间随机错峰
	//（2026-10-23 事故整改：并发扇出是机器人指纹）。
	states := p.cfg.Pool.List()

	var accts []queueAccount
	first := true
	for _, st := range states {
		if st.Disabled {
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		one := queueAccount{a: a}
		// D4 门控：global 账号无 CN 成长任务体系，不发起任何上游调用。
		if a.IsGlobal() {
			continue
		}
		// 企业版门控：同上（企业版无个人成长体系，任务端点上游一律 403）。
		if a.IsEnterprise() {
			continue
		}
		// 账号间随机错峰（轻查询档）。
		if !first {
			time.Sleep(stagger.Light())
		}
		first = false
		if growth {
			if tasks, err := p.cfg.Upstream.ListTasks(a); err == nil {
				for _, t := range tasks {
					if growthPending(t) {
						one.grow = append(one.grow, t)
					}
				}
				// 合并小程序口径待办（与 tasksScanAll 同口径：mp 列表是默认口径
				// 超集，按 code 去重；失败静默）。此前此处漏合并——扫描显示
				// mp 待办而队列报"无可执行待办"。
				if mpTasks, mpErr := p.cfg.Upstream.ListTasksMP(a); mpErr == nil {
					seen := map[string]bool{}
					for _, t := range one.grow {
						seen[t.TaskCode] = true
					}
					for _, t := range mpTasks {
						if growthPending(t) && !seen[t.TaskCode] {
							one.grow = append(one.grow, t)
						}
					}
				}
				sort.Slice(one.grow, func(i, j int) bool { // 按 autoActions 顺序（依赖前置）
					return autoActionIndex(one.grow[i].TaskCode) < autoActionIndex(one.grow[j].TaskCode)
				})
			}
		}
		if len(one.grow) > 0 {
			accts = append(accts, one)
		}
	}

	// 组装队列（账号分组，保持顺序）。
	var items []queueItem
	for _, one := range accts {
		for _, t := range one.grow {
			items = append(items, queueItem{UID: one.a.UID, Nickname: one.a.Nickname, Kind: "growth", Code: t.TaskCode, Status: "pending"})
		}
	}
	if len(items) == 0 {
		log.Printf("panel: 队列启动：无可执行待办（全部账号任务已完成）")
		q.mu.Lock()
		q.running = false
		q.startedAt = time.Time{}
		q.mu.Unlock()
		return
	}

	q.mu.Lock()
	q.items = items
	q.conc = concurrency
	q.seq++
	q.mu.Unlock()

	go p.runQueueItems(accts, items, concurrency)
	log.Printf("panel: 队列启动：%d 项（并发 %d，成长 %v）", len(items), concurrency, growth)
}

// RunGrowthQueueOnce 调度器 growth 时点回调（sch.SetGrowthHook 挂载）：与
// 「执行全部待办」按钮完全同管线（成长，串行并发 1）。Sequential 族
// 每日零点解锁一环，此前只能手动扫描推进；此回调让链条每天自动走一环。
// 异步执行（扫描+执行全在后台 goroutine，本函数立即返回，不再阻塞调度循环），
// 已在跑/无待办安全跳过。
func (p *Panel) RunGrowthQueueOnce() {
	started, _, _ := p.startGrowthQueue(1, true)
	if started {
		log.Printf("panel: 定时成长任务队列已启动")
	}
}

// runQueueItems 队列执行主体：纯串行（2026-10-23 事故整改：同渠道多账号绝不
// 并发操作，concurrency 参数保留仅为兼容队列状态展示，实际强制 1）。
// 账号内项间沿用 reportGap 节流，账号间加随机错峰。每项结果写回队列状态。
func (p *Panel) runQueueItems(accts []queueAccount, items []queueItem, concurrency int) {
	q := p.queue()
	defer func() {
		q.mu.Lock()
		q.running = false
		q.mu.Unlock()
		log.Printf("panel: 队列执行结束（共 %d 项）", len(items))
	}()

	first := true
	for _, one := range accts {
		// 账号间随机错峰（重操作档）：任务动作是写操作。
		if !first {
			time.Sleep(stagger.Heavy())
		}
		first = false
		// per-account 互斥：与单任务/一键完成共用一把锁。
		if !p.tryLockAccount(one.a.UID) {
			p.queueSet(q, one.a.UID, func(it *queueItem) {
				it.Status, it.Message = "skipped", "该账号有其它任务动作在执行，跳过"
			})
			continue
		}
		// 前置：批量接受尚未接受的任务。上游对 not_accepted 的任务不计数——
		// 面板「一键完成」一直有这步，队列路径此前漏了（表现为上报 200 但进度
		// 一直 not_accepted、无法领奖）。失败不阻塞（行为事件才是进度判据）。
		if accepted := p.acceptPendingTasks(one.a); accepted > 0 {
			time.Sleep(reportGap) // 给上游状态流转留时间
		}
		for i := range q.items {
			uid, kind, code := q.snapshotAt(i)
			if uid != one.a.UID {
				continue
			}
			p.queueMarkAt(i, "running", "")
			var msg string
			var err error
			switch kind {
			case "growth":
				msg, err = p.runGrowthQueued(one.a, code)
			}
			if err != nil {
				p.queueMarkAt(i, "error", err.Error())
			} else {
				p.queueMarkAt(i, "done", msg)
			}
			time.Sleep(reportGap) // 项间节流
		}
		p.unlockAccount(one.a.UID)
	}
}

// queueAccount 队列执行的账号单元（runQueueItems 参数）。
type queueAccount struct {
	a    *auth.Auth
	grow []upstream.Task
}

// snapshotAt 锁内读条目三元组（避免锁外持有指针）。
func (q *queueState) snapshotAt(i int) (uid, kind, code string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.items[i].UID, q.items[i].Kind, q.items[i].Code
}

// queueMarkAt 按索引更新队列条目状态（条目数组固定不再增删）。
func (p *Panel) queueMarkAt(i int, status, msg string) {
	q := p.queue()
	q.mu.Lock()
	q.items[i].Status, q.items[i].Message = status, msg
	q.mu.Unlock()
}

// queueSet 按 uid 批量改状态。
func (p *Panel) queueSet(q *queueState, uid string, fn func(*queueItem)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i := range q.items {
		if q.items[i].UID == uid {
			fn(&q.items[i])
		}
	}
}

// acceptPendingTasks 批量接受该账号未接受的任务，返回接受的个数（失败返回 0 不阻塞）。
func (p *Panel) acceptPendingTasks(a *auth.Auth) int {
	tasks, err := p.cfg.Upstream.ListTasks(a)
	if err != nil {
		return 0
	}
	var codes []string
	for _, t := range tasks {
		if !t.Claimed && !t.Locked && t.AcceptStatus != "accepted" && t.AcceptStatus != "completed" {
			codes = append(codes, t.TaskCode)
		}
	}
	if len(codes) == 0 {
		return 0
	}
	if err := p.cfg.Upstream.AcceptTasks(a, codes); err != nil {
		log.Printf("panel: 队列 accept uid=%s: %v（不阻塞）", a.UID, err)
		return 0
	}
	log.Printf("panel: 队列 accept uid=%s: 已接受 %d 个任务", a.UID, len(codes))
	return len(codes)
}

// runGrowthQueued 执行单个成长任务（动作 + 回读 + 自动领奖；与
// accountTaskAuto 同语义，结果以文字返回）。
func (p *Panel) runGrowthQueued(a *auth.Auth, code string) (string, error) {
	act := autoActionFor(code)
	if act == nil {
		return "", fmt.Errorf("任务 %s 无自动动作", code)
	}
	// taskByCode 已双口径（mp 专属码自动回落 mp 列表）。
	before, err := p.taskByCode(a, code)
	if err != nil {
		return "", err
	}
	if before == nil {
		return "该账号无此任务", nil
	}
	isMP := isMPTaskCode(code)
	if before.Claimed {
		return "已完成（已领取）", nil
	}
	msg, err := act.run(p, a)
	if err != nil {
		return "", err
	}
	var after *upstream.Task
	if isMP {
		after, _ = p.taskByCodeMP(a, code)
	} else {
		after, _ = p.taskByCodeWaiting(a, code)
	}
	if after != nil && after.Claimable {
		var credit, energy int64
		var cerr error
		if isMP {
			credit, energy, cerr = p.cfg.Upstream.ClaimRewardMP(a, code)
		} else {
			credit, energy, cerr = p.cfg.Upstream.ClaimReward(a, code)
		}
		if cerr == nil && (credit > 0 || energy > 0) {
			msg += fmt.Sprintf("；自动领奖 +%d 分 +%d 能", credit, energy)
		}
	}
	if after != nil {
		msg += "（进度 " + taskProgressText(after) + "）"
	}
	log.Printf("panel: 队列 growth uid=%s code=%s: %s", a.UID, code, msg)
	return msg, nil
}

// tasksQueueStatus 队列状态（轮询用）。
func (p *Panel) tasksQueueStatus(w http.ResponseWriter, r *http.Request) {
	q := p.queue()
	q.mu.Lock()
	defer q.mu.Unlock()
	items := make([]queueItem, len(q.items))
	copy(items, q.items)
	writeJSON(w, http.StatusOK, map[string]any{
		"running":    q.running,
		"total":      len(items),
		"conc":       q.conc,
		"started":    !q.startedAt.IsZero(),
		"started_at": q.startedAt,
		"seq":        q.seq,
		"items":      items,
	})
}

// schoolVouchers 我的券码：逐 CN 账号查开学季 /vouchers。2026-10-25 改两段式：
// GET 无参=触发后台采集（立即返回 started）；带 collect=1 表示取结果。串行 +
// 账号间随机分钟级错峰（2026-10-23 事故整改），失败只在对应账号标 error。
// global 账号无开学季，不发上游调用。
func (p *Panel) schoolVouchers(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("collect") == "" {
		if !p.bgStart("vouchers", p.collectVouchers) {
			writeErr(w, http.StatusConflict, "已有后台任务在执行，请稍后再试")
			return
		}
		log.Printf("panel: 券码采集已触发（后台执行）")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
		return
	}
	bg := p.bgSnapshot()
	if bg.Kind != "vouchers" || bg.Running || !bg.Done {
		writeErr(w, http.StatusConflict, "券码采集尚未完成")
		return
	}
	v, ok := voucherData.Load().(map[string]any)
	if !ok {
		writeErr(w, http.StatusNotFound, "暂无券码采集结果")
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// voucherData 最近一次券码采集结果（bgStart 单槽保证只有采集者写）。
var voucherData atomic.Value

// collectVouchers 逐号查券码并缓存（schoolVouchers 后台段）。
func (p *Panel) collectVouchers(done func(err string)) {
	accts := p.cfg.Pool.List()
	type row struct {
		UID      string                   `json:"uid"`
		Nickname string                   `json:"nickname"`
		Vouchers []upstream.SchoolVoucher `json:"vouchers"`
		Err      string                   `json:"error,omitempty"`
	}
	res := make([]row, 0, len(accts))
	first := true
	for _, st := range accts {
		if st.Disabled {
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		it := row{UID: a.UID, Nickname: a.Nickname}
		switch {
		case a.IsGlobal():
			it.Err = "global realm（无开学季活动）"
		default:
			// 账号间随机错峰（轻查询档）：只对真正发起上游调用的账号计时。
			if !first {
				time.Sleep(stagger.Light())
			}
			first = false
			vs, err := p.cfg.Upstream.SchoolVouchers(a)
			if err != nil {
				it.Err = err.Error()
			} else {
				it.Vouchers = vs
			}
		}
		res = append(res, it)
	}
	voucherData.Store(map[string]any{"accounts": res})
}
