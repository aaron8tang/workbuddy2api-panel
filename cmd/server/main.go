// main.go workbuddy2api 入口：加载配置、构建 pool、起调度器与 HTTP 服务。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/aiwork"
	"github.com/linguo2625469/workbuddy2api-panel/internal/apichan"
	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/autoclaw"
	"github.com/linguo2625469/workbuddy2api-panel/internal/codearts"
	"github.com/linguo2625469/workbuddy2api-panel/internal/comate"
	cosypool "github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
	"github.com/linguo2625469/workbuddy2api-panel/internal/doubao"
	"github.com/linguo2625469/workbuddy2api-panel/internal/livecfg"
	"github.com/linguo2625469/workbuddy2api-panel/internal/loomy"
	"github.com/linguo2625469/workbuddy2api-panel/internal/modelgroup"
	"github.com/linguo2625469/workbuddy2api-panel/internal/officeace"
	"github.com/linguo2625469/workbuddy2api-panel/internal/panel"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/qoder"
	"github.com/linguo2625469/workbuddy2api-panel/internal/qodercn"
	"github.com/linguo2625469/workbuddy2api-panel/internal/qwenwork"
	"github.com/linguo2625469/workbuddy2api-panel/internal/redisstore"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/scheduler"
	"github.com/linguo2625469/workbuddy2api-panel/internal/server"
	"github.com/linguo2625469/workbuddy2api-panel/internal/trae"
	traeauth "github.com/linguo2625469/workbuddy2api-panel/internal/trae/auth"
	traepool "github.com/linguo2625469/workbuddy2api-panel/internal/trae/pool"
	traescheduler "github.com/linguo2625469/workbuddy2api-panel/internal/trae/scheduler"
	traeupstream "github.com/linguo2625469/workbuddy2api-panel/internal/trae/upstream"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
	"github.com/linguo2625469/workbuddy2api-panel/internal/usage"
)

// appVersion 网关版本（fork 版：面板 + 任务体系），透出到 /panel/api/overview。
const appVersion = "1.13.0-panel"

// buildChannelCheckinHooks 装配渠道签到钩子表：把各渠道的每日动作（签到/领奖励/
// 福利池）挂到主签到时点上一起执行。
//
// 各渠道网关 nil（渠道未启用）或渠道名在 schedule.channel_checkin.exclude 里 →
// 不挂该渠道；schedule.channel_checkin.enabled=false（或缺省，指针 nil 视为 true）
// → 整表为空（只签主账号池，老行为）。
func buildChannelCheckinHooks(cfg *Config,
	traeSched *traescheduler.Scheduler,
	qoderGw *qoder.Gateway,
	qodercnGw *qodercn.Gateway,
	qwenworkGw *qwenwork.Gateway,
	codeartsGw *codearts.Gateway,
	officeaceGw *officeace.Gateway,
	autoclawGw *autoclaw.Gateway,
	aiworkGw *aiwork.Gateway,
) []scheduler.ChannelCheckinHook {
	if !cfg.channelCheckinEnabled() {
		return nil
	}
	var hooks []scheduler.ChannelCheckinHook
	add := func(name string, run func() []string) {
		if cfg.channelCheckinExcluded(name) {
			log.Printf("[checkin] 渠道 %s 在 channel_checkin.exclude 里，跳过", name)
			return
		}
		hooks = append(hooks, scheduler.ChannelCheckinHook{Name: name, Run: run})
	}
	// trae：走它自己的调度器（与面板「立即签到」按钮同路径，含 9074 退避重试闭环）。
	if traeSched != nil {
		add("trae", func() []string {
			traeSched.RunCheckinNow()
			return []string{"已触发（trae 调度器内部记账，结果见 trae 日志）"}
		})
	}
	// qoder / qodercn / qwenwork：sash campaigns 签到（每账号一行；状态文案在
	// 渠道内统一维护，手动后台路径与定时路径同口径）。2026-10-26 补齐 qoder/qwenwork。
	if qoderGw != nil {
		add("qoder", qoderGw.CheckinLogLines)
	}
	if qodercnGw != nil {
		add("qodercn", qodercnGw.CheckinLogLines)
	}
	if qwenworkGw != nil {
		add("qwenwork", qwenworkGw.CheckinLogLines)
	}
	// codearts：福利池档案注册/领取（幂等）。
	if codeartsGw != nil {
		add("codearts", codeartsGw.CheckinLogLines)
	}
	// officeace：订阅奖励领取（幂等，按天）。
	if officeaceGw != nil {
		add("officeace", officeaceGw.CheckinLogLines)
	}
	// autoclaw：签到 + 活动福利触发（user-info 是唯一入账动作）。
	if autoclawGw != nil {
		add("autoclaw", autoclawGw.CheckinLogLines)
	}
	// aiwork：活动签到（控制面 access token 缺失时逐号跳过并记一行）。
	if aiworkGw != nil {
		add("aiwork", aiworkGw.CheckinLogLines)
	}
	if len(hooks) > 0 {
		names := make([]string, 0, len(hooks))
		for _, h := range hooks {
			names = append(names, h.Name)
		}
		log.Printf("[checkin] 渠道自动签到已启用：%v", names)
	}
	return hooks
}

// usagePathFor 由 state 文件路径推出用量文件路径：同目录、文件名 usage.json。
// 这样 config 里改 state_file 时用量数据跟着走，不需要额外配置项。
func usagePathFor(stateFile string) string { return stateSibling(stateFile, "usage.json") }

// stateSibling 返回与 state 文件同目录的指定文件名路径（相对路径场景回落当前目录）。
// usage.json（用量记录）与 output_probes.json（模型上限探测）共用本规则。
func stateSibling(stateFile, name string) string {
	dir := filepath.Dir(stateFile)
	if dir == "" || dir == "." {
		return name
	}
	return filepath.Join(dir, name)
}

// logCosyBoot COSY 渠道启动日志（有账号带条数，无账号提示导入路径）。
func logCosyBoot(name, dir string, accounts int) {
	if accounts == 0 {
		log.Printf("[%s] 渠道已启用但暂无账号（%s 下无 %s-*.json）：面板导入后即生效",
			name, dir, name)
		return
	}
	log.Printf("[%s] 渠道已启用：%d 个账号（模型以 %s: 前缀暴露）", name, accounts, name)
}

