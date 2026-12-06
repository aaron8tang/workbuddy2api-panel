// umidagent 宿主机常驻小服务：在原生 Windows 上执行 Qoder 的 runtime-info.exe，
// 为容器内的网关按需签发设备风控身份，并在后台定时刷新 auths/umid/<uid>.json。
//
// 为什么需要它：machineToken 约 1 小时过期，而容器（Linux）无法执行 Windows 的
// runtime-info.exe。靠外部计划任务刷文件会有窗口期且容易失效；本服务把「生成身份」
// 变成一个可按需调用的本地能力，容器在身份缺失/临期时直接请求它，见
// qoder.umid_agent_url。
//
// 构建（宿主机 Windows，必须带 -H=windowsgui）：
//
//	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
//	  -ldflags "-H=windowsgui -s -w" -o bin/umidagent.exe ./cmd/umidagent
//
// 漏掉 -H=windowsgui 会编成 CONSOLE 子系统程序，登录自启（Run 注册表）时
// 直接弹出一个空控制台窗口——日志走 -log-file，不需要控制台。
//
// 启动（宿主机，建议注册为登录自启的计划任务）：
//
//	umidagent.exe -listen 0.0.0.0:18082 -token <共享token> \
//	  -auth-dir E:\...\auths -out-dir E:\...\auths\umid -refresh 30m \
//	  -log-file E:\...\logs\umidagent.log
//
// 端点：
//
//	GET  /healthz          健康检查（无需鉴权）
//	POST /mint {"account":"<uid>"}  按需签发（需 X-Umid-Token）
//	GET  /mint?account=<uid>        同上（便于 curl 验证）
//
// 安全：绑定非 loopback 地址时必须提供 -token，否则拒绝启动。
package main

import (
	"crypto/subtle"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/qoder"
)

type agent struct {
	exe       string
	env       int
	ttl       int64
	machineID string
	outDir    string
	authDir   string
	token     string
	logger    *log.Logger
	mintMu    sync.Mutex
}

func main() {
	var (
		listen    = flag.String("listen", "127.0.0.1:18082", "监听地址；容器访问需 0.0.0.0:<port>")
		token     = flag.String("token", os.Getenv("QODER_UMID_TOKEN"), "共享鉴权 token（绑定非 loopback 时必填）")
		exeFlag   = flag.String("exe", "", "runtime-info.exe 路径（空 = 自动探测）")
		env       = flag.Int("env", 3, "runtime-info env：3=桌面客户端，4=CLI")
		ttl       = flag.Int64("ttl", 3600, "machineToken 有效期（秒），写入 expiresAt")
		machineID = flag.String("machine-id", "", "Cosy-MachineId（空 = 读桌面客户端 auth.machine-id）")
		authDir   = flag.String("auth-dir", "", "账号目录（扫描 qoder-*.json；空 = 不后台刷新）")
		outDir    = flag.String("out-dir", "", "身份输出目录（<uid>.json；空 = 不落盘，仅按需返回）")
		refresh   = flag.Duration("refresh", 30*time.Minute, "后台批量刷新间隔（0 = 关闭）")
		logFile   = flag.String("log-file", "", "日志文件（空 = 仅 stderr）")
	)
	flag.Parse()

	logger := log.New(os.Stderr, "", log.LstdFlags)
	// windowsgui 子系统下 stderr 句柄无效，MultiWriter 会在第一次写 stderr 时
	// 直接返回错误、导致文件日志也写不进去；指定 log-file 时只写文件。
	if strings.TrimSpace(*logFile) != "" {
		if err := os.MkdirAll(filepath.Dir(*logFile), 0o755); err == nil {
			if f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				logger.SetOutput(f)
			}
		}
	}

	if *token == "" && !isLoopback(*listen) {
		logger.Fatalf("监听 %s 不是 loopback，必须提供 -token（或 QODER_UMID_TOKEN）", *listen)
	}
	exe, err := qoder.ResolveUMIDExe(*exeFlag)
	if err != nil {
		logger.Fatalf("%v", err)
	}
	mid := strings.TrimSpace(*machineID)
	if mid == "" {
		mid = qoder.DesktopMachineID()
	}
	a := &agent{
		exe: exe, env: *env, ttl: *ttl, machineID: mid,
		outDir: strings.TrimSpace(*outDir), authDir: strings.TrimSpace(*authDir),
		token: strings.TrimSpace(*token), logger: logger,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "exe": a.exe, "env": a.env, "accounts": a.accountCount(),
		})
	})
	mux.HandleFunc("/mint", a.auth(a.mint))

	if a.authDir != "" && *refresh > 0 {
		go a.refreshLoop(*refresh)
	}
	logger.Printf("umidagent 启动：listen=%s exe=%s env=%d auth_dir=%s out_dir=%s refresh=%s",
		*listen, a.exe, a.env, a.authDir, a.outDir, refresh.String())
	if err := http.ListenAndServe(*listen, mux); err != nil {
		logger.Fatalf("监听失败：%v", err)
	}
}

