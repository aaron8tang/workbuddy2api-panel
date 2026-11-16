// chat.go API 渠道的对话转发 + 失败轮换内核。
//
// 请求路径：server.chatCompletions 对 realm=="api" 的请求整体移交本文件
// （语义同 COSY 系渠道——子网关自含选路/换渠道/冷却；不自打表格行，外层
// chatStat 行就是请求级运行日志，状态码经 responseObserver 回填）。
//
// 轮换规则（对齐需求第 3 条）：
//   - 候选 = Model 字段等于请求模型名的启用渠道（未冷却者优先，冷却者垫底兜底）；
//   - 失败判定：网络错误 / 超时 / HTTP ≥ 400 / 非 JSON 响应 / 缺 choices 字段；
//     失败即指数退避冷却（30s×2ⁿ，封顶 10 分钟）并切下一个候选；
//   - 每次切换打一条日志标明「哪条渠道失败、切到了哪条」；
//   - 4xx 客户端错误同样换渠道重试（免费中转的 400 常是网关侧问题而非请求错，
//     换一家常能救活；若各渠道一致拒绝，最终错误原样透传给客户端）。
package apichan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
)

// maxBodyBytes 请求体上限（对齐 qwenwork 渠道口径）。
const maxBodyBytes = 8 << 20

// maxRespBytes 非流式响应读入上限。
const maxRespBytes = 16 << 20

// newHTTPClient 无整体超时的出站客户端（流式响应可长连）；
// 拨号/TLS/响应头各有独立超时——挂死渠道在 headerTimeout 内即被判失败换下一个。
func newHTTPClient() *httpClient {
	return &httpClient{c: &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   8,
		},
	}}
}

type httpClient struct{ c *http.Client }

// writeOpenAIError OpenAI 形态错误响应（与 server 包同构，本包内自足）。
func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": code, "code": code},
	})
}

// ChatCompletions 处理一次 API 渠道对话（已由主路由剥 "api:" 前缀）。
// 严格单模型：候选只取 Model 字段等于 bareModel 的启用渠道，绝不升档/降级
//（客户端显式点名的模型必须按名命中）。
// onAccount：选中渠道经它回写请求统计（uid=渠道 ID、nick=渠道名）；
// onOutcome：全部候选失败时回传最终 outcome（面板「状态」列展示）。
func (r *Registry) ChatCompletions(w http.ResponseWriter, req *http.Request, bareModel string,
	onAccount func(uid, nick string), onOutcome reqlog.OutcomeReporter) {

	r.chat(w, req, []string{bareModel}, onAccount, onOutcome)
}

// ChatCompletionsAuto 模型组 default 专用：models 是**按档位升序**的 API 模型链
//（server 侧由组内 api 条目按 lite→flash→基座→pro→max 生成）。
//
// 升档规则：当前模型的全部候选（含冷却垫底兜底）都失败后才切下一个模型；
// 每档内部仍是同模型多渠道轮换 + 指数退避冷却（语义与 ChatCompletions 完全一致）。
// 流式响应已开始（200 已发出）后不升档——客户端已收到响应头，换模型重写会撕裂
// 同一条响应。链全部失败时原样报错，不静默转去非 api 渠道（api 不参与跨渠道
// failover 的边界不变）。
func (r *Registry) ChatCompletionsAuto(w http.ResponseWriter, req *http.Request, models []string,
	onAccount func(uid, nick string), onOutcome reqlog.OutcomeReporter) {

	r.chat(w, req, models, onAccount, onOutcome)
}