func main() {
	cfgPath := flag.String("config", "config.json", "配置文件路径（默认当前目录 config.json；不存在时自动生成推荐配置）")
	flag.Parse()

	cfg, err := Load(*cfgPath)
	if err != nil {
		// errors.Is 才能看穿 Load 里 fmt.Errorf("%w") 的包装；os.IsNotExist 不行。
		if errors.Is(err, fs.ErrNotExist) {
			// 首次运行：目录下没有配置 → 自动落一份推荐配置（含随机 api_key）再加载。
			// 双击 exe / 裸跑 docker 即开，无需先手工复制样例。
			if key, werr := WriteDefault(*cfgPath); werr == nil {
				log.Printf("config %s 不存在，已生成推荐配置（api_key=%s，记录在该文件里，可自行修改）", *cfgPath, key)
				cfg, err = Load(*cfgPath)
			}
			if err != nil {
				// 生成失败（目录只读等）：退回纯默认 + env（旧行为兜底），不阻塞启动。
				log.Printf("config %s not found (auto-generate failed), using defaults+env: %v", *cfgPath, err)
				cfg, err = Load("")
			}
		}
		if err != nil {
			log.Fatalf("load config: %v", err)
		}
	}

	auths, err := auth.LoadDir(cfg.AuthDir)
	if err != nil {
		log.Fatalf("load auths: %v", err)
	}
	log.Printf("loaded %d account(s) from %s", len(auths), cfg.AuthDir)

	// redisstore：未配置/连接失败 → Noop（纯内存模式，一切功能照常）。
	store := redisstore.New(cfg.Upstash.URL, cfg.Upstash.Token)

	p := pool.New(cfg.StateFile)
	// 停机序：先 pool.Close()（最后一次 Flush → SaveState 已提交到 store），
	// 再 store.Close() 排空在途异步写（最后一笔 Redis 镜像必须写完才关连接）。
	defer func() {
		p.Close()
		_ = store.Close()
	}()
	p.SetStore(store)
	p.RestoreFromSnapshot() // 择新恢复：Redis 快照比本地新才采用，否则本地优先
	p.SyncToDir(auths)      // 与 auths 目录对齐：新账号加入、已删除文件账号剔除（状态保留）

	// 熔断器 + 在途上限（含 global 分档）+ 连败降权 + 闲置补偿调优（从 config 注入，
	// 非正值回退默认）。
	p.SetBreaker(cfg.Pool.BreakerThreshold, cfg.BreakerCooldownDur, cfg.BreakerCooldownMaxD)
	p.SetMaxInFlight(cfg.Pool.MaxInFlight)
	p.SetMaxInFlightGlobal(cfg.Pool.MaxInFlightGlobal) // global 域 WAF 风控分档（P1-1）
	p.SetDegrade(cfg.Pool.DegradeThreshold, cfg.DegradeCooldownDur, cfg.DegradeCooldownMaxD)
	p.SetSoftRateMax(cfg.SoftRateMaxDur)                 // 软冷却指数退避封顶（soft_rate_max，默认 2h）
	p.SetCostExploreInterval(cfg.CostExploreIntervalDur) // costTier 探索窗口（issue #136，默认 30m；0 关停）
	p.SetCreditFloor(cfg.Pool.CreditFloor)               // 积分保底（默认 0 = 关闭）
	p.SetWeights(cfg.Pool.IdleWeightPerHour, cfg.Pool.IdleWeightMax)
	p.SetPreferExpiring(cfg.Pool.PreferExpiring)
	p.SetExpiringSoonWindow(cfg.ExpiringSoonDur) // 快过期窗口：路由 pkgs 信号与 scheduler 快照同源
	p.SetAccountOrder(cfg.Pool.AccountOrder)     // 手工使用顺序（空 = 自动加权）

	// redisstore 模式观测（"upstash" / "noop"，供 /status 透出）。
	// 会话粘性已整体移除：prompt_cache_key 统一后同会话跨账号/跨池 cache key 恒定，
	// 粘性无缓存收益，反而把请求钉死在临期账号上（chenwei 实案）——所有请求一律
	// 走 pick() 加权轮换（临期硬优先 + FEFO），session.Router 装配随之摘除。
	redisMode := "noop"
	if _, ok := store.(redisstore.Noop); !ok {
		redisMode = "upstash"
	}

	up := upstream.New()

	// 积分保底的「收费」兜底判据：接上游模型目录的积分倍率表。本地实测台账无观测
	// 时用它判收费——否则「没学过」恒等于「放行」，高价新模型会把触底号一笔打穿
	// （kimi-k3-1 实案：全池无观测 → 保底全放行 → 两笔打穿并硬冷却到次日 04:00）。
	// 位于 up 装配之后：倍率表由探测下发，闭包每次调用读实时快照。
	p.SetModelRateOf(func(realm, model string) string { return up.ModelRate(realm, model) })

	// 短 RPC 总时长上限（refresh/checkin/balance/FetchModels），语义不变。
	up.HTTP.Timeout = time.Duration(cfg.Upstream.TimeoutSeconds) * time.Second
	// 聊天 SSE 首字节前（响应头）上限：cfg 已 normalize（缺省回落 timeout_seconds）。
	up.HeaderTimeout = time.Duration(cfg.Upstream.HeaderTimeoutSeconds) * time.Second
	if tr, ok := up.ChatHTTP.Transport.(*http.Transport); ok {
		tr.ResponseHeaderTimeout = up.HeaderTimeout
	}
	// 聊天 SSE 流中空闲上限（S3 空闲监控读取）。
	up.IdleTimeout = time.Duration(cfg.Upstream.IdleTimeoutSeconds) * time.Second
	up.SanitizeFingerprints.Store(cfg.Features.SanitizeBlacklistFingerprints)
	// 出站 UA 与归属头（issue #42 + 上游同步）：
	// UserAgent 非空则完全覆盖；ClientVersion/CliVersion 缺省对齐官方形态；
	// ClientName 非空时 chat 路径注入 X-IDE-* 四头（用量归因对齐官方桌面端）。
	up.UserAgent = cfg.Upstream.UserAgent
	up.ClientVersion = cfg.Upstream.ClientVersion
	up.CliVersion = cfg.Upstream.CliVersion
	up.ClientName = cfg.Upstream.ClientName
	up.DeviceToken = cfg.Upstream.DeviceToken
	up.DeviceTokenFile = cfg.Upstream.DeviceTokenFile
	up.PassthroughIP = cfg.Upstream.PassthroughIP
	// global realm 路由（config global 段）：上游侧开关（第一道闸）+ base 覆盖；
	// auth 侧开关（auth.SetGlobalEnabled）是第二道闸，两者同 config global.enabled。
	up.GlobalEnabled = cfg.Global.Enabled
	up.ChatBaseGlobal = cfg.Global.ChatBase
	up.BillingBaseGlobal = cfg.Global.BillingBase
	auth.SetGlobalEnabled(cfg.Global.Enabled)
	// model.json 本地缓存接线（context_length/max_output_tokens 四级查找链第 3 级）：
	// 数据目录与 state.json 同风格（Docker volume 持久化路径）。首次缺失/损坏自动
	// 回落仓库内嵌种子；models.dev 按需拉取成功后原子写回。
	upstream.SetModelCatalogPath(stateSibling(cfg.StateFile, "model.json"))

	// ---------------------------------------------------------------------------
	// trae 渠道（阶段 2b 彻底合并）：独立账号池 / 上游客户端 / 调度器 / 回调监听。
	// Enabled=false 或无账号时渠道不参与服务（Servable=false、models 不追加条目、
	// handler Trae 为 nil），workbuddy 主链路零回归。
	// ---------------------------------------------------------------------------
	var traeGw *trae.Gateway
	var traeSched *traescheduler.Scheduler
	if cfg.Trae.Enabled {
		traeAuthDir := cfg.Trae.AuthDir
		if traeAuthDir == "" {
			traeAuthDir = cfg.AuthDir // 空 = 跟随顶层 auth_dir（workbuddy*.json 与 trae-*.json glob 互不相交）
		}
		migrateTraeLegacy(traeAuthDir, cfg.Trae.StateFile)

		traeAuths, err := traeauth.LoadDir(traeAuthDir)
		if err != nil {
			log.Fatalf("load trae auths: %v", err)
		}
		tp := traepool.New(cfg.Trae.StateFile)
		tp.SyncToDir(traeAuths) // 与 trae-*.json 对齐：加入新账号、剔除已删文件账号（状态保留）

		tu := traeupstream.New()
		tu.UserAgent = cfg.Trae.UserAgent // 空 = 内置默认 "hertz"（SOLO 对话/模型路径）
		traeGw = trae.New(trae.Config{
			Pool:            tp,
			Upstream:        tu,
			AuthDir:         traeAuthDir,
			MaxRotate:       cfg.Trae.MaxRotate,
			PlanCooldown:    cfg.TraePlanCooldownDur,
			SoftCooldown:    cfg.TraeSoftCooldownDur,
			ErrThreshold:    cfg.Trae.ErrThreshold,
			ErrCooldown:     cfg.TraeErrCooldownDur,
			RefreshSkew:     cfg.TraeRefreshSkewDur,
			DefaultModel:    cfg.Trae.DefaultModel,
			WorkBridgeURL:   cfg.Trae.WorkBridgeURL,
			WorkBridgeToken: cfg.Trae.WorkBridgeToken,
			WorkMode:        cfg.TraeWorkMode,
			CreditResetDay:  cfg.Trae.CreditResetDay,
		})
		traeSched = traescheduler.New(traescheduler.Config{
			Pool:         tp,
			Upstream:     tu,
			CheckinHour:  cfg.Trae.CheckinHour,
			RefreshHours: cfg.Trae.RefreshHours,
			RefreshSkew:  cfg.TraeRefreshSkewDur,
		})
		traeGw.SetScheduler(traeSched)
		traeGw.SetCallbackPort(cfg.Trae.CallbackPort)
		traeGw.StartCallbackServer(cfg.Trae.CallbackPort)

		switch {
		case len(traeAuths) == 0:
			log.Printf("[trae] 渠道已启用但暂无账号（%s 下无 trae-*.json）：面板登录/导入后即生效", traeAuthDir)
		default:
			log.Printf("[trae] 渠道已启用：%d 个账号（模型以 trae: 前缀暴露，回调监听 :%s）",
				len(traeAuths), cfg.Trae.CallbackPort)
		}
	}

	// ---------------------------------------------------------------------------
	// COSY 协议族三渠道（qoder / qodercn / qwenwork）：独立账号池 + 凭证目录，
	// 主路由按 "qoder:"/"qodercn:"/"qwenwork:" 前缀分发。Enabled=false 或无账号
	// 时不参与服务（Servable=false、models 不追加条目、handler/panel 对应门面 nil）。
	// 签名/编码/SSE 底座在 internal/cosy；凭据格式：
	//   qoder     qoder-<uid>.json     （API-Console 口径：OAuth 设备流 + 持久运行时字段）
	//   qodercn  qodercn-<uid>.json（旧 qoderwork-<uid>.json 兼容；dt/drt + 每请求会话）
	//   qwenwork  qwenwork-<uid>.json  （千问办公桌面端解密 auth-v2.dat 口径）
	// ---------------------------------------------------------------------------
	var qoderGw *qoder.Gateway
	var qodercnGw *qodercn.Gateway
	var qwenworkGw *qwenwork.Gateway
	var loomyGw *loomy.Gateway
	var comateGw *comate.Gateway
	var codeartsGw *codearts.Gateway
	var doubaoGw *doubao.Gateway
	var officeaceGw *officeace.Gateway
	var autoclawGw *autoclaw.Gateway
	var aiworkGw *aiwork.Gateway
	if cfg.Qoder.Enabled {
		dir := cfg.Qoder.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		state := cfg.Qoder.StateFile
		if state == "" {
			state = stateSibling(cfg.StateFile, "qoder_state.json")
		}
		cp := cosypool.NewPool(state)
		durs := cfg.CosyDurs["qoder"]
		qc := qoder.NewClient()
		qc.UserAgent = cfg.Qoder.UserAgent // 空 = 渠道默认 "node"
		qoderGw = qoder.New(qoder.Config{
			Pool: cp, Upstream: qc, AuthDir: dir,
			MaxRotate: cfg.Qoder.MaxRotate, HardCooldown: durs.Hard,
			SoftCooldown: durs.Soft, ErrThreshold: cfg.Qoder.ErrThreshold,
			ErrCooldown: durs.Err, DefaultModel: cfg.Qoder.DefaultModel,
			UmidPath: cfg.Qoder.UmidPath, UmidEnv: cfg.Qoder.UmidEnv,
			UmidAgentURL: cfg.Qoder.UmidAgentURL, UmidAgentToken: cfg.Qoder.UmidAgentToken,
			ClientVersion: qc.OAuth.ClientVersion,
			// 保活按天记账与池状态同目录，容器重建后仍保留当天幂等结论。
			KeepaliveStateFile: stateSibling(cfg.StateFile, "qoder_keepalive.json"),
		})
		logCosyBoot("qoder", dir, len(qoderGw.Pool().List()))
	}
	if cfg.QoderCN.Enabled {
		dir := cfg.QoderCN.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		state := cfg.QoderCN.StateFile
		if state == "" {
			state = stateSibling(cfg.StateFile, "qodercn_state.json")
		}
		cp := cosypool.NewPool(state)
		durs := cfg.CosyDurs["qodercn"]
		qwc := qodercn.NewClient()
		qwc.UserAgent = cfg.QoderCN.UserAgent // 空 = 渠道默认 "Go-http-client/2.0"
		qodercnGw = qodercn.New(qodercn.Config{
			Pool: cp, Upstream: qwc, AuthDir: dir,
			MaxRotate: cfg.QoderCN.MaxRotate, HardCooldown: durs.Hard,
			SoftCooldown: durs.Soft, ErrThreshold: cfg.QoderCN.ErrThreshold,
			ErrCooldown: durs.Err, DefaultModel: cfg.QoderCN.DefaultModel,
		})
		logCosyBoot("qodercn", dir, len(qodercnGw.Pool().List()))
	}
	if cfg.QwenWork.Enabled {
		dir := cfg.QwenWork.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		state := cfg.QwenWork.StateFile
		if state == "" {
			state = stateSibling(cfg.StateFile, "qwenwork_state.json")
		}
		cp := cosypool.NewPool(state)
		durs := cfg.CosyDurs["qwenwork"]
		qnc := qwenwork.NewClient()
		qnc.UserAgent = cfg.QwenWork.UserAgent // 空 = 渠道默认 "undici"
		qwenworkGw = qwenwork.New(qwenwork.Config{
			Pool: cp, Upstream: qnc, AuthDir: dir,
			MaxRotate: cfg.QwenWork.MaxRotate, HardCooldown: durs.Hard,
			SoftCooldown: durs.Soft, ErrThreshold: cfg.QwenWork.ErrThreshold,
			ErrCooldown: durs.Err, DefaultModel: cfg.QwenWork.DefaultModel,
		})
		logCosyBoot("qwenwork", dir, len(qwenworkGw.Pool().List()))
	}
	// Loomy 渠道（讯飞 Loomy 桌面端）：OpenAI 兼容对话（session token）+ 积分控制面。
	if cfg.Loomy.Enabled {
		dir := cfg.Loomy.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		state := cfg.Loomy.StateFile
		if state == "" {
			state = stateSibling(cfg.StateFile, "loomy_state.json")
		}
		cp := cosypool.NewPool(state)
		durs := cfg.CosyDurs["loomy"]
		lc := loomy.NewClient()
		lc.UserAgent = cfg.Loomy.UserAgent
		loomyGw = loomy.New(loomy.Config{
			Pool: cp, Upstream: lc, AuthDir: dir,
			MaxRotate: cfg.Loomy.MaxRotate, HardCooldown: durs.Hard,
			SoftCooldown: durs.Soft, ErrThreshold: cfg.Loomy.ErrThreshold,
			ErrCooldown: durs.Err, DefaultModel: cfg.Loomy.DefaultModel,
		})
		logCosyBoot("loomy", dir, len(loomyGw.Pool().List()))
	}
	// Comate 渠道（百度 Comate）：license key 导入制 + conversation/task/execute
	// 三连对话。无签到/积分概念，不挂 balanceHooks / 渠道签到钩子。
	if cfg.Comate.Enabled {
		dir := cfg.Comate.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		state := cfg.Comate.StateFile
		if state == "" {
			state = stateSibling(cfg.StateFile, "comate_state.json")
		}
		cp := cosypool.NewPool(state)
		durs := cfg.CosyDurs["comate"]
		cc := comate.NewClient()
		cc.UserAgent = cfg.Comate.UserAgent
		comateGw = comate.New(comate.Config{
			Pool: cp, Upstream: cc, AuthDir: dir,
			MaxRotate:    cfg.Comate.MaxRotate,
			SoftCooldown: durs.Soft, ErrThreshold: cfg.Comate.ErrThreshold,
			ErrCooldown: durs.Err, DefaultModel: cfg.Comate.DefaultModel,
		})
		logCosyBoot("comate", dir, len(comateGw.Pool().List()))
	}

	// ---------------------------------------------------------------------------
	// 华为云两渠道（codearts / officeace）：独立凭证目录，主路由按
	// "codearts:"/"officeace:" 前缀分发。Enabled=false 或无账号时不参与服务
	//（Servable=false、models 不追加条目、handler/panel 对应门面 nil）。
	// 凭据格式：codearts-<uid>.json（STS 三元组 + refresh token + PKCE/DPoP 上下文）、
	// officeace-<uid>.json（网关 Basic 对 + 控制面临时凭据 + refresh token + DPoP）。
	// ---------------------------------------------------------------------------
	if cfg.CodeArts.Enabled {
		dir := cfg.CodeArts.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		codeartsGw = codearts.New(codearts.Config{
			AuthDir:       dir,
			MaxRotate:     cfg.CodeArts.MaxRotate,
			CallbackPort:  cfg.CodeArts.CallbackPort,
			ErrThreshold:  cfg.CodeArts.ErrThreshold,
			ErrCooldown:   cfg.HWDurs.CodeArtsErr,
			QuotaCooldown: cfg.HWDurs.CodeArtsQuota,
			RateCooldown:  cfg.HWDurs.CodeArtsRate,
			StateFile:     cfg.CodeArts.StateFile,
			UserAgent:     cfg.CodeArts.UserAgent, // 空 = 不设 UA 头
		})
		codeartsGw.StartCallbackServer(cfg.CodeArts.CallbackPort)
		switch {
		case cfg.CodeArts.CallbackPort == "" || cfg.CodeArts.CallbackPort == "0":
			log.Printf("[codearts] 渠道已启用（Web 登录回调未启动）：面板可粘贴凭证 JSON 导入")
		case !codeartsGw.HasAccounts():
			log.Printf("[codearts] 渠道已启用但暂无账号（%s 下无 codearts-*.json）：面板 Web 登录/导入后即生效", dir)
		default:
			log.Printf("[codearts] 渠道已启用：%d 个账号（模型以 codearts: 前缀暴露，回调监听 :%s）",
				len(codeartsGw.PoolRef().UIDs()), cfg.CodeArts.CallbackPort)
		}
	}
	if cfg.OfficeAce.Enabled {
		dir := cfg.OfficeAce.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		officeaceGw = officeace.New(officeace.Config{
			AuthDir:      dir,
			MaxRotate:    cfg.OfficeAce.MaxRotate,
			SoftCooldown: cfg.HWDurs.OfficeAceSoft,
			ErrThreshold: cfg.OfficeAce.ErrThreshold,
			ErrCooldown:  cfg.HWDurs.OfficeAceErr,
			UserAgent:    cfg.OfficeAce.UserAgent, // 空 = 不设 UA 头
		})
		if !officeaceGw.HasAccounts() {
			log.Printf("[officeace] 渠道已启用但暂无账号（%s 下无 officeace-*.json）：面板 Web 登录/导入后即生效", dir)
		} else {
			log.Printf("[officeace] 渠道已启用：%d 个账号（模型以 officeace: 前缀暴露）", len(officeaceGw.List()))
		}
	}
	// ---------------------------------------------------------------------------
	// 豆包工作渠道：独立凭证目录 doubao-*.json（sessionid cookie），主路由按
	// "doubao:" 前缀分发。Enabled=false 或无账号时不参与服务（零回归）。
	// 凭据导入：面板粘贴 sessionid（www.doubao.com 登录态 cookie）。
	// ---------------------------------------------------------------------------
	if cfg.Doubao.Enabled {
		dir := cfg.Doubao.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		doubaoGw = doubao.New(doubao.Config{
			AuthDir:      dir,
			StateFile:    cfg.Doubao.StateFile,
			MaxRotate:    cfg.Doubao.MaxRotate,
			ErrThreshold: cfg.Doubao.ErrThreshold,
			ErrCooldown:  cfg.HWDurs.DoubaoErr,
			UserAgent:    cfg.Doubao.UserAgent, // 空 = 伪造 Chrome 131 浏览器 UA
		})
		if !doubaoGw.HasAccounts() {
			log.Printf("[doubao] 渠道已启用但暂无账号（%s 下无 doubao-*.json）：面板粘贴 sessionid 导入后即生效", dir)
		} else {
			log.Printf("[doubao] 渠道已启用：%d 个账号（模型以 doubao: 前缀暴露）", len(doubaoGw.PoolRef().List()))
		}
	}
	// ---------------------------------------------------------------------------
	// AutoClaw 渠道（智谱 autoglm）：独立凭证目录 autoclaw-*.json，主路由按
	// "autoclaw:" 前缀分发。Enabled=false 或无账号时不参与服务（零回归）。
	// 登录：手机验证码（面板两步 send-code → verify）；凭证也可直接粘贴明文 JWT
	// / enc: safeStorage 密文 / 桌面端 auth.json 整包。
	// ---------------------------------------------------------------------------
	if cfg.AutoClaw.Enabled {
		dir := cfg.AutoClaw.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		autoclawGw = autoclaw.New(autoclaw.Config{
			Region:       autoclaw.RegionCN,
			AuthDir:      dir,
			MaxRotate:    cfg.AutoClaw.MaxRotate,
			SoftCooldown: cfg.HWDurs.AutoClawSoft,
			ErrThreshold: cfg.AutoClaw.ErrThreshold,
			ErrCooldown:  cfg.HWDurs.AutoClawErr,
			UserAgent:    cfg.AutoClaw.UserAgent, // 空 = 不设 UA 头
		})
		if !autoclawGw.HasAccounts() {
			log.Printf("[autoclaw] 渠道已启用但暂无账号（%s 下无 autoclaw-*.json）：面板手机验证码登录/导入后即生效", dir)
		} else {
			log.Printf("[autoclaw] 渠道已启用：%d 个账号（模型以 autoclaw: 前缀暴露）", len(autoclawGw.List()))
		}
	}

	// ---------------------------------------------------------------------------
	// AiWork 渠道：独立凭证目录 aiwork-*.json（sk 为主，access/refresh token 可缺省），
	// 主路由按 "aiwork:" 前缀分发。Enabled=false 或无账号时不参与服务（零回归）。
	// ---------------------------------------------------------------------------
	if cfg.AiWork.Enabled {
		dir := cfg.AiWork.AuthDir
		if dir == "" {
			dir = cfg.AuthDir
		}
		state := cfg.AiWork.StateFile
		if state == "" {
			state = stateSibling(cfg.StateFile, "aiwork_state.json")
		}
		aiworkGw = aiwork.New(aiwork.Config{
			Pool:         aiwork.NewPool(state),
			AuthDir:      dir,
			StateFile:    state,
			MaxRotate:    cfg.AiWork.MaxRotate,
			SoftCooldown: cfg.HWDurs.AiWorkSoft,
			ErrThreshold: cfg.AiWork.ErrThreshold,
			ErrCooldown:  cfg.HWDurs.AiWorkErr,
			DefaultModel: cfg.AiWork.DefaultModel,
			UserAgent:    cfg.AiWork.UserAgent,
		})
		if !aiworkGw.HasAccounts() {
			log.Printf("[aiwork] 渠道已启用但暂无账号（%s 下无 aiwork-*.json）：面板导入后即生效", dir)
		} else {
			log.Printf("[aiwork] 渠道已启用：%d 个账号（模型以 aiwork: 前缀暴露）", len(aiworkGw.Pool().List()))
		}
	}

	sch := scheduler.New(scheduler.Config{
		Pool:           p,
		Upstream:       up,
		CheckinHours:   cfg.Schedule.CheckinHours,
		TravelHours:    cfg.Schedule.TravelHours,
		ActivityHours:  cfg.Schedule.ActivityHours,
		KeepaliveHours: cfg.Schedule.KeepaliveHours,
		BlackcatHours:  cfg.Schedule.BlackcatHours,
		GrowthHours:    cfg.Schedule.GrowthHours,
		// 快过期积分优先消耗：签到/余额刷新按此窗口分桶（issue:积分过期）。
		ExpiringSoonWindow: cfg.ExpiringSoonDur,
		CheckinDisabled:    !cfg.Schedule.CheckinEnabled,
		TravelDisabled:     !cfg.Schedule.TravelEnabled,
		ActivityDisabled:   !cfg.Schedule.ActivityEnabled,
		KeepaliveDisabled:  !cfg.Schedule.KeepaliveEnabled,
		BlackcatDisabled:   !cfg.Schedule.BlackcatEnabled,
		GrowthDisabled:     !cfg.Schedule.GrowthEnabled,
		// 保号类四任务是否覆盖禁用账号（缺省 false = 禁用即跳过，保持既有行为）。
		IncludeDisabledInTasks: cfg.Schedule.IncludeDisabledInTasks,
	})
	switch {
	case !cfg.Schedule.CheckinEnabled:
		log.Printf("签到已禁用（schedule.checkin_enabled=false）")
	default:
		log.Printf("签到已启用：%v 点（签到 + 余额查询解冻）", cfg.Schedule.CheckinHours)
	}
	switch {
	case !cfg.Schedule.TravelEnabled:
		log.Printf("猫猫旅行已禁用（schedule.travel_enabled=false）")
	default:
		log.Printf("猫猫旅行已启用：%v 点（独立排程：领养 / 派出 / 领奖）", cfg.Schedule.TravelHours)
	}
	switch {
	case !cfg.Schedule.ActivityEnabled:
		log.Printf("活跃上报已禁用（schedule.activity_enabled=false）")
	default:
		log.Printf("活跃上报已启用：%v 点（每日 1 次，点亮连登 + 解锁 first_buddy）", cfg.Schedule.ActivityHours)
	}
	if !cfg.Schedule.KeepaliveEnabled {
		log.Printf("token 保活已禁用（schedule.keepalive_enabled=false）")
	} else {
		log.Printf("token 保活已启用：%v 点", cfg.Schedule.KeepaliveHours)
	}
	switch {
	case !cfg.Schedule.BlackcatEnabled:
		log.Printf("夜猫子已禁用（schedule.blackcat_enabled=false）")
	default:
		log.Printf("夜猫子已启用：%v 点（23:00–08:00 窗口 glm-5.2 对话补足）", cfg.Schedule.BlackcatHours)
	}
	switch {
	case !cfg.Schedule.BalanceRefreshEnabled:
		log.Printf("余额后台刷新已禁用（schedule.balance_refresh_enabled=false）")
	case cfg.BalanceRefreshInterval > 0:
		log.Printf("余额后台刷新：每 %s（签到时点照常额外刷新）", cfg.BalanceRefreshInterval)
	}
	if cfg.Schedule.IncludeDisabledInTasks {
		log.Printf("保号任务覆盖禁用账号（schedule.include_disabled_in_tasks=true）：禁用号仍签到 / 活跃 / 保活 / 刷新余额，但不参与选号")
	}

	// 管理面板日志镜像：标准 log（stderr）与 chat 表格日志（stdout）双路复制进
	// 面板环形缓冲，供 /panel/api/logs 读取；控制台输出行为完全不变。
	// live 承载可热改字段（api_key/soft_rate/脱敏开关），面板保存配置时在线替换。
	live := livecfg.New(livecfg.Snapshot{
		APIKey:               cfg.APIKey,
		SoftCooldown:         cfg.SoftRateDur,
		SanitizeFingerprints: cfg.Features.SanitizeBlacklistFingerprints,
		RecordClientInfo:     cfg.Logging.RequestClientInfo,
	})
	// 用量记录器：与 state 文件同目录，随 state_file 配置一起搬移。
	// datapath 由 state 文件路径推出，避免再加一个配置项。
	usagePath := usagePathFor(cfg.StateFile)
	rec := usage.New(usagePath)
	rec.Start()
	defer rec.Stop()
	log.Printf("[usage] 逐请求用量记录已启用: %s (%s)", usagePath, rec.Describe())

	// 请求指标始终启用；JSONL 归档只写脱敏元数据，写盘失败不影响聊天请求。
	requestLog := reqlog.New(reqlog.Config{
		Dir:           stateSibling(cfg.StateFile, "request-logs"),
		Enabled:       cfg.Logging.RequestArchiveEnabled,
		RetentionDays: cfg.Logging.RequestRetentionDays,
		MaxBytes:      int64(cfg.Logging.RequestArchiveMaxMB) << 20,
	})
	defer requestLog.Close()
	rs := requestLog.Snapshot().Archive
	if rs.Enabled {
		log.Printf("[reqlog] 请求指标已启用；JSONL 归档 %s（保留 %d 天，上限 %d MiB）",
			rs.Dir, cfg.Logging.RequestRetentionDays, cfg.Logging.RequestArchiveMaxMB)
	} else {
		log.Printf("[reqlog] 请求指标已启用；JSONL 归档已关闭")
	}

	// 模型组注册表：装配期以 config.model_groups.groups 初始化；面板保存配置时
	// 经 Replace 热替换。空清单 = 未启用模型组（/{group}/v1/* 恒 404，零回归）。
	mgr := modelgroup.NewRegistry(cfg.ModelGroups.Groups)
	if len(cfg.ModelGroups.Groups) > 0 {
		names := make([]string, 0, len(cfg.ModelGroups.Groups))
		for _, g := range cfg.ModelGroups.Groups {
			names = append(names, g.Name)
		}
		log.Printf("模型组已启用：%v（API 形态 /{组名}/v1/chat/completions，OpenAI base_url 填 /{组名}/v1）", names)
	}

	// API 渠道注册表（用户自添加的 OpenAI 兼容第三方）：面板在线编辑后热替换，
	// 请求路径按 "api:" 前缀分发（轮换/冷却见 internal/apichan）。
	apiReg := apichan.NewRegistry(cfg.APIChannels.Channels)

	pn := panel.New(panel.Config{
		Pool:       p,
		Usage:      rec,
		RequestLog: requestLog,
		Upstream:   up,
		Scheduler:  sch,
		AuthDir:    cfg.AuthDir,
		APIKey:     cfg.APIKey,
		RedisMode:  redisMode,
		Version:    appVersion,
		Live:       live,
		// 模型组注册表：面板「模型与档位 → 模型组」在线编辑后经 SaveConfig 热替换
		//（路由 pattern 是通配 {group} 段，组存在性在请求期查表，无需重启）。
		ModelGroups: mgr,
		// trae 渠道门面（nil = 渠道关闭：/panel/api/trae/* 不注册）。
		Trae: traeGw,
		// COSY 协议族三渠道门面（nil = 渠道关闭：对应 /panel/api/* 不注册）。
		Qoder:    qoderGw,
		QoderCN:  qodercnGw,
		QwenWork: qwenworkGw,
		Loomy:    loomyGw,
		Comate:   comateGw,
		// 华为云两渠道门面（nil = 渠道关闭）。
		CodeArts:  codeartsGw,
		OfficeAce: officeaceGw,
		// 豆包工作渠道门面（nil = 渠道关闭）。
		Doubao: doubaoGw,
		// AutoClaw 门面（nil = 渠道关闭）。
		AutoClaw: autoclawGw,
		// AiWork 门面（nil = 渠道关闭）。
		AiWork: aiworkGw,
		// API 渠道注册表（nil 不可能——恒非 nil，空清单 = 无候选）。
		APIChan: apiReg,
		// 模型上限探测数据（scripts/probe_max_tokens.py --panel-out 写入）：
		// 与 state 文件同目录，缺省 data/output_probes.json。
		ProbeFile:  stateSibling(cfg.StateFile, "output_probes.json"),
		ConfigPath: *cfgPath,
		LoadConfig: func() (any, error) {
			return Load(*cfgPath)
		},
		SaveConfig: func(raw []byte) ([]string, error) {
			return saveConfig(raw, *cfgPath, live, p, up, sch, mgr, apiReg)
		},
	})
	// 成长任务队列每日自动执行（与「执行全部待办」同管线）：Sequential 族零点解锁后
	// 无需手动扫描；hook 返回即启动（异步执行），已在跑时内部跳过。
	sch.SetGrowthHook(pn.RunGrowthQueueOnce)
	log.SetOutput(io.MultiWriter(os.Stderr, pn.Logs()))
	server.SetChatLogOutput(io.MultiWriter(os.Stdout, pn.Logs()))
	// trae 自打的 "| trae #" 表格行同样镜像进面板运行日志（此前只写 stdout，
	// 面板里 trae 的请求级行一直缺席，只有它的调度日志可见）。
	trae.SetChatLogOutput(io.MultiWriter(os.Stdout, pn.Logs()))

	h := server.NewHandler(server.Config{
		Pool:         p,
		Upstream:     up,
		APIKey:       cfg.APIKey,
		RedisMode:    redisMode,
		SoftCooldown: cfg.SoftRateDur,
		Panel:        pn,
		Live:         live,
		Usage:        rec,
		RequestLog:   requestLog,
		PromptMode:   cfg.Prompt.Mode,
		PromptText:   cfg.PromptText,
		// 来源记录开关经 livecfg 热生效；此处同时填静态字段，供 Live 为 nil 的
		// 裸用/测试路径拿到同一缺省值。
		RecordClientInfo: cfg.Logging.RequestClientInfo,
		// handler 侧第三道闸（global realm）：false（显式逃生门）时不列 global: 模型名。
		GlobalEnabled: cfg.Global.Enabled,
		// 模型组注册表（/{group}/v1/* 路由的请求期查表；面板保存后热替换）。
		ModelGroups: mgr,
		// trae 渠道门面（nil = 渠道关闭：trae: 模型前缀恒 404，零回归）。
		Trae: traeGw,
		// COSY 协议族三渠道门面（nil = 渠道关闭：前缀恒 404，零回归）。
		Qoder:    qoderGw,
		QoderCN:  qodercnGw,
		QwenWork: qwenworkGw,
		Loomy:    loomyGw,
		Comate:   comateGw,
		// 华为云两渠道门面（nil = 渠道关闭：前缀恒 404，零回归）。
		CodeArts:  codeartsGw,
		OfficeAce: officeaceGw,
		// 豆包工作渠道门面（nil = 渠道关闭：前缀恒 404，零回归）。
		Doubao: doubaoGw,
		// AutoClaw 门面（nil = 渠道关闭：前缀恒 404，零回归）。
		AutoClaw: autoclawGw,
		// AiWork 门面（nil = 渠道关闭：前缀恒 404，零回归）。
		AiWork: aiworkGw,
		// API 渠道注册表（"api:" 前缀分发；空清单 = 前缀 404）。
		APIChan: apiReg,
	})
	// 跨渠道失败转移：单渠道连续失败后把请求交给下一个渠道，而不是把错误透传
	// 给客户端（默认开启；config.failover 可关）。
	if cfg.failoverEnabled() {
		h.SetFailover(server.FailoverConfig{
			Enabled:      true,
			ChannelFails: cfg.failoverChannelFails(),
			SkipOnCredit: cfg.failoverSkipOnCredit(),
			MaxChannels:  cfg.Failover.MaxChannels,
		})
		log.Printf("跨渠道失败转移已启用：连续 %d 次失败切渠道（max_channels=%d, skip_on_credit=%v）",
			cfg.failoverChannelFails(), cfg.Failover.MaxChannels, cfg.failoverSkipOnCredit())
	}

	// 渠道自动签到：把各渠道的每日动作挂到主签到时点上一起跑（网关 nil = 渠道关闭
	// = 不挂；schedule.channel_checkin.enabled=false 或渠道在 exclude 名单里也跳过）。
	sch.SetChannelCheckinHooks(buildChannelCheckinHooks(cfg, traeSched, qoderGw, qodercnGw, qwenworkGw, codeartsGw, officeaceGw, autoclawGw, aiworkGw))
	// qoder 余额端点（/sash/api/v2/me/usage）随主池余额刷新一并回查。
	balanceHooks := []scheduler.ChannelCheckinHook{}
	// 渠道保活钩子：主池 token 保活时点（schedule.keepalive_hours，默认每天 22:00）
	// 把渠道账号一起带上。定时与面板「全部保活」两条入口都经 doKeepalive，
	// 渠道级闸门保证不与签到并发。
	keepaliveHooks := []scheduler.ChannelCheckinHook{}
	if qoderGw != nil {
		balanceHooks = append(balanceHooks, scheduler.ChannelCheckinHook{Name: "qoder", Run: qoderGw.RefreshBalances})
		// Qoder：每个账号发一次真实对话累加服务端连续活跃天数。
		keepaliveHooks = append(keepaliveHooks, scheduler.ChannelCheckinHook{Name: "qoder", Run: qoderGw.KeepaliveLogLines})
	}
	// codearts / officeace：临时 AK/SK 约 2~24h + refresh token 一次性轮换。
	// 只靠每日签到顺带续期会漏掉短寿命 refresh token（实测上游会签发 13 分钟的
	// RT，隔天再续必然 STS5.1806 refresh code has expired），所以两者另有独立
	// 高频巡检（StartKeepalive，见下），这里只额外挂一个保活时点。
	if codeartsGw != nil {
		keepaliveHooks = append(keepaliveHooks, scheduler.ChannelCheckinHook{Name: "codearts", Run: codeartsGw.KeepaliveLogLines})
	}
	if officeaceGw != nil {
		keepaliveHooks = append(keepaliveHooks, scheduler.ChannelCheckinHook{Name: "officeace", Run: officeaceGw.KeepaliveLogLines})
	}
	// qodercn / qwenwork：设备凭证（dt/drt）。EnsureDT 是惰性判据——dt 未进
	// 续期窗口时零请求，所以挂上来没有额外上游压力，却能在 dt 真临期时及时续。
	if qodercnGw != nil {
		keepaliveHooks = append(keepaliveHooks, scheduler.ChannelCheckinHook{Name: "qodercn", Run: qodercnGw.KeepaliveLogLines})
	}
	if qwenworkGw != nil {
		keepaliveHooks = append(keepaliveHooks, scheduler.ChannelCheckinHook{Name: "qwenwork", Run: qwenworkGw.KeepaliveLogLines})
	}
	if len(keepaliveHooks) > 0 {
		sch.SetChannelKeepaliveHooks(keepaliveHooks)
	}
	// loomy 积分端点（/api/v1/points/records）随主池余额刷新一并回查。
	if loomyGw != nil {
		balanceHooks = append(balanceHooks, scheduler.ChannelCheckinHook{Name: "loomy", Run: loomyGw.RefreshBalances})
	}
	// aiwork 额度（/api/v1/user/usage-summary）随主池余额刷新一并回查。
	if aiworkGw != nil {
		balanceHooks = append(balanceHooks, scheduler.ChannelCheckinHook{Name: "aiwork", Run: aiworkGw.RefreshBalances})
	}
	if len(balanceHooks) > 0 {
		sch.SetChannelBalanceHooks(balanceHooks)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go sch.Run(ctx)
	// trae 调度：主排程（签到/token 预刷新）+ 9074 签到退避重试循环
	// + 积分明细定点刷新（启动即刷一轮，之后每 6h；与 DeductCredits 内存预扣
	// 构成「调用扣减 → 权威校准」闭环，面板 24h/48h 到期列实时反映消耗）。
	if traeSched != nil {
		go traeSched.Run(ctx)
		go traeSched.RetryLoop(ctx, 15*time.Minute)
		go traeSched.CreditsLoop(ctx)
	}
	sch.StartBalanceRefresh(ctx, cfg.BalanceRefreshInterval)
	// 华为云两渠道的独立凭证巡检：临时 AK/SK 只有 2~24h 寿命，refresh token 还是
	// 一次性轮换且上游可能签发短寿命 RT——每日签到一两个时点根本撑不住，必须
	// 自己按分钟级巡检（判定在渠道内：STS 进 RefreshLead 或 RT 剩余 < 20min 才续，
	// 健康账号一天也就一次，不会额外压上游）。
	if codeartsGw != nil {
		codeartsGw.StartKeepalive(ctx.Done())
	}
	if officeaceGw != nil {
		officeaceGw.StartKeepalive(ctx.Done())
	}
	// qoder / qodercn / qwenwork 的凭证巡检：设备 token 寿命有限且 refresh token
	// 一次性轮换，只靠每日 22:00 一个保活时点太脆——进程重启跨过时点、或闸门
	// 被签到/余额等批量任务长占，当天保活就整体丢失，账号随即判死。改为独立
	// 分钟级巡检兜底（EnsureDT 惰性判据，健康账号零上游请求）。
	if qoderGw != nil {
		qoderGw.StartCredentialWatch(ctx.Done())
	}
	if qodercnGw != nil {
		qodercnGw.StartCredentialWatch(ctx.Done())
	}
	if qwenworkGw != nil {
		qwenworkGw.StartCredentialWatch(ctx.Done())
	}
	// 启动预热三件套——倍率目录 → 权威余额 → 积分包明细，同一条 goroutine
	// **严格串行**（风控铁律：同渠道多账号绝不并发打上游，宁可余额数值暂不
	// 准确；2026-10-23 批量吊销事故口径）。倍率目录只有 2 个请求且是积分保底
	// 判据的来源，排最前尽早填表。之后每日 05:20 只刷包：余额的后续收敛不
	// 依赖后台循环——每笔 usage.credit 由 NoteModelCost 实扣、缺 credit 的由
	// EstimateModelCost 按账本单价估算扣减（内存插值），所以
	// schedule.balance_refresh_minutes 可调大（如 240）压上游访问频次，而启动
	// 轮无条件执行（余额刷新开关关闭时也刷），state.json 里的陈旧值不带着跑。
	// RunBalanceRefreshNow/RunPackageRefreshNow 各自再过全局批量闸门，与运行期
	// 定时族/面板手动批量互斥。
	go func() {
		warmModelRates(ctx, up, p)
		sch.RunBalanceRefreshNow()
		sch.RunPackageRefreshNow()
		sch.StartPackageRefresh(ctx)
	}()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           h,
		ReadHeaderTimeout: 30 * time.Second,
		// ReadTimeout 覆盖整个请求读取（含 body 上传）：防慢速 body 拖死连接。
		// 请求体已无网关侧上限（max_body_mb 移除）。缺省 300s（issue #100：旧固定
		// 60s 会掐掉大上下文/文件块经反代链的慢速上传，客户端收到
		// 400 "read body: ... i/o timeout"）；server.read_timeout="0" 显式关闭。
		// 改动需重启进程。
		ReadTimeout: cfg.ServerReadTimeoutDur,
		// IdleTimeout keep-alive 空闲连接回收：配合 chat 出站 ctx 传播防连接泄漏堆积。
		// 注意：SSE 流式响应期间连接非空闲，不受此项掐断；不设全局 WriteTimeout
		// （长流式生成合法时长可达数分钟，全局 WriteTimeout 会误杀在途 SSE）。
		IdleTimeout: 120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		p.Flush() // 信号触发：先落盘再做优雅停机
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("workbuddy2api listening on %s (api_key=%v)，管理面板 http://127.0.0.1%s/panel/", cfg.Listen, cfg.APIKey != "", panelListenPath(cfg.Listen))
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http: %v", err)
	}
	log.Printf("bye")
}

