// Package apichan 实现「API 渠道」：用户自添加的通用 OpenAI 兼容第三方渠道。
//
// 与 trae/qwenwork 等逆向渠道完全独立——一个 Channel 就是一份
// {name, base_url, api_key, model} 四元组，网关只做 OpenAI 协议透传 +
// 多渠道失败轮换。请求形态：模型名带 "api:" 前缀（internal/server.resolveModel
// 剥离），bare = 出站模型名；**凡是 Model 字段等于 bare 的启用渠道都是候选**，
// 逐个尝试、失败短期冷却并切下一个（详见 chat.go）。
//
// 持久化沿用项目既有方式：config.json 的 api_channels 段（与 model_groups 同
// 模式——面板保存经 SaveConfig 深合并落盘、注册表 Replace 热生效，无需重启）。
package apichan

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Channel 一个第三方 OpenAI 兼容渠道。
type Channel struct {
	// ID 稳定标识（8 字节 hex；新增时生成，编辑按 ID 匹配保留原值——
	// 面板回显的 api_key 是脱敏形态，保存时空 Key 一律按「未修改」沿用旧值）。
	ID string `json:"id"`
	// Name 展示名（唯一，日志与轮换记录用它标识渠道）。
	Name string `json:"name"`
	// BaseURL OpenAI 兼容根地址（如 https://api.example.com/v1；尾部 / 归一化去除，
	// 出站拼 base+"/chat/completions"、测试拼 base+"/models"）。
	BaseURL string `json:"base_url"`
	// APIKey Bearer 密钥；允许为空（个别免费端点不鉴权）。
	APIKey string `json:"api_key,omitempty"`
	// Model 出站模型名（一个渠道一个模型；多个渠道填同一个 Model 即天然构成
	// 该模型的轮换候选池）。
	Model string `json:"model"`
	// Enabled 停用开关（true = 参与候选）。指针只为区分「缺省」与显式 false，
	// 缺省视为 true。
	Enabled *bool `json:"enabled,omitempty"`
}

// IsEnabled 渠道是否启用（nil = true）。
func (c Channel) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

// Normalize 就地修剪空白并归一化 URL 尾斜杠。
func (c *Channel) Normalize() {
	c.ID = strings.TrimSpace(c.ID)
	c.Name = strings.TrimSpace(c.Name)
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.APIKey = strings.TrimSpace(c.APIKey)
	c.Model = strings.TrimSpace(c.Model)
}

// NewID 生成渠道 ID（8 字节 hex）。
func NewID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ch-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// Validate 校验渠道清单（整体通过或整体拒绝，不落半份）。
func Validate(channels []Channel) error {
	ids := map[string]bool{}
	names := map[string]bool{}
	for i := range channels {
		c := &channels[i]
		c.Normalize()
		if c.Name == "" {
			return fmt.Errorf("第 %d 个渠道缺少名称", i+1)
		}
		if ids[c.ID] || names[c.Name] {
			return fmt.Errorf("渠道 %q：ID 或名称重复", c.Name)
		}
		if c.BaseURL == "" {
			return fmt.Errorf("渠道 %q：缺少 API URL", c.Name)
		}
		u, err := url.Parse(c.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("渠道 %q：API URL 非法（需 http(s):// 开头的完整地址）", c.Name)
		}
		if c.Model == "" {
			return fmt.Errorf("渠道 %q：缺少模型名称", c.Name)
		}
		if c.ID == "" {
			c.ID = NewID()
		}
		ids[c.ID] = true
		names[c.Name] = true
	}
	return nil
}

// MaskKey 密钥脱敏展示：保留前 4 + 后 4（长度足够时），中间以 **** 代替。
func MaskKey(k string) string {
	k = strings.TrimSpace(k)
	if k == "" {
		return ""
	}
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "****" + k[len(k)-4:]
}

// ---------------------------------------------------------------------------
// 失败冷却与轮换注册表
// ---------------------------------------------------------------------------

// 冷却参数：首败 30s，指数退避（×2 累乘），封顶 10 分钟；成功一次即清零。
const (
	cooldownBase = 30 * time.Second
	cooldownMax  = 10 * time.Minute
)

// cooldownState 单渠道失败熔断状态。
type cooldownState struct {
	until time.Time // 冷却解除时刻（零值 = 无冷却）
	fails int       // 连续失败次数（成功清零）
}

// Registry 渠道注册表 + 轮换/冷却状态。并发安全。
type Registry struct {
	mu       sync.Mutex
	channels []Channel
	cool     map[string]*cooldownState // key: channel ID
	rr       int                       // 轮转游标（同模型多候选时错开起点，避免都打第一个）
	client   *httpClient
}

// NewRegistry 装配期构建（config.api_channels.channels）。
func NewRegistry(channels []Channel) *Registry {
	r := &Registry{cool: map[string]*cooldownState{}, client: newHTTPClient()}
	r.Replace(channels)
	return r
}

// Replace 整体替换渠道清单（面板保存配置后热调）；冷却状态对仍存在的 ID 保留
// （改名/重排不重置冷却，避免瞬态抖动把它清掉）。
func (r *Registry) Replace(channels []Channel) {
	out := make([]Channel, len(channels))
	copy(out, channels)
	for i := range out {
		out[i].Normalize()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.channels = out
	for id := range r.cool {
		found := false
		for _, c := range out {
			if c.ID == id {
				found = true
				break
			}
		}
		if !found {
			delete(r.cool, id)
		}
	}
}

// List 当前渠道清单快照（含 Key 原文——仅服务端内部使用；面板出站前另行脱敏）。
func (r *Registry) List() []Channel {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Channel, len(r.channels))
	copy(out, r.channels)
	return out
}

