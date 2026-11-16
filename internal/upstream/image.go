// image.go 图像生成（文生图 / 图生图）：POST /v2/images/generations 与
// POST /v2/images/edits。
//
// 端点来源：官方桌面端 CLI 的 image_service（codebuddy-lite 内
// `generateImage` / `editImage` 两处拼 `${endpoint}/v2/images/...`）。请求体与
// 响应形态实测（2026-11-01，CN 账号）：
//
//	请求  {"model","prompt","size","n"?,"quality"?,"style"?,"background"?,"response_format"?}
//	响应  {"code":0,"msg":"OK","requestId":..,"data":{"created":..,"data":[{"url"|"b64_json"}],"usage":{"credit":..}}}
//
// 模型分支（官方客户端 buildBaseRequestBody 的三态，必须照抄——上游按模型名
// 前缀分派，参数集不对会 400）：
//   - hunyuan-*：只带 model/prompt/size/n（+footnote/revise）；**不接受**
//     response_format，恒返回 COS 签名 URL。
//   - gemini-*：只带 model/prompt/size，恒返回 URL。
//   - 其余（gpt-image 系）：可带 response_format/n/quality/style/background；
//     response_format=b64_json 时返回 base64，缺省返回 URL。
//
// 图像模型不在 /v1/models 的对话目录里（nonChatModel 按 tags 剔除），单独由
// imageModels() 探测后并入模型列表。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

const (
	// ImageGenerationsPath 文生图。
	ImageGenerationsPath = "/v2/images/generations"
	// ImageEditsPath 图生图（带 image 数组的编辑）。
	ImageEditsPath = "/v2/images/edits"

	// defaultImageSize 官方客户端缺省尺寸。
	defaultImageSize = "1024x1024"
)

// ImageRequest 出站图像请求（由 handler 从 OpenAI 形态的入站 body 归一化而来）。
// 只保留上游认识的字段；其余（如 user/response_format 之外的 OpenAI 扩展）不转发。
type ImageRequest struct {
	Model          string
	Prompt         string
	Size           string
	N              int
	Quality        string
	Style          string
	Background     string
	ResponseFormat string
	// Images 图生图输入（data URL / http(s) URL / 裸 base64，官方客户端三种都接受）。
	Images []string
	// InputFidelity 图生图的保真度档（仅 edits 且客户端显式给出时透传）。
	InputFidelity string
}

// IsImageModel 判断模型名是否为图像生成模型（官方客户端按名字前缀分派参数集）。
func IsImageModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(m, "hunyuan-image") ||
		strings.Contains(m, "-image-") ||
		strings.HasPrefix(m, "gpt-image") ||
		strings.HasPrefix(m, "gemini-") && strings.Contains(m, "image")
}

// imageBody 按模型分支构造出站请求体（对齐官方 buildBaseRequestBody）。
func imageBody(req ImageRequest, model string) map[string]any {
	size := req.Size
	if size == "" {
		size = defaultImageSize
	}
	lower := strings.ToLower(model)
	isHunyuan := strings.HasPrefix(lower, "hunyuan-")
	isGemini := strings.HasPrefix(lower, "gemini-")
	body := map[string]any{
		"model":  model,
		"prompt": req.Prompt,
		"size":   size,
	}
	if isHunyuan {
		body["n"] = 1
		if req.N > 0 {
			body["n"] = req.N
		}
		return body
	}
	if isGemini {
		// gemini 分支官方只带 model/prompt/size（多带 response_format 会被拒）。
		return body
	}
	if req.ResponseFormat != "" {
		body["response_format"] = req.ResponseFormat
	}
	if req.N > 0 {
		body["n"] = req.N
	}
	if req.Quality != "" {
		body["quality"] = req.Quality
	}
	if req.Style != "" {
		body["style"] = req.Style
	}
	if req.Background != "" {
		body["background"] = req.Background
	}
	return body
}

// ImageResult 一次图像生成的归一化结果。
type ImageResult struct {
	// Data 每张图的输出（url 与 b64_json 二者之一）。
	Data []map[string]any
	// Credit 上游 usage.credit（本次真实扣费积分）；缺失为 0。
	Credit float64
	// HasCredit 是否拿到 usage.credit。
	HasCredit bool
	// RevisedPrompt 上游改写后的提示词（hunyuan 系会回，逐图取首个非空）。
	RevisedPrompt string
	// RequestID 上游 requestId（排障用）。
	RequestID string
}