// warmModelRates 启动预热各域模型积分倍率表（供积分保底的目录兜底判定）。
//
// 为什么需要：倍率表只在 FetchModels（CN）/ FetchGlobalModelInfos（global）成功时
// 填充，两者都是懒触发（被 /v1/models 或面板模型页访问才跑）。重启后到首次触发
// 之间的空窗期里 ModelRate 恒返回空串，保底的目录兜底判不出收费，触底号会被
// 当成「收费未知」放行并打穿（实测：重启后 2 分钟，97 分的账号打收费模型归零）。
//
// 失败处理：单域失败只记 WARN（不阻塞、不致命——后续懒触发仍会补上）；global 域
// 仅在其路由开关开启时预热（逃生门关锁时按 CN 处理，无需探测）。
func warmModelRates(ctx context.Context, up *upstream.Client, p *pool.Pool) {
	// 预热不得拖住进程退出：ctx 取消（SIGINT/SIGTERM）时立刻放弃剩余域。
	if ctx.Err() != nil {
		return
	}
	// CN：有可用 CN 账号才拉（与面板 models 同口径，避免无谓上游调用）。
	if uids := p.AvailableUIDsForRealm("cn"); len(uids) > 0 {
		if a := p.AuthByUID(uids[0]); a != nil {
			if _, err := up.FetchModels(a); err != nil {
				log.Printf("WARN: [upstream] warm model rates (cn): %v", err)
			} else {
				log.Printf("[upstream] warm model rates: cn ok")
			}
		}
	}
	// global：独立目录端点（workbuddy.ai），倍率按 "global" 域键存储。
	if up.GlobalEnabled && ctx.Err() == nil {
		if uids := p.AvailableUIDsForRealm("global"); len(uids) > 0 {
			if a := p.AuthByUID(uids[0]); a != nil {
				// FetchGlobalModelInfos 无错误返回（内部负缓存自行节流），
				// 仅按结果条数判断是否拿到目录。
				if infos := up.FetchGlobalModelInfos(a); len(infos) == 0 {
					log.Printf("WARN: [upstream] warm model rates (global): empty model list")
				} else {
					log.Printf("[upstream] warm model rates: global ok (%d models)", len(infos))
				}
			}
		}
	}
}

