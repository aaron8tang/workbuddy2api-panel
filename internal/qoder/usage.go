// usage.go Qoder 国际版余额/额度查询。
//
// 端点依据（本机 Qoder 客户端 0.5.3 的 agent worker，
// resources/app.asar.unpacked/node_modules/@qoder-ai/qoder-agent-sdk/dist/_worker/
// qoder-worker-runtime.obf.mjs）：
//   - 新版展示口径：GET {openapi}/sash/api/v2/me/usage，Bearer accessToken +
//     Accept: application/json（worker 的 getUsagePresentation，401 才刷新 token）
//   - 旧版兼容：GET {openapi}/api/v2/quota/usage（同鉴权）
//   - 响应 qoderUsage.userQuota / addOnQuota / orgResourcePackage 各有
//     total/used/remaining/percentage/unit；qoderUsage.totalUsagePercentage /
//     isQuotaExceeded / expiresAt / userType。
//
// 真实样本（2026-11-04 实测，personal_standard）：
//
//	{"qoderUsage":{"userType":"personal_standard","userQuota":{"total":0,"used":0,
//	 "remaining":0},"addOnQuota":{"total":1000,"used":414,"remaining":586,
//	 "unit":"credits"},"isQuotaExceeded":false,"expiresAt":253402214400000}}
package qoder

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/cosy"
)

// balanceExpirySentinel 9999-12-30（上游表示「永不」的时间戳，展示为无到期）。
const balanceExpirySentinel int64 = 253402214400000

// QuotaBucket 单桶额度（套餐额度 / 加油包 / 组织共享）。
type QuotaBucket struct {
	Name   string  `json:"name"`
	Remain float64 `json:"remain"`
	Total  float64 `json:"total,omitempty"`
	Used   float64 `json:"used,omitempty"`
	Unit   string  `json:"unit,omitempty"`
}

// Balance 账号额度快照（面板「余额」按钮与状态列的数据源）。
type Balance struct {
	Known      bool          `json:"known"`
	Credit     float64       `json:"credit"`
	Total      float64       `json:"total"`
	Used       float64       `json:"used"`
	Percentage float64       `json:"percentage"` // 0..100
	Unit       string        `json:"unit"`
	Exceeded   bool          `json:"exceeded"`
	Plan       string        `json:"plan,omitempty"`
	ExpiresAt  int64         `json:"expires_at,omitempty"` // Unix 秒，0 = 无到期
	UpgradeURL string        `json:"upgrade_url,omitempty"`
	Buckets    []QuotaBucket `json:"buckets,omitempty"`
	At         time.Time     `json:"at"`
}

// quotaJSON 兼容缺省字段（nil = 上游没下发该桶）。
type quotaJSON struct {
	Total      *float64 `json:"total"`
	Used       *float64 `json:"used"`
	Remaining  *float64 `json:"remaining"`
	Percentage *float64 `json:"percentage"`
	Unit       string   `json:"unit"`
	ExpiresAt  *int64   `json:"expiresAt"`
}

type usageJSON struct {
	UserType             string     `json:"userType"`
	TotalUsagePercentage *float64   `json:"totalUsagePercentage"`
	IsQuotaExceeded      bool       `json:"isQuotaExceeded"`
	ExpiresAt            *int64     `json:"expiresAt"`
	UpgradeURL           string     `json:"upgradeUrl"`
	UserQuota            *quotaJSON `json:"userQuota"`
	AddOnQuota           *quotaJSON `json:"addOnQuota"`
	OrgResourcePackage   *quotaJSON `json:"orgResourcePackage"`
	SharedQuota          *quotaJSON `json:"sharedQuota"`
}

// FetchBalance 查询账号余额。dt 过期时返回 cosy.ErrTokenExpired 供调用方刷新。
func (c *Client) FetchBalance(cr *Cred) (*Balance, error) {
	if strings.TrimSpace(cr.DT) == "" {
		return nil, &cosy.Error{Kind: cosy.ErrTokenExpired, Msg: "no access token"}
	}
	paths := []string{"/sash/api/v2/me/usage", "/api/v2/quota/usage"}
	var lastErr error
	for _, p := range paths {
		raw, code, err := c.getJSON(c.OpenAPI+p, cr.DT, c.UserAgent)
		if err != nil {
			return nil, err
		}
		if code == http.StatusNotFound {
			lastErr = fmt.Errorf("balance http 404: %s", truncateForLog(raw))
			continue
		}
		if code >= 400 {
			return nil, classifyQoder(code, raw)
		}
		bal, err := parseBalance(raw)
		if err != nil {
			lastErr = err
			continue
		}
		bal.At = time.Now()
		return bal, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("balance endpoint unavailable")
	}
	return nil, lastErr
}