// chat 单/多模型轮换内核。models 长度 1 = 严格单模型（不升档）；长度 > 1 =
// 档位升档链（当前档全部候选失败后切下一档）。
func (r *Registry) chat(w http.ResponseWriter, req *http.Request, models []string,
	onAccount func(uid, nick string), onOutcome reqlog.OutcomeReporter) {

	body, err := io.ReadAll(io.LimitReader(req.Body, maxBodyBytes+1))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	if len(body) > maxBodyBytes {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 8MB limit")
		return
	}
	var peek struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &peek)

	// 模型链归一化：剥模型组条目的 "|effort" 后缀（本渠道无思考强度概念，后缀
	// 不透传）、去空白、去重、丢空项。链为空时回退请求体 model（防御性）。
	chain := make([]string, 0, len(models))
	seen := map[string]bool{}
	for _, m := range models {
		m = strings.TrimSpace(m)
		if i := strings.LastIndex(m, "|"); i >= 0 {
			m = strings.TrimSpace(m[:i])
		}
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		chain = append(chain, m)
	}
	if len(chain) == 0 {
		m := strings.TrimSpace(peek.Model)
		if i := strings.LastIndex(m, "|"); i >= 0 {
			m = strings.TrimSpace(m[:i])
		}
		if m == "" {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
			return
		}
		chain = []string{m}
	}
	auto := len(chain) > 1

	var lastCh Channel
	var lastErr error
	var lastStatus int
	triedChannels := 0
	committed := false // 响应已开始写（流式 200），此后不得换模型重写
	for mi, model := range chain {
		cands := r.candidates(model)
		if len(cands) == 0 {
			if !auto {
				writeOpenAIError(w, http.StatusNotFound, "unknown_model",
					fmt.Sprintf("no API channel serves model %q (configure it in panel: API 渠道)", model))
				return
			}
			continue // 配置在请求间隙被改：该档已无启用渠道，直接看下一档
		}
		triedChannels += len(cands)
		for i, ch := range cands {
			if onAccount != nil {
				onAccount(ch.ID, ch.Name)
			}
			status, rerr := r.forward(w, ch, model, body, peek.Stream)
			if rerr == nil {
				r.markSuccess(ch.ID)
				return
			}
			lastCh, lastErr, lastStatus = ch, rerr, status
			cool := r.markFail(ch.ID)
			if i+1 < len(cands) {
				next := cands[i+1]
				log.Printf("[apichan] 渠道 %q 失败（%s），切换到 %q（冷却 %s）",
					ch.Name, rerr.Error(), next.Name, cool)
			} else {
				log.Printf("[apichan] 渠道 %q 失败（%s）：模型 %q 的全部 %d 个候选渠道均不可用",
					ch.Name, rerr.Error(), model, len(cands))
			}
		}
		if peek.Stream && lastStatus == http.StatusOK {
			committed = true
		}
		if committed || mi+1 >= len(chain) {
			break
		}
		next := chain[mi+1]
		log.Printf("[apichan] 模型 %q（档位 %s）全部候选失败，升档到 %q（档位 %s）",
			model, TierName(TierOf(model)), next, TierName(TierOf(next)))
	}
	if triedChannels == 0 {
		writeOpenAIError(w, http.StatusNotFound, "unknown_model",
			fmt.Sprintf("no API channel serves any of models [%s] (configure it in panel: API 渠道)",
				strings.Join(chain, ", ")))
		return
	}
	if onOutcome != nil && lastCh.ID != "" {
		outcome := reqlog.OutcomeHTTPError
		if peek.Stream && lastStatus == http.StatusOK {
			// 流内失败不重试（响应已开始），归类为流式错误。
			outcome = reqlog.OutcomeStreamError
		}
		onOutcome(lastCh.ID, lastCh.Name, outcome, statusOr(lastStatus, http.StatusBadGateway))
	}
	if auto {
		writeOpenAIError(w, statusOr(lastStatus, http.StatusBadGateway), "upstream_error",
			fmt.Sprintf("API 渠道模型链 [%s] 全部失败：%s（已尝试 %d 个模型 / %d 个渠道）",
				strings.Join(chain, " → "), lastErr.Error(), len(chain), triedChannels))
		return
	}
	writeOpenAIError(w, statusOr(lastStatus, http.StatusBadGateway), "upstream_error",
		fmt.Sprintf("API 渠道 %q 失败：%s（已尝试 %d 个候选渠道）", lastCh.Name, lastErr.Error(), triedChannels))
}

// statusOr 上游状态码缺失时用兜底码。
func statusOr(status, fallback int) int {
	if status > 0 {
		return status
	}
	return fallback
}

// forward 单渠道一次转发。失败返回 (上游状态码或 0, 错误)；成功时响应已完整
// 写回 w（流式边收边写）。流式响应 200 后才转发 body——响应头阶段即可判失败
// 换渠道；一旦开始转发流内错误不再重试（客户端已收到 200，与 trae/COSY 渠道
// 同一口径）。
func (r *Registry) forward(w http.ResponseWriter, ch Channel, model string, body []byte, stream bool) (int, error) {
	// 出站 body：model 改写为本渠道配置的模型名（bare 即它，防御性再写一次，
	// 客户端漏写 model 字段时由这里补齐）。
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0, fmt.Errorf("请求体不是合法 JSON: %w", err)
	}
	payload["model"], _ = json.Marshal(model)
	out, err := json.Marshal(payload)
	if err != nil {
		return 0, fmt.Errorf("重编码请求体: %w", err)
	}

	endpoint := ch.BaseURL + "/chat/completions"
	hreq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(out))
	if err != nil {
		return 0, err
	}
	hreq.ContentLength = int64(len(out))
	hreq.Header.Set("Content-Type", "application/json")
	if stream {
		hreq.Header.Set("Accept", "text/event-stream")
	} else {
		hreq.Header.Set("Accept", "application/json")
	}
	if key := strings.TrimSpace(ch.APIKey); key != "" {
		hreq.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := r.client.c.Do(hreq)
	if err != nil {
		return 0, fmt.Errorf("请求失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		detail := strings.TrimSpace(string(raw))
		if detail == "" {
			detail = resp.Status
		}
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(detail, 300))
	}

	// 非流式：整读校验（JSON + choices 字段），格式异常按失败换渠道。
	if !stream {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
		if err != nil {
			return resp.StatusCode, fmt.Errorf("读响应体: %w", err)
		}
		if len(raw) > maxRespBytes {
			return resp.StatusCode, fmt.Errorf("响应体超过 %dMB 上限", maxRespBytes>>20)
		}
		var check struct {
			Choices []json.RawMessage `json:"choices"`
			Error   *json.RawMessage  `json:"error"`
		}
		if jerr := json.Unmarshal(raw, &check); jerr != nil {
			return resp.StatusCode, fmt.Errorf("响应不是合法 JSON: %s", truncate(strings.TrimSpace(string(raw)), 200))
		}
		if check.Error != nil {
			return resp.StatusCode, fmt.Errorf("上游业务错误: %s", truncate(strings.TrimSpace(string(*check.Error)), 300))
		}
		if len(check.Choices) == 0 {
			return resp.StatusCode, fmt.Errorf("响应缺少 choices 字段: %s", truncate(strings.TrimSpace(string(raw)), 200))
		}
		ct := resp.Header.Get("Content-Type")
		if ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return resp.StatusCode, nil
	}

	// 流式：响应头判活后边收边写（body 阶段的网络中断无法换渠道重试）。
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "text/event-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return resp.StatusCode, nil // 客户端断开，不再报错重试
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return resp.StatusCode, nil
			}
			return resp.StatusCode, fmt.Errorf("流式读取中断: %w", rerr)
		}
	}
}

// truncate 超长文本截断（日志与错误消息用）。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
