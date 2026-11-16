// image.go 图像生成端点：POST /v1/images/generations 与 POST /v1/images/edits
// （OpenAI 兼容形态），转发到 WorkBuddy 上游 /v2/images/*。
//
// 与 chat 的差异只在「协议形态」：图像是同步 JSON 一次返回，没有 SSE、没有
// usage token（计费口径是上游返回的 usage.credit 直接扣积分）。选号/轮转/冷却
// 策略与 chat 完全复用（pickForGroup + applyErrorPolicy），因此 429 软冷却、
// 402 硬冷却、11102 模型级避让等行为两处一致。
package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/modelgroup"
	"github.com/linguo2625469/workbuddy2api-panel/internal/reqlog"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
	"github.com/linguo2625469/workbuddy2api-panel/internal/usage"
)

// errNoImageAccount 图像请求选不到账号（区别于上游错误）。
var errNoImageAccount = errors.New("no healthy account for image generation")

// imageSuffixes 图像端点后缀（generations / edits）。
var imageSuffixes = []string{"/images/generations", "/images/edits"}

// isImagesPath 判断路径是否为图像端点（主路由 /v1/... + 模型组两形态），供
// ServeHTTP 的请求追踪包裹识别（与 chat 同享 X-Request-Id 与请求记录）。
func isImagesPath(p string) bool {
	for _, suf := range imageSuffixes {
		if !strings.HasSuffix(p, suf) {
			continue
		}
		rest := strings.TrimSuffix(p, suf) // 主形态 "/v1"，别名 "/v1/{group}"，组形态 "/{group}/v1"
		return rest == "/v1" || strings.HasPrefix(rest, "/v1/") || strings.HasSuffix(rest, "/v1")
	}
	return false
}

// imagesMain 主路由入口（/v1/images/generations 与 /v1/images/edits，无模型组上下文）。
func (h *Handler) imagesMain(w http.ResponseWriter, r *http.Request) {
	h.images(w, r, "", strings.Contains(r.URL.Path, "/images/edits"))
}

// imagesGroup 模型组路由入口（/{group}/v1/images/* 与 /v1/{group}/images/*）。
func (h *Handler) imagesGroup(w http.ResponseWriter, r *http.Request) {
	h.images(w, r, r.PathValue("group"), strings.Contains(r.URL.Path, "/images/edits"))
}