// panelListenPath 从 listen 地址提取 ":port" 形式，用于启动日志拼面板 URL
// （":7863" 或 "0.0.0.0:7863" → ":7863"；异常输入原样返回）。
func panelListenPath(listen string) string {
	for i := len(listen) - 1; i >= 0; i-- {
		if listen[i] == ':' {
			return listen[i:]
		}
	}
	return listen
}

// saveConfig 面板保存配置：校验 → 落盘 → 热应用 → 返回需重启的字段列表。
//
// 热生效范围（设计取舍）：
//   - api_key / cooldown.soft_rate / features.sanitize_blacklist_fingerprints → livecfg 快照
//   - pool.* → pool.SetBreaker/SetMaxInFlight/SetSoftRateMax/SetWeights/SetCostExploreInterval/SetPreferExpiring/SetCreditFloor
//   - schedule.* → scheduler.Reconfigure/SetBalanceInterval/SetExpiringSoonWindow
//
// 需重启（涉及监听地址、HTTP client 超时、auth_dir 等装配期依赖）：
//   - listen / auth_dir / state_file / upstream.* / upstash.*（TTL 类）
//
// 落盘用"先写 tmp 再 rename"原子替换，且优先保留磁盘上的原始 JSON 结构（只改
// 面板表单覆盖到的键），避免把用户手写的注释性字段/未知键洗掉——这里直接整体
// 序列化校验后的配置，未知键在 json.Unmarshal 时已丢失，故先合并原始 map。
func saveConfig(raw []byte, path string, live *livecfg.Holder, p *pool.Pool, up *upstream.Client, sch *scheduler.Scheduler, mgr *modelgroup.Registry, apiReg *apichan.Registry) ([]string, error) {
	// 1) 解析原始 JSON 为 map（保留用户手写的未知键），再叠加面板提交的键。
	oldRaw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read current config: %w", err)
	}
	var cur, incoming map[string]any
	if err := json.Unmarshal(oldRaw, &cur); err != nil {
		cur = map[string]any{}
	}
	if err := json.Unmarshal(raw, &incoming); err != nil {
		return nil, fmt.Errorf("parse submitted config: %w", err)
	}
	merged := mergeConfigMaps(cur, incoming)

	// 2) 校验（与启动同一套 Default+normalize），失败直接返回、不落盘。
	newCfg, err := ParseConfig(mergedJSON(merged))
	if err != nil {
		return nil, err
	}

	// 3) 落盘（原子替换）。
	out, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return nil, fmt.Errorf("write config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		// A single-file Docker bind mount cannot be renamed over its mount
		// target (Linux returns EBUSY / "device or resource busy"). Keep the
		// atomic path for regular files, but update the mounted file in place
		// for this specific deployment shape.
		if !errors.Is(err, syscall.EBUSY) {
			return nil, fmt.Errorf("replace config: %w", err)
		}
		f, openErr := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
		if openErr != nil {
			_ = os.Remove(tmp)
			return nil, fmt.Errorf("replace config (bind mount fallback): %w", openErr)
		}
		_, writeErr := f.Write(out)
		if writeErr == nil {
			writeErr = f.Sync()
		}
		closeErr := f.Close()
		// 写失败时保留 tmp（挂载文件已被 O_TRUNC 破坏，tmp 里是完整新内容，
		// 可手工恢复）；写成功才清理。
		if writeErr != nil {
			return nil, fmt.Errorf("replace config (bind mount fallback, 完整新内容保留在 %s): %w", tmp, writeErr)
		}
		_ = os.Remove(tmp)
		if closeErr != nil {
			return nil, fmt.Errorf("replace config (bind mount fallback): %w", closeErr)
		}
	}

	// 4) 热应用：能立即生效的字段全部应用，并列出仍需重启的字段。
	live.Store(livecfg.Snapshot{
		APIKey:               newCfg.APIKey,
		SoftCooldown:         newCfg.SoftRateDur,
		SanitizeFingerprints: newCfg.Features.SanitizeBlacklistFingerprints,
		RecordClientInfo:     newCfg.Logging.RequestClientInfo,
	})
	up.SanitizeFingerprints.Store(newCfg.Features.SanitizeBlacklistFingerprints)
	p.SetBreaker(newCfg.Pool.BreakerThreshold, newCfg.BreakerCooldownDur, newCfg.BreakerCooldownMaxD)
	p.SetMaxInFlight(newCfg.Pool.MaxInFlight)
	p.SetMaxInFlightGlobal(newCfg.Pool.MaxInFlightGlobal)
	p.SetDegrade(newCfg.Pool.DegradeThreshold, newCfg.DegradeCooldownDur, newCfg.DegradeCooldownMaxD)
	p.SetSoftRateMax(newCfg.SoftRateMaxDur)
	p.SetCostExploreInterval(newCfg.CostExploreIntervalDur) // costTier 探索窗口热生效（0 关停）
	p.SetCreditFloor(newCfg.Pool.CreditFloor)               // 积分保底热生效（0 = 关闭）
	p.SetWeights(newCfg.Pool.IdleWeightPerHour, newCfg.Pool.IdleWeightMax)
	p.SetPreferExpiring(newCfg.Pool.PreferExpiring)
	p.SetExpiringSoonWindow(newCfg.ExpiringSoonDur) // 快过期窗口热生效（路由 pkgs 信号同步）
	p.SetAccountOrder(newCfg.Pool.AccountOrder)     // 手工使用顺序热生效（面板账号池 ↑↓）
	sch.SetExpiringSoonWindow(newCfg.ExpiringSoonDur)
	sch.Reconfigure(
		newCfg.Schedule.CheckinHours, newCfg.Schedule.TravelHours,
		newCfg.Schedule.ActivityHours, newCfg.Schedule.KeepaliveHours, newCfg.Schedule.BlackcatHours,
		newCfg.Schedule.GrowthHours,
		!newCfg.Schedule.CheckinEnabled, !newCfg.Schedule.TravelEnabled,
		!newCfg.Schedule.ActivityEnabled, !newCfg.Schedule.KeepaliveEnabled, !newCfg.Schedule.BlackcatEnabled,
		!newCfg.Schedule.GrowthEnabled)
	sch.SetBalanceInterval(newCfg.BalanceRefreshInterval)
	sch.SetIncludeDisabledInTasks(newCfg.Schedule.IncludeDisabledInTasks)
	// 模型组热生效：路由 pattern 是通配 {group} 段，注册表整体替换后下一个请求
	// 即按新清单路由（新增/删除组均无需重启）。
	mgr.Replace(newCfg.ModelGroups.Groups)
	// API 渠道热生效：注册表整体替换（冷却状态对仍存在的渠道 ID 保留），
	// 下一个 "api:" 请求即按新清单轮换。
	apiReg.Replace(newCfg.APIChannels.Channels)

	// 跨校验（软告警，不阻断保存）：模型组里的 api: 条目应能在 API 渠道清单中
	// 找到同名启用渠道；找不到说明组引用悬空（渠道被删/停用/改名）。面板
	// 「API 渠道 → 被组引用」列同步提示，两边口径同源（HasModel 只看启用渠道）。
	for _, g := range newCfg.ModelGroups.Groups {
		for _, m := range g.Models {
			entry, _ := modelgroup.SplitEffort(m)
			if realm, bare := server.ResolveModel(entry); realm == "api" && !apiReg.HasModel(bare) {
				log.Printf("WARN: [config] 模型组 %q 引用 api:%q，但 API 渠道中没有该模型的启用渠道（组内该条目不可服务）",
					g.Name, bare)
			}
		}
	}

	return restartRequiredFields(newCfg), nil
}