// imageEnvelope 上游统一信封（与 chat 同构，data 是本次结果对象）。
type imageEnvelope struct {
	Code      int             `json:"code"`
	Msg       string          `json:"msg"`
	RequestID string          `json:"requestId"`
	Data      json.RawMessage `json:"data"`
}

// imageData 信封内 data 的形态。
type imageData struct {
	Created int64 `json:"created"`
	Data    []struct {
		URL           string `json:"url"`
		B64JSON       string `json:"b64_json"`
		RevisedPrompt string `json:"revised_prompt"`
	} `json:"data"`
	Usage struct {
		Credit float64 `json:"credit"`
	} `json:"usage"`
}

// GenerateImage 在一个账号上执行一次图像生成/编辑。
//
// 出站头走 ChatHeaders（同 chat：Authorization / X-User-Id / X-Domain / 设备与
// 会话头族），实测该端点与 chat 共用同一套鉴权与风控头——少 X-CodeBuddy-Request
// 或 Origin 会被 WAF 拦。errors 走与 chat 相同的 Classify，让 handler 复用既有
// 冷却/轮转策略（429 软冷却、402 硬冷却、11102 模型级避让等）。
func (c *Client) GenerateImage(ctx context.Context, a *auth.Auth, req ImageRequest, clientIP string, meta ChatMeta) (*ImageResult, error) {
	model := req.Model
	path := ImageGenerationsPath
	body := imageBody(req, model)
	if len(req.Images) > 0 {
		path = ImageEditsPath
		imgs := make([]any, 0, len(req.Images))
		for _, s := range req.Images {
			imgs = append(imgs, s)
		}
		body["image"] = imgs
		if req.InputFidelity != "" {
			body["input_fidelity"] = req.InputFidelity
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	endpoint := c.chatBase(a) + path
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	c.ChatHeaders(hreq, a, clientIP, meta)
	// 图像是同步 JSON 响应（非 SSE），Accept 覆盖 ChatHeaders 的流式声明。
	hreq.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// 图像响应可达数 MB（gpt-image 的 b64 实测 2MB/张），上限放宽到 32MB。
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode >= 400 {
		kind := Classify(resp.StatusCode, string(raw))
		ue := &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 200)}
		if d, ok := ParseRetryAfter(resp.Header); ok {
			ue.RetryAfter = d
		}
		return nil, ue
	}
	var env imageEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &Error{Kind: ErrClient, Status: resp.StatusCode,
			Msg: "image response parse failed: " + truncate(string(raw), 120)}
	}
	if env.Code != 0 {
		// 业务信封错误：按 msg 走同一套分类（14401 模型路由缺失等落 ErrClient/模型级）。
		kind := Classify(resp.StatusCode, env.Msg)
		if kind == ErrNone {
			kind = ErrClient
		}
		return nil, &Error{Kind: kind, Status: resp.StatusCode,
			Msg: fmt.Sprintf("code=%d msg=%s", env.Code, truncate(env.Msg, 160))}
	}
	var data imageData
	if err := json.Unmarshal(env.Data, &data); err != nil {
		return nil, &Error{Kind: ErrClient, Status: resp.StatusCode,
			Msg: "image data parse failed: " + truncate(string(env.Data), 120)}
	}
	out := &ImageResult{RequestID: env.RequestID}
	if data.Usage.Credit > 0 {
		out.Credit = data.Usage.Credit
		out.HasCredit = true
	}
	for _, d := range data.Data {
		item := map[string]any{}
		if d.B64JSON != "" {
			item["b64_json"] = d.B64JSON
		}
		if d.URL != "" {
			item["url"] = d.URL
		}
		if d.RevisedPrompt != "" {
			item["revised_prompt"] = d.RevisedPrompt
			if out.RevisedPrompt == "" {
				out.RevisedPrompt = d.RevisedPrompt
			}
		}
		if len(item) == 0 {
			continue
		}
		out.Data = append(out.Data, item)
	}
	if len(out.Data) == 0 {
		return nil, &Error{Kind: ErrClient, Status: resp.StatusCode,
			Msg: "upstream returned no image data"}
	}
	return out, nil
}