// auth token 校验（constant-time）；未配置 token（仅 loopback 允许）时跳过。
func (a *agent) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.token != "" {
			got := r.Header.Get("X-Umid-Token")
			if got == "" {
				got = r.URL.Query().Get("token")
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid umid token"})
				return
			}
		}
		next(w, r)
	}
}

func (a *agent) mint(w http.ResponseWriter, r *http.Request) {
	account := strings.TrimSpace(r.URL.Query().Get("account"))
	var body struct {
		Account string `json:"account"`
	}
	if r.Method == http.MethodPost {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<10))
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
				return
			}
			account = strings.TrimSpace(body.Account)
		}
	}
	if account == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "account required"})
		return
	}

	a.mintMu.Lock()
	defer a.mintMu.Unlock()
	id, err := qoder.MintIdentity(a.exe, a.env, account, a.machineID, a.ttl)
	if err != nil {
		a.logger.Printf("mint %s 失败：%v", account, err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if a.outDir != "" {
		if err := qoder.WriteIdentityFile(filepath.Join(a.outDir, account+".json"), id); err != nil {
			a.logger.Printf("写 identity %s 失败：%v", account, err)
		}
	}
	a.logger.Printf("mint %s 成功（到期 %s）", account,
		time.Unix(id.ExpiresAt, 0).Format("2006-01-02 15:04:05"))
	writeJSON(w, http.StatusOK, id)
}

// refreshLoop 启动即刷一轮，之后按 interval 批量刷新（容器也可随时按需 /mint）。
func (a *agent) refreshLoop(interval time.Duration) {
	a.refreshAll()
	t := time.NewTicker(interval)
	defer t.Stop()
	for range t.C {
		a.refreshAll()
	}
}

func (a *agent) refreshAll() {
	files, _ := filepath.Glob(filepath.Join(a.authDir, "qoder-*.json"))
	if len(files) == 0 {
		a.logger.Printf("刷新跳过：%s 下没有 qoder-*.json", a.authDir)
		return
	}
	ok, failed := 0, 0
	for _, f := range files {
		uid := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "qoder-"), ".json")
		a.mintMu.Lock()
		id, err := qoder.MintIdentity(a.exe, a.env, uid, a.machineID, a.ttl)
		if err == nil && a.outDir != "" {
			err = qoder.WriteIdentityFile(filepath.Join(a.outDir, uid+".json"), id)
		}
		a.mintMu.Unlock()
		if err != nil {
			failed++
			a.logger.Printf("刷新 %s 失败：%v", uid, err)
			continue
		}
		ok++
	}
	a.logger.Printf("批量刷新完成：ok=%d failed=%d（%s）", ok, failed, a.authDir)
}

func (a *agent) accountCount() int {
	if a.authDir == "" {
		return 0
	}
	files, _ := filepath.Glob(filepath.Join(a.authDir, "qoder-*.json"))
	return len(files)
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host == "localhost"
	}
	return ip.IsLoopback()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