// restartRequiredFields 返回本次改动中无法热生效、需要重启进程的字段名。
// 恒返回完整清单中的"与当前进程装配期依赖相关"的项——面板据此提示用户。
func restartRequiredFields(c *Config) []string {
	var out []string
	// 这些字段在进程内被监听地址/HTTP client/目录句柄等装配期对象捕获。
	if c.Listen != "" {
		out = append(out, "listen")
	}
	if c.AuthDir != "" {
		out = append(out, "auth_dir")
	}
	if c.StateFile != "" {
		out = append(out, "state_file")
	}
	out = append(out, "upstream.timeout_seconds", "upstream.header_timeout_seconds", "upstream.idle_timeout_seconds")
	// upstream.user_agent 在装配期被写进出站 client（main.go 的 up.UserAgent = ...），
	// 之后不再读取——不在 livecfg 热快照里，也无法热改。此前漏列，导致面板改完
	// 显示"已保存"却不提示需要重启，用户以为没生效（issue #102 附带发现 2）。
	out = append(out, "upstream.user_agent")
	if c.Upstash.URL != "" || c.Upstash.Token != "" {
		out = append(out, "upstash")
	}
	out = append(out, "logging.request_archive_enabled", "logging.request_retention_days", "logging.request_archive_max_mb")
	out = append(out, "server.read_timeout")
	// trae 渠道的池/上游/调度器/回调监听都是装配期对象，暂不支持热替换；
	// 深合并保证 trae 段保存不丢失，重启后生效。
	out = append(out, "trae.enabled", "trae.auth_dir", "trae.state_file", "trae.callback_port",
		"trae.checkin_hour", "trae.refresh_hours", "trae.refresh_skew", "trae.max_rotate",
		"trae.plan_cooldown", "trae.soft_cooldown", "trae.err_threshold", "trae.err_cooldown",
		"trae.default_model", "trae.work_mode", "trae.work_bridge_url", "trae.work_bridge_token",
		"trae.credit_reset_day", "trae.user_agent")
	// COSY 三渠道同 trae 口径：池/网关都是装配期对象，改动需重启。
	for _, name := range []string{"qoder", "qodercn", "qwenwork"} {
		out = append(out, name+".enabled", name+".auth_dir", name+".state_file",
			name+".max_rotate", name+".hard_cooldown", name+".soft_cooldown",
			name+".err_threshold", name+".err_cooldown", name+".default_model", name+".user_agent")
	}
	// qoder 的 UMID 身份来源在装配期注入网关，改动需重启。
	out = append(out, "qoder.umid_path", "qoder.umid_env",
		"qoder.umid_agent_url", "qoder.umid_agent_token")
	// Loomy 同 COSY 口径：池/网关都是装配期对象，改动需重启。
	out = append(out, "loomy.enabled", "loomy.auth_dir", "loomy.state_file",
		"loomy.max_rotate", "loomy.hard_cooldown", "loomy.soft_cooldown",
		"loomy.err_threshold", "loomy.err_cooldown", "loomy.default_model", "loomy.user_agent")
	// Comate 同 COSY 口径：池/网关都是装配期对象，改动需重启（无积分体系，无 hard_cooldown）。
	out = append(out, "comate.enabled", "comate.auth_dir", "comate.state_file",
		"comate.max_rotate", "comate.soft_cooldown",
		"comate.err_threshold", "comate.err_cooldown", "comate.default_model", "comate.user_agent")
	// 华为云两渠道同 trae 口径：池/网关/回调监听都是装配期对象，改动需重启。
	out = append(out, "codearts.enabled", "codearts.auth_dir", "codearts.callback_port",
		"codearts.max_rotate", "codearts.quota_cooldown", "codearts.rate_cooldown",
		"codearts.err_threshold", "codearts.err_cooldown", "codearts.user_agent",
		"officeace.enabled", "officeace.auth_dir", "officeace.max_rotate",
		"officeace.soft_cooldown", "officeace.err_threshold", "officeace.err_cooldown",
		"officeace.user_agent")
	// 豆包工作渠道同 trae 口径：池/网关都是装配期对象，改动需重启。
	out = append(out, "doubao.enabled", "doubao.auth_dir", "doubao.state_file",
		"doubao.max_rotate", "doubao.err_threshold", "doubao.err_cooldown", "doubao.user_agent")
	// AutoClaw 同 trae 口径：网关是装配期对象（含每小时强制刷新后台任务），改动需重启。
	out = append(out, "autoclaw.enabled", "autoclaw.auth_dir", "autoclaw.max_rotate",
		"autoclaw.soft_cooldown", "autoclaw.err_threshold", "autoclaw.err_cooldown",
		"autoclaw.user_agent")
	// AiWork 同 COSY 口径：池/网关都是装配期对象，改动需重启。
	out = append(out, "aiwork.enabled", "aiwork.auth_dir", "aiwork.state_file",
		"aiwork.max_rotate", "aiwork.soft_cooldown", "aiwork.err_threshold",
		"aiwork.err_cooldown", "aiwork.default_model", "aiwork.user_agent")
	// 渠道自动签到钩子是装配期挂载的（网关对象在启动时注入 scheduler），改动需重启。
	out = append(out, "schedule.channel_checkin.enabled", "schedule.channel_checkin.exclude")	// 跨渠道失败转移配置同样是装配期注入 handler 的（SetFailover），改动需重启。
	out = append(out, "failover.enabled", "failover.exclude",
		"failover.channel_fails", "failover.max_channels", "failover.skip_on_credit")
	return out
}

