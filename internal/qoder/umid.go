package qoder

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// ResolveUMIDExe 定位官方设备身份组件 runtime-info.exe（或显式路径/环境变量）。
// 显式路径 > QODER_UMID_PATH > Qoder 启动器 install.ini 的 installDir > 常见安装目录。
func ResolveUMIDExe(explicit string) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		return p, nil
	}
	if p := strings.TrimSpace(os.Getenv("QODER_UMID_PATH")); p != "" {
		return p, nil
	}
	var roots []string
	if dir := readLauncherInstallDir(); dir != "" {
		roots = append(roots, dir)
	}
	local := os.Getenv("LOCALAPPDATA")
	home, _ := os.UserHomeDir()
	roots = append(roots,
		filepath.Join(local, "Programs", "Qoder"),
		filepath.Join(local, "Qoder"),
		filepath.Join(home, "Qoder"),
		filepath.Join(home, ".qoder"),
	)
	for _, root := range roots {
		p := filepath.Join(root, ".qoder-versions", "*", "resources", "umid", "runtime-info.exe")
		if m, _ := filepath.Glob(p); len(m) > 0 {
			return m[len(m)-1], nil
		}
	}
	return "", fmt.Errorf("未找到 runtime-info.exe，请用 -exe 指定")
}

// readLauncherInstallDir 读 Qoder 启动器记录的安装目录（install.ini 的 installDir）。
func readLauncherInstallDir() string {
	p := filepath.Join(os.Getenv("LOCALAPPDATA"), "Qoder", "Qoder Launcher", "install.ini")
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "installDir") {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// DesktopMachineID 桌面客户端的机器 id（Cosy-MachineId 口径）。
// 优先 %APPDATA%\com.qoder.app.stable\auth.machine-id，兼容中国版与旧版目录。
func DesktopMachineID() string {
	paths := []string{
		filepath.Join(os.Getenv("APPDATA"), "com.qoder.app.stable", "auth.machine-id"),
		filepath.Join(os.Getenv("APPDATA"), "com.qodercn.app.stable", "auth.machine-id"),
		filepath.Join(os.Getenv("APPDATA"), "Qoder", "machineid"),
	}
	for _, p := range paths {
		if raw, err := os.ReadFile(p); err == nil {
			if v := strings.TrimSpace(string(raw)); v != "" {
				return v
			}
		}
	}
	return ""
}

// MintIdentity 生成一份完整身份（含 account/machineId/expiresAt）。
func MintIdentity(exe string, env int, uid, machineID string, ttl int64) (*RiskIdentity, error) {
	id, err := GenerateRiskIdentity(exe, env, uid)
	if err != nil {
		return nil, err
	}
	id.Account = uid
	id.MachineID = machineID
	if ttl > 0 {
		id.ExpiresAt = time.Now().Unix() + ttl
	}
	return id, nil
}

// WriteIdentityFile 原子写 identity JSON（先写 .tmp 再 rename，避免容器读到半截）。
func WriteIdentityFile(dest string, id *RiskIdentity) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	tmp := dest + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

// findUMID 与 ResolveUMIDExe 同源的自动探测（供 riskIdentity 使用；保留旧调用点）。
func findUMID(explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("QODER_UMID_PATH")); p != "" {
		return p
	}
	var patterns []string
	name := "runtime-info"
	if runtime.GOOS == "windows" {
		name = "runtime-info.exe"
		home, _ := os.UserHomeDir()
		local := os.Getenv("LOCALAPPDATA")
		patterns = []string{
			filepath.Join(local, "Programs", "Qoder", ".qoder-versions", "*", "resources", "umid", name),
			filepath.Join(local, "Qoder", ".qoder-versions", "*", "resources", "umid", name),
			filepath.Join(os.Getenv("ProgramFiles"), "Qoder", ".qoder-versions", "*", "resources", "umid", name),
			filepath.Join(home, "Qoder", ".qoder-versions", "*", "resources", "umid", name),
			filepath.Join(home, ".qoder", ".qoder-versions", "*", "resources", "umid", name),
			filepath.Join(home, ".qoder", ".bin", "umid-*", name),
		}
	} else {
		home, _ := os.UserHomeDir()
		patterns = []string{
			filepath.Join(home, ".qoder", ".bin", "umid-*", name),
			filepath.Join(home, ".qoder", ".qoder-versions", "*", "resources", "umid", name),
		}
	}
	var found []string
	for _, p := range patterns {
		m, _ := filepath.Glob(p)
		found = append(found, m...)
	}
	sort.Strings(found)
	if len(found) == 0 {
		return ""
	}
	return found[len(found)-1]
}