// ByID 按 ID 取单个渠道（面板测试连接用；找不到返回 false）。
func (r *Registry) ByID(id string) (Channel, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.channels {
		if c.ID == id {
			return c, true
		}
	}
	return Channel{}, false
}

// Servable 是否至少有一个启用渠道（healthz / healthz realm_servable 用）。
func (r *Registry) Servable() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.channels {
		if c.IsEnabled() {
			return true
		}
	}
	return false
}

// Models 启用渠道的去重模型名清单（保持首次出现序）。
func (r *Registry) Models() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, c := range r.channels {
		if c.IsEnabled() && !seen[c.Model] {
			seen[c.Model] = true
			out = append(out, c.Model)
		}
	}
	return out
}

// ModelEntries /v1/models 条目：id 带 "api:" 前缀（resolveModel 对称剥出），
// owned_by=渠道名。多渠道同模型只出一条（轮换候选池对客户端透明）。
func (r *Registry) ModelEntries() []map[string]any {
	var out []map[string]any
	for _, m := range r.Models() {
		out = append(out, map[string]any{
			"id":       "api:" + m,
			"object":   "model",
			"created":  1753600000,
			"owned_by": "apichan",
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// 档位识别（模型组 default 自动选模型用）
// ---------------------------------------------------------------------------

// 档位序（能力/价格由小到大）。基座 = 模型名不含任何档位关键字。
const (
	TierLite  = 0
	TierFlash = 1
	TierBase  = 2
	TierPro   = 3
	TierMax   = 4
)

// tierWords 档位关键字表。只认这些完整词元（大小写不敏感），不认子串——
// "glm-5.3-flash" 的 flash 是档位词，"flashlight" 不是。
var tierWords = map[string]int{
	"lite": TierLite, "flash": TierFlash, "pro": TierPro, "max": TierMax,
}

// tierSep 模型名词元分隔符（不引入新命名规范：只按既有模型名的连字符/下划线/
// 点/斜杠/冒号/空白切词）。
func tierSep(r rune) bool {
	switch r {
	case '-', '_', '.', '/', ':', ' ', '@', '+':
		return true
	}
	return false
}

// TierOf 从渠道模型名推导档位（升序 lite→flash→基座→pro→max）：
//
//   - 先剥模型组条目的 "|档位" 思考强度后缀（那是 reasoning_effort，不是价格档位；
//     "glm-5.3|max" 属基座档 + effort max）；
//   - 再按分隔符切词，命中档位关键字（lite/flash/pro/max，大小写不敏感）；
//   - 多个关键字取**最大**档（如 "xxx-flash-max" → max），避免误把高档当低档；
//   - 未命中任何关键字（含 preview/mini 等未知命名）→ 基座档：不冒充高档（免得
//     抢占 pro/max 的先用权），也不算最低档（免得被当成 lite 优先顶上去）。
func TierOf(model string) int {
	if i := strings.LastIndexByte(model, '|'); i >= 0 {
		model = model[:i]
	}
	best := -1
	for _, tok := range strings.FieldsFunc(model, tierSep) {
		if t, ok := tierWords[strings.ToLower(tok)]; ok && t > best {
			best = t
		}
	}
	if best < 0 {
		return TierBase
	}
	return best
}

// TierName 档位展示名（日志/面板）。
func TierName(tier int) string {
	switch tier {
	case TierLite:
		return "lite"
	case TierFlash:
		return "flash"
	case TierPro:
		return "pro"
	case TierMax:
		return "max"
	}
	return "base"
}

// HasModel 报告该模型名是否至少有一个启用渠道（可能正在冷却——冷却候选仍可
// 兜底尝试，故这里只看配置存在性）。
func (r *Registry) HasModel(model string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.channels {
		if c.IsEnabled() && c.Model == model {
			return true
		}
	}
	return false
}

// candidates 轮换候选序：
//  1. 未冷却的启用渠道——从 rr 游标起轮转排布（同模型多渠道时分摊首击）；
//  2. 冷却中的启用渠道垫底（按冷却解除时刻升序）——全部新鲜候选失败后仍兜底
//     一试，避免「冷却窗口恰好覆盖短暂恢复期」把可用渠道永久雪藏。
func (r *Registry) candidates(model string) []Channel {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	var fresh, cooling []Channel
	for _, c := range r.channels {
		if !c.IsEnabled() || c.Model != model {
			continue
		}
		if st := r.cool[c.ID]; st != nil && now.Before(st.until) {
			cooling = append(cooling, c)
		} else {
			fresh = append(fresh, c)
		}
	}
	if n := len(fresh); n > 1 {
		off := r.rr % n
		r.rr++
		fresh = append(fresh[off:], fresh[:off]...)
	}
	sort.Slice(cooling, func(i, j int) bool {
		ti, tj := r.cool[cooling[i].ID], r.cool[cooling[j].ID]
		return ti.until.Before(tj.until)
	})
	return append(fresh, cooling...)
}

// markFail 记一次失败并按指数退避进入冷却；返回本次冷却时长。
func (r *Registry) markFail(id string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.cool[id]
	if st == nil {
		st = &cooldownState{}
		r.cool[id] = st
	}
	st.fails++
	d := cooldownBase << (st.fails - 1)
	if d > cooldownMax {
		d = cooldownMax
	}
	st.until = time.Now().Add(d)
	return d
}

// markSuccess 清除渠道冷却状态。
func (r *Registry) markSuccess(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.cool, id)
}
