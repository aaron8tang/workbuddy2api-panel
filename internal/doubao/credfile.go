// credfile.go 豆包凭证落盘：doubao-<uid>.json（sessionid + 备注）。
package doubao

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LoadDir 扫描目录下全部 doubao-*.json 凭证。
func LoadDir(dir string) ([]*Cred, error) {
	entries, err := filepath.Glob(filepath.Join(dir, "doubao-*.json"))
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
		if err != nil || cr.SessionID == "" {
			continue
		}
		cr.FilePath = p
		out = append(out, cr)
	}
	return out, nil
}

// ParseCred 导入解析：兼容 {"auth":{...}} 包裹与平铺形态。
func ParseCred(raw []byte) (*Cred, error) {
	var wrapper struct {
		Auth *json.RawMessage `json:"auth"`
	}
	payload := raw
	if json.Unmarshal(raw, &wrapper) == nil && wrapper.Auth != nil {
		payload = *wrapper.Auth
	}
	var c Cred
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, fmt.Errorf("豆包凭证不是合法 JSON: %w", err)
	}
	return &c, nil
}

// extractSessionID 从粘贴文本取 sessionid：支持裸值，也支持整段 Cookie 头
// （"a=1; sessionid=xxx; b=2"），减少用户手工摘取的出错面。
func extractSessionID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "=") && !strings.Contains(raw, ";") {
		return raw
	}
	for _, part := range strings.Split(raw, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && strings.TrimSpace(kv[0]) == "sessionid" {
			return strings.TrimSpace(kv[1])
		}
	}
	return raw
}

// SaveAtomic 原子写盘（tmp + rename）。
func (c *Cred) SaveAtomic(dir string) error {
	if dir == "" {
		return nil
	}
	c.muLikeLock()
	fp := c.FilePath
	if fp == "" {
		fp = filepath.Join(dir, "doubao-"+c.SafeUID()+".json")
		c.FilePath = fp
	}
	wrapper := map[string]any{"auth": c}
	raw, err := json.MarshalIndent(wrapper, "", "  ")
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

// muLikeLock Cred 当前无可变并发写（导入即静态），预留占位保持接口对齐。
func (c *Cred) muLikeLock() {}
