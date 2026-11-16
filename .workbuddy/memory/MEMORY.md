# workbuddy2api-panel 项目长期记忆

> 策展摘要（2026-11-06 三次精简）。**细节、证据链、验证记录一律见 `.workbuddy/memory/YYYY-MM-DD.md`**，按日期查；本文件只留结论、口诀与指针。

## 1. 项目概况
- Go 网关 + 内嵌 Web 面板：OpenAI 兼容 API（/v1/chat/completions、/v1/models）+ /panel/，:7863，入口 `cmd/server`，appVersion="1.13.0-panel"。
- 渠道前缀 `trae:/qoder:/qodercn:/qwenwork:/codearts:/officeace:/doubao:/autoclaw:/api:` + 主池 `cn:/global:`；包见 internal/{server,pool,upstream,scheduler,panel,modelgroup,trae,hwauth,codearts,officeace,qoder,qodercn,qwenwork,autoclaw,apichan,doubao,cosy,session,stagger,batchgate}。
- 路由：/healthz（无可用账号 503，realm_servable 含各渠道）、/panel/、/status、/v1/*（含 /v1/search/messages）、模型组 /{组名}/v1 主 + /v1/{组名} 别名。
- config.json（api_key=test_key）、凭证 `auths/`（globs 互不相交：workbuddy*.json / trae-*.json / qoder-*.json / qodercn*.json〔兼容旧 qoderwork-*.json〕/ qwenwork-*.json / codearts-*.json / officeace-*.json / doubao-*.json）、状态 `data/`（state.json、usage.json、qoder_keepalive.json、request-logs/ JSONL）。
- **加新渠道接线清单**：resolve_model 枚举 → handler.Config + hwChannel/cosyChannel 分发 + healthz + models → config.go 段 + normalize → main.go 装配 + panel/server 门面 + restartRequiredFields → panel.Config + 路由 → index.html box + app.js（COSY_CHANNELS/登录轮询/渲染）。门面 nil = 渠道完全关闭（零回归）。

## 2. 环境与运行
- Go 1.27.1 @ `d:\devhome\Go`；GOPROXY=https://goproxy.cn,direct；`go build -o wb2api.exe ./cmd/server && wb2api.exe -config config.json`。core.autocrlf=true：CRLF 噪音使 gofmt -l 整文件报差异，别误判。
- Docker Desktop 29.7.2；Docker Hub（registry-1.docker.io）DNS 污染阻断；GHCR/goproxy.cn/daocloud/apk CDN 可达。从 Hub 拉镜像用 `docker pull docker.m.daocloud.io/library/<name>:<tag>`（**不带 docker.io 段**）再 `docker tag` 成原名（golang:1.23-alpine、alpine:3.20 已就位）。Dockerfile 已去 `# syntax=docker/dockerfile:1` + 加 `ENV GOPROXY`。
- **更新用 `./update-docker.sh` / `update-docker.bat`**（纯 ASCII 英文；构建→删旧容器→起新容器→healthz 探测→失败自动回滚；**勿并行跑两个**，单容器名互抢 rm/run）。三挂载点 config.json、data、auths → 数据在宿主机天然保留；往宿主 `auths/` 放文件等同于写容器 /app/auths。
- **凭证只在启动时加载一次**（main.go `auth.LoadDir`）：手工增删 auths/ 文件后必须 `docker restart`；面板「添加账号」走 `pool.Add` 热加载免重启——两条入口别混。挂载目录不支持 chown/chmod（Windows bind mount）；Git Bash `docker exec` 目标路径需 `MSYS_NO_PATHCONV=1` 或 `//app/...`。容器与本地 wb2api.exe 都占 7863，只能起一个。
- **当前运行（2026-11-06 14:52）**：`./update-docker.sh` 重建后容器 `workbuddy2api-panel:local` Up (healthy)；/healthz healthy=8/8；11 域中 9 true、doubao=false（未导入凭证）、global=false。git 最近提交 `38f77df`；**156 项未提交**。

## 3. 关键实现决策（细节见日期日志）

### 余额与成本
- 主池余额内存化闭环（10-28）：刷新间隔可调大（240min），三层补平 = 启动预热三件套严格串行（warmModelRates→余额轮→积分包轮，启动期零并发）+ 每笔 `usage.credit` 走 NoteModelCost 实扣（FEFO 扣包快照，签到/SetCredits* 重置 creditFrac 防双扣）+ 缺 credit 走 `pool.EstimateModelCost` 按账本实测单价估算扣减（不写账本、无观测不扣）。插值余额只会偏低（方向安全）。成本观测池级共享（pick.go sharedModelCost）。

### 模型组
- ServeMux 通配段注册期 panic → 用 "/" 兜底 groupDispatch + r.SetPathValue。models 空=不限 / 非空=白名单；组内按**当前生效积分倍率升序**（限时免费=0 最前，`groupModelPriority`）；`model` 缺省/等于组名/`default` 三者等价（取组内默认并改写 body）；accounts 空=跟随池、非空=按序钉死（全不可用 503 不回落）。
- 保留字 v1/panel/status/healthz/static/assets/favicon.ico/**chat**。`模型|档位` 强制覆盖 reasoning_effort；**glm-5.3-flash 只认 max**（其余档会关掉思考），deepseek 系缺档回退补 high。面板保存热生效（深合并 + Registry.Replace）。客户端 base_url 实测用 `/v1` 主路由。

### 渠道要点（协议细节按日期查日志）
- **trae（10-11）**：第三 realm `"trae"`，chatCompletions 在 st.done 后整体移交 `trae.Gateway.ChatCompletions`；nil 则 trae: 恒 404 / 面板路由不注册 / healthz false。16 个 `trae.*` 全在 restartRequiredFields；登录回调绑 :18080 全网卡；积分临期闭环 = CreditsLoop(6h) + DeductCredits FEFO + 池级 calib(EMA 0.5)。
- **qoder 国际（11-04/06）**：控制面 openapi.qoder.sh，对话 `api2-v2.qoder.sh/model/v1/chat/completions`（CLI 面，无需 COSY 签名），余额 `/sash/api/v2/me/usage`，签到 campaigns→claim（桌面「每天领 100 Credits」= `act-20261102-999`，活动页经 campaign:apiRequest 桥接，无独立端点）。
  - **签到根因（11-06 定论，推翻旧结论）**：sash 请求必须带 **`Cosy-ClientType: 10`**（桌面 `electronMain.js` 的 `q5.clientType=10` + `N1x()` 头工厂）；写字符串名称恒返回空 campaigns + `hasClaimableCampaign=false`，与账号/时间窗/token 类型/风控头无关。`10` + UMID 头 → `claimable=true` 下发 CREDITS 100 / 30 天。修复：`risk.go` 常量 `sashClientType="10"` + `checkin.go` 的 `sashDo` 兜底覆盖 + 回归测试。端到端已验证（余额 100→200、重复 `already:true`）。
  - UMID：`cmd/umidgen -all` 宿主机生成 `auths/umid/<uid>.json`（容器跑不了 Windows runtime-info.exe），config `qoder.umid_path` 指向目录；machineToken ~1h，**需 30min 计划任务刷新，否则签到回 `no_risk`**；identity 必须无 BOM。**SSE 硬折行坑**：按空行分块、块内续行拼接还原（walkSSE），不能按行 parse。
- **doubao（10-28）**：`/samantha/` Web API + sessionid cookie + 合成 9 字段 Cookie/假 msToken/a_bogus，一段式全文对话，惰性开流；**尚未真实账号验证**。
- **api: 渠道（11-04/06）**：`internal/apichan` 注册表（config `api_channels.channels`，GET 脱敏、保存空 Key=沿用旧值），SaveConfig → `apiReg.Replace` 热生效；失败→30s×2ⁿ 退避封顶 10min + 切下一渠道，**绝不跨渠道 failover**（开流后不换）。组条目 `api:<模型>` 需 BareOf/CanonicalOf 防裸名落 cn 主池；`TierOf` lite<flash<base<pro<max，档内轮换、整档全失败才升档。**方案 B（组内空 `api:` 引用整池）未实现**。
- 全渠道出站 UA 可配（需重启）；请求日志 `ua="WorkBuddy/5.9.3"` 是**入站**客户端版本。**hwauth（10-18）** = DPoP ES256 + CodeArts/OfficeAce 双签名（金向量测试钉死）。**成长任务 expert_use_*（10-28/31）** = 召唤链 + X-Expert-Id 真实对话 + requestId expert_actual_use；市场搜索唯一有效字段 `keyword`。

### Qoder 渠道保活（11-06 新增，完整证据链见 2026-11-06.md 追加 9）
- **机制**：活跃天数由**真实 task/conversation 请求**隐式累加（官方规则：仅登录/空会话不算，同日多次不重复计天）；`/sash/api/v1/ai-conversations/` 只有 seat-activity / credits-summary / credits-heatmap 三个**只读 GET**，桌面端只做 `account.getProfileMetric` 查询，**无活跃上报写端点**。`GET seat-activity` 返回累计/当前连续/最长/最近活跃日，**按日离线结算（T+1）**——当天发完整对话后回读不变，故只作观测 oracle，**不能用于当日幂等判定**；签到 `claimable` 与连续天数非强绑定。
- **CLI 模型目录已变（11-06 实测）**：`fast`→`Unsupported model "fast"`、`auto`→`Model not exist`、`efficient`→`All backends failed`；**可用** `ultimate/qmodel/gmodel/dmodel/kmodel`。网关 `qoder:Fast` 主链路当前也因 `fast` 失效报错（既有问题，未修）。保活用候选列表逐个回退。
- 实现 `internal/qoder/keepalive_gateway.go`：**完整读 SSE 到 [DONE]** 才算一次有效对话（中途断开上游可能不记账）；EnsureDT→前置 seat-activity→对话→回读→落盘。按天幂等用**本地记账** `data/qoder_keepalive.json`（uid+自然日，容器重建不丢）。与签到**共用 `g.checkin` 渠道闸门**、账号间 `stagger.Heavy()` first 范式、逐账号实时落 `[qoder] keepalive` 日志；探测失败不改池状态。
- 接线：面板 `POST /qoder/keepalive`（全部，后台）、`POST /qoder/accounts/{uid}/keepalive`（单账号，同步）、`GET /qoder/activity`（纯本地快照，5s 轮询安全）；前端 qoder 卡片加「全部保活」+ 账号行「保活」按钮、note 显示活跃天数。`scheduler.Config.ChannelKeepaliveHooks` + `SetChannelKeepaliveHooks` + `doKeepalive()` 末尾 `runChannelKeepalives()`（并发 + recover）+ main.go 装配 `qoderGw.KeepaliveLogLines`；定时（keepalive_hours [22]）与 `RunKeepaliveNow()` 手动两条入口都覆盖，两级闸门不嵌套。
- 端到端：`ok:true / model=qmodel / active_days=18`，重复 `already:true`，批量 `started:true` + 实时日志 + 连点 409；7 个 qoder 单测 + 3 个 scheduler 钩子单测全绿。**唯一未闭环**：T+1 后回读确认累计天数是否 +1，若未涨则改走 IDE agent 链路。

### 风控铁律：同渠道多账号绝不并发（10-24 整改）
- 10-23 事故：keepalive 串行但零延迟，5 个 CN 账号刷新落同一秒 → 上游批量吊销（12153），定性为机器人指纹。
- 三阶段整改：① `internal/stagger` Heavy()=5min+rand(0~5min) / Light()=1min+rand(0~2min)，**first 范式**（所有 continue 门控之后、首个上游调用前 sleep）；覆盖主池 scheduler、trae、各渠道 CheckinAll/RefreshBalances/KeepaliveAll、panel 扇出。② 全局 `batchgate.TryAcquire`（手动×定时×连点×ticker 全互斥，忙时 409）+ RunXxxNow 包装 doXxx 本体避免嵌套 + `FireJitter()` 0~5min（**仅定时入口**）。③ 主池外全量核查。
- **新增后台批量循环必须同时接渠道闸门 + FireJitter + Heavy，三者缺一不可**；固定间隔也是指纹，必须随机。

### 上下文压缩责任边界（10-13）
- `cn:step-5-preview` 190K tokens 触发压缩是 **WorkBuddy 客户端自身行为**，与网关/上游无关。网关 promptcache 触发条件是请求体 >2MB（与 token 无关），入口日志 `compact+summary conv=`。/v1/models 的 context_length 是上游权威值（该模型 1M），客户端按约 63% 阈值压缩。直连查模型：取 `auths/workbuddy-*.json` accessToken，GET `copilot.tencent.com/console/enterprises/personal/models`。

## 4. 选号与路由机制（排障必读：三条路径）
- **① 粘性快路径（有绑定，优先级最高）**：session.ExtractKey → ResolveForModel → PickByUIDForModel 直取，**pick() 全部加权逻辑不执行**。键优先级 metadata.conversation_id → conversationId → conversation_id → prompt_cache_key → 内容派生 SHA256(system+首条user) 前缀 `d-`；带 user_id 不派生。解绑：6004/11102 限额、在途占满、realm 不符、组钉账号不在清单，否则等 TTL。
- **①′ 粘性慢路径（新会话分配，盲区之首）**：ResolveForModel 内就地分配，pick() 不参与；`AllocationUIDsForModelRealm`（含快过期硬优先，**手工顺序模式整体让位**）；自动=稳定哈希、手工=首个空闲号；可用性判定用未过滤清单（Available/Allocate 分离）。同 key 跨重启分配一致（hashIndex 确定性，非持久化）。
- **② 加权轮换 pick()**：候选过滤（healthyForModel/realm/floorBlocked credit_floor=100/在途 cn3 global2）→ 成本分层硬过滤（tier0 免费 < tier1 无观测 < tier2 收费；tier0 垄断且存在 tier1 时 30m 探索一次）→ 快过期硬优先（24h）→ 手工 `pool.account_order` override（压过权重与临期，三条路径一致）→ 权重 credits/max×10 + 闲置补偿 → top5 洗牌 → minPickGap=100ms → LRU 兜底 → 无 healthy 走 pickEarliestExpiryLocked。
- **口诀**：落错号先确认走哪条路（流水行不告诉你）；验证选号必须用全新内容探针（同内容=同派生键=同绑定，跨重启复现）。粘性换上游 prefix cache 命中，失效征兆日志 `cache miss: model=...`；缓解递增：等 TTL → 关 sticky → 组钉 accounts → 拆多组/多客户端。

## 5. 测试与环境坑
- 全量回归排除 internal/upstream（绑真实 listener 挂起）：`go test $(go list ./... | Where-Object { $_ -notmatch 'internal/upstream$' })`；scheduler 包有 TestMain 设 `stagger.SetTestFactor(0)`，qoder 包无 TestMain 需用例内设 0 再 defer 恢复 1。TestModelsGrouped 会污染 dynamicModelsCache 需 resetModelsCache；GET req.Body 可能 nil。
- **UTF-8 BOM 坑**：PowerShell `Set-Content -Encoding utf8` 写 BOM → Go json.Unmarshal `invalid character '\ufeff'` fatal；用 `[System.IO.File]::WriteAllText(path, raw, UTF8Encoding($false))` 或 Go 写盘，喂程序前查前 3 字节。
- 网关 API 强制 `Authorization: Bearer <api_key>`（前缀大小写敏感，缺失 401）；**无 CORS**（OPTIONS 404）；本机 IPv6 回环不可用（用 127.0.0.1）。cmd.exe 不认单引号；PowerShell 内联 JSON 吞引号（写文件后 `-d "@body.json"`）；cmd 批处理 `if (...)` 块内 echo 不能含未转义半角 `)`。
- /tmp 有时不通（临时文件写项目目录内）；改 normalize() 链式校验别把 `return a()` 直接换成 `return b()`。排障落号：`data/request-logs/requests-YYYY-MM-DD.jsonl` 先看 path 再按 account 聚合。

## 6. 待办（2026-11-06 更新）
- **全仓 156 项未 git 提交**（10-07 起累积；最近提交 38f77df）。按「先提交再改」习惯建议尽快分批落 commit。
- Qoder UMID 30min 刷新计划任务仍未配置（identity 到期后签到回 `no_risk`；本轮 14:51 刷新后 15:51 到期）。
- **保活 T+1 观测**：次日回读 seat-activity 确认 11-06 保活后累计天数是否 +1；若未涨，改走 IDE agent 端点或复核是否只有桌面 task 事件计数。`qoder:Fast` 主链路因 `fast` 失效报错待修。
- 方案 B（组内空 `api:` 引用整池）未实现；doubao 真实 sessionid 导入 + 冒烟；trae 真实账号端到端验证（含 migrateTraeLegacy）。
- `scripts/` 临时探针未清理（qwenchatprobe/、probe_*.ps1、extract_chunk.ps1、_chunk_index.js）；本轮逆向 `scripts/_investigate/`（63MB）已删除。
- config.json 的 api_key 换强密钥（公网须 HTTPS 反代，服务无内置 TLS）；chat2 模型组若仍需使用要重建（配置未落盘，/chat2/v1/* 报 unknown_model_group）。
- 遗留：报 "connection error" 的客户端名与报错原文未知；「工作区」确切所指未确认（面板无此元素）。
