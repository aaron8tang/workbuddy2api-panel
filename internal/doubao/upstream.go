// upstream.go 豆包上游客户端：POST /samantha/chat/completion（SSE）。
//
// 协议来源：LLM-Red-Team/doubao-free-api 逆向（2026-02 快照），与本地
// DoubaoWork 客户端 User Data/ahanet/server.json 的「www.doubao.com
// /chat/completion → api-normal.doubao.com」分发规则交叉印证。
//
// 关键点：
//   - 认证 = 合成 Cookie（sessionid/sid_tt/sid_guard 等 9 字段）+ 伪造浏览器头；
//   - 反爬签名 msToken/a_bogus 用随机假串（上游只验格式不验算法——free-api 实测）；
//   - 请求体一段式全文（messages 摊平成单条 content），conversation_id 恒 "0"；
//   - 响应 SSE：event:* 行 + data:{...} JSON 行，message.content 为增量文本，
//     conversation_id 从首帧取（OpenAI id 字段回传给客户端做多轮句柄）。
package doubao

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// BaseURL 豆包 Web 端主域（本地客户端分发规则里的源域）。
	BaseURL = "https://www.doubao.com"
	// ChatCompletionPath 对话端点（samantha API 族）。
	ChatCompletionPath = "/samantha/chat/completion"
	// ThreadDeletePath 会话删除（响应收尾后异步清理，不污染账号会话历史）。
	ThreadDeletePath = "/samantha/thread/delete"
	// AccountInfoPath token 有效性探测（POST，含 user_id 即有效）。
	AccountInfoPath = "/passport/account/info/v2"
	// versionCode API 版本号（free-api 硬编码 20800）。
	versionCode = "20800"
	// assistantID 默认助手 ID（豆包默认智能体）。
	assistantID = "497858"
	// chromeUA 伪造浏览器 UA（Chrome 131 / Windows，free-api 同款）；
	// config doubao.user_agent 可覆盖。
	chromeUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// Upstream 上游客户端。
//
// HTTP 用于对话流（长超时）；Probe 用于轻量探测（导入校验/面板「检测」），
// 短超时避免离线时把面板请求拖到分钟级。
type Upstream struct {
	HTTP  *http.Client
	Probe *http.Client
	// UserAgent 出站 UA 覆盖（config doubao.user_agent）；空 = 伪造 Chrome 131
	// 浏览器 UA（豆包 Web 端指纹）。
	UserAgent string
	// baseURL 覆盖上游根地址（仅测试用；空 = BaseURL 常量）。
	baseURL string
}

// root 上游根地址（测试可覆盖）。
func (u *Upstream) root() string {
	if u.baseURL != "" {
		return u.baseURL
	}
	return BaseURL
}

// NewUpstream 生产默认（对话 300s 总超时；探测 15s）。
func NewUpstream() *Upstream {
	return &Upstream{
		HTTP:  &http.Client{Timeout: 300 * time.Second},
		Probe: &http.Client{Timeout: 15 * time.Second},
	}
}

// stableIDs 进程级稳定设备标识：每次进程启动随机一次（free-api 同款——稳定
// 而非每请求随机，避免同会话跨请求设备指纹跳变）。
var (
	deviceID = randHex(16)
	webID    = randHex(16)
	userID   = randHex(16)
)

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// fakeHeaders 伪造浏览器请求头（Chrome 131 / Windows，free-api 同款）。
func fakeHeaders() [][2]string {
	return [][2]string{
		{"User-Agent", chromeUA},
		{"Sec-Ch-Ua", `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`},
		{"Sec-Ch-Ua-Platform", `"Windows"`},
		{"Origin", BaseURL},
		{"Referer", BaseURL},
		{"Sec-Fetch-Mode", "cors"},
		{"Sec-Fetch-Site", "same-origin"},
		{"Accept", "text/event-stream"},
	}
}

// headers 本客户端的出站头组：UserAgent 配置覆盖伪造浏览器 UA。
func (u *Upstream) headers() [][2]string {
	hs := fakeHeaders()
	if u.UserAgent != "" {
		for i := range hs {
			if hs[i][0] == "User-Agent" {
				hs[i][1] = u.UserAgent
			}
		}
	}
	return hs
}