// getJSON 控制面 GET（短超时，复用控制面 client）。
func (c *Client) getJSON(url, dt, ua string) ([]byte, int, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if dt != "" {
		req.Header.Set("Authorization", "Bearer "+dt)
	}
	req.Header.Set("User-Agent", firstNonEmpty(ua, "Qoder"))
	resp, err := controlClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return raw, resp.StatusCode, nil
}

// parseBalance 解析两种响应包（qoderUsage 包裹 / data 包裹 / 根字段旧版）。
func parseBalance(raw []byte) (*Balance, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("balance parse: %w", err)
	}
	body := root
	// 新版：{"displayMode":"qoder","qoderUsage":{...}}
	for _, key := range []string{"qoderUsage", "data"} {
		if node, ok := root[key]; ok {
			var inner map[string]json.RawMessage
			if json.Unmarshal(node, &inner) == nil && hasQuotaField(inner) {
				body = inner
				break
			}
		}
	}
	var u usageJSON
	if err := json.Unmarshal(mustJSON(body), &u); err != nil {
		return nil, fmt.Errorf("balance body parse: %w", err)
	}

	bal := &Balance{Unit: "credits", Plan: u.UserType, Exceeded: u.IsQuotaExceeded, UpgradeURL: u.UpgradeURL}
	if u.ExpiresAt != nil && *u.ExpiresAt > 0 && *u.ExpiresAt < balanceExpirySentinel {
		bal.ExpiresAt = *u.ExpiresAt / 1000
	}
	add := func(name string, q *quotaJSON) {
		if q == nil {
			return
		}
		b := QuotaBucket{Name: name}
		if q.Remaining != nil {
			bal.Known = true
			b.Remain = *q.Remaining
			bal.Credit += *q.Remaining
		}
		if q.Total != nil {
			b.Total = *q.Total
			bal.Total += *q.Total
		}
		if q.Used != nil {
			b.Used = *q.Used
			bal.Used += *q.Used
		}
		if q.Unit != "" {
			b.Unit = q.Unit
			bal.Unit = q.Unit
		}
		bal.Buckets = append(bal.Buckets, b)
	}
	add("套餐额度", u.UserQuota)
	add("加油包", u.AddOnQuota)
	add("组织共享", u.OrganizationQuota())
	add("共享额度", u.SharedQuota)

	if !bal.Known {
		return bal, nil
	}
	if bal.Total <= 0 {
		bal.Total = bal.Credit + bal.Used
	}
	if u.TotalUsagePercentage != nil {
		bal.Percentage = normalizePercent(*u.TotalUsagePercentage)
	} else if bal.Total > 0 {
		bal.Percentage = normalizePercent(bal.Used / bal.Total)
	}
	return bal, nil
}

// OrganizationQuota 兼容命名（usageJSON 里叫 orgResourcePackage）。
func (u usageJSON) OrganizationQuota() *quotaJSON { return u.OrgResourcePackage }

// normalizePercent 上游 ratio（0.41）与百分数（41）都可能出现，统一成 0..100。
func normalizePercent(v float64) float64 {
	if v <= 1 {
		v *= 100
	}
	return v
}

// hasQuotaField 内层是否真的是额度对象（避免把别的 data 字段当额度）。
func hasQuotaField(m map[string]json.RawMessage) bool {
	for _, k := range []string{"userQuota", "addOnQuota", "orgResourcePackage", "sharedQuota", "user_quota", "add_on_quota"} {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

func mustJSON(m map[string]json.RawMessage) []byte {
	raw, _ := json.Marshal(m)
	return raw
}

// SummaryLine 面板/日志一行摘要。
func (b *Balance) SummaryLine() string {
	if b == nil || !b.Known {
		return "额度未知"
	}
	return fmt.Sprintf("剩余 %g %s", b.Credit, firstNonEmpty(b.Unit, "credits"))
}
