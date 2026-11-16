// umidgen 宿主机小工具：在原生 Windows 上调用 Qoder 的 runtime-info.exe 生成一次
// 设备风控身份，写成 identity JSON；容器里的服务把 qoder.umid_path / QODER_UMID_PATH
// 指向该文件即可复用（Linux 无法执行 Windows 的 runtime-info.exe）。
//
// 用法（原生 Windows）：
//
//	go run ./cmd/umidgen -all                      # 给 auths/qoder-*.json 所有账号批量生成到 auths/umid/
//	go run ./cmd/umidgen -uid <uid> -out umid-<uid>.json
//	go run ./cmd/umidgen -uid <uid> -exe "d:\devhome\Qoder\.qoder-versions\0.5.5\resources\umid\runtime-info.exe"
//
// 注意：身份与机器绑定，换机需重新生成；machineToken 有时效（约 1h），
// 到期后容器签到会明确报「UMID identity 文件已过期」。建议用 Windows 计划任务
// 每 30 分钟跑一次 -all，容器按需读取，避免长期复用过期身份：
//
//	schtasks /Create /TN QoderUmidRefresh /SC MINUTE /MO 30 /F ^
//	  /TR "cmd /c cd /d <repo> && go run ./cmd/umidgen -all"
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/qoder"
)

func main() {
	var (
		uid       = flag.String("uid", "", "Qoder 账号 uid（活动列表顶层 uid）")
		all       = flag.Bool("all", false, "批量模式：为 auths 下所有 qoder-<uid>.json 生成 identity")
		authDir   = flag.String("auth-dir", "auths", "批量模式：账号文件目录（文件名 qoder-<uid>.json）")
		exe       = flag.String("exe", "", "runtime-info.exe 路径（空 = 自动探测 Qoder 安装目录）")
		env       = flag.Int("env", 3, "runtime-info env：3=桌面客户端，4=CLI")
		out       = flag.String("out", "", "单账号输出文件（空 = stdout）")
		outDir    = flag.String("out-dir", "auths/umid", "批量模式输出目录（<uid>.json）")
		machineID = flag.String("machine-id", "", "Cosy-MachineId（空 = 桌面客户端 auth.machine-id）")
		ttl       = flag.Int64("ttl", 3600, "machineToken 有效期（秒），写入 expiresAt")
	)
	flag.Parse()

	exePath, err := qoder.ResolveUMIDExe(*exe)
	if err != nil {
		fatal(err.Error())
	}
	mid := firstNonEmpty(*machineID, qoder.DesktopMachineID())

	if *all {
		pattern := filepath.Join(*authDir, "qoder-*.json")
		files, _ := filepath.Glob(pattern)
		if len(files) == 0 {
			fatal("批量模式未找到账号文件：" + pattern)
		}
		if err := os.MkdirAll(*outDir, 0o755); err != nil {
			fatal("写目录失败：" + err.Error())
		}
		failed := 0
		for _, f := range files {
			u := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "qoder-"), ".json")
			dest := filepath.Join(*outDir, u+".json")
			if err := mintAndWrite(exePath, *env, u, mid, *ttl, dest); err != nil {
				failed++
				fmt.Fprintf(os.Stderr, "%s: %v\n", u, err)
			}
		}
		if failed > 0 {
			os.Exit(1)
		}
		return
	}

	if strings.TrimSpace(*uid) == "" {
		fatal("-uid 必填（或使用 -all 批量生成）")
	}
	if *out == "" {
		id, err := mint(exePath, *env, strings.TrimSpace(*uid), mid, *ttl)
		if err != nil {
			fatal("生成失败：" + err.Error())
		}
		raw, _ := json.MarshalIndent(id, "", "  ")
		fmt.Println(string(raw))
		return
	}
	if err := mintAndWrite(exePath, *env, strings.TrimSpace(*uid), mid, *ttl, *out); err != nil {
		fatal("生成失败：" + err.Error())
	}
}

// mint 生成一份 identity（未落盘）。
func mint(exePath string, env int, uid, machineID string, ttl int64) (*qoder.RiskIdentity, error) {
	return qoder.MintIdentity(exePath, env, uid, machineID, ttl)
}

// mintAndWrite 生成并写入 identity JSON（原子写，避免容器读到半截）。
func mintAndWrite(exePath string, env int, uid, machineID string, ttl int64, dest string) error {
	id, err := mint(exePath, env, uid, machineID, ttl)
	if err != nil {
		return err
	}
	if err := qoder.WriteIdentityFile(dest, id); err != nil {
		return err
	}
	fmt.Printf("已写入 %s（account=%s env=%d 到期 %s）\n", dest, uid, env,
		time.Unix(id.ExpiresAt, 0).Format("2006-01-02 15:04:05"))
	return nil
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
