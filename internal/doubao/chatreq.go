// chatreq.go 请求辅助：摊平 OpenAI messages + 流式判定 + 错误解包。
package doubao

import (
	"encoding/json"
	"errors"
	"strings"
)

// buildPromptBytes 从已读 body 摊平 messages。
func buildPromptBytes(body []byte) (string, error) {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", errors.New("请求体不是合法 JSON")
	}
	if len(req.Messages) == 0 {
		return "", errors.New("messages 为空")
	}
	var sb strings.Builder
	for _, m := range req.Messages {
		text := contentText(m.Content)
		if text == "" {
			continue
		}
		switch strings.ToLower(m.Role) {
		case "system", "developer":
			sb.WriteString("[系统指令]\n" + text + "\n\n")
		case "assistant":
			sb.WriteString("[助手]\n" + text + "\n\n")
		default:
			sb.WriteString("[用户]\n" + text + "\n\n")
		}
	}
	out := strings.TrimSpace(sb.String())
	if out == "" {
		return "", errors.New("messages 无文本内容")
	}
	return out, nil
}

// bodyWantsStream 从已读 body 判定 stream 标志。
func bodyWantsStream(body []byte) bool {
	var req struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &req)
	return req.Stream
}

// contentText 从 OpenAI content（string 或 blocks 数组）提取纯文本。
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// asChatError errors.As 包装。
func asChatError(err error, target **chatError) bool {
	ce, ok := err.(*chatError)
	if ok {
		*target = ce
	}
	return ok
}
