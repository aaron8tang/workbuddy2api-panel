// apichan.go 面板「API 渠道」管理端点：清单（脱敏）/ 保存（经 SaveConfig
// 落盘 + main 闭包热替换）/ 测试连接（真实轻量请求）。
//
// 密钥安全口径：GET 返回 MaskKey 脱敏形态 + has_key 布尔；POST 保存时
// api_key 为空串 = 该渠道「未修改密钥」沿用旧值（按 ID 匹配），仅新增渠道
// 必须携带明文 Key。前端编辑表单据此把 Key 输入框留空表达"不改"。
package panel

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/apichan"
	"github.com/linguo2625469/workbuddy2api-panel/internal/modelgroup"
)

// apiChannelView 渠道的脱敏出站形态。
type apiChannelView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	BaseURL   string `json:"base_url"`
	Model     string `json:"model"`
	Enabled   bool   `json:"enabled"`
	HasKey    bool   `json:"has_key"`
	KeyMasked string `json:"api_key_masked,omitempty"`
	// Groups 引用了本渠道模型（组条目 "api:<model>"）的模型组名清单；未被
	// 任何组引用时省略。删除/停用渠道前据此可见组内引用是否悬空。
	Groups []string `json:"groups,omitempty"`
}

// apiGroupRefs 反向引用：哪些模型组的 api: 条目指向该模型名。
func apiGroupRefs(reg *modelgroup.Registry, model string) []string {
	if reg == nil {
		return nil
	}
	var out []string
	for _, g := range reg.List() {
		for _, m := range g.Models {
			mm, _ := modelgroup.SplitEffort(m)
			if strings.HasPrefix(mm, "api:") && mm[len("api:"):] == model {
				out = append(out, g.Name)
				break
			}
		}
	}
	return out
}

// apiChannelsGet GET /panel/api/apichannels：当前渠道清单（Key 脱敏）。
func (p *Panel) apiChannelsGet(w http.ResponseWriter, _ *http.Request) {
	if p.cfg.APIChan == nil {
		writeErr(w, http.StatusNotImplemented, "api channel registry not configured")
		return
	}
	list := p.cfg.APIChan.List()
	views := make([]apiChannelView, 0, len(list))
	for _, c := range list {
		views = append(views, apiChannelView{
			ID: c.ID, Name: c.Name, BaseURL: c.BaseURL, Model: c.Model,
			Enabled: c.IsEnabled(), HasKey: c.APIKey != "", KeyMasked: apichan.MaskKey(c.APIKey),
			Groups: apiGroupRefs(p.cfg.ModelGroups, c.Model),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "channels": views})
}

// apiChannelsSave POST /panel/api/apichannels：整体替换渠道清单。
// 请求体 {"channels":[{id,name,base_url,api_key,model,enabled}]}；
// api_key 空串 = 沿用同 ID 渠道的旧密钥；缺 id = 新增（服务端生成）。
func (p *Panel) apiChannelsSave(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIChan == nil {
		writeErr(w, http.StatusNotImplemented, "api channel registry not configured")
		return
	}
	if p.cfg.SaveConfig == nil {
		writeErr(w, http.StatusNotImplemented, "config saving not available")
		return
	}
	var in struct {
		Channels []apichan.Channel `json:"channels"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "parse body: "+err.Error())
		return
	}
	// 空密钥沿用旧值（按 ID 匹配；仅对已存在的渠道生效，新增渠道空 Key 合法——
	// 个别免费端点不鉴权，此处不强制）。
	old := map[string]apichan.Channel{}
	for _, c := range p.cfg.APIChan.List() {
		old[c.ID] = c
	}
	for i := range in.Channels {
		c := &in.Channels[i]
		if c.APIKey == "" {
			if prev, ok := old[c.ID]; ok {
				c.APIKey = prev.APIKey
			}
		}
		if c.ID == "" {
			c.ID = apichan.NewID()
		}
	}
	if err := apichan.Validate(in.Channels); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	raw, err := json.Marshal(map[string]any{"api_channels": map[string]any{"channels": in.Channels}})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "marshal config: "+err.Error())
		return
	}
	// SaveConfig：深合并落盘 + ParseConfig 校验 + main 闭包里 apiReg.Replace 热替换。
	// 校验失败时不写盘（原清单保持不变）。
	if _, err := p.cfg.SaveConfig(raw); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(in.Channels)})
}

// apiChannelsTest POST /panel/api/apichannels/test：真实发起一次轻量探测。
// 请求体二选一：{"id":"..."} 测已保存渠道；{"name","base_url","api_key","model"}
// 测未保存的草稿（保存前先试连通性；api_key 空串且给 id 时沿用旧密钥）。
func (p *Panel) apiChannelsTest(w http.ResponseWriter, r *http.Request) {
	if p.cfg.APIChan == nil {
		writeErr(w, http.StatusNotImplemented, "api channel registry not configured")
		return
	}
	var in apichan.Channel
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil && err.Error() != "EOF" {
		writeErr(w, http.StatusBadRequest, "parse body: "+err.Error())
		return
	}
	in.Normalize()
	// 按 ID 测试已保存渠道：未提供的字段（含纯 {"id":...} 调用）从已保存值回填；
	// 草稿模式 Key 留空且带 ID = 沿用已保存密钥（前端编辑框留空=不改）。
	if in.ID != "" {
		if prev, ok := p.cfg.APIChan.ByID(in.ID); ok {
			if in.BaseURL == "" {
				in.BaseURL = prev.BaseURL
			}
			if in.APIKey == "" {
				in.APIKey = prev.APIKey
			}
			if in.Model == "" {
				in.Model = prev.Model
			}
			if in.Name == "" {
				in.Name = prev.Name
			}
		}
	}
	if in.BaseURL == "" {
		writeErr(w, http.StatusBadRequest, "base_url is required")
		return
	}
	res := apichan.TestConnection(in, 20*time.Second)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}
