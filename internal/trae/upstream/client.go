// client.go SOLO 上游客户端：llm_utils_chat / get_detail_param / ExchangeToken /
// checkin_credits / ide_user_ent_usage + 错误分类。
package upstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/promptcache"
	"github.com/linguo2625469/workbuddy2api-panel/internal/trae/auth"
)

// ErrKind 错误分类，pool 据此决定冷却时长（SPEC §4.3）。
type ErrKind int

const (
	ErrNone        ErrKind = iota // 成功
	ErrPlanLimit                  // 1005 + plan → 权益不足（硬冷却 12h）
	ErrSoftRate                   // 429 → 短冷却 60s
	ErrSessionDead                // 401 + Cloud-IDE-JWT 失效 → 禁用
	ErrNotFound                   // 404 → 短冷却 60s 不累计 errCount
	ErrServer                     // 5xx
	ErrClient                     // 其他 4xx
)

func (k ErrKind) String() string {
	switch k {
	case ErrPlanLimit:
		return "plan_limit"
	case ErrSoftRate:
		return "soft_rate"
	case ErrSessionDead:
		return "session_dead"
	case ErrNotFound:
		return "not_found"
	case ErrServer:
		return "server"
	case ErrClient:
		return "client"
	default:
		return "none"
	}
}

// Error 带分类的上游错误。
type Error struct {
	Kind   ErrKind
	Status int
	Msg    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("upstream %s (http %d): %s", e.Kind, e.Status, e.Msg)
}

var sessionDeadMarkers = []string{"login", "token 失效", "token invalid", "session", "unauthorized", "401"}

// Classify 按 HTTP 状态码 + body 判定错误类别（SPEC §4.3）。
func Classify(status int, body string) ErrKind {
	lower := strings.ToLower(body)
	// 1005 plan 权益不足
	if strings.Contains(body, `"code":1005`) || (strings.Contains(body, "1005") && strings.Contains(lower, "plan")) {
		return ErrPlanLimit
	}
	// session 失效
	if status == http.StatusUnauthorized {
		for _, m := range sessionDeadMarkers {
			if strings.Contains(lower, strings.ToLower(m)) {
				return ErrSessionDead
			}
		}
		return ErrSessionDead
	}
	if status == http.StatusTooManyRequests {
		return ErrSoftRate
	}
	if status == http.StatusNotFound {
		return ErrNotFound
	}
	if status >= 500 {
		return ErrServer
	}
	if status >= 400 {
		return ErrClient
	}
	return ErrNone
}

// Client SOLO 上游 HTTP 客户端。Host 字段可覆盖便于测试。
type Client struct {
	// HTTP 用于短 JSON 请求（ExchangeToken/模型/签到/积分），有总超时兜底。
	HTTP *http.Client
	// StreamHTTP 用于 SSE 流式对话：不设总超时，避免长流被截断；
	// 通过 Transport.ResponseHeaderTimeout 兜底「上游一直不返回首字节」的悬挂。
	// 与 HTTP 共享同一 Transport（连接池复用）。nil 时 ChatStream 回退 HTTP。
	StreamHTTP *http.Client

	AgentHost string // https://trae-api-cn.mchost.guru
	UgHost    string // https://api.trae.cn
	OAuthHost string // https://api.trae.com.cn
	ClientID  string // en1oxy7wnw8j9n

	// UserAgent SOLO 对话/模型请求出站 User-Agent 覆盖（config trae.user_agent）。
	// 空 = 内置默认 "hertz"（WorkBuddy 客户端调 trae 后端的特征 UA）。
	// 仅影响 SOLOHeaders 路径（llm_utils_chat / get_detail_param）；
	// ug/oauth 域（签到/积分/token 刷新）仍用内置 Trae/<IdeVersion>。
	UserAgent string
}

