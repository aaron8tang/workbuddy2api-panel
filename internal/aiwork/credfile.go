// credfile.go AiWork 凭证落盘与导入解析：aiwork-<uid>.json。
//
// 支持两种导入来源：
//   - JSON：网关落盘形态（{"uid","sk","access_token",...}），也兼容 {"auth":{...}} 包裹。
//   - .env：AiWork 桌面端 C:\Users\<user>\.agentix\.env 的 KEY=VALUE 文本，
//     抽取 AGENTIX_CONFIG_* / AGENTIX_USER_ID 等键。
package aiwork

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// .env 键名（AiWork 桌面端 Agentix 落盘口径）。
const (
	envUserID       = "AGENTIX_USER_ID"
	envClientID     = "AGENTIX_CONFIG_AIWORK_EXTERNAL_AUTH_CLIENT_ID"
	envAccessToken  = "AGENTIX_CONFIG_AIWORK_EXTERNAL_AUTH_ACCESS_TOKEN"
	envRefreshToken = "AGENTIX_CONFIG_AIWORK_EXTERNAL_AUTH_REFRESH_TOKEN"
	envExpiresAt    = "AGENTIX_CONFIG_AIWORK_EXTERNAL_AUTH_EXPIRES_AT"
	envRouterSK     = "AGENTIX_CONFIG_MODELS_AIWORK_ROUTER_API_KEY"
)

// LoadDir 扫描目录下全部 aiwork-*.json 凭证。
func LoadDir(dir string) ([]*Cred, error) {
	entries, err := filepath.Glob(filepath.Join(dir, "aiwork-*.json"))
	if err != nil {
		return nil, err
	}
	out := make([]*Cred, 0, len(entries))
	for _, p := range entries {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		cr, err := ParseCred(raw)
		if err != nil || !cr.Valid() {
			continue
		}
		cr.FilePath = p
		out = append(out, cr)
	}
	return out, nil
}

// ParseCred 导入解析：自动识别 JSON 与 .env 文本。
func ParseCred(raw []byte) (*Cred, error) {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil, fmt.Errorf("AiWork 凭证为空")
	}
	if strings.HasPrefix(text, "{") {
		return parseJSONCred(raw)
	}
	return parseEnvCred(text)
}

// parseJSONCred 兼容平铺形态与 {"auth":{...}} 包裹。
func parseJSONCred(raw []byte) (*Cred, error) {
	var wrapper struct {
		Auth *json.RawMessage `json:"auth"`
	}
	payload := raw
	if json.Unmarshal(raw, &wrapper) == nil && wrapper.Auth != nil {
		payload = *wrapper.Auth
	}
	var c Cred
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, fmt.Errorf("AiWork 凭证不是合法 JSON: %w", err)
	}
	c.normalize()
	return &c, nil
}

// parseEnvCred 解析 .env 文本（KEY=VALUE，支持 # 注释、可选引号）。
func parseEnvCred(text string) (*Cred, error) {
	kv := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		// 桌面端 .env 里有未展开的 shell 占位符（如 AGENTIX_USER_ID=${USER:-}）。
		// 直接当值用会把 "${USER:-}" 写进文件名和面板，故视为空。
		if strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}") {
			v = ""
		}
		kv[k] = v
	}
	c := &Cred{
		UID:          kv[envUserID],
		ClientID:     kv[envClientID],
		AccessToken:  kv[envAccessToken],
		RefreshToken: kv[envRefreshToken],
		SK:           kv[envRouterSK],
	}
	if s := kv[envExpiresAt]; s != "" {
		var n int64
		if _, err := fmt.Sscanf(s, "%d", &n); err == nil {
			c.ExpiresAt = n
		}
	}
	c.normalize()
	if !c.Valid() && c.AccessToken == "" && c.RefreshToken == "" {
		return nil, fmt.Errorf("未在 .env 中找到 sk 或 access token（需要 %s 或 %s）", envRouterSK, envAccessToken)
	}
	return c, nil
}

// normalize 补默认值。
func (c *Cred) normalize() {
	if strings.TrimSpace(c.ClientID) == "" {
		c.ClientID = "AiWorkGUI"
	}
	if strings.TrimSpace(c.RouterBaseURL) == "" {
		c.RouterBaseURL = ProdBase
	}
	c.SK = strings.TrimSpace(c.SK)
	c.AccessToken = strings.TrimSpace(c.AccessToken)
	c.RefreshToken = strings.TrimSpace(c.RefreshToken)
}

// SaveAtomic 原子写盘（tmp + rename，0600）。
func (c *Cred) SaveAtomic(dir string) error {
	if dir == "" {
		return nil
	}
	fp := c.FilePath
	if fp == "" {
		fp = filepath.Join(dir, "aiwork-"+c.SafeUID()+".json")
		c.FilePath = fp
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := fp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, fp)
}