// generateCookie 合成 Cookie 头（free-api generateCookie 同款字段集）。
// sessionid/sid_tt/sessionid_ss 三处同值；sid_guard 带过期元数据。
func generateCookie(sessionID string) string {
	msToken := fakeMsToken()
	guard := fmt.Sprintf("%s_%d_1.0.0_1.0.0", sessionID, time.Now().Unix())
	return "is_staff_user=false; store-region=cn-gd; store-region-src=uid; " +
		"sid_guard=" + guard + "; " +
		"uid_tt=" + userID + "; uid_tt_ss=" + userID + "; " +
		"sid_tt=" + sessionID + "; sessionid=" + sessionID + "; sessionid_ss=" + sessionID + "; " +
		"msToken=" + msToken
}

// fakeMsToken 128 字符 base64url 随机串（上游只验长度/字符集）。
// 96 字节 raw base64url 恰 128 字符且无 '=' 填充（cookie 值里不允许分隔符）。
func fakeMsToken() string {
	b := make([]byte, 96)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// fakeABogus 形如 "mf-<34>-<6>" 的随机串（free-api 实测上游不校验算法）。
func fakeABogus() string {
	// 25 字节 → raw base64url 恰 34 字符；5 字节 → 恰 7 字符（取前 6）。
	head := make([]byte, 25)
	tail := make([]byte, 5)
	_, _ = rand.Read(head)
	_, _ = rand.Read(tail)
	return "mf-" + base64.RawURLEncoding.EncodeToString(head)[:34] + "-" +
		base64.RawURLEncoding.EncodeToString(tail)[:6]
}

// chatRequest 对话请求体（free-api 同款字段集；section_id 固定 0）。
type chatRequest struct {
	Content           string `json:"content"` // 一段式全文（多轮已在上层摊平）
	ConversationID    string `json:"conversation_id"`
	LocalMessageID    string `json:"local_message_id"`
	SectionID         string `json:"section_id"`
	SupportedFeatures string `json:"supported_features,omitempty"`
}

// ChatStream 发起对话并返回 SSE 原始流（调用方负责 Close 与解析）。
// 非 2xx 时返回错误（body 摘要附带）。
func (u *Upstream) ChatStream(cred *Cred, prompt string) (io.ReadCloser, error) {
	body, _ := json.Marshal(chatRequest{
		Content:           prompt,
		ConversationID:    "0",
		LocalMessageID:    randHex(8),
		SectionID:         "0",
		SupportedFeatures: "sss",
	})
	req, err := http.NewRequest(http.MethodPost,
		u.root()+ChatCompletionPath+
			"?device_id="+deviceID+"&web_id="+webID+"&tea_uuid="+webID+
			"&msToken="+fakeMsToken()+"&a_bogus="+fakeABogus()+
			"&version_code="+versionCode+"&region=CN&a=1",
		bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for _, kv := range u.headers() {
		req.Header.Set(kv[0], kv[1])
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", generateCookie(cred.SessionID))

	resp, err := u.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("豆包请求失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		return nil, fmt.Errorf("豆包返回 HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	return resp.Body, nil
}

// sseFrame 一帧 SSE 解析结果。
type sseFrame struct {
	ConversationID string
	Delta          string // 增量文本（空 = 无文本事件）
	Done           bool   // 流结束标志（message_type=end 或 stop_reason）
	Err            string // 上游业务错误（data.error / status_code != 0）
}

// ParseSSE 逐帧解析豆包 SSE 流，回调每帧；返回首个错误或 io.EOF/正常结束。
//
// 豆包 SSE 形如：
//
//	event: message
//	data: {"event_data":{...},"message":{"content":"..."},"conversation_id":"..."}
//
// 文本增量在 message.content；conversation_id 首帧携带。
func ParseSSE(rc io.ReadCloser, onFrame func(sseFrame) error) error {
	defer rc.Close()
	br := bufio.NewReaderSize(rc, 64*1024)
	var dataLine string
	flush := func() error {
		if dataLine == "" {
			return nil
		}
		line := strings.TrimSpace(strings.TrimPrefix(dataLine, "data:"))
		dataLine = ""
		if line == "" || line == "[DONE]" {
			return nil
		}
		var payload struct {
			ConversationID string `json:"conversation_id"`
			Message        struct {
				Content     string `json:"content"`
				MessageType string `json:"message_type"`
			} `json:"message"`
			EventData struct {
				Message struct {
					Content     string `json:"content"`
					MessageType string `json:"message_type"`
				} `json:"message"`
			} `json:"event_data"`
			Code     int    `json:"code"`
			Status   int    `json:"status_code"`
			ErrorMsg string `json:"error_msg"`
		}
		if json.Unmarshal([]byte(line), &payload) != nil {
			return nil // 非 JSON 行（心跳等）忽略
		}
		f := sseFrame{ConversationID: payload.ConversationID}
		// content 在 message 或 event_data.message 两处之一（随上游版本漂移）。
		f.Delta = payload.Message.Content
		msgType := payload.Message.MessageType
		if f.Delta == "" && payload.EventData.Message.Content != "" {
			f.Delta = payload.EventData.Message.Content
			msgType = payload.EventData.Message.MessageType
		}
		if msgType == "end" || msgType == "stop" {
			f.Done = true
		}
		if payload.Code != 0 || payload.Status != 0 {
			f.Err = strings.TrimSpace(payload.ErrorMsg)
			if f.Err == "" {
				f.Err = fmt.Sprintf("code=%d status=%d", payload.Code, payload.Status)
			}
		}
		return onFrame(f)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			_ = flush()
			if err == io.EOF {
				return nil
			}
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "data:") {
			dataLine = line
			if ferr := flush(); ferr != nil {
				return ferr
			}
		}
	}
}

// DeleteThread 异步删除会话（响应收尾后调用；失败静默——只是历史清理）。
func (u *Upstream) DeleteThread(cred *Cred, conversationID string) {
	if conversationID == "" || conversationID == "0" {
		return
	}
	body := fmt.Sprintf(`{"thread_id":"%s","conversation_id":"%s"}`, conversationID, conversationID)
	req, err := http.NewRequest(http.MethodPost,
		u.root()+ThreadDeletePath+"?device_id="+deviceID+"&web_id="+webID+
			"&msToken="+fakeMsToken()+"&a_bogus="+fakeABogus()+"&version_code="+versionCode+"&region=CN",
		strings.NewReader(body))
	if err != nil {
		return
	}
	for _, kv := range u.headers() {
		req.Header.Set(kv[0], kv[1])
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", generateCookie(cred.SessionID))
	resp, err := u.HTTP.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// CheckToken 探测 sessionid 是否有效（POST /passport/account/info/v2，含
// user_id 即有效）。频率约束：每 token ≥10min（README 风控提示），调用方自管。
func (u *Upstream) CheckToken(cred *Cred) (bool, error) {
	req, err := http.NewRequest(http.MethodPost,
		u.root()+AccountInfoPath+"?device_id="+deviceID+"&web_id="+webID+
			"&msToken="+fakeMsToken()+"&a_bogus="+fakeABogus()+"&version_code="+versionCode+"&region=CN",
		strings.NewReader("{}"))
	if err != nil {
		return false, err
	}
	for _, kv := range u.headers() {
		req.Header.Set(kv[0], kv[1])
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", generateCookie(cred.SessionID))
	resp, err := u.probeClient().Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	var payload struct {
		UserID any `json:"user_id"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return false, fmt.Errorf("豆包账号信息响应不可解析: %s", truncate(string(raw), 200))
	}
	if payload.UserID == nil {
		return false, nil // 无 user_id = sessionid 失效（非传输错误）
	}
	return true, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// probeClient 探测用客户端（未注入时回落 HTTP，测试构造零值 Upstream 也安全）。
func (u *Upstream) probeClient() *http.Client {
	if u.Probe != nil {
		return u.Probe
	}
	if u.HTTP != nil {
		return u.HTTP
	}
	return http.DefaultClient
}
