// aiwork.go 面板 AiWork 渠道端点（网关 nil 时整组不注册）。
package panel

// aiworkRoutes 注册 AiWork 渠道端点（/panel/api/aiwork/*）。
// 导入接受 .env 文本（AiWorkGUI 落盘格式）或 JSON；账号池 API 自带额度/签到。
func (p *Panel) aiworkRoutes() {
	g := p.cfg.AiWork
	if g == nil {
		return
	}
	prefix := "/panel/api/aiwork"
	p.mux.HandleFunc("GET "+prefix+"/status", p.withAuth(g.StatusHandler))
	p.mux.HandleFunc("GET "+prefix+"/accounts", p.withAuth(g.AccountsHandler))
	p.mux.HandleFunc("POST "+prefix+"/accounts/import", p.withAuth(g.ImportHandler))
	p.mux.HandleFunc("DELETE "+prefix+"/accounts/{uid}", p.withAuth(g.DeleteHandler))
	p.mux.HandleFunc("PATCH "+prefix+"/accounts/{uid}", p.withAuth(g.PatchHandler))
	p.mux.HandleFunc("POST "+prefix+"/accounts/{uid}/refresh", p.withAuth(g.RefreshHandler))
	p.mux.HandleFunc("POST "+prefix+"/accounts/{uid}/credits", p.withAuth(g.CreditsHandler))
	p.mux.HandleFunc("GET "+prefix+"/accounts/{uid}/json", p.withAuth(g.JSONHandler))
	p.mux.HandleFunc("POST "+prefix+"/accounts/{uid}/checkin", p.withAuth(g.CheckinOneHandler))
	p.mux.HandleFunc("POST "+prefix+"/checkin", p.withAuth(g.CheckinHandler))
	p.mux.HandleFunc("POST "+prefix+"/models/refresh", p.withAuth(g.ModelsRefreshHandler))
}