// New 生产默认值。配置连接池减少 TLS 握手。
func New() *Client {
	tr := &http.Transport{
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 120 * time.Second, // 首字节兜底（长推理预留），不限制整流时长
	}
	return &Client{
		HTTP:       &http.Client{Timeout: 120 * time.Second, Transport: tr},
		StreamHTTP: &http.Client{Transport: tr}, // 无总超时
		AgentHost:  AgentHost,
		UgHost:     UgHost,
		OAuthHost:  OAuthHost,
		ClientID:   ClientID,
	}
}

func (c *Client) agentBase() string { return c.AgentHost }
func (c *Client) ugBase() string    { return c.UgHost }
func (c *Client) oauthBase() string { return c.OAuthHost }

// doJSON 发请求并解 JSON；HTTP 非 2xx 时返回带 body 片段的 *Error。
func (c *Client) doJSON(req *http.Request) (json.RawMessage, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(raw))
		return nil, &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
	}
	return raw, nil
}

// RefreshToken 通过 ExchangeToken 强制刷新 access token（refreshToken 轮换）。
// 成功时更新 a 的字段；调用方负责 SaveAtomic。全程持 a 写锁。
func (c *Client) RefreshToken(a *auth.Auth) error {
	a.Lock()
	defer a.Unlock()
	return c.refreshLocked(a)
}

// RefreshTokenIfNeeded 仅当 token 在 skew 内即将过期（或已过期）时才刷新，
// 返回是否真正刷新。持锁内重查，避免并发请求对同一账号重复 ExchangeToken 轮换。
// 调用方仅在 returned 为 true 时需要 SaveAtomic。
func (c *Client) RefreshTokenIfNeeded(a *auth.Auth, skew time.Duration) (bool, error) {
	a.Lock()
	defer a.Unlock()
	if !a.NeedsRefreshLocked(skew) {
		return false, nil
	}
	if err := c.refreshLocked(a); err != nil {
		return false, err
	}
	return true, nil
}

// refreshLocked 是 RefreshToken 的持锁内部实现；调用方必须已持有 a 写锁。
// 交换失败不改写 a 字段（旧 refreshToken 仍可重试）；「僵尸签发」自愈见下。
func (c *Client) refreshLocked(a *auth.Auth) error {
	if strings.TrimSpace(a.RefreshToken) == "" {
		return fmt.Errorf("no refreshToken")
	}
	if err := c.exchangeLocked(a); err != nil {
		return err
	}
	// 上游怪癖（jinkun 实案 2026-10-26）：会话 14 天窗口死亡**之后**才来刷新时，
	// 第一次 ExchangeToken 会「成功」签出一个僵尸 token——exp 仍是旧会话死线
	//（签发即过期），但 refreshToken 已被轮换；紧接着用轮换后的 refreshToken
	// 再交换一次才重开新的 14 天窗口。检测到签发即过期就自动补一次交换；补交换
	// 失败则保留第一次的结果落盘（旧 refreshToken 已被上游消费，轮换后的才是
	// 唯一有效凭证），下次刷新路径会再走到这里继续自愈。
	if a.ExpiresAt > 0 && a.ExpiresAt <= time.Now().Unix() {
		log.Printf("[trae] refresh %s: 上游签发的 token 已过期（会话窗口死亡后的僵尸签发），用轮换后的 refreshToken 立即重交换", a.UID)
		if err := c.exchangeLocked(a); err != nil {
			return fmt.Errorf("zombie re-exchange: %w", err)
		}
	}
	return nil
}