// images 图像请求主流程。
//
// 路由与模型裁决顺序（与 chat 一致）：组名 → 组内模型白名单 → realm 前缀剥离。
// 图像模型只有 cn/global 主链路支持（其它渠道没有该端点），非 cn/global 的 realm
// 直接 404 并说明原因，不做跨渠道失败转移（转移目标同样没有图像端点）。
func (h *Handler) images(w http.ResponseWriter, r *http.Request, groupName string, isEdit bool) {
	var grp *modelgroup.Group
	if groupName != "" {
		g, ok := h.groupLookup(groupName)
		if !ok {
			writeOpenAIError(w, http.StatusNotFound, "unknown_model_group",
				"unknown model group: "+groupName+" (configure it in panel: 模型与档位 → 模型组)")
			return
		}
		grp = &g
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var peek imageRequestPeek
	if err := json.Unmarshal(body, &peek); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "body is not a JSON object")
		return
	}
	if peek.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	// 组内白名单：按裸名判等（剥 cn:/global: 前缀与思考档位后缀）。
	if grp != nil && len(grp.Models) > 0 && !grp.Allows(modelgroup.BareOf(peek.Model)) {
		writeOpenAIError(w, http.StatusBadRequest, "model_not_in_group",
			"model "+peek.Model+" is not in group "+groupName)
		return
	}
	realm, bare := resolveModel(peek.Model)
	if realm != "cn" && realm != "global" {
		writeOpenAIError(w, http.StatusNotFound, "unknown_model",
			"image generation is only available on the workbuddy (cn/global) channels, got realm "+realm)
		return
	}
	if !h.realmServable(realm) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account",
			"no healthy "+realm+" account for image generation")
		return
	}

	st := newChatStat(time.Now(), body, false)
	if tr := requestTraceFrom(r); tr != nil {
		tr.stat = st
		st.clientIP, st.userAgent = tr.clientIP, tr.userAgent
	}
	defer st.done()

	ireq, ierr := parseImageRequest(body, bare, isEdit)
	if ierr != "" {
		st.status = http.StatusBadRequest
		st.outcome = reqlog.OutcomeHTTPError
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", ierr)
		return
	}
	clientIP := upstream.ExtractClientIP(r)
	modelRate := ""
	if h.cfg.Upstream != nil {
		modelRate = h.cfg.Upstream.ModelRate(realm, bare)
	}
	tried := map[string]bool{}
	var lastErr error
	lastStatus := 0
	for i := 0; i < h.cfg.MaxRotate; i++ {
		acct := h.pickForGroup(grp, tried, bare, realm)
		if acct == nil {
			lastErr = errNoImageAccount
			break
		}
		st.uid, st.nick = acct.UID, acct.Nickname
		tried[acct.UID] = true
		if !h.cfg.Pool.Acquire(acct.UID) {
			if !rotateBackoff(i, r.Context()) {
				break
			}
			continue
		}
		started := time.Now()
		if acct.NeedsRefresh(h.cfg.RefreshSkew) {
			if rerr := h.cfg.Upstream.RefreshToken(acct); rerr != nil {
				lastErr = rerr
				var ue *upstream.Error
				if errors.As(rerr, &ue) && ue.Kind == upstream.ErrSessionDead {
					h.cfg.Pool.Disable(acct.UID, "refresh session dead")
				} else {
					h.cfg.Pool.NoteError(acct.UID)
				}
				h.cfg.Pool.Release(acct.UID)
				if !rotateBackoff(i, r.Context()) {
					break
				}
				continue
			}
			if serr := acct.SaveAtomic(); serr != nil {
				lastErr = serr
			}
		}
		res, gerr := h.cfg.Upstream.GenerateImage(r.Context(), acct, ireq, clientIP, upstream.ChatMeta{})
		h.cfg.Pool.Release(acct.UID)
		latency := time.Since(started)
		if gerr != nil {
			lastErr = gerr
			var ue *upstream.Error
			if errors.As(gerr, &ue) {
				lastStatus = ue.Status
				h.applyErrorPolicy(acct.UID, ue.Kind, ue.Msg, bare, ue)
			} else {
				lastStatus = http.StatusBadGateway
				h.cfg.Pool.NoteFailures(acct.UID)
			}
			if h.cfg.Usage != nil {
				h.cfg.Usage.Add(time.Now(), realm, acct.UID, bare,
					usageDeltaImage(0, false, modelRate, latency), false)
			}
			// 请求级错误（参数/内容/图片无效/超长）：换号结果同样，直接终止轮转。
			if ue != nil && (ue.Kind == upstream.ErrBadParams || ue.Kind == upstream.ErrContentBlocked ||
				ue.Kind == upstream.ErrImageInvalid || ue.Kind == upstream.ErrPromptTooLong) {
				break
			}
			if !rotateBackoff(i, r.Context()) {
				break
			}
			continue
		}
		st.attempts = i + 1
		if res.HasCredit {
			st.credit, st.hasCredit = res.Credit, true
			h.cfg.Pool.DeductCredit(acct.UID, res.Credit)
		}
		if h.cfg.Usage != nil {
			h.cfg.Usage.Add(time.Now(), realm, acct.UID, bare,
				usageDeltaImage(res.Credit, res.HasCredit, modelRate, latency), true)
		}
		h.cfg.Pool.NoteSuccess(acct.UID)
		h.cfg.Pool.BlockModelClear(acct.UID, bare)
		writeJSON(w, http.StatusOK, map[string]any{
			"created": time.Now().Unix(),
			"data":    res.Data,
		})
		st.status = http.StatusOK
		st.outcome = reqlog.OutcomeSuccess
		return
	}
	// 轮转耗尽：有上游原文就透传（error-passthrough 口径，与 chat 末端一致）。
	var ue *upstream.Error
	if errors.As(lastErr, &ue) {
		status := lastStatus
		if status <= 0 || status == http.StatusBadGateway {
			status = http.StatusBadGateway
		}
		if ue.Kind == upstream.ErrSoftRate {
			status = http.StatusTooManyRequests
		} else if ue.Kind == upstream.ErrHardCredit {
			status = http.StatusPaymentRequired
		}
		st.status = status
		st.outcome = reqlog.OutcomeHTTPError
		writeOpenAIError(w, status, "upstream_error", ue.Msg)
		return
	}
	st.status = http.StatusServiceUnavailable
	st.outcome = reqlog.OutcomeHTTPError
	writeOpenAIError(w, http.StatusServiceUnavailable, "no_healthy_account",
		"all accounts are temporarily unavailable, please retry later")
}

// usageDeltaImage 图像请求的用量增量：无 token，只有 credit 与延迟。
func usageDeltaImage(credit float64, hasCredit bool, modelRate string, latency time.Duration) usage.Delta {
	ms := latency.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return usage.Delta{
		Credit:     credit,
		HasCredit:  hasCredit,
		ModelRate:  modelRate,
		LatencyMs:  ms,
		HasLatency: true,
	}
}

// parseImageRequest 把 OpenAI 形态的入站 body 归一化为上游 ImageRequest。
// 返回空串表示成功，否则为错误文案。
func parseImageRequest(body []byte, bare string, isEdit bool) (upstream.ImageRequest, string) {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return upstream.ImageRequest{}, "body is not a JSON object"
	}
	req := upstream.ImageRequest{Model: bare}
	prompt, _ := obj["prompt"].(string)
	if prompt == "" {
		return req, "prompt is required"
	}
	req.Prompt = prompt
	if v, ok := obj["size"].(string); ok {
		req.Size = v
	}
	if v, ok := obj["quality"].(string); ok {
		req.Quality = v
	}
	if v, ok := obj["style"].(string); ok {
		req.Style = v
	}
	if v, ok := obj["background"].(string); ok {
		req.Background = v
	}
	if v, ok := obj["response_format"].(string); ok {
		req.ResponseFormat = v
	}
	if v, ok := obj["input_fidelity"].(string); ok {
		req.InputFidelity = v
	}
	switch n := obj["n"].(type) {
	case float64:
		req.N = int(n)
	case int:
		req.N = n
	}
	if isEdit {
		switch img := obj["image"].(type) {
		case string:
			req.Images = []string{img}
		case []any:
			for _, v := range img {
				if s, ok := v.(string); ok && s != "" {
					req.Images = append(req.Images, s)
				}
			}
		}
		if len(req.Images) == 0 {
			return req, "image is required for /images/edits (string or array of strings)"
		}
	}
	return req, ""
}

// imageRequestPeek 入站请求体的模型字段（选号/路由裁决用）。
type imageRequestPeek struct {
	Model string `json:"model"`
}
