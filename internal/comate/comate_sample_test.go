package comate

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// TestUnmarshalRealModelsSample 用宿主机抓取的真实模型目录样本回归解析
// （样本路径 %TEMP%\comate_models.json，不存在则跳过）。
func TestUnmarshalRealModelsSample(t *testing.T) {
	path := `C:\Users\aaron\AppData\Local\Temp\comate_models.json`
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Skip("sample not available:", err)
	}
	var env struct {
		Status string      `json:"status"`
		Data   []ModelInfo `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal real sample: %v", err)
	}
	if env.Status != "OK" || len(env.Data) == 0 {
		t.Fatalf("unexpected sample: status=%q n=%d", env.Status, len(env.Data))
	}
	found := false
	for _, m := range env.Data {
		if strings.HasPrefix(m.ModelID, "deepseek-v4-flash_") && m.Ratio == "0.3x" {
			found = true
		}
	}
	if !found {
		t.Fatalf("deepseek-v4-flash entry with string ratio not parsed correctly")
	}
}