// exchangeLocked 执行一次 ExchangeToken 并把结果写进 a（调用方必须已持有 a 写锁）。
func (c *Client) exchangeLocked(a *auth.Auth) error {
	host := a.ApiHost
	if host == "" {
		host = c.oauthBase()
	}
	body := map[string]any{
		"ClientID":     c.ClientID,
		"RefreshToken": a.RefreshToken, // 已持 a 写锁，直接读
		"ClientSecret": "-",
		"UserID":       "",
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, host+EpExchange, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	OAuthHeaders(req)
	data, err := c.doJSON(req)
	if err != nil {
		return err
	}
	var resp struct {
		Result struct {
			Token               string `json:"Token"`
			TokenExpireAt       int64  `json:"TokenExpireAt"`
			TokenExpireDuration int64  `json:"TokenExpireDuration"`
			RefreshToken        string `json:"RefreshToken"`
			RefreshExpireAt     int64  `json:"RefreshExpireAt"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("exchange parse: %w", err)
	}
	if resp.Result.Token == "" {
		return fmt.Errorf("refresh_failed: no token in response — re-login required")
	}
	a.AccessToken = resp.Result.Token
	if resp.Result.RefreshToken != "" {
		a.RefreshToken = resp.Result.RefreshToken
	}
	// 过期时间：优先 TokenExpireAt（上游返回毫秒，需归一化为 Unix 秒）
	if resp.Result.TokenExpireAt > 0 {
		a.ExpiresAt = normalizeExpiresAt(resp.Result.TokenExpireAt)
	} else if resp.Result.TokenExpireDuration > 0 {
		a.ExpiresAt = time.Now().Add(time.Duration(resp.Result.TokenExpireDuration) * time.Second).Unix()
	}
	return nil
}

// normalizeExpiresAt 把 ExchangeToken 的 TokenExpireAt 归一化为 Unix 秒。
// 上游返回毫秒（如 1786847930141），auth 文件用秒（1786847930）。
// 毫秒时间戳 ~1.7e12，秒时间戳 ~1.7e9，用 1e12 区分。
func normalizeExpiresAt(v int64) int64 {
	if v > 1e12 {
		return v / 1000
	}
	return v
}

// ChatStream 发 llm_utils_chat 请求并返回原始 SSE body 流（调用方负责 Close）。
// 非 2xx 时 rc 为 nil、body 为上游响应体（供调用方 Classify）、err 为 nil；
// 只有传输层失败才返回 err。
// conversationID 为编排层（chat.go）用 promptcache 统一解析链在原始 body/
// 请求头上解析出的会话标识，用作 prompt_cache_key 的会话哈希源（P0 费用
// 优化）。key 去账号化（promptcache 共享实现）：同会话跨账号轮询/跨池往返
// 时 key 恒定，池内前缀缓存不失配。
func (c *Client) ChatStream(a *auth.Auth, body []byte, conversationID string) (rc io.ReadCloser, status int, respBody []byte, err error) {
	prepared := PrepareBody(body)
	// 注入 prompt_cache_key（必须在 PrepareBody 之后：白名单此前会剔掉该
	// 字段；白名单现已放行）。注入在瘦身前：CompactBody 的 reassemble 保留
	// 其余顶层字段，key 在瘦身后存活；key 仅 ~80B 不影响瘦身预算。
	prepared = promptcache.InjectPromptCacheKey(prepared, conversationID)
	// 超长历史瘦身：3MB 级 agent 会话触发上游 3004（按体量限流，换号无效）。
	// 优先两段式 compaction（P1）：稳定裁剪点 + 摘要前置 → 出站前缀跨轮
	// 字节一致，上方注入的 prompt_cache_key 才能真正命中；无 conversationID /
	// 无法处理时回落旧 CompactBody 滑动裁剪。channel="solo"：summaryCache
	// 按通道分桶（两池 PrepareBody 改写语义不同，跨池指纹必失配）。
	compacted, dropped := promptcache.CompactBodyWithSummary(prepared, promptcache.CompactLimits{}, "solo", conversationID)
	if compacted == nil {
		compacted, dropped = promptcache.CompactBody(prepared, promptcache.CompactLimits{})
		if dropped > 0 {
			promptcache.LogCompactResult("solo", len(prepared), len(compacted), dropped)
		}
	}
	if compacted != nil {
		prepared = compacted
	}
	req, err := http.NewRequest(http.MethodPost, c.agentBase()+EpChat, bytes.NewReader(prepared))
	if err != nil {
		return nil, 0, nil, err
	}
	c.SOLOHeaders(req, a, true)
	// 用专用流客户端（无总超时），避免长 SSE 流被 HTTP.Timeout 截断。
	hc := c.HTTP
	if c.StreamHTTP != nil {
		hc = c.StreamHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		log.Printf("chat_stream uid=%s: transport error: %v", a.UID, err)
		return nil, 0, nil, err
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		kind := Classify(resp.StatusCode, string(raw))
		log.Printf("chat_stream uid=%s: upstream %d %s body=%s",
			a.UID, resp.StatusCode, kind, truncate(string(raw), 200))
		return nil, resp.StatusCode, raw, nil
	}
	return resp.Body, resp.StatusCode, nil, nil
}

// ModelInfo 动态模型信息。
type ModelInfo struct {
	ID            string
	Name          string
	ContextWindow int64   // = maxInputTokens
	MaxTokens     int64   // = maxOutputTokens
	Rate          float64 // consumption_rate.data.rate 计费倍率；0 = 未知/未启用
}

// FetchModels 拉 SOLO 模型表（get_detail_param，32 配置）。
func (c *Client) FetchModels(a *auth.Auth) ([]ModelInfo, error) {
	body := map[string]any{
		"function":            Function,
		"config_names":        nil,
		"need_prompt":         false,
		"current_config_info": nil,
		"poly_prompt":         true,
		"mode_type":           nil,
		"agent_type":          nil,
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, c.agentBase()+EpModels, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c.SOLOHeaders(req, a, false)
	data, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		ConfigInfoList []struct {
			ConfigName    string `json:"config_name"`
			DisplayConfig struct {
				DisplayName string `json:"display_name"`
			} `json:"display_config"`
			// display_contact_config 内嵌 JSON 字符串（与 display_config 是两个字段）：
			// {"consumption_rate":{"enable":true,"data":{"rate":0.06}}} —— TraeCN
			// 客户端「模型倍率」展示列的数据源（实测 glm-5.3-flash=0.06、glm-5.3=0.78）。
			DisplayContactConfig string `json:"display_contact_config"`
			ModelDetailList      []struct {
				ModelName string `json:"model_name"`
			} `json:"model_detail_list"`
		} `json:"config_info_list"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("models parse: %w", err)
	}
	out := make([]ModelInfo, 0, len(resp.ConfigInfoList))
	for _, cfg := range resp.ConfigInfoList {
		if cfg.ConfigName == "" {
			continue
		}
		out = append(out, ModelInfo{
			ID:   cfg.ConfigName,
			Name: cfg.DisplayConfig.DisplayName,
			Rate: parseConsumptionRate(cfg.DisplayContactConfig),
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("models api returned empty list")
	}
	return out, nil
}

// parseConsumptionRate 从 display_contact_config 内嵌 JSON 提取
// consumption_rate.data.rate（模型计费倍率）。字段缺失/不可解析/enable=false
// 一律返回 0（调用方按「未知倍率」处理：不预扣积分、组裁决排未知档）。
func parseConsumptionRate(displayContactConfig string) float64 {
	if displayContactConfig == "" {
		return 0
	}
	var cc struct {
		ConsumptionRate struct {
			Enable bool `json:"enable"`
			Data   struct {
				Rate float64 `json:"rate"`
			} `json:"data"`
		} `json:"consumption_rate"`
	}
	if err := json.Unmarshal([]byte(displayContactConfig), &cc); err != nil {
		return 0
	}
	if !cc.ConsumptionRate.Enable {
		return 0
	}
	return cc.ConsumptionRate.Data.Rate
}

// ErrCheckinRateLimited 上游签到设备级限流（业务码 9074）。
// 同一设备 ID 短时间内重复领取会延长限流窗口，调用方应轮换设备 ID
// 并延后到下次定时任务重试，不得立即重发。
var ErrCheckinRateLimited = errors.New("checkin rate limited (9074)")

// IsModelConfigMismatch 报告是否为"模型在当前 function 下不可用"
// （SOLO 业务码 4001 + model config is empty）。
// 这是模型问题而非账号问题，调用方不得冷却/计数该账号。
// Source: smart-open/TraeWorkAssistant models_sync.rs（solo_agent-only 模型实测）
// 与 muskke/trae-api-proxy 最小请求 4001 规则（双源佐证机制；
// 具体哪三个模型需 solo_agent 为单源断言，本服务不切换 function）。
func IsModelConfigMismatch(status int, body string) bool {
	if status != http.StatusBadRequest {
		return false
	}
	var v struct {
		Code    json.Number `json:"code"`
		Message string      `json:"message"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		return false
	}
	// code 必须精确等于 4001（json.Number 保留原文，40012 不会误判）。
	return v.Code.String() == "4001" &&
		strings.Contains(strings.ToLower(v.Message), "model config is empty")
}

// IsModelConfigMismatchCode 是 IsModelConfigMismatch 的流内版本
// （SSE event:error 已解析出 code/msg，无 HTTP 状态）。
func IsModelConfigMismatchCode(code int64, msg string) bool {
	return code == 4001 &&
		strings.Contains(strings.ToLower(msg), "model config is empty")
}

// CheckinStatus 查询签到状态。deviceID 为签到专用设备 ID
// （CheckinDevice 派生或操作员 pin）。
// 上游同样用 HTTP 200 + 业务码：9074 返回 ErrCheckinRateLimited
// （调用方应轮换设备 ID），其他非零码一律报错。
func (c *Client) CheckinStatus(a *auth.Auth, deviceID string) (checkedIn bool, credits int64, enable bool, err error) {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpCheckinStatus, bytes.NewReader([]byte("{}")))
	if err != nil {
		return false, 0, false, err
	}
	CheckinHeaders(req, a, deviceID)
	data, err := c.doJSON(req)
	if err != nil {
		return false, 0, false, err
	}
	var resp struct {
		Code      int64  `json:"code"`
		Message   string `json:"message"`
		CheckedIn bool   `json:"checked_in"`
		Credits   int64  `json:"credits"`
		Enable    bool   `json:"enable"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return false, 0, false, fmt.Errorf("checkin status parse: %w", err)
	}
	switch resp.Code {
	case 0:
		return resp.CheckedIn, resp.Credits, resp.Enable, nil
	case 9074:
		return false, 0, false, fmt.Errorf("checkin status %d: %s: %w", resp.Code, resp.Message, ErrCheckinRateLimited)
	default:
		return false, 0, false, fmt.Errorf("checkin status code %d: %s", resp.Code, resp.Message)
	}
}

// CheckinClaim 执行签到。上游用 HTTP 200 + 业务码返回结果，
// 因此必须检查 code：0 成功；9074 设备限流（ErrCheckinRateLimited）；
// 其他非零码一律报错（此前会把 9004 等失败误报为成功）。
func (c *Client) CheckinClaim(a *auth.Auth, deviceID string) error {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpCheckinClaim, bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	CheckinHeaders(req, a, deviceID)
	data, err := c.doJSON(req)
	if err != nil {
		return err
	}
	var resp struct {
		Code    int64  `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("checkin claim parse: %w", err)
	}
	switch resp.Code {
	case 0:
		return nil
	case 9074:
		return fmt.Errorf("checkin claim %d: %s: %w", resp.Code, resp.Message, ErrCheckinRateLimited)
	default:
		return fmt.Errorf("checkin claim code %d: %s", resp.Code, resp.Message)
	}
}

// EntPack 单个权益包明细（ide_user_ent_usage 的 user_entitlement_pack_list 项）。
// 桌面客户端「每天过期多少积分」即这些包按 expire_time 聚合的视图。
type EntPack struct {
	ID       string  // entitlement_id（如 checkin_20260920_<uid> / monthly_bonus_202610_<uid>）
	Limit    int64   // entitlement_base_info.quota.credits_limit
	Used     float64 // usage.credits_amount（对象缺失/为空 = 0）
	ExpireAt int64   // expire_time（Unix 秒）——该包剩余积分的作废时刻；0 = 无限期
}

// EntPacks 拉取账号权益包明细（含各包积分到期时刻）。
// 仅保留 credits_limit>0 且 remain>0 的包：到期排序只关心还能烧掉的积分，
// 已耗尽/无限期的包不参与。不做 status 过滤——实测生效包 status=1，但旧
// 测试桩与未知状态值（0）按原 EntUsage 语义一并计入。
func (c *Client) EntPacks(a *auth.Auth) ([]EntPack, error) {
	req, err := http.NewRequest(http.MethodPost, c.ugBase()+EpEntUsage, bytes.NewReader([]byte("{}")))
	if err != nil {
		return nil, err
	}
	UgHeaders(req, a)
	data, err := c.doJSON(req)
	if err != nil {
		return nil, err
	}
	var resp struct {
		UserEntitlementPackList []struct {
			EntitlementID string `json:"entitlement_id"`
			EntitlementBaseInfo struct {
				Quota struct {
					CreditsLimit int64 `json:"credits_limit"`
				} `json:"quota"`
			} `json:"entitlement_base_info"`
			ExpireTime int64           `json:"expire_time"`
			Usage      json.RawMessage `json:"usage"` // 空对象/null/含 credits_amount
		} `json:"user_entitlement_pack_list"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("ent usage parse: %w", err)
	}
	out := make([]EntPack, 0, len(resp.UserEntitlementPackList))
	for _, p := range resp.UserEntitlementPackList {
		l := p.EntitlementBaseInfo.Quota.CreditsLimit
		if l <= 0 {
			continue
		}
		// usage 为空对象（免费包等）或 null 时 credits_amount 缺省 0。
		var u struct {
			CreditsAmount float64 `json:"credits_amount"`
		}
		if len(p.Usage) > 0 {
			_ = json.Unmarshal(p.Usage, &u)
		}
		if int64(u.CreditsAmount) >= l {
			continue // 已耗尽
		}
		out = append(out, EntPack{
			ID:       p.EntitlementID,
			Limit:    l,
			Used:     u.CreditsAmount,
			ExpireAt: p.ExpireTime,
		})
	}
	return out, nil
}

// UserEntUsage 聚合积分（ide_user_ent_usage 的 credits_limit 求和）。
func (c *Client) UserEntUsage(a *auth.Auth) (remain int64, err error) {
	remain, _, _, _, err = c.EntUsage(a)
	return remain, err
}

// EntUsage 查询账号额度明细（积分总量/已用/剩余/权益包数）。
// remain = limit - used，usage.credits_amount 是已用积分（实测）。
func (c *Client) EntUsage(a *auth.Auth) (remain, limit, used int64, packs int, err error) {
	ps, err := c.EntPacks(a)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	for _, p := range ps {
		u := int64(p.Used)
		limit += p.Limit
		used += u
		remain += p.Limit - u
		packs++
	}
	return remain, limit, used, packs, nil
}

// GetUserInfo 查询账号信息（登录用）。
func (c *Client) GetUserInfo(a *auth.Auth) (uid, nickname, enterpriseID string, err error) {
	host := a.ApiHost
	if host == "" {
		host = c.oauthBase()
	}
	body := map[string]any{"ReqSource": "IDE", "IDEVersion": IdeVersion}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, host+EpUserInfo, bytes.NewReader(raw))
	if err != nil {
		return "", "", "", err
	}
	OAuthHeaders(req)
	req.Header.Set("X-Cloudide-Token", a.JWT()) // 读锁快照
	data, err := c.doJSON(req)
	if err != nil {
		return "", "", "", err
	}
	var resp struct {
		Result struct {
			UserID       string `json:"UserID"`
			ScreenName   string `json:"ScreenName"`
			EnterpriseID string `json:"EnterpriseID"`
		} `json:"Result"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", "", "", fmt.Errorf("userinfo parse: %w", err)
	}
	return resp.Result.UserID, resp.Result.ScreenName, resp.Result.EnterpriseID, nil
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}
