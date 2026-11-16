// doubao.go 面板豆包工作渠道端点（挂 /panel/api/doubao/*，鉴权同 withAuth）。
package panel

// doubaoRoutes 注册豆包工作渠道端点（网关 nil 时不注册）。
func (p *Panel) doubaoRoutes() {
	if g := p.cfg.Doubao; g != nil {
		prefix := "/panel/api/doubao"
		p.mux.HandleFunc("GET "+prefix+"/status", p.withAuth(g.StatusHandler))
		p.mux.HandleFunc("GET "+prefix+"/accounts", p.withAuth(g.AccountsHandler))
		p.mux.HandleFunc("POST "+prefix+"/accounts/import", p.withAuth(g.ImportHandler))
		p.mux.HandleFunc("DELETE "+prefix+"/accounts/{uid}", p.withAuth(g.DeleteHandler))
		p.mux.HandleFunc("PATCH "+prefix+"/accounts/{uid}", p.withAuth(g.PatchHandler))
		p.mux.HandleFunc("POST "+prefix+"/accounts/{uid}/refresh", p.withAuth(g.RefreshHandler))
		p.mux.HandleFunc("POST "+prefix+"/models/refresh", p.withAuth(g.ModelsRefreshHandler))
	}
}
