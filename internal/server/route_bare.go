// route_bare.go 裸模型名跨渠道路由：/v1 主路径上不带渠道前缀的裸模型名（如
// "glm-5.3-flash"），若不是 cn 域已知模型（upstream.HasModel 判定）、而其它渠道
// 的模型目录里有它，就直接派发到恰当渠道——不再让 cn 主池白烧一次出站尝试、
// 靠上游报 unknown model 收场。
//
// 候选顺序沿用既有 failoverOrder（trae/qodercn/qoder/qwenwork/codearts/officeace/
// doubao/autoclaw/loomy），api（用户自配第三方）追加末位；派发复用
// failoverDispatchCands/tryChannel——未写出任何响应即换下一渠道，全部失败落回
// cn 老路径拿上游原始错误。
//
// 零回归边界：真 cn 模型（HasModel 命中）不走本路径，仍进主池轮转；cn 域目录
// 快照为空（启动后从未探测）时 HasModel 恒 false、索引也无渠道可派发时原样
// 落 cn——宁可走老路，不做无据猜测。显式带前缀的请求根本不进此路径。
package server

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// bareRouteTTL 裸名索引缓存窗口。各渠道 ModelEntries 自带内部缓存（loomy 动态
// 目录 1h、trae 动态探测等），这层缓存只避免每请求重建索引 map；渠道模型目录
// 刷新（面板「刷新模型」）最迟 60s 后反映到路由。
const bareRouteTTL = 60 * time.Second

// bareRouteCache 裸名索引缓存（Handler 级）。索引值 = 提供该裸模型名的 realm
// 清单（构建顺序即 failoverOrder + api 的稳定序，派发时直接按序取用）。
type bareRouteCache struct {
	mu    sync.Mutex
	at    time.Time
	index map[string][]string // 小写裸名 → realm 清单
}

// bareModelIndex 返回（带缓存的）裸模型名 → 渠道清单索引。
//
// 数据源：各网关 ModelEntries()——条目 id 剥 "realm:" 前缀得裸名，另收
// upstream_key 字段（部分渠道显示名与上游真名不同，如 qoder 系列，两者任一
// 命中即可路由）。匹配大小写不敏感。只收录已装配网关；渠道自带可服务门控的
// （如 doubao 无账号时返回空列表）自然不进索引。
func (h *Handler) bareModelIndex() map[string][]string {
	h.bareRoute.mu.Lock()
	defer h.bareRoute.mu.Unlock()
	if h.bareRoute.index != nil && time.Since(h.bareRoute.at) < bareRouteTTL {
		return h.bareRoute.index
	}
	index := make(map[string][]string)
	add := func(realm string, entries []map[string]any) {
		for _, e := range entries {
			for _, b := range bareNamesOfEntry(realm, e) {
				key := strings.ToLower(b)
				if key == "" || slices.Contains(index[key], realm) {
					continue
				}
				index[key] = append(index[key], realm)
			}
		}
	}
	// 逐指针判 nil 再取条目：直接装箱会踩 typed-nil 陷阱（非 nil 接口包 nil 指针，
	// 方法内访问字段 panic）。顺序即候选稳定序（与 failoverOrder + api 对齐）。
	if h.cfg.Trae != nil {
		add("trae", h.cfg.Trae.ModelEntries())
	}
	if h.cfg.Qoder != nil {
		add("qoder", h.cfg.Qoder.ModelEntries())
	}
	if h.cfg.QoderCN != nil {
		add("qodercn", h.cfg.QoderCN.ModelEntries())
	}
	if h.cfg.QwenWork != nil {
		add("qwenwork", h.cfg.QwenWork.ModelEntries())
	}
	if h.cfg.Loomy != nil {
		add("loomy", h.cfg.Loomy.ModelEntries())
	}
	if h.cfg.Comate != nil {
		add("comate", h.cfg.Comate.ModelEntries())
	}
	if h.cfg.CodeArts != nil {
		add("codearts", h.cfg.CodeArts.ModelEntries())
	}
	if h.cfg.OfficeAce != nil {
		add("officeace", h.cfg.OfficeAce.ModelEntries())
	}
	if h.cfg.Doubao != nil {
		add("doubao", h.cfg.Doubao.ModelEntries())
	}
	if h.cfg.AutoClaw != nil {
		add("autoclaw", h.cfg.AutoClaw.ModelEntries())
	}
	if h.cfg.APIChan != nil {
		add("api", h.cfg.APIChan.ModelEntries())
	}
	h.bareRoute.index = index
	h.bareRoute.at = time.Now()
	return index
}

// bareNamesOfEntry 从一条 /v1/models 条目提取可路由的裸模型名集合：id 剥
// "realm:" 前缀（主判据）+ upstream_key 字段（显示名≠上游真名的渠道）。
func bareNamesOfEntry(realm string, e map[string]any) []string {
	var out []string
	if id, _ := e["id"].(string); id != "" {
		out = append(out, strings.TrimPrefix(id, realm+":"))
	}
	if k, _ := e["upstream_key"].(string); k != "" && k != realm {
		out = append(out, k)
	}
	return out
}

// dispatchBareCrossChannel 裸名跨渠道派发主入口：候选 = 索引命中 bareModel 的
// 渠道，按 failoverOrder + api 末位的稳定顺序、经 servableByName 可服务门控过滤；
// 逐渠道 tryChannel，首个写出响应者胜出；全部失败返回 false（调用方落回 cn 老
// 路径，拿上游的原始 unknown model 错误——比凭空编造 404 更诚实）。
func (h *Handler) dispatchBareCrossChannel(w http.ResponseWriter, r *http.Request,
	body []byte, bareModel string, st *chatStat) bool {
	realms := h.bareModelIndex()[strings.ToLower(bareModel)]
	if len(realms) == 0 {
		return false
	}
	// 稳定排序键：failoverOrder 次序，api 渠道追加末位（用户自配第三方做兜底，
	// 不抢内建渠道——与模型组优先级里 api 排已知倍率渠道之后的口径一致）。
	rank := make(map[string]int, len(failoverOrder)+1)
	for i, n := range failoverOrder {
		rank[n] = i
	}
	rank["api"] = len(failoverOrder)
	cands := make([]failoverCand, 0, len(realms))
	for _, realm := range realms {
		gw := h.channelByName(realm)
		if gw == nil || !h.servableByName(realm) {
			continue
		}
		cands = append(cands, failoverCand{realm: realm, gw: gw, bareModel: bareModel})
	}
	if len(cands) == 0 {
		return false
	}
	slices.SortStableFunc(cands, func(a, b failoverCand) int {
		return rank[a.realm] - rank[b.realm]
	})
	return h.failoverDispatchCands(w, r, body, cands, "cn", "bare-route", st)
}