// migrateTraeLegacy 一次性迁移旧 trae2api 独立部署的数据（阶段 2b 合并适配）：
//   - 池状态：目标 state 文件不存在且旧部署 data/state.json 存在 → 复制过来
//   - 凭证：trae auth 目录无 trae-*.json 且旧部署 auths/trae-*.json 存在 → 逐个复制
//
// 只在目标缺失时执行（幂等）；旧路径按兄弟目录 trae2api 探测（../trae2api 与
// ./trae2api），失败仅记日志不阻塞启动。
func migrateTraeLegacy(authDir, stateFile string) {
	legacyRoots := []string{"../trae2api", "trae2api"}
	if _, err := os.Stat(stateFile); err != nil {
		for _, root := range legacyRoots {
			raw, err := os.ReadFile(filepath.Join(root, "data", "state.json"))
			if err != nil {
				continue
			}
			if mkErr := os.MkdirAll(filepath.Dir(stateFile), 0o755); mkErr != nil {
				log.Printf("[trae] 迁移池状态失败（mkdir）: %v", mkErr)
				break
			}
			if wErr := os.WriteFile(stateFile, raw, 0o600); wErr == nil {
				log.Printf("[trae] 已从旧部署迁移池状态 %s → %s", filepath.Join(root, "data", "state.json"), stateFile)
			} else {
				log.Printf("[trae] 迁移池状态失败: %v", wErr)
			}
			break
		}
	}
	own, _ := filepath.Glob(filepath.Join(authDir, "trae-*.json"))
	if len(own) > 0 {
		return
	}
	for _, root := range legacyRoots {
		legacy, err := filepath.Glob(filepath.Join(root, "auths", "trae-*.json"))
		if err != nil || len(legacy) == 0 {
			continue
		}
		if mkErr := os.MkdirAll(authDir, 0o755); mkErr != nil {
			log.Printf("[trae] 迁移凭证失败（mkdir）: %v", mkErr)
			break
		}
		n := 0
		for _, src := range legacy {
			raw, err := os.ReadFile(src)
			if err != nil {
				continue
			}
			dst := filepath.Join(authDir, filepath.Base(src))
			if os.WriteFile(dst, raw, 0o600) == nil {
				n++
			}
		}
		if n > 0 {
			log.Printf("[trae] 已从旧部署迁移 %d 个凭证 → %s", n, authDir)
		}
		break
	}
}

// mergeConfigMaps 把 incoming 深合并进 cur（原地），返回 cur。
// 对嵌套对象逐键覆盖而不是整体替换：面板表单只提交它管理的键，
// 未提交的兄弟键（含用户手写的未知键）保持原样。
func mergeConfigMaps(cur, incoming map[string]any) map[string]any {
	for k, v := range incoming {
		if inMap, ok := v.(map[string]any); ok {
			if curMap, ok := cur[k].(map[string]any); ok {
				cur[k] = mergeConfigMaps(curMap, inMap)
				continue
			}
		}
		cur[k] = v
	}
	return cur
}

// mergedJSON 把合并后的 map 序列化回 JSON（供 ParseConfig 校验）。
func mergedJSON(m map[string]any) []byte {
	b, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return b
}
