// test.go 渠道「测试连接」：真实发一次轻量请求并回报成功/失败与耗时。
//
// 策略（两层回退，覆盖各类免费中转）：
//  1. GET {base}/models（带 Bearer）——绝大多数 OpenAI 兼容端点都有；
//  2. 端点未实现 /models（404/405）时回退最小对话：POST /chat/completions
//     {model, messages:[{user,"hi"}], max_tokens:1, stream:false}，校验 choices。
package apichan

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// TestResult 测试连接结果（面板直接渲染）。
type TestResult struct {
	OK        bool   `json:"ok"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Endpoint  string `json:"endpoint"` // 实际命中的探测端点（/models 或 /chat/completions）
	Status    int    `json:"status"`   // HTTP 状态码（网络错误为 0）
	Detail    string `json:"detail"`   // 成功摘要或失败原因（错误体片段等）
}

// TestConnection 对给定渠道发起一次真实轻量探测。timeout 控制总时长。
func TestConnection(ch Channel, timeout time.Duration) TestResult {
	ch.Normalize()
	start := time.Now()
	if ch.BaseURL == "" {
		return TestResult{Detail: "API URL 为空"}
	}
	client := &http.Client{Timeout: timeout}

	// 第一步：GET /models。
	status, detail := probeModels(client, ch)
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		// 第二步：回退最小对话。
		status2, detail2 := probeChat(client, ch)
		return TestResult{
			OK:        status2 >= 200 && status2 < 300,
			ElapsedMS: time.Since(start).Milliseconds(),
			Endpoint:  "/chat/completions",
			Status:    status2,
			Detail:    detail2,
		}
	}
	return TestResult{
		OK:        status >= 200 && status < 300,
		ElapsedMS: time.Since(start).Milliseconds(),
		Endpoint:  "/models",
		Status:    status,
		Detail:    detail,
	}
}

func probeModels(client *http.Client, ch Channel) (int, string) {
	req, err := http.NewRequest(http.MethodGet, ch.BaseURL+"/models", nil)
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Accept", "application/json")
	if ch.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ch.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var body struct {
			Data []json.RawMessage `json:"data"`
		}
		if jerr := json.Unmarshal(raw, &body); jerr != nil {
			return resp.StatusCode, fmt.Sprintf("HTTP %d 但响应不是 OpenAI 模型清单 JSON", resp.StatusCode)
		}
		return resp.StatusCode, fmt.Sprintf("HTTP %d，/models 可用（%d 个模型）", resp.StatusCode, len(body.Data))
	}
	return resp.StatusCode, httpErrDetail(resp.StatusCode, raw)
}

func probeChat(client *http.Client, ch Channel) (int, string) {
	payload, _ := json.Marshal(map[string]any{
		"model":      ch.Model,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		"max_tokens": 1,
		"stream":     false,
	})
	req, err := http.NewRequest(http.MethodPost, ch.BaseURL+"/chat/completions", strings.NewReader(string(payload)))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if ch.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ch.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var body struct {
			Choices []json.RawMessage `json:"choices"`
		}
		if jerr := json.Unmarshal(raw, &body); jerr != nil || len(body.Choices) == 0 {
			return resp.StatusCode, fmt.Sprintf("HTTP %d 但响应缺少 choices（非标准 OpenAI 对话响应）", resp.StatusCode)
		}
		return resp.StatusCode, fmt.Sprintf("HTTP %d，最小对话成功（模型 %q）", resp.StatusCode, ch.Model)
	}
	return resp.StatusCode, httpErrDetail(resp.StatusCode, raw)
}

// httpErrDetail 从错误响应体里尽量抠出可读信息（OpenAI error.message 优先）。
func httpErrDetail(status int, raw []byte) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &body); err == nil {
		if body.Error.Message != "" {
			return fmt.Sprintf("HTTP %d: %s", status, truncate(body.Error.Message, 300))
		}
		if body.Message != "" {
			return fmt.Sprintf("HTTP %d: %s", status, truncate(body.Message, 300))
		}
	}
	return fmt.Sprintf("HTTP %d: %s", status, truncate(strings.TrimSpace(string(raw)), 300))
}
