'use strict';
/* ── 状态 ─────────────────────────────────────────────────────────── */
const LS_KEY = 'wb2api.key', LS_THEME = 'wb2api.theme';
let theme = localStorage.getItem(LS_THEME) || 'auto';   // auto | light | dark
let view = 'accounts';
let overviewData = null, cfgLoaded = null, poolOrder = null, lastAccRender = null;
let logPin = true, loginState = null, loginTimer = null;
let refTimer = null;
/* 视图级筛选状态（模块级声明放在文件顶部，避免顶层 go() 早于声明执行时踩 TDZ）。 */
let mdFilter = { q: '', realm: '', cap: '', effort: '', promo: '', sort: 'default' };
let mdAll = [], mdProbes = {}, mdProbeOf = () => undefined;
let mgGroups = [], mgAccts = [], mgEditing = -1;   // 模型组（模型与档位视图）
let reqFilter = { q: '', outcome: '' };
let reqEntries = [];
let usDim = 'account', usCreditDim = 'account', usSort = 'total';
let usageData = null;
let reqRangeState = null; // 请求记录的时间范围（用量页的见 trangeState）

const $ = id => document.getElementById(id);

/* ── 主题 ─────────────────────────────────────────────────────────── */
/* 两态翻转（浅/深），首次访问跟随系统偏好；点击总是切换可见外观，符合直觉。 */
function effTheme() {
  return theme === 'auto' ? (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark') : theme;
}
function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  $('icoTheme').innerHTML = eff === 'light'
    ? '<circle cx="8" cy="8" r="3"/><path d="M8 1v2M8 13v2M1 8h2M13 8h2M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
    : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  $('btnTheme').title = eff === 'light' ? '切换到深色' : '切换到浅色';
}
addEventListener('change', applyTheme);
$('btnTheme').onclick = () => {
  theme = effTheme() === 'light' ? 'dark' : 'light';
  localStorage.setItem(LS_THEME, theme);
  applyTheme();
};
applyTheme();

/* ── 请求 ─────────────────────────────────────────────────────────── */
async function api(path, opts = {}) {
  const h = Object.assign({}, opts.headers || {});
  const k = localStorage.getItem(LS_KEY);
  if (k) h['Authorization'] = 'Bearer ' + k;
  if (opts.body) h['Content-Type'] = 'application/json';
  const r = await fetch('/panel/api/' + path, Object.assign({}, opts, { headers: h }));
  if (r.status === 401) { openKey(); throw new Error('密钥无效或未填写'); }
  const d = await r.json().catch(() => ({}));
  // 错误体两种形态都收：面板 writeErr 的 {error:"..."} 与 OpenAI 形态的
  // {error:{message:"..."}}（trae/qodercn 渠道返回）。
  const msg = (d.error && d.error.message) || d.error || ('HTTP ' + r.status);
  if (!r.ok) throw new Error(msg);
  return d;
}
/* 后台任务结果轮询：配两段式端点（先无参触发拿到 started，再用 collect/refresh
   查询参数取结果）。api() 丢失 HTTP 状态码，这里自带 fetch：409=尚未完成继续等，
   200=返回数据，其他按后端错误消息抛出。扫描/采集按账号分钟级错峰（stagger
   Light 约 1~3 分钟/号），30 分钟兜底超时。 */
async function pollBg(path, timeoutMs) {
  const deadline = Date.now() + (timeoutMs || 30 * 60 * 1000);
  while (Date.now() < deadline) {
    await new Promise(res => setTimeout(res, 5000));
    const h = {};
    const k = localStorage.getItem(LS_KEY);
    if (k) h['Authorization'] = 'Bearer ' + k;
    const r = await fetch('/panel/api/' + path, { headers: h });
    if (r.status === 200) return await r.json();
    if (r.status === 401) { openKey(); throw new Error('密钥无效或未填写'); }
    if (r.status !== 409) {
      const d = await r.json().catch(() => ({}));
      throw new Error(d.error || ('HTTP ' + r.status));
    }
  }
  throw new Error('后台任务超时（30 分钟），请稍后重试');
}
function toast(msg, cls) {
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  $('toasts').appendChild(el);
  setTimeout(() => el.remove(), 3600);
}
// esc 文本/属性双安全转义。不能只用 div.innerHTML（它转义 <>& 但不转义引号），
// 否则字符串拼进 HTML 属性（如 title="uid: ..."）时引号可闭合属性并注入事件处理器。
// 显式替换 5 个字符：& < > " '（& 必须最先，避免二次转义）。
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}
function ago(iso) {
  if (!iso || iso.startsWith('0001-')) return '—';
  const s = (Date.now() - new Date(iso)) / 1000;
  if (s < 0) return '刚刚';
  if (s < 60) return Math.floor(s) + ' 秒前';
  if (s < 3600) return Math.floor(s / 60) + ' 分钟前';
  if (s < 86400) return Math.floor(s / 3600) + ' 小时前';
  return Math.floor(s / 86400) + ' 天前';
}
function dur(sec) {
  sec = Math.max(0, Math.round(sec));
  const h = Math.floor(sec / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  return h ? h + '时' + String(m).padStart(2, '0') + '分' : m ? m + '分' + String(s).padStart(2, '0') + '秒' : s + '秒';
}
function parseAPITime(value) {
  const text = String(value || '');
  if (!text || text.startsWith('0001-')) return 0;
  const ms = Date.parse(text);
  return Number.isFinite(ms) ? ms : 0;
}
function fmtLocalDateTime(ms) {
  const d = new Date(ms);
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}

/* ── 时间范围控件（用量 / 请求记录共用）────────────────────────────────
   预设项：今天 / 近 24 小时 / 近 3 天 / 近 7 天 / 近 30 天 / 全部历史 / 自定义。

   为什么区间一律由前端算好再发：
     - 「今天」必须是**浏览器本地时区**的 00:00 起。服务端时区未必与浏览器一致
       （容器常挂 TZ=Asia/Shanghai，而浏览器可能在任何时区），让服务端算"今天"
       会在跨时区时切错日子。
     - 「自定义」本来就是用户挑的具体时刻，没有任何服务端推导空间。

   滚动预设（近 N 小时/天）则保留 hours 参数：服务端按整点对齐的滚动窗口与旧
   行为逐位一致，前端自己减 N 小时会多算/少算一个边界桶。 */
const TRANGE_PRESETS = [
  ['today', '今天'],
  ['24', '近 24 小时'],
  ['72', '近 3 天'],
  ['168', '近 7 天'],
  ['720', '近 30 天'],
  ['0', '全部历史'],
  ['custom', '自定义…'],
];
const TRANGE_DEFAULT = '72';
const trangeStates = new Map(); // hostId → { preset, from: Date|null, to: Date|null }

// dtLocalValue / dtLocalParse 与 <input type=datetime-local> 的取值格式互转
// （YYYY-MM-DDTHH:mm，本地时区；ES 里"带时间的日期串"按本地解析，正是我们要的）。
function dtLocalValue(d) {
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}
function dtLocalParse(s) {
  if (!s) return null;
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d;
}

// trangeMidnight 今天 00:00（本地时区）。
function trangeMidnight() {
  const d = new Date();
  d.setHours(0, 0, 0, 0);
  return d;
}

function trangeState(id) {
  if (!trangeStates.has(id)) {
    // 「自定义」的初始值给一段有意义的默认：今天 00:00 → 现在。
    trangeStates.set(id, { preset: TRANGE_DEFAULT, from: trangeMidnight(), to: new Date() });
  }
  return trangeStates.get(id);
}

// trangeRender 画出控件骨架（幂等：重复调用会保留当前状态）。
function trangeRender(id) {
  const host = $(id);
  if (!host) return;
  const st = trangeState(id);
  const custom = st.preset === 'custom';
  host.innerHTML =
    '<select class="tr-preset" aria-label="时间范围">' +
    TRANGE_PRESETS.map(([v, label]) =>
      '<option value="' + v + '"' + (v === st.preset ? ' selected' : '') + '>' + esc(label) + '</option>').join('') +
    '</select>' +
    '<span class="tr-custom"' + (custom ? '' : ' hidden') + '>' +
    '<input type="datetime-local" class="tr-from" value="' + esc(st.from ? dtLocalValue(st.from) : '') + '" aria-label="起始时间">' +
    '<span class="tr-sep">→</span>' +
    '<input type="datetime-local" class="tr-to" value="' + esc(st.to ? dtLocalValue(st.to) : '') + '" aria-label="结束时间">' +
    '</span>';
  const preset = host.querySelector('.tr-preset');
  if (preset) preset.onchange = () => {
    st.preset = preset.value;
    // 从别的预设切到自定义时，把区间重置为"今天 00:00 → 现在"，
    // 免得用户上次留下的半年区间被无声沿用。
    if (st.preset === 'custom' && (!st.from || !st.to)) { st.from = trangeMidnight(); st.to = new Date(); }
    trangeRender(id);
    trangeEmit(id);
  };
  const fromEl = host.querySelector('.tr-from');
  const toEl = host.querySelector('.tr-to');
  const readCustom = () => {
    st.from = dtLocalParse(fromEl.value);
    st.to = dtLocalParse(toEl.value);
    // 起止颠倒就地标红（不静默纠正：用户可能正输到一半）。
    const bad = st.from && st.to && st.from > st.to;
    fromEl.classList.toggle('tr-bad', !!bad);
    toEl.classList.toggle('tr-bad', !!bad);
    if (bad) return;
    trangeEmit(id);
  };
  if (fromEl) fromEl.onchange = readCustom;
  if (toEl) toEl.onchange = readCustom;
}

const trangeHandlers = new Map();
// trangeBind 渲染控件并登记变化回调。**不**在绑定时触发回调：各视图的首次加载
// 由 go() 统一驱动，这里再触发一次会让打开页面时打两遍接口。
function trangeBind(id, onChange, preset) {
  trangeHandlers.set(id, onChange);
  if (preset) trangeState(id).preset = preset;
  trangeRender(id);
}
function trangeEmit(id) {
  const fn = trangeHandlers.get(id);
  if (fn) fn();
}

// trangeQuery 把当前选择翻译成查询参数。
//   rolling=true  → 滚动预设发 hours（服务端整点对齐），今天/自定义发 from/to
//   rolling=false → 一律发 from/to（归档是线性日志，前端算区间更直观）
// 「全部历史」两者都不发。
function trangeQuery(id, rolling) {
  const st = trangeState(id);
  const q = new URLSearchParams();
  const sec = d => Math.floor(d.getTime() / 1000);
  if (st.preset === 'custom') {
    if (st.from) q.set('from', sec(st.from));
    if (st.to) q.set('to', sec(st.to));
    return q;
  }
  if (st.preset === 'today') {
    q.set('from', sec(trangeMidnight()));
    return q;
  }
  // 全部历史：滚动端点（用量）必须**显式**传 hours=0。
  //
  // 后端对「什么都不给」的缺省是 72 小时（见 panel.go 的说明：
  // 「都不给：等同于 hours=72（保持旧调用方行为）」），所以这里返回空 query 会被
  // 当成「近 3 天」—— 正是 issue #121 报的现象：选了「全部历史」，数字却和
  // 「近 3 天」一模一样。
  //
  // 非滚动端点（请求记录）没有缺省窗口：不传 from/to 即"不限起点"，保持空 query。
  if (st.preset === '0') {
    if (rolling) q.set('hours', '0');
    return q;
  }
  if (rolling) { q.set('hours', st.preset); return q; }
  q.set('from', sec(new Date(Date.now() - Number(st.preset) * 3600 * 1000)));
  return q;
}

// trangeLabel 人读口径，用于「用量总览」右上角这类需要回显区间的位置。
function trangeLabel(id) {
  const st = trangeState(id);
  const found = TRANGE_PRESETS.find(p => p[0] === st.preset);
  if (st.preset !== 'custom') return found ? found[1] : '';
  if (!st.from && !st.to) return '自定义';
  const f = d => d ? (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0') + ' ' +
    String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0') : '…';
  return f(st.from) + ' → ' + f(st.to);
}
function rateLimitMeta(row, now) {
  const model = String(row && row.model || '未知模型');
  const kind = String(row && row.kind || 'rate_limit');
  const resetAt = parseAPITime(row && row.reset_at);
  const until = parseAPITime(row && row.until);
  const deadline = resetAt || until;
  const remaining = deadline > now ? Math.round((deadline - now) / 1000) : 0;
  if (kind === 'model_unavailable') {
    return {
      model,
      kind,
      detail: remaining ? '预计 ' + dur(remaining) + ' 后重试' : '等待重新探测',
      title: model + '\n模型当前不可用' + (deadline ? '\n最早重试：' + fmtLocalDateTime(deadline) : ''),
    };
  }
  let detail = resetAt
    ? '预计 ' + fmtLocalDateTime(resetAt) + ' 解封' + (remaining ? '（剩余 ' + dur(remaining) + '）' : '')
    : (until ? '预计 ' + fmtLocalDateTime(until) + ' 恢复（剩余 ' + dur(remaining) + '）' : '预计解封时间未知');
  const title = [model, resetAt ? '上游重置：' + fmtLocalDateTime(resetAt) : '上游重置：时间未知'];
  if (until && resetAt && until < resetAt) {
    detail += ' · 网关最快 ' + dur(Math.max(0, Math.round((until - now) / 1000))) + ' 后重试';
    title.push('网关最早重试：' + fmtLocalDateTime(until));
  }
  return { model, kind, detail, title: title.join('\n') };
}
function rateLimitRowsHtml(rows, now) {
  const list = Array.isArray(rows) ? rows.filter(row => row && row.model) : [];
  if (!list.length) return '';
  return '<div class="rate-limits">' + list.map(row => {
    const m = rateLimitMeta(row, now);
    return '<div class="rate-limit ' + (m.kind === 'model_unavailable' ? 'model-unavailable' : '') +
      '" title="' + esc(m.title) + '"><b>' + esc(m.model) + '</b><span>' + esc(m.detail) + '</span></div>';
  }).join('') + '</div>';
}

function formatTokenCount(tokens) {
  if (tokens == null || tokens === '') return '—';
  const n = Number(tokens);
  if (!Number.isFinite(n) || n < 0) return '—';
  if (n < 1000) return String(Math.round(n));
  const units = [['k', 1e3], ['m', 1e6], ['b', 1e9]];
  let unit = units[0];
  for (const candidate of units) {
    if (n >= candidate[1]) unit = candidate;
  }
  let value = n / unit[1];
  let rounded = Number(value.toFixed(1));
  // 999999 → 1m，而不是 1000k；四舍五入后自动升级单位。
  const next = units[units.indexOf(unit) + 1];
  if (next && rounded >= 1000) {
    unit = next;
    value = n / unit[1];
    rounded = Number(value.toFixed(1));
  }
  return rounded + unit[0];
}

function formatLatency(ms) {
  if (ms == null || ms === '') return '—';
  const n = Number(ms);
  if (!Number.isFinite(n) || n <= 0) return '—';
  return n < 1000 ? Math.round(n) + 'ms' : (n / 1000).toFixed(1).replace(/\.0$/, '') + 's';
}
function formatRate(rate) {
  if (rate == null || rate === '') return '—';
  const n = Number(rate);
  if (!Number.isFinite(n) || n < 0) return '—';
  return n.toFixed(1) + 'tok/s';
}

/* ── 密钥门 ───────────────────────────────────────────────────────── */
function openKey() { $('keyVeil').classList.add('on'); setTimeout(() => $('keyInput').focus(), 60); }
$('btnKey').onclick = async () => {
  const v = $('keyInput').value.trim();
  if (!v) return;
  localStorage.setItem(LS_KEY, v);
  try {
    await api('overview');
    $('keyErr').hidden = true;
    $('keyVeil').classList.remove('on');
    start();
  } catch (e) { $('keyErr').hidden = false; }
};
$('keyInput').addEventListener('keydown', e => { if (e.key === 'Enter') $('btnKey').click(); });

/* ── 路由 ─────────────────────────────────────────────────────────── */
/* 积分包明细共享缓存：「积分构成」视图与首页「积分到期提醒」卡片共用同一份
   /panel/api/packages 数据（逐账号实时查上游，能省一次是一次）。声明在路由区
   是因为 go() 的初始调用就会触发首页卡片的渲染，必须先于它就位。 */
let lastPackages = null;
let lastPackagesAt = 0;
let expFetching = false;                       // 到期卡片在途标记（防重复打上游）
const EXP_FRESH_MS = 2 * 60 * 1000;            // 缓存新鲜窗口：2 分钟内复用

const TITLES = { accounts: '腾讯渠道', trae: '字节渠道', cosy: '阿里渠道', hw: '华为渠道', other: '其他渠道', apichan: 'API 渠道', usage: '用量', packages: '积分构成', taskscenter: '任务中心', models: '模型与档位', config: '配置', logs: '运行日志' };
function go(v) {
  view = v;
  document.querySelectorAll('.view').forEach(s => s.hidden = s.id !== 'view-' + v);
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  if (v === 'models' && !$('mdBody').children.length) loadModels();
  if (v === 'models') loadModelGroups();
  if (v === 'config') loadConfig();
  if (v === 'logs') loadLogs();
  if (v === 'usage') loadUsage();
  if (v === 'packages') loadPackages();
  if (v === 'trae') loadTrae();
  if (v === 'cosy') loadCosy();
  if (v === 'hw') loadHw();
  if (v === 'other') loadOther();
  if (v === 'apichan') loadApiChan();
  // 到期提醒卡片不再「打开账号池就自动查」：逐账号实时查上游，账号一多打开面板
  // 就卡死。数据只由卡片上的「检查」按钮显式触发；卡片初始隐藏。
  if (v === 'taskscenter') reattachQueueView();
}
document.querySelectorAll('.nav a').forEach(a => a.onclick = e => { e.preventDefault(); go(a.dataset.view); history.replaceState(null, '', '#' + a.dataset.view); });
/* 首次进入延到本轮脚本求值之后再 go()。
   原因：go() 会同步触发视图的数据加载（loadUsage/loadLogs/loadPackages…），而这些
   函数读到的模块级 let/const（usageRateWarmAt、PK_* 等）在文件后半段才初始化——
   直接深链 #usage / #packages 打开页面时会踩 TDZ（"Cannot access 'x' before
   initialization"），表现为该页永远显示"读取失败"，而点导航进去一切正常。
   延迟 0ms 让整份脚本先求值完，是修这一类问题最省事也最不容易再犯的办法。 */
setTimeout(() => {
  const hash = (location.hash || '#accounts').slice(1);
  go(hash in TITLES ? hash : 'accounts');
}, 0);

/* ── 账号池 ───────────────────────────────────────────────────────── */
// expWindowSumsByUID 从 lastPackages（积分构成/到期卡片共享缓存）提取每账号在
// 指定小时窗口内到期的积分合计（未到期批次按到期日折算：批次到期日落在
// [今天, 今天+winDays] 即计入——上游按天粒度扣包，窗口近似到天）。账号池表格的
// 「24h/48h到期」列与 FEFO 展示排序共用；缓存不存在（本次会话没查过到期）时
// count=0，展示保持后端原序——不自动触发上游查询（逐账号实时查很重，保持到期
// 卡片的按需查询策略）。
function expWindowSumsByUID(winHours) {
  const byUID = {};
  let count = 0;
  if (lastPackages) {
    const today = new Date(); today.setHours(0, 0, 0, 0);
    const winDays = Math.floor(winHours / 24); // 24h→1 天、48h→2 天（天粒度批次）
    for (const a of lastPackages.accounts || []) {
      if (a.error) continue;
      const bs = expBatches(a.packages).filter(b => {
        const d = expDaysLeft(b.date, today);
        return d >= 0 && d <= winDays;
      });
      if (bs.length) { byUID[a.uid] = bs.reduce((s, b) => s + b.remain, 0); count++; }
    }
  }
  return { byUID, count };
}

// earliestExpiryByUID 从 lastPackages 提取每账号最早未到期批次日期，FEFO 展示
// 排序用（「24h/48h到期」两列只显示量，排序仍按最早到期先后——与上游扣包顺序同源）。
function earliestExpiryByUID() {
  const byUID = {};
  let count = 0;
  if (lastPackages) {
    const today = new Date(); today.setHours(0, 0, 0, 0);
    for (const a of lastPackages.accounts || []) {
      if (a.error) continue;
      const bs = expBatches(a.packages).filter(b => expDaysLeft(b.date, today) >= 0);
      if (bs.length) { byUID[a.uid] = bs[0].date; count++; }
    }
  }
  return { byUID, count };
}

function renderAccounts(list) {
  const tb = $('accBody');
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="11"><div class="empty"><div class="big">账号池是空的</div>点击右上角「添加账号」，用浏览器登录一个 WorkBuddy 账号</div></td></tr>';
    return;
  }
  // 展示顺序（与使用顺序同源）：① 手工使用顺序（poolOrder 非空，↑↓ 维护，选号
  // 按此优先）② FEFO——最早到期批次升序（上游扣包按失效时刻先后，最先到期的
  // 最该先用），需要到期缓存数据，无数据保持后端原序。未覆盖/无到期的账号垫底，
  // 保持原相对序（稳定排序）。
  list = list.slice();
  const exp = earliestExpiryByUID();
  const exp24 = expWindowSumsByUID(24);
  const exp48 = expWindowSumsByUID(48);
  // 到期数据源：后端 Status 透出的包快照派生值（s.exp_24h / s.exp_48h /
  // s.earliest_expiry_day：每日拉取写入 + 每次消耗实时 FEFO 扣减 + 落盘防重启，
  // 实时准确）优先；无快照（旧后端/快照未建）回退 lastPackages 缓存（到期卡片
  // 显式检查后才有数据）。有快照时 exp_24h/exp_48h 因 omitempty 零值缺席按 0 计。
  const hasPkgs = s => !!s.earliest_expiry_day;
  const v24Of = s => (hasPkgs(s) ? (s.exp_24h || 0) : exp24.byUID[s.uid]);
  const v48Of = s => (hasPkgs(s) ? (s.exp_48h || 0) : exp48.byUID[s.uid]);
  const expKeyOf = s => (hasPkgs(s) ? s.earliest_expiry_day : exp.byUID[s.uid]);
  const hasExpData = list.some(hasPkgs) || exp.count > 0;
  if (poolOrder) {
    const idx = new Map(poolOrder.map((u, i) => [u, i]));
    const base = poolOrder.length;
    list.sort((x, y) => (idx.has(x.uid) ? idx.get(x.uid) : base) - (idx.has(y.uid) ? idx.get(y.uid) : base));
  } else if (hasExpData) {
    list.sort((x, y) => {
      const dx = expKeyOf(x), dy = expKeyOf(y);
      if (dx === dy) return 0;
      if (!dx) return 1;
      if (!dy) return -1;
      return dx < dy ? -1 : 1;
    });
  }
  lastAccRender = list;
  // 有总额度（credits_total）→ 进度条按自身 剩余/总额 百分比；旧数据无总额 → 退回池内最高=100%
  const maxCred = Math.max(1, ...list.map(s => s.credits || 0));
  tb.innerHTML = list.map(s => {
    const bl = (new Date(s.breaker_until || 0) - Date.now()) / 1000;
    const dg = (new Date(s.degrade_until || 0) - Date.now()) / 1000;
    const cool = Math.max(s.cool_remaining_sec || 0, bl > 0 ? bl : 0, dg > 0 ? dg : 0);
    let cls = '', tag;
    if (s.disabled) { cls = 'off'; tag = '<span class="tag bad">已禁用</span>'; }
    else if (s.paused) { cls = 'off'; tag = '<span class="tag warn">已暂停选号</span>'; }
    else if (cool > 0) {
      cls = 'cool';
      const kind = bl > Math.max(s.cool_remaining_sec || 0, dg > 0 ? dg : 0) ? '熔断'
        : (dg > (s.cool_remaining_sec || 0) ? '连败降权' : (s.cool_kind === 'hard_credit' ? '积分冷却' : '限流冷却'));
      tag = '<span class="tag warn">' + kind + ' · ' + dur(cool) + '</span>';
    } else tag = '<span class="tag ok">可用</span>' + (s.in_flight ? '' : '');
    const note = s.reason ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' + esc(s.reason) + '</div>' : '';
    const rateLimits = rateLimitRowsHtml(s.rate_limited_models, Date.now());
    const short = s.uid.length > 16 ? s.uid.slice(0, 16) + '…' : s.uid;
    // 企业版不限量：上游 limitNum == -1，网关以 credits_total=-1 透出（见 upstream
    // enterpriseUnlimitedTotal）。此时剩余额度不参与展示，直接标「不限」。
    const unlimited = s.credits_total === -1;
    const cred = unlimited ? '不限'
      : (s.credits == null ? '—' : (s.credits_total > 0 ? s.credits + '<span class="of">/' + s.credits_total + '</span>' : String(s.credits)));
    const pct = unlimited ? 100
      : (s.credits_total > 0
        ? Math.min(100, Math.round((s.credits || 0) / s.credits_total * 100))
        : Math.round((s.credits || 0) / maxCred * 100));
    // 成本台账 tooltip（model_costs）：每模型实测单价（≤0 = 实测免费），运维据此
    // 看「为什么总选它」——免费号垄断 / 单价排序一眼可见。
    let credTip;
    if (unlimited) credTip = '企业版不限量（上游 limitNum=-1）';
    else if (s.credits_total > 0) {
      credTip = (s.enterprise ? '企业版剩余额度 ' : '剩余 ')
        + s.credits + ' / ' + (s.enterprise ? '分配 ' : '总额 ') + s.credits_total + '（' + pct + '%）';
    } else credTip = '积分（相对池内最高）';
    const costs = (s.model_costs || []).filter(c => c.model);
    if (costs.length) {
      credTip += '\n实测单价（credits/1K）：\n' + costs.map(c =>
        '  ' + c.model + '：' + (c.cost_per_1k <= 0 ? '免费' : c.cost_per_1k)).join('\n');
    }
    const frozen = s.disabled || cool > 0;
    const tu = s.token_usage || {};
    const req = tu.request_count || 0;
    const totalTok = formatTokenCount(tu.total_tokens);
    const totalTokUnit = totalTok === '—' ? '' : '<em>tok</em>';
    const latency = formatLatency(tu.last_latency_ms);
    const rate = formatRate(tu.last_tokens_per_second);
    const usageTitle = '最近一次：' + req + ' 次 / ' + totalTok + ' / 延迟 ' + latency + ' / ' + rate;
    // 24h/48h 到期积分列：窗口内作废的积分量（天粒度近似）。数据源见上方
    // v24Of/v48Of（后端包快照派生值优先，lastPackages 缓存回退）。「24h」列含
    // 当天到期批次；FEFO 排序仍按最早到期先后（exp 列的 title 保留日期）。
    const v24 = v24Of(s), v48 = v48Of(s);
    const expDate = expKeyOf(s);
    const noData = v24 == null && v48 == null && !expDate;
    const winCell = (v, hours) => '<td class="num"' +
      (v > 0 ? ' style="color:var(--warn);font-weight:600"' : ' style="color:var(--ink-3)"') +
      ' title="' + (v > 0 ? hours + ' 小时内到期积分合计' : (noData ? '无到期数据（点「积分到期提醒」的检查后显示）' : hours + ' 小时内无到期积分')) + '">' +
      (v > 0 ? fmtTok(v) : (noData ? '—' : '0')) + '</td>';
    const expCell = '<td class="num" title="' + (expDate ? '最早未到期批次 ' + esc(expDate) + '（FEFO 排序依据，上游按失效先后优先扣减）' : '无到期数据') + '"' +
      (expDate ? '' : ' style="color:var(--ink-3)"') + '>' + (expDate ? esc(expDate.slice(5)) : '—') + '</td>';
    return '<tr class="' + cls + '" title="uid: ' + esc(s.uid) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td class="who"><div class="nm">' + (s.nickname ? esc(s.nickname) : '<span style="color:var(--ink-3)">未命名</span>') + (s.realm === 'global' ? ' <span class="realm-tag">国际版</span>' : '') + (s.enterprise ? ' <span class="realm-tag">企业版</span>' : '') + '</div><div class="id">' + esc(short) + '</div></td>' +
      '<td>' + tag + note + rateLimits + '</td>' +
      '<td class="cred" title="' + esc(credTip) + '"><div class="n">' + cred + '</div><div class="bar"><i style="width:' + pct + '%"></i></div></td>' +
      '<td class="num">' + (s.success_count || 0) + ' <span style="color:var(--ink-3)">/</span> <span style="color:var(--bad)">' + (s.err_total || 0) + '</span></td>' +
      '<td class="num">' + (s.in_flight || 0) + '</td>' +
      '<td class="num usage-cell" title="' + esc(usageTitle) + '"><span class="usage-line" aria-label="' + esc(usageTitle) + '">' +
        '<span class="usage-item usage-count"><b>' + req + '</b><em>次</em></span>' +
        '<span class="usage-item usage-total"><b>' + totalTok + '</b>' + totalTokUnit + '</span>' +
        '<span class="usage-item usage-latency"><b>' + latency + '</b></span>' +
        '<span class="usage-item usage-rate"><b>' + rate + '</b></span>' +
      '</span></td>' +
      winCell(v24, 24) +
      winCell(v48, 48) +
      expCell +
      '<td class="acts">' +
        '<button class="xs ghost" data-a="moveup" data-u="' + esc(s.uid) + '" title="上移：更早被使用（顺序即使用优先级）">↑</button>' +
        '<button class="xs ghost" data-a="movedn" data-u="' + esc(s.uid) + '" title="下移：更晚被使用">↓</button>' +
        // 企业版无个人成长体系（签到 400「企业账号不支持该操作」/ 成长任务 403）：
        // 不渲染「签到」「任务」按钮，只留「额度」——点它走 /balance，企业额度由
        // upstream 的 get-enterprise-user-usage 口径填充。
        (s.enterprise ? '' :
          '<button class="xs ghost" data-a="checkin" data-u="' + esc(s.uid) + '"' + (s.checkin_done ? ' title="今日已签到；点击可重新签到并刷新余额"' : '') + '>' + (s.checkin_done ? '已签' : '签到') + '</button>') +
        '<button class="xs ghost" data-a="balance" data-u="' + esc(s.uid) + '"' + (s.enterprise ? ' title="刷新企业版已分配额度（上游 get-enterprise-user-usage）"' : '') + '>' + (s.enterprise ? '额度' : '余额') + '</button>' +
        (s.enterprise ? '' :
          '<button class="xs ghost" data-a="tasks" data-u="' + esc(s.uid) + '">任务</button>') +
        (frozen ? '<button class="xs primary" data-a="revive" data-u="' + esc(s.uid) + '">解冻</button>'
                : (s.paused ? '<button class="xs primary" data-a="resume" data-u="' + esc(s.uid) + '">恢复选号</button>'
                            : '<button class="xs ghost" data-a="pause" data-u="' + esc(s.uid) + '" title="' + (s.enterprise ? '退出选号，但照常保活 / 刷新额度' : '退出选号，但照常签到 / 活跃上报 / 保活 / 刷新余额') + '">暂停选号</button>')) +
        (s.disabled ? '' : '<button class="xs ghost" data-a="disable" data-u="' + esc(s.uid) + '">禁用</button>') +
        '<button class="xs ghost danger" data-a="remove" data-u="' + esc(s.uid) + '">移除</button>' +
      '</td></tr>';
  }).join('');
}

// renderModelLocks 模型锁池：哪些模型不能用、锁了几个号、还要锁多久。
// 后端 model_locks 已按「整池不可用 → 没号可用 → 部分限流」排好序，这里只做展示。
function renderModelLocks(rows) {
  const tb = $('mlBody');
  if (!tb) return;
  const note = $('mlNote');
  if (!rows || !rows.length) {
    tb.innerHTML = '<tr><td colspan="8"><div class="empty">当前没有模型级限流 —— 所有模型均可选</div></td></tr>';
    if (note) note.textContent = '';
    return;
  }
  const STATE = { locked: ['bad', '整池不可用'], starved: ['warn', '没号可用'], partial: ['warn', '部分限流'] };
  const left = iso => {
    const ms = parseAPITime(iso);
    return ms ? dur(Math.max(0, Math.round((ms - Date.now()) / 1000))) : '—';
  };
  tb.innerHTML = rows.map(r => {
    const st = STATE[r.state] || ['mute', r.state || '—'];
    const realm = r.realm === 'global' ? '国际版' : '国内版';
    return '<tr>' +
      '<td>' + esc(r.model) + '</td>' +
      '<td><span class="realm-tag">' + realm + '</span></td>' +
      '<td><span class="tag ' + st[0] + '">' + st[1] + '</span></td>' +
      '<td class="num">' + (r.servable || 0) + ' / ' + (r.total || 0) + '</td>' +
      '<td class="num">' + (r.locked || 0) + '</td>' +
      '<td class="num">' + left(r.unlock_at || r.fully_unlock_at) + '</td>' +
      '<td class="num">' + left(r.fully_unlock_at) + '</td>' +
      '<td>' + (r.reason ? '<div class="note">' + esc(r.reason) + '</div>' : '—') + '</td>' +
      '</tr>';
  }).join('');
  if (note) {
    const bad = rows.filter(r => r.state === 'locked' || r.state === 'starved').length;
    note.textContent = bad ? bad + ' 个模型整池不可用' : rows.length + ' 个模型部分限流';
  }
}

async function loadOverview(quiet) {
  try {
    const d = await api('overview');
    overviewData = d;
    $('sTotal').textContent = d.total;
    $('sHealthy').textContent = d.healthy;
    $('sCooling').textContent = d.cooling;
    $('sDisabled').textContent = d.disabled;
    // 暂停选号单列（issue #125）：它只关选号、照常签到保活，与禁用是两种状态。
    if ($('sPaused')) $('sPaused').textContent = d.paused == null ? '-' : d.paused;
    const remSum = (d.accounts || []).reduce((a, s) => a + (s.credits || 0), 0);
  const totSum = (d.accounts || []).reduce((a, s) => a + (s.credits_total || 0), 0);
  $('sCredits').textContent = totSum > 0 ? remSum + ' / ' + totSum : remSum;
    $('navSub').textContent = 'v' + d.version;
    $('navVer').textContent = 'v' + d.version;
    $('navRedis').textContent = d.redis_mode === 'upstash' ? 'Redis 镜像' : '本地内存';
    $('navState').textContent = d.healthy > 0 ? '服务正常' : (d.total ? '无可用账号' : '待添加账号');
    const p = $('navPulse');
    p.className = 'pulse' + (d.healthy > 0 ? '' : (d.total ? ' warn' : ' bad'));
    // poolOrder 先取值再渲染：展示排序/提示/按钮都依赖本次最新的手工顺序。
    poolOrder = (d.account_order && d.account_order.length) ? d.account_order : null;
    $('accNote').textContent = (d.in_flight_full ? d.in_flight_full + ' 个账号在途占满' + (poolOrder ? ' · ' : '') : '') +
      (poolOrder ? '手工使用顺序生效中（选号按面板顺序优先）' : '');
    if ($('btnAutoOrder')) $('btnAutoOrder').hidden = !poolOrder;
    const up = Math.floor(d.uptime_sec);
    $('subMeta').textContent = '运行 ' + (up >= 86400 ? Math.floor(up / 86400) + ' 天 ' : '') + Math.floor(up % 86400 / 3600) + ' 时 ' + Math.floor(up % 3600 / 60) + ' 分';
    renderAccounts(d.accounts || []);
    renderModelLocks(d.model_locks);
  } catch (e) { if (!quiet) toast(e.message, 'err'); }
}

$('accBody').addEventListener('click', async ev => {
  const b = ev.target.closest('button[data-a]');
  if (!b) return;
  const u = b.dataset.u, a = b.dataset.a;
  if (a === 'remove' && !confirm('移除账号将删除池状态与 auths/ 下的凭证文件，且不可恢复。确认移除？')) return;
  if (a === 'disable' && !confirm('禁用后该账号不再参与选号（保号任务默认也跳过），需手动解冻才能恢复。若只是想临时让位、仍要保号，请改用「暂停选号」。确认禁用？')) return;
  b.disabled = true;
  try {
    if (a === 'checkin') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/checkin', { method: 'POST' });
      toast('签到完成' + (r.credits != null ? '，积分 ' + r.credits + (r.credits_total > 0 ? '/' + r.credits_total : '') : '') + (r.checkin_message ? '（' + r.checkin_message + '）' : ''), 'ok');
    } else if (a === 'balance') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/balance', { method: 'POST' });
      toast('余额已更新：' + r.credits + (r.credits_total > 0 ? ' / ' + r.credits_total : ''), 'ok');
    } else if (a === 'moveup' || a === 'movedn') {
      // 手工使用顺序：↑↓ 即时保存（config pool.account_order 持久化 + 选号热生效）。
      // 基线语义：首次点击时以「当前展示顺序」为起点微调（FEFO 已排好的样子就是
      // 用户看到的样子），而不是从后端原始顺序开始跳变。
      if (!poolOrder) poolOrder = (lastAccRender || []).map(s => s.uid);
      const i = poolOrder.indexOf(u), j = i + (a === 'moveup' ? -1 : 1);
      if (i < 0 || j < 0 || j >= poolOrder.length) return;
      const tmp = poolOrder[i]; poolOrder[i] = poolOrder[j]; poolOrder[j] = tmp;
      await api('config', { method: 'POST', body: JSON.stringify({ pool: { account_order: poolOrder } }) });
      toast('使用顺序已保存：选号按面板顺序优先（排前者先用）', 'ok');
      // 顺序刷新交给本层 finally 的 loadOverview(true)（重拉 overview → 按 poolOrder 重排）。
      return;
    } else if (a === 'revive') {
      await api('accounts/' + encodeURIComponent(u) + '/revive', { method: 'POST' });
      toast('已解冻', 'ok');
    } else if (a === 'disable') {
      await api('accounts/' + encodeURIComponent(u) + '/disable', { method: 'POST' });
      toast('已禁用', 'ok');
    } else if (a === 'pause') {
      await api('accounts/' + encodeURIComponent(u) + '/pause', { method: 'POST' });
      toast('已暂停选号（签到 / 保活照常）', 'ok');
    } else if (a === 'resume') {
      await api('accounts/' + encodeURIComponent(u) + '/resume', { method: 'POST' });
      toast('已恢复选号', 'ok');
    } else if (a === 'tasks') {
      openTasks(u);
    } else if (a === 'remove') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/remove', { method: 'POST' });
      toast(r.file_error ? '已移除（凭证文件删除失败：' + r.file_error + '）' : '已移除', 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
  finally { b.disabled = false; loadOverview(true); }
});

$('btnCheckinAll').onclick = async () => {
  try { await api('checkin_all', { method: 'POST' }); toast('全部签到已开始，结果见日志', 'ok'); }
  catch (e) { toast('全部签到未发起：' + e.message, 'err'); }
};
$('btnKeepaliveAll').onclick = async () => {
  try { await api('keepalive_all', { method: 'POST' }); toast('全部保活已开始，结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};
$('btnTravelAll').onclick = async () => {
  try { await api('travel_all', { method: 'POST' }); toast('旅行巡检已开始（含领养链路），结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};
$('btnActivityAll').onclick = async () => {
  try { await api('activity_all', { method: 'POST' }); toast('活跃上报已开始，结果见日志', 'ok'); }
  catch (e) { toast(e.message, 'err'); }
};

// 恢复自动排序：清空手工使用顺序（config pool.account_order 置空 + 选号回加权随机），
// 展示回到 FEFO（最早到期升序，有到期缓存时）。
if ($('btnAutoOrder')) $('btnAutoOrder').onclick = async () => {
  try {
    await api('config', { method: 'POST', body: JSON.stringify({ pool: { account_order: [] } }) });
    poolOrder = null;
    toast('已恢复自动模式：展示按最早到期排序，选号回加权随机 + 快过期硬优先', 'ok');
    // FEFO 展示依赖到期批次数据（lastPackages）：本次会话没查过到期时缓存为空，
    // 表格会保持后端原序——按钮承诺的「按最早到期排序」不兑现，观感即「排序反了/
    // 没反应」（原序第一恰好可能是到期最远的号）。缓存缺失/过期时主动查一次
    // （与到期卡片「检查」同源同重），等数据回来再重拉 overview 让 FEFO 生效。
    if (!lastPackages || Date.now() - lastPackagesAt > EXP_FRESH_MS) await loadExpiry(true);
    loadOverview(true);
  } catch (e) { toast(e.message, 'err'); }
};

/* ── 模型 ─────────────────────────────────────────────────────────── */
/* 实测上限标注：scripts/probe_max_tokens.py --panel-out 写入探测结果，
   /panel/api/model_probes 只读透传。探测键带域前缀（cn:glm-5.2），模型表
   显示裸名，按「精确命中或 :后缀」关联。无数据时本列退回上游声称值。 */
function fmtK(n) { n = Number(n || 0); return n >= 1000 ? Math.round(n / 1000) + 'K' : String(n); }
function probeDays(ts) {
  if (!ts) return null;
  const t = new Date(String(ts).replace(' ', 'T'));
  const d = (Date.now() - t.getTime()) / 86400000;
  return isNaN(d) ? null : Math.floor(d);
}
function outCell(m, pr) {
  if (!pr) return '<td class="num">' + (m.max_output_tokens ? fmtK(m.max_output_tokens) : '—') + '</td>';
  const tip = '声称 ' + (pr.claimed ? fmtK(pr.claimed) : '?') + ' · 实测 ' + (pr.measured ? fmtK(pr.measured) : '?') +
    (pr.note ? ' · ' + pr.note : '') + (pr.tested_at ? ' · 探测于 ' + pr.tested_at : '');
  const days = probeDays(pr.tested_at);
  const stale = days !== null && days > 30 ? ' · ' + days + ' 天前' : '';
  if (pr.verdict === 'clamped' && pr.measured) {
    if (pr.claimed && pr.measured < pr.claimed) {
      const x = pr.claimed / pr.measured;
      const xs = (x >= 10 ? Math.round(x) : Math.round(x * 10) / 10) + '×';
      return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--warn);font-weight:600">' +
        fmtK(pr.measured) + ' ⚠</span><div class="note">钳制 ' + xs + stale + '</div></td>';
    }
    return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ok)">' + fmtK(pr.measured) +
      (pr.claimed && pr.measured > pr.claimed ? ' ↑' : ' ✓') + '</span></td>';
  }
  if (pr.verdict === 'at_least' && pr.measured)
    return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ink-3)">≥' + fmtK(pr.measured) + '</span></td>';
  return '<td class="num" title="' + esc(tip) + '"><span style="color:var(--ink-3)">?</span><div class="note">未测出' + stale + '</div></td>';
}

/* rateCell 倍率列：牌价 vs 生效价。上游 credits 是牌价（转正后基准倍率），
   modelPromotions 给当前生效折扣（限时免费 factor=0 / 夜间五折 0.5 等）——
   WorkBuddy 客户端显示的正是生效价。有折扣：生效价大字 + 标签 + 划线牌价，
   悬停带时段说明；无 factor 只有标签（错峰类）：牌价 + 标签。 */
function rateCell(m) {
  const tip = m.promo_note ? ' title="' + esc(m.promo_note) + '"' : '';
  if (m.promo_factor != null && m.promo_credits) {
    const base = m.credits ? ' <s style="color:var(--ink-3);font-size:11.5px">' + esc(m.credits) + '</s>' : '';
    const label = m.promo_label ? ' <span class="tag ok">' + esc(m.promo_label) + '</span>' : '';
    return '<span' + tip + ' style="cursor:help"><b>' + esc(m.promo_credits) + '</b>' + label + base + '</span>';
  }
  if (m.promo_label) {
    return '<span' + tip + ' style="cursor:help">' + (m.credits ? esc(m.credits) : '—') +
      ' <span class="tag warn">' + esc(m.promo_label) + '</span></span>';
  }
  return m.credits ? esc(m.credits) : '—';
}

async function loadModels() {
  const tb = $('mdBody');
  tb.innerHTML = '<tr><td colspan="7"><div class="empty">正在向上游查询…</div></td></tr>';
  try {
    // 探测数据是可选增强：拉取失败不影响模型列表本身
    const [d, pr] = await Promise.all([api('models'), api('model_probes').catch(() => ({}))]);
    mdAll = d.models || [];
    mdProbes = pr.probes || {};
    if (!mdAll.length) {
      tb.innerHTML = '<tr><td colspan="7"><div class="empty">上游未返回模型</div></td></tr>';
      $('mdCount').textContent = '';
      $('mdNote').textContent = '上游未返回模型';
      return;
    }
    // 探测键带域前缀（cn:glm-5.2），模型表显示裸名，按「精确命中或 :后缀」关联。
    const probeKeys = Object.keys(mdProbes);
    mdProbeOf = id => mdProbes[id] || mdProbes[probeKeys.find(k => k.endsWith(':' + id))];
    const hit = mdAll.filter(m => mdProbeOf(m.id)).length;
    $('mdNote').textContent = mdAll.length + ' 个模型 · 已刷新降级缓存' + (hit ? ' · ' + hit + ' 个有实测上限' : '');
    renderModels();
  } catch (e) {
    mdAll = [];
    tb.innerHTML = '<tr><td colspan="7"><div class="empty">' + esc(e.message) + '</div></td></tr>';
    $('mdCount').textContent = '';
  }
}

/* ── 模型筛选（按条件查询）───────────────────────────────────────────
   模型目录一次拉全（几十条），筛选与排序全部在前端完成：改条件零延迟，且不会
   因为调一次筛选就打一次上游——/panel/api/models 是直连上游的实时查询，很贵。
   条件之间是 AND；每个条件为空即不参与判定。 */
// mdRateValue 当前生效的积分倍率数值：优先促销价（限时免费 = 0），无倍率记为
// Infinity 排到最后（排序时"没有价格"不该冒充最便宜）。
function mdRateValue(m) {
  const raw = (m.promo_credits != null && m.promo_credits !== '') ? m.promo_credits : m.credits;
  const n = parseFloat(String(raw == null ? '' : raw).replace(/[^\d.]/g, ''));
  return Number.isFinite(n) ? n : Infinity;
}

// mdSearchText 参与关键字搜索的字段（ID / 展示名 / 厂商 / 描述 / 标签）。
function mdSearchText(m) {
  return [m.id, m.name, m.vendor, m.description, (m.tags || []).join(' ')]
    .filter(Boolean).join(' ').toLowerCase();
}

// mdMatch 单个模型是否满足全部筛选条件。
function mdMatch(m, f) {
  f = f || mdFilter;
  if (f.q) {
    const text = mdSearchText(m);
    // 空格分词后逐个匹配：多关键词是 AND，便于"cn 视觉"这类组合查询。
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  if (f.realm && !String(m.id || '').startsWith(f.realm + ':')) return false;
  if (f.cap === 'tool' && !m.supports_tool_call) return false;
  if (f.cap === 'vision' && !m.supports_images) return false;
  if (f.cap === 'reasoning' && !m.supports_reasoning) return false;
  if (f.cap === 'default' && !m.is_default) return false;
  if (f.effort === 'off') {
    if (!m.can_disable_thinking) return false;
  } else if (f.effort && !(m.supported_efforts || []).includes(f.effort)) {
    return false;
  }
  const factor = m.promo_factor == null ? null : Number(m.promo_factor);
  if (f.promo === 'promo' && factor == null && !m.promo_label) return false;
  if (f.promo === 'free' && !(factor === 0)) return false;
  if (f.promo === 'discount' && !(factor != null && factor > 0)) return false;
  return true;
}

// mdSortList 按当前排序条件返回新数组（不改动入参，保持上游原始顺序可回溯）。
function mdSortList(list, f) {
  f = f || mdFilter;
  const out = list.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  if (f.sort === 'rate') out.sort((a, b) => mdRateValue(a) - mdRateValue(b));
  else if (f.sort === 'context') out.sort((a, b) => num(b.context_length) - num(a.context_length));
  else if (f.sort === 'output') out.sort((a, b) => num(b.max_output_tokens) - num(a.max_output_tokens));
  else if (f.sort === 'name') out.sort((a, b) => String(a.id || '').localeCompare(String(b.id || '')));
  return out;
}

// mdRowHtml 单个模型行（纯渲染，便于独立测试）。
function mdRowHtml(m, pr) {
  const eff = (m.supported_efforts || []).slice();
  if (m.can_disable_thinking && eff.length && !eff.includes('off')) eff.push('off（可关）');
  const effs = eff.length ? eff.map(e => '<span class="tag warn">' + esc(e) + '</span>').join(' ')
    : '<span style="color:var(--ink-3);font-size:12.5px">' + (m.supports_reasoning ? '固定档 · 默认 ' + esc(m.default_effort || '?') : '不支持思考') + '</span>';
  // 能力徽标：默认模型 / 工具调用 / 视觉 / 纯推理 / 图像生成（上游目录全字段透出，缺失不显示）
  const caps = [];
  if (m.image_generation) caps.push('<span class="tag ok">图像</span>');
  if (m.is_default) caps.push('<span class="tag ok">默认</span>');
  if (m.supports_tool_call) caps.push('<span class="tag warn">工具</span>');
  if (m.supports_images) caps.push('<span class="tag warn">视觉</span>');
  if (m.supports_reasoning && !m.can_disable_thinking) caps.push('<span class="tag warn">思考常开</span>');
  const capHtml = caps.length ? '<div class="id" style="margin-top:2px">' + caps.join(' ') + '</div>' : '';
  const tip = m.description ? ' title="' + esc(m.description) + '"' : '';
  return '<tr><td class="mark" aria-hidden="true"><i></i></td><td class="who"' + tip + '><div class="nm">' + esc(m.id) + '</div><div class="id">' + esc(m.name || '') + '</div>' + capHtml + '</td>' +
    '<td class="num">' + rateCell(m) + '</td>' +
    '<td>' + (m.default_effort ? '<span class="tag ok">' + esc(m.default_effort) + '</span>' : '<span style="color:var(--ink-3)">—</span>') + '</td>' +
    '<td class="efs" style="white-space:normal">' + effs + '</td>' +
    '<td class="num">' + (m.context_length ? Math.round(m.context_length / 1000) + 'K' : '—') + '</td>' +
    outCell(m, pr) + '</tr>';
}

function renderModels() {
  const tb = $('mdBody');
  const list = mdSortList(mdAll.filter(m => mdMatch(m)));
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="7"><div class="empty">没有符合当前筛选条件的模型</div></td></tr>';
  } else {
    tb.innerHTML = list.map(m => mdRowHtml(m, mdProbeOf(m.id))).join('');
  }
  const filtered = list.length !== mdAll.length;
  $('mdCount').textContent = !mdAll.length ? ''
    : filtered ? '命中 ' + list.length + ' / ' + mdAll.length + ' 个模型'
    : mdAll.length + ' 个模型';
  $('mdCount').className = filtered ? 'note src-off' : 'note';
}

/* ── 模型组（/{组名}/v1 独立路由）─────────────────────────────────────
   组 = { name, models[], accounts[] }：
   - models 顺序即默认模型优先级（客户端 model 缺省/等于组名时按序取第一个未被
     模型级限流的模型）；空 = 组内不限模型。
   - accounts 按序优先；空 = 按账号池既有规则选号（优先免费/低费率/粘性）。
   保存走 POST /panel/api/model_groups：服务端深合并落盘 config.json 并热替换
   注册表，路由立即生效、无需重启。 */
async function loadModelGroups() {
  try {
    const d = await api('model_groups');
    mgGroups = d.groups || [];
    mgAccts = d.accounts || [];
    renderMg();
    $('mgNote').textContent = mgGroups.length ? mgGroups.length + ' 个模型组' : '';
  } catch (e) {
    $('mgNote').textContent = '读取失败：' + esc(e.message);
  }
}

// mgModelLabel 组内模型条目展示："cn:glm-5.3-flash|max" → 模型名 + 档位小标签
//（思考强度后缀，见后端 modelgroup.SplitEffort；无后缀 = 模型默认档）。
function mgModelLabel(raw) {
  const i = raw.lastIndexOf('|');
  if (i < 0) return esc(raw);
  const eff = raw.slice(i + 1).trim();
  if (!eff) return esc(raw.slice(0, i));
  return esc(raw.slice(0, i)) + ' <span class="tag warn" style="margin-left:2px">思考:' + esc(eff) + '</span>';
}

function mgRowHtml(g, i) {
  const models = (g.models || []).length
    ? (g.models || []).map(mgModelLabel).join(' → ')
    : '<span style="color:var(--ink-3)">不限模型</span>';
  const accts = (g.accounts || []).length
    ? (g.accounts || []).map(uid => {
        const a = mgAccts.find(x => x.uid === uid);
        return a && a.nickname ? esc(a.nickname) + '<span class="of">·' + esc(uid.slice(0, 8)) + '</span>' : esc(uid.slice(0, 12));
      }).join(' → ')
    : '<span style="color:var(--ink-3)">按账号池规则</span>';
  return '<tr>' +
    '<td><span class="tag ok">' + esc(g.name) + '</span></td>' +
    '<td class="mg-mono">/' + esc(g.name) + '/v1</td>' +
    '<td style="white-space:normal">' + models + '</td>' +
    '<td style="white-space:normal">' + accts + '</td>' +
    '<td class="acts">' +
      '<button class="xs ghost" data-a="mg-edit" data-i="' + i + '">编辑</button>' +
      '<button class="xs ghost danger" data-a="mg-del" data-i="' + i + '">删除</button>' +
    '</td></tr>';
}

function renderMg() {
  const tb = $('mgBody');
  tb.innerHTML = mgGroups.length
    ? mgGroups.map(mgRowHtml).join('')
    : '<tr><td colspan="5"><div class="empty">暂无模型组 —— 点右上角「新建模型组」，为不同客户端暴露独立的 API 地址</div></td></tr>';
}

const MG_NAME_RE = /^[a-z0-9][a-z0-9_-]{0,31}$/;

function mgOpenEditor(i) {
  mgEditing = i;
  const g = i >= 0 ? (mgGroups[i] || {}) : {};
  $('mgName').value = g.name || '';
  // 编辑态禁改组名：组名即路由路径段（/{组名}/v1），改名等于删除重建，避免歧义。
  $('mgName').disabled = i >= 0;
  $('mgModels').value = (g.models || []).join('\n');
  $('mgAccounts').value = (g.accounts || []).join('\n');
  $('mgEditNote').textContent = '';
  mgUpdatePreview();
  mgRenderChips();
  $('mgEditor').hidden = false;
  // 用 center 而不是 nearest：编辑器高约 300px，nearest 在顶边已入视口时不再滚动，
  // 保存/取消按钮会留在折叠线下，用户会以为「点了没反应」。
  $('mgEditor').scrollIntoView({ block: 'center' });
  // 模型 chips 数据源（mdAll）只在进「模型与档位」视图时拉过——直接进模型组
  // 编辑器时是空的，chips 只剩提示文案（渠道前缀模型如 officeace:/codearts:
  // 全在目录尾部，最容易被漏看）。这里自动补拉一次，拉完重渲 chips。
  if (!mdAll.length) loadModels().then(() => mgRenderChips());
}

function mgUpdatePreview() {
  $('mgPreview').textContent = '/' + ($('mgName').value.trim() || '{组名}') + '/v1';
}

function mgLines(taId) {
  return $(taId).value.split('\n').map(s => s.trim()).filter(Boolean);
}

// mgRenderChips 可点选的模型/账号 chips：点一下追加到对应 textarea（已存在则置灰）。
// 模型来自模型目录缓存 mdAll（需先点上方「重新获取」拉一次）；账号来自池清单。
function mgRenderChips() {
  const curM = mgLines('mgModels');
  // 前 80 条 + 特殊条目补齐（追加在目录尾部，截断可能切掉；组编辑器需要能点选）：
  //   - 渠道前缀条目（trae:/qoder:/.../doubao:）
  //   - 图像生成条目（image_generation 标记，/v1/images/* 专用）
  //   - cn:/global: 前缀条目（模型组条目本就写全前缀形态，chips 应给出同样的值）
  const PREFIXED = /^(trae|qoder|qodercn|qwenwork|codearts|officeace|autoclaw|doubao|loomy|comate|aiwork|cn|global):/;
  const chipList = mdAll.slice(0, 80);
  for (const m of mdAll.slice(80)) {
    if (PREFIXED.test(String(m.id || '')) || m.image_generation) chipList.push(m);
  }
  $('mgModelChips').innerHTML = chipList.length
    ? chipList.map(m => {
        const used = curM.includes(m.id);
        const img = m.image_generation ? ' 🖼' : '';
        return '<span class="tag warn mg-chip' + (used ? ' used' : '') + '" data-mg-model="' + esc(m.id) +
          '" title="' + esc(m.name || m.id) + (m.image_generation ? '（图像生成模型）' : '') + '">' + esc(m.id) + img + '</span>';
      }).join('')
    : '<span class="note">点上方「重新获取」拉取模型目录后，可在此点选模型</span>';
  const curA = mgLines('mgAccounts');
  $('mgAcctChips').innerHTML = mgAccts.length
    ? mgAccts.map(a => {
        const used = curA.includes(a.uid);
        const label = (a.nickname || a.uid.slice(0, 8)) +
          (a.realm === 'global' ? '·国际版' : '') + (a.disabled ? '·已禁用' : '');
        return '<span class="tag warn mg-chip' + (used ? ' used' : '') + '" data-mg-acct="' + esc(a.uid) +
          '" title="' + esc(a.uid) + '">' + esc(label) + '</span>';
      }).join('')
    : '<span class="note">账号池为空（先到「账号池」添加账号）</span>';
}

function mgAppendLine(taId, val) {
  const lines = mgLines(taId);
  if (!lines.includes(val)) {
    lines.push(val);
    $(taId).value = lines.join('\n');
  }
  mgRenderChips();
}

async function mgPost(groups) {
  try {
    const d = await api('model_groups', { method: 'POST', body: JSON.stringify({ groups }) });
    mgGroups = d.groups || groups;
    renderMg();
    $('mgEditor').hidden = true;
    mgEditing = -1;
    $('mgNote').textContent = mgGroups.length ? mgGroups.length + ' 个模型组' : '';
    toast('模型组已保存并生效（无需重启）', 'ok');
    // 思考档位自动更正：后端把模型不支持的 |档位 校正到最近档，此处回显改了什么
    //（entries 已被后端改写并在 d.groups 生效，用户看到的是"保存后实际是什么"）。
    const fixes = d.effort_fixes || [];
    if (fixes.length) {
      toast('已自动更正 ' + fixes.length + ' 个思考档：' + fixes.map(f => f.from + ' → ' + f.to).join('；'), 'warn');
    }
  } catch (e) {
    $('mgEditNote').textContent = '保存失败：' + e.message;
  }
}

async function mgSave() {
  const name = $('mgName').value.trim();
  if (mgEditing < 0 && !MG_NAME_RE.test(name)) {
    $('mgEditNote').textContent = '组名不合法：小写字母/数字开头，仅含小写字母、数字、-、_，1-32 字符';
    return;
  }
  const groups = mgGroups.slice();
  const g = { name, models: mgLines('mgModels'), accounts: mgLines('mgAccounts') };
  if (mgEditing >= 0) groups[mgEditing] = g; else groups.push(g);
  await mgPost(groups);
}

function resetModelFilter() {
  mdFilter = { q: '', realm: '', cap: '', effort: '', promo: '', sort: 'default' };
  $('mdQ').value = ''; $('mdRealm').value = ''; $('mdCap').value = '';
  $('mdEffort').value = ''; $('mdPromo').value = ''; $('mdSort').value = 'default';
  renderModels();
}

// 筛选控件：输入框防抖 120ms（长列表逐字符重排不必每键一次），下拉即时。
let mdQTimer = null;
$('mdQ').oninput = () => {
  clearTimeout(mdQTimer);
  mdQTimer = setTimeout(() => { mdFilter.q = $('mdQ').value.trim(); renderModels(); }, 120);
};
for (const [id, key] of [['mdRealm', 'realm'], ['mdCap', 'cap'], ['mdEffort', 'effort'], ['mdPromo', 'promo'], ['mdSort', 'sort']]) {
  const el = $(id);
  if (!el) continue;
  el.onchange = () => { mdFilter[key] = el.value; renderModels(); };
}
$('mdReset').onclick = resetModelFilter;
$('btnModels').onclick = loadModels;

/* ── 日志（频道：全部/任务/对话/系统） ─────────────────────────────── */
let logCh = 'all';
$('logChips').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-ch]');
  if (!b) return;
  logCh = b.dataset.ch;
  document.querySelectorAll('#logChips .chip').forEach(c => c.classList.toggle('on', c === b));
  loadLogs();
});
async function loadLogs() {
  const box = $('logBox');
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
  const limit = ($('reqLimit') && $('reqLimit').value) || 100;
  // 时间范围由归档侧过滤（不是前端筛已拉取的条目）：区间落在更早的时间段时，
  // 「最近 N 条」里根本不会有那些记录，必须让服务端按时间取。
  const rq = trangeQuery('reqRange', false);
  rq.set('limit', limit);
  try {
    const [d, metrics, requestRows] = await Promise.all([
      api('logs'),
      api('request_metrics').catch(() => ({})),
      api('request_logs?' + rq.toString()).catch(() => ({ entries: [] })),
    ]);
    // 归档开启时以归档为准——「区间内没有记录」是一个真实结果，不能回落成内存里
    // 的最近 100 条（那会把筛选条件之外、时间范围之外的请求显示出来）。
    // 只有归档关闭时才回落到内存指标，保证没有归档的部署仍能看到最近请求。
    const archiveOn = !!(metrics && metrics.archive && metrics.archive.enabled);
    const recent = archiveOn ? (requestRows.entries || []) : (metrics.recent || []);
    renderRequestMetrics(metrics, recent);
    const entries = (d.entries || []).filter(e => logCh === 'all' || e.ch === logCh);
    box.innerHTML = entries.length
      ? entries.map(e => {
        const lvl = /error|失败|错误/.test(e.text) ? ' e' : /warn|冷却|熔断/.test(e.text) ? ' w' : '';
        const t = e.ts ? new Date(e.ts).toLocaleTimeString('zh-CN', { hour12: false }) : '';
        const ch = logCh === 'all' ? '<i class="lch c-' + esc(e.ch) + '">' + ({ task: '任务', chat: '对话', sys: '系统' }[e.ch] || e.ch) + '</i>' : '';
        return '<span class="ln' + lvl + '">' + ch + esc(t + ' ' + e.text) + '</span>';
      }).join('')
      : '<span style="color:var(--ink-3)">暂无日志</span>';
    if (logPin && atEnd) box.scrollTop = box.scrollHeight;
    const counts = {};
    for (const e of (d.entries || [])) counts[e.ch] = (counts[e.ch] || 0) + 1;
    $('logNote').textContent = logCh === 'all'
      ? '任务 ' + (counts.task || 0) + ' · 对话 ' + (counts.chat || 0) + ' · 系统 ' + (counts.sys || 0)
      : (logCh === 'task' ? '任务' : logCh === 'chat' ? '对话' : '系统') + ' ' + entries.length + ' 行';
  } catch (e) { /* 概览已提示 */ }
}

function renderRequestMetrics(m, entries) {
  m = m || {};
  const a = m.archive || {};
  $('reqSummary').textContent =
    '已完成 ' + fmtTok(m.completed) +
    ' · 成功 ' + (m.success_rate == null ? '—' : Number(m.success_rate).toFixed(1) + '%') +
    ' · HTTP ' + (m.http_success_rate == null ? '—' : Number(m.http_success_rate).toFixed(1) + '%') +
    ' · 平均 ' + fmtMs(m.avg_duration_ms) +
    ' · 进行中 ' + String(m.in_flight || 0);
  $('reqNote').textContent = a.enabled
    ? 'JSONL 归档 ' + fmtBytes(a.bytes) + (a.dropped_writes ? ' · 丢弃 ' + a.dropped_writes + ' 条' : '') +
      (a.last_error ? ' · 错误：' + a.last_error : '')
    : '仅内存指标，JSONL 归档已关闭';

  reqEntries = entries || [];
  renderRequestTable();
}

/* reqMatch 请求记录筛选：q 对 IP/UA/模型/账号/请求 ID 做空格分词的 AND 包含匹配，
   outcome 精确匹配。两者都在已拉取的条目上做（最多 1000 条），不发新请求。 */
function reqMatch(e, f) {
  f = f || reqFilter;
  if (f.outcome && String(e && e.outcome || '') !== f.outcome) return false;
  if (f.q) {
    const text = [e && e.client_ip, e && e.user_agent, e && e.model, e && e.account, e && e.request_id]
      .filter(Boolean).join(' ').toLowerCase();
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  return true;
}

function reqOutcomeTag(e) {
  const outcome = String(e && e.outcome || '');
  const label = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' }[outcome] || outcome || '—';
  const cls = outcome === 'success' ? 'ok'
    : outcome === 'interrupted' ? 'warn'
    : outcome ? 'bad' : 'mute';
  return '<span class="tag ' + cls + '">' + esc(String(e && e.status || '—') + ' ' + label) + '</span>';
}

function reqTokenCell(e) {
  const total = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  return total ? fmtTok(total) : '—';
}

function reqCreditCell(e) {
  if (!e || !e.credit_known) return '<span class="muted">—</span>';
  const v = Number(e.credit);
  return Number.isFinite(v) ? trimFixed(v.toFixed(2)) : '<span class="muted">—</span>';
}

/* renderRequestTable 渲染请求记录表。来源列是这一版的重点：IP 用等宽字体方便扫，
   UA 单行截断（完整值在 title 里，行本身用 requestLogText 作 tooltip）。 */
function renderRequestTable() {
  const list = reqEntries.filter(e => reqMatch(e));
  const tb = $('reqBody');
  if (!tb) return;
  tb.innerHTML = list.map(e => {
    const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
    const ip = e && e.client_ip ? e.client_ip : '';
    const ua = e && e.user_agent ? e.user_agent : '';
    const rid = e && e.request_id ? e.request_id : '';
    return '<tr title="' + esc(requestLogText(e)) + '">' +
      '<td class="num">' + esc(when) + '</td>' +
      '<td>' + reqOutcomeTag(e) + '</td>' +
      '<td>' + esc(e && e.model || '—') + '</td>' +
      '<td>' + esc(e && e.account || '—') + '</td>' +
      '<td>' + (ip ? '<span class="clip ip" title="' + esc(ip) + '">' + esc(ip) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td>' + (ua ? '<span class="clip" title="' + esc(ua) + '">' + esc(ua) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td class="num">' + fmtMs(e && e.duration_ms) + '</td>' +
      '<td class="num">' + reqTokenCell(e) + '</td>' +
      '<td class="num">' + reqCreditCell(e) + '</td>' +
      '<td>' + (rid ? '<span class="clip rid" title="' + esc(rid) + '">' + esc(rid) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '</tr>';
  }).join('') || '<tr><td colspan="10" class="empty">' +
      (reqEntries.length ? '没有符合当前筛选条件的请求记录' : '暂无请求记录') + '</td></tr>';

  const filtered = list.length !== reqEntries.length;
  // 归档里的旧条目没有来源字段（该功能上线前写入）：这时提示开关/历史原因，
  // 而不是让人以为筛选坏了。
  const hasSource = reqEntries.some(e => e && (e.client_ip || e.user_agent));
  $('reqCount').textContent = !reqEntries.length ? ''
    : (filtered ? '命中 ' + list.length + ' / ' + reqEntries.length + ' 条' : reqEntries.length + ' 条') +
      (hasSource ? '' : ' · 来源未记录');
  $('reqCount').className = (filtered || !hasSource) ? 'note src-off' : 'note';
}

/* 请求记录筛选控件。搜索框防抖 150ms：最多 1000 行重渲染，不必每键一次。
   这段顶层绑定放在 requestLogText 之前，是为了让"纯函数切片"式前端测试
   （slice requestLogText → fmtBytes）只拿到无副作用的格式化函数。 */
let reqQTimer = null;
if ($('reqQ')) $('reqQ').oninput = () => {
  clearTimeout(reqQTimer);
  reqQTimer = setTimeout(() => { reqFilter.q = $('reqQ').value.trim(); renderRequestTable(); }, 150);
};
if ($('reqOutcome')) $('reqOutcome').onchange = () => {
  reqFilter.outcome = $('reqOutcome').value;
  renderRequestTable();
};
if ($('reqLimit')) $('reqLimit').onchange = loadLogs;
if ($('btnReqReload')) $('btnReqReload').onclick = loadLogs;
// 时间范围：默认「全部历史」——请求记录页的历史行为就是"取最近 N 条"，
// 加一个默认收窄的区间会让打开页面时看到的条数凭空变少。
if ($('reqRange')) trangeBind('reqRange', loadLogs, '0');

function requestLogText(e) {
  const when = e && e.time ? new Date(e.time).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
  const outcomeLabel = { success: '成功', http_error: 'HTTP 错误', stream_error: '流错误', interrupted: '中断' };
  const token = Number(e && e.total_tokens || 0) ||
    (Number(e && e.prompt_tokens || 0) + Number(e && e.completion_tokens || 0));
  let credit = 'credit —';
  if (e && e.credit_known) {
    const value = Number(e.credit);
    if (Number.isFinite(value)) credit = String(Number(value.toFixed(2))) + ' credit';
  }
  return [
    when,
    String(e && e.status || '—') + ' ' + (outcomeLabel[e && e.outcome] || (e && e.outcome) || '—'),
    e && e.model || '—',
    e && e.account || '—',
    e && e.client_ip || '—',
    e && e.user_agent || '—',
    fmtMs(e && e.duration_ms),
    fmtTok(token) + ' tok',
    credit,
    cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens) === '—' ? '' : '命中 ' + cacheRateText(e && e.cache_hit_tokens, e && e.cache_miss_tokens),
    e && e.request_id || '—',
  ].filter(Boolean).join(' | ');
}

/* 缓存命中率纯文本（issue #92）：requestLogText 与积分表/kpi 卡共用。
   自包含（不依赖 trimFixed）：前端纯函数切片测试只截取本段。 */
function cacheRateText(hit, miss) {
  const h = Number(hit || 0), m = Number(miss || 0), total = h + m;
  if (!total) return '—';
  return String(Math.round(h / total * 1000) / 10) + '%';
}

function fmtBytes(bytes) {
  const n = Number(bytes || 0);
  if (n < 1024) return n + ' B';
  if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
  return (n / 1024 / 1024).toFixed(1) + ' MB';
}
$('btnLogPin').onclick = () => {
  logPin = !logPin;
  $('btnLogPin').textContent = '自动滚动：' + (logPin ? '开' : '关');
};

/* ── 配置 ─────────────────────────────────────────────────────────── */
const CFG_MAP = {
  listen: ['listen'], api_key: ['api_key'],
  package_detail_limit: ['panel', 'package_detail_limit'],
  checkin_hours: ['schedule', 'checkin_hours'], checkin_enabled: ['schedule', 'checkin_enabled'], growth_hours: ['schedule', 'growth_hours'], growth_enabled: ['schedule', 'growth_enabled'],
  travel_hours: ['schedule', 'travel_hours'], travel_enabled: ['schedule', 'travel_enabled'],
  activity_hours: ['schedule', 'activity_hours'], activity_enabled: ['schedule', 'activity_enabled'],
  keepalive_hours: ['schedule', 'keepalive_hours'], keepalive_enabled: ['schedule', 'keepalive_enabled'],
  balance_refresh_enabled: ['schedule', 'balance_refresh_enabled'], balance_refresh_minutes: ['schedule', 'balance_refresh_minutes'],
  include_disabled_in_tasks: ['schedule', 'include_disabled_in_tasks'],
  channel_checkin_enabled: ['schedule', 'channel_checkin', 'enabled'],
  channel_checkin_exclude: ['schedule', 'channel_checkin', 'exclude'],
  failover_enabled: ['failover', 'enabled'],
  failover_exclude: ['failover', 'exclude'],
  failover_max_channels: ['failover', 'max_channels'],
  failover_skip_on_credit: ['failover', 'skip_on_credit'],
  max_in_flight: ['pool', 'max_in_flight'], max_in_flight_global: ['pool', 'max_in_flight_global'],
  breaker_threshold: ['pool', 'breaker_threshold'],
  degrade_threshold: ['pool', 'degrade_threshold'], degrade_cooldown: ['pool', 'degrade_cooldown'],
  degrade_cooldown_max: ['pool', 'degrade_cooldown_max'],
  cost_explore_interval: ['pool', 'cost_explore_interval'],
  credit_floor: ['pool', 'credit_floor'],
  prefer_expiring: ['pool', 'prefer_expiring'], expiring_soon: ['pool', 'expiring_soon'],
  soft_rate: ['cooldown', 'soft_rate'], soft_rate_max: ['cooldown', 'soft_rate_max'],
  breaker_cooldown: ['pool', 'breaker_cooldown'], breaker_cooldown_max: ['pool', 'breaker_cooldown_max'],
  idle_weight_per_hour: ['pool', 'idle_weight_per_hour'], idle_weight_max: ['pool', 'idle_weight_max'],
  timeout_seconds: ['upstream', 'timeout_seconds'], header_timeout_seconds: ['upstream', 'header_timeout_seconds'],
  idle_timeout_seconds: ['upstream', 'idle_timeout_seconds'], user_agent: ['upstream', 'user_agent'],
  trae_user_agent: ['trae', 'user_agent'],
  qoder_user_agent: ['qoder', 'user_agent'],
  qodercn_user_agent: ['qodercn', 'user_agent'],
  qwenwork_user_agent: ['qwenwork', 'user_agent'],
  codearts_user_agent: ['codearts', 'user_agent'],
  officeace_user_agent: ['officeace', 'user_agent'],
  autoclaw_user_agent: ['autoclaw', 'user_agent'],
  doubao_user_agent: ['doubao', 'user_agent'],
  prompt_mode: ['prompt', 'mode'], prompt_file: ['prompt', 'file'],
  sanitize_blacklist_fingerprints: ['features', 'sanitize_blacklist_fingerprints'],
  request_client_info: ['logging', 'request_client_info'],
};
/* 「覆盖型」文本字段：空串本身是有意义的取值（= 回落到内置默认），必须照发。
 *
 * 其余文本字段保持「空 = 不下发」的既有语义——那是防误清空的保护，不是 bug：
 * 表单里某个框没填，通常意味着"没改"，把它当成"请清空"会静默抹掉配置。
 *
 * 但覆盖型字段正好相反：清空 = 明确要求回到默认。漏发它们会让面板显示"已保存"
 * 而值其实没变（issue #102 附带发现 2：user_agent 清空后 config.json 里仍是旧值）。
 *
 * 刻意不含 api_key：清空它 = 关闭整个鉴权，误触代价是网关变成无鉴权公开服务。
 * 该字段（以及提示文案"留空 = 不鉴权"与现状不符的问题）单独处理。
 */
const CLEARABLE_CFG = new Set(['user_agent', 'trae_user_agent',
  'qoder_user_agent', 'qodercn_user_agent', 'qwenwork_user_agent',
  'codearts_user_agent', 'officeace_user_agent', 'autoclaw_user_agent', 'doubao_user_agent',
  'prompt_file']);

function dig(obj, path) { return path.reduce((o, k) => (o == null ? undefined : o[k]), obj); }
function put(obj, path, val) {
  let o = obj;
  for (let i = 0; i < path.length - 1; i++) { if (typeof o[path[i]] !== 'object' || o[path[i]] === null) o[path[i]] = {}; o = o[path[i]]; }
  o[path[path.length - 1]] = val;
}

async function loadConfig() {
  try {
    const d = await api('config');
    cfgLoaded = d.config;
    $('cfgPath').textContent = d.path || '';
    const f = $('cfgForm');
    for (const [name, path] of Object.entries(CFG_MAP)) {
      const el = f.elements[name];
      if (!el) continue;
      const v = dig(cfgLoaded, path);
      if (el.type === 'checkbox') el.checked = !!v;
      else if (Array.isArray(v)) el.value = v.join(', ');
      else el.value = v == null ? '' : v;
    }
    markDurationFields(); // 回填后重置校验态（清掉残留红框；现值来自后端必然合法）
    $('cfgNote').textContent = '';
  } catch (e) { toast('读取配置失败：' + e.message, 'err'); }
}
function collectConfig() {
  const f = $('cfgForm'), out = {};
  for (const [name, path] of Object.entries(CFG_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    let v;
    if (el.type === 'checkbox') v = el.checked;
    else if (el.type === 'number') { v = el.value.trim() === '' ? undefined : Number(el.value); }
    else {
      const raw = el.value.trim();
      // 渠道排除名单：逗号分隔 → 字符串数组（清空 = 明确要全部参与，照发 []）。
      if (name.endsWith('_exclude')) v = raw.split(/[,，\s]+/).filter(Boolean);
      // 覆盖型字段空串照发（见 CLEARABLE_CFG）；其余空 = 不下发。
      else if (raw === '') v = CLEARABLE_CFG.has(name) ? '' : undefined;
      else if (name.endsWith('_hours')) v = raw.split(/[,，\s]+/).filter(Boolean).map(Number);
      else v = raw;
    }
    if (v !== undefined) put(out, path, v);
  }
  return out;
}
/* Go 时长字段即时校验：空 = 沿用现值（collectConfig 跳过发送）；非空必须是
   ParseDuration 语法（30m / 2h / 600s / 1h30m，可组合可带小数）。与后端
   config.go normalize() 的 time.ParseDuration 同口径，脏值在前端就地标红，
   不再等到保存被拒。 */
const DURATION_RE = /^(\d+(\.\d+)?(ns|us|µs|ms|s|m|h))+$/;
const DURATION_FIELDS = ['soft_rate', 'soft_rate_max', 'breaker_cooldown', 'breaker_cooldown_max',
  'degrade_cooldown', 'degrade_cooldown_max', 'cost_explore_interval', 'expiring_soon', 'ttl'];
const DURATION_TIP = '格式应为 Go 时长：30m / 2h / 600s / 1h30m';
function durationBad(name) {
  const el = $('cfgForm').elements[name];
  if (!el) return false;
  const v = el.value.trim();
  return v !== '' && !DURATION_RE.test(v);
}
function markDurationFields() {
  for (const name of DURATION_FIELDS) {
    const el = $('cfgForm').elements[name];
    if (!el) continue;
    const bad = durationBad(name);
    el.classList.toggle('invalid', bad);
    el.title = bad ? DURATION_TIP : '';
  }
}
$('cfgForm').addEventListener('input', ev => {
  if (DURATION_FIELDS.includes(ev.target.name)) markDurationFields();
});
$('btnEye').onclick = () => {
  const el = $('cfgKey');
  const show = el.type === 'password';
  el.type = show ? 'text' : 'password';
  $('btnEye').textContent = show ? '隐藏' : '显示';
};
$('btnCfgReload').onclick = loadConfig;
$('cfgForm').onsubmit = async ev => {
  ev.preventDefault();
  // 时长字段脏值拦截：标红 + toast 点名，不发保存请求（后端同样会拒，这里前置）。
  markDurationFields();
  const firstBad = DURATION_FIELDS.find(durationBad);
  if (firstBad) {
    const el = $('cfgForm').elements[firstBad];
    el.focus();
    toast('「' + (el.closest('.fld')?.querySelector('.lb')?.textContent || firstBad) + '」' + DURATION_TIP, 'err');
    return;
  }
  const btn = $('btnCfgSave');
  btn.disabled = true; btn.textContent = '保存中…';
  try {
    const r = await api('config', { method: 'POST', body: JSON.stringify(collectConfig()) });
    const n = (r.restart_required || []).length;
    toast(n ? '配置已保存，其中 ' + n + ' 项需重启进程生效' : '配置已保存并立即生效', 'ok');
    // 密钥可能已改：本次会话沿用新值，避免下一次轮询被 401。
    const k = $('cfgKey').value.trim();
    if (k) localStorage.setItem(LS_KEY, k);
    loadConfig();
    loadOverview(true);
  } catch (e) { toast('保存失败：' + e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '保存配置'; }
};

/* ── 添加账号 ─────────────────────────────────────────────────────── */
function openAdd() {
  $('addVeil').classList.add('on');
  // 重置到登录标签
  switchAddTab('login');
  $('addPick').hidden = false;
  $('addLoad').hidden = true; $('addReady').hidden = true;
  $('addDone').hidden = true; $('addErr').hidden = true;
  $('importDone').hidden = true; $('importErr').hidden = true;
  $('btnCopyUrl').hidden = true; $('btnOpenUrl').hidden = true;
  $('btnStartLogin').hidden = false; $('btnStartLogin').disabled = false;
  stopPoll();
}
function switchAddTab(tab) {
  document.querySelectorAll('#addTabs .tab').forEach(b => b.classList.toggle('on', b.dataset.tab === tab));
  $('addTabLogin').hidden = tab !== 'login';
  $('addTabImport').hidden = tab !== 'import';
}
document.querySelectorAll('#addTabs .tab').forEach(b => {
  b.onclick = () => switchAddTab(b.dataset.tab);
});
function startAddLogin() {
  const realm = (document.querySelector('input[name="addRealm"]:checked') || {}).value || 'cn';
  $('btnStartLogin').disabled = true;
  $('addLoad').hidden = false; $('addErr').hidden = true;
  api('login/start', { method: 'POST', body: JSON.stringify({ realm }) }).then(r => {
    loginState = r.state;
    $('addUrl').textContent = r.url;
    $('addPick').hidden = true; // 选域锁定（会话已按该域发起）
    $('addLoad').hidden = true; $('addReady').hidden = false;
    $('btnStartLogin').hidden = true;
    $('btnCopyUrl').hidden = false; $('btnOpenUrl').hidden = false;
    loginTimer = setInterval(pollLogin, 3000);
  }).catch(e => {
    $('addLoad').hidden = true;
    $('btnStartLogin').disabled = false;
    $('addErr').hidden = false;
    $('addErr').textContent = e.message;
  });
}
function stopPoll() { if (loginTimer) { clearInterval(loginTimer); loginTimer = null; } }
async function pollLogin() {
  if (!loginState) return;
  try {
    const r = await api('login/poll?state=' + encodeURIComponent(loginState));
    if (r.done) {
      stopPoll();
      $('addReady').hidden = true;
      $('addDone').hidden = false;
      $('addDone').textContent = '已添加 ' + (r.nickname || r.uid) + (r.realm === 'global' ? '（国际版）' : '') + (r.credits >= 0 ? ' · 积分 ' + r.credits + (r.credits_total > 0 ? '/' + r.credits_total : '') : '') + '，账号已载入池中';
      setTimeout(() => { closeAdd(); loadOverview(true); }, 1600);
    }
  } catch (e) {
    stopPoll();
    $('addReady').hidden = true;
    $('addErr').hidden = false;
    $('addErr').textContent = e.message + '（关闭后重新添加）';
  }
}
function closeAdd() { stopPoll(); loginState = null; $('addVeil').classList.remove('on'); }
$('btnCloseAdd').onclick = closeAdd;
$('btnStartLogin').onclick = startAddLogin;
$('btnOpenUrl').onclick = () => open($('addUrl').textContent, '_blank');
$('btnCopyUrl').onclick = () => navigator.clipboard.writeText($('addUrl').textContent)
  .then(() => toast('链接已复制', 'ok'), () => toast('复制失败，请手动选择复制', 'err'));
$('importFile').onchange = async () => {
  const file = $('importFile').files[0];
  if (!file) return;
  $('importDone').hidden = true; $('importErr').hidden = true;
  const fd = new FormData();
  fd.append('file', file);
  const h = {};
  const k = localStorage.getItem(LS_KEY);
  if (k) h['Authorization'] = 'Bearer ' + k;
  try {
    const r = await fetch('/panel/api/import/cockpit', { method: 'POST', body: fd, headers: h });
    const d = await r.json();
    if (!r.ok) throw new Error(d.error || ('HTTP ' + r.status));
    $('importDone').hidden = false;
    $('importDone').textContent = '导入完成：成功 ' + d.imported + ' 个' + (d.skipped ? '，跳过 ' + d.skipped + ' 个' : '');
    if (d.errors && d.errors.length) {
      console.warn('import errors:', d.errors);
    }
    loadOverview(true);
  } catch (e) {
    $('importErr').hidden = false;
    $('importErr').textContent = '导入失败：' + e.message;
  }
  $('importFile').value = '';
};

/* ── TRAE 渠道 ────────────────────────────────────────────────────── */
let traeLoginPending = null, traeLoginTimer = null;
// trae 手工使用顺序（status.account_order；↑↓ 维护，选号按面板顺序优先）。
let traeOrder = null, lastTraeRender = null;

// 渠道关闭（Trae 未装配）时 /panel/api/trae/* 整组端点不注册 → 404，
// 前端据此切到「未启用」提示，主面板视图零回归。
function traeSetDisabledUI(off) {
  $('traeDisabled').hidden = !off;
  $('traeMain').hidden = off;
}
async function loadTrae(quiet) {
  try {
    const st = await api('trae/status');
    traeSetDisabledUI(false);
    // 手工顺序先取再渲染：展示排序/提示/↑↓ 基线都依赖本次最新顺序。
    traeOrder = (st.account_order && st.account_order.length) ? st.account_order : null;
    if ($('btnTraeAutoOrder')) $('btnTraeAutoOrder').hidden = !traeOrder;
    $('traeNote').textContent = (st.servable ? '渠道可服务' : '当前无可服务账号') +
      (traeOrder ? ' · 手工使用顺序生效中' : '');
    renderTraeAccounts(st.accounts || []);
  } catch (e) {
    if (String(e.message).includes('404')) { traeSetDisabledUI(true); }
    else if (!quiet) { toast('读取 TRAE 渠道失败：' + e.message, 'err'); return; }
  }
  // 豆包工作同属「字节渠道」视图：单独探测（404 只隐藏该 box）。
  await probeGroup(['doubao'], quiet);
}
function renderTraeAccounts(list) {
  const tb = $('traeBody');
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="9"><div class="empty"><div class="big">TRAE 账号是空的</div>点击右上角「Web 登录」添加一个 TRAE 账号，或粘贴回调链接导入凭证</div></td></tr>';
    return;
  }
  // 展示顺序（与使用顺序同源）：① 手工使用顺序生效时按 traeOrder 重排，未覆盖的
  // 账号垫底（与主池 renderAccounts 同语义，稳定排序）；② 自动模式按最早积分到期
  // 升序（FEFO：最早到期的最该先用；credit_expires_at=0 表示未刷新过明细，垫底
  // 保持原相对序）。
  list = list.slice();
  if (traeOrder) {
    const idx = new Map(traeOrder.map((u, i) => [u, i]));
    const base = traeOrder.length;
    list.sort((x, y) => (idx.has(x.uid) ? idx.get(x.uid) : base) - (idx.has(y.uid) ? idx.get(y.uid) : base));
  } else if (list.some(s => s.credit_expires_at > 0)) {
    list.sort((x, y) => {
      const dx = x.credit_expires_at || 0, dy = y.credit_expires_at || 0;
      if (!dx && !dy) return 0;
      if (!dx) return 1;
      if (!dy) return -1;
      return dx - dy;
    });
  }
  lastTraeRender = list;
  tb.innerHTML = list.map(s => {
    let cls = '', tag;
    if (s.disabled) { cls = 'off'; tag = '<span class="tag bad">已禁用</span>'; }
    else if (s.cooling) { cls = 'cool'; tag = '<span class="tag warn">冷却中</span>'; }
    else if (!s.enabled) { cls = 'off'; tag = '<span class="tag warn">已停用</span>'; }
    else tag = '<span class="tag ok">可用</span>';
    const note = s.reason ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' + esc(s.reason) + '</div>' : '';
    const name = s.nickname ? esc(s.nickname) : '<span class="hint">未命名</span>';
    const uidShort = s.uid.length > 12 ? s.uid.slice(0, 12) + '…' : s.uid;
    const err = s.err_count ? ' · 连败 ' + s.err_count : '';
    let exp = '—';
    if (s.expires_at > 0) {
      exp = new Date(s.expires_at * 1000).toLocaleString();
      if (s.expired_soon) exp += ' <span class="tag warn">临近过期</span>';
    }
    // 积分到期：权益包 expire_time 明细（签到包=领取日+31天、月赠=月末清零）。
    // 7 天内到期打标；"—" = 尚未刷新过积分明细（点「刷新」拉取）。
    let cexp = '—';
    if (s.credit_expires_at > 0) {
      cexp = new Date(s.credit_expires_at * 1000).toLocaleString();
      if (s.credit_expires_at * 1000 - Date.now() < 7 * 86400e3) cexp += ' <span class="tag warn">即将过期</span>';
    }
    // 24h/48h 到期列：后端按 credit_packs 天粒度窗口聚合（exp_24h/exp_48h）。
    // credit_packs 缺失 = 从未刷新过明细（显示 —，点「刷新」/「查积分」拉取）；
    // 有明细则 0 也如实显示，>0 打 warn 色。
    const noPacks = !s.credit_packs || !s.credit_packs.length;
    const winCell = (v, hours) => '<td class="num"' +
      (v > 0 ? ' style="color:var(--warn);font-weight:600"' : ' style="color:var(--ink-3)"') +
      ' title="' + (noPacks ? '无到期数据（点「刷新」或「查积分」后显示）' : (v > 0 ? hours + ' 小时内到期积分合计' : hours + ' 小时内无到期积分')) + '">' +
      (noPacks ? '—' : fmtTok(v || 0)) + '</td>';
    const toggle = s.enabled
      ? '<button class="xs" data-a="trae-off" data-u="' + esc(s.uid) + '">停用</button>'
      : '<button class="xs" data-a="trae-on" data-u="' + esc(s.uid) + '">启用</button>';
    return '<tr class="' + cls + '" title="uid: ' + esc(s.uid) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td>' + name + '<div class="hint" style="font-size:11.5px;color:var(--ink-3)">' + esc(uidShort) + err + '</div>' + note + '</td>' +
      '<td>' + tag + '</td>' +
      '<td>' + s.credits + '</td>' +
      winCell(s.exp_24h || 0, 24) +
      winCell(s.exp_48h || 0, 48) +
      '<td>' + cexp + '</td>' +
      '<td>' + exp + '</td>' +
      '<td class="c-acts">' +
      '<button class="xs ghost" data-a="trae-moveup" data-u="' + esc(s.uid) + '" title="上移：更早被使用（顺序即使用优先级）">↑</button>' +
      '<button class="xs ghost" data-a="trae-movedn" data-u="' + esc(s.uid) + '" title="下移：更晚被使用">↓</button>' +
      toggle +
      '<button class="xs" data-a="trae-refresh" data-u="' + esc(s.uid) + '">刷新</button>' +
      '<button class="xs" data-a="trae-credits" data-u="' + esc(s.uid) + '">查积分</button>' +
      '<button class="xs ghost" data-a="trae-checkin" data-u="' + esc(s.uid) + '"' +
        (s.checkin_done ? ' title="今日已签到；点击可重新签到并刷新余额"' : ' title="只签这一个账号（单次上游调用，立即返回）"') + '>' +
        (s.checkin_done ? '已签' : '签到') + '</button>' +
      '<button class="xs ghost" data-a="trae-del" data-u="' + esc(s.uid) + '">移除</button></td>' +
      '</tr>';
  }).join('');
}
// 恢复自动排序：清空 trae 手工使用顺序（POST accounts/order 空数组 = 清空 + 选号
// 回积分权重），展示回到 FEFO（最早积分到期升序）。
if ($('btnTraeAutoOrder')) $('btnTraeAutoOrder').onclick = async () => {
  try {
    await api('trae/accounts/order', { method: 'POST', body: JSON.stringify({ order: [] }) });
    traeOrder = null;
    toast('已恢复自动模式：展示按最早积分到期排序，选号回积分权重', 'ok');
    loadTrae(true);
  } catch (e) { toast(e.message, 'err'); }
};

$('traeBody').onclick = async ev => {
  const b = ev.target.closest('button[data-a]');
  if (!b) return;
  const uid = b.dataset.u, act = b.dataset.a;
  const enc = encodeURIComponent(uid);
  if (act === 'trae-moveup' || act === 'trae-movedn') {
    // trae 手工使用顺序：↑↓ 即时保存（POST accounts/order 持久化 + 选号热生效）。
    // 基线语义与主池一致：首次点击以「当前展示顺序」为起点微调。
    if (!traeOrder) traeOrder = (lastTraeRender || []).map(s => s.uid);
    const i = traeOrder.indexOf(uid), j = i + (act === 'trae-moveup' ? -1 : 1);
    if (i < 0 || j < 0 || j >= traeOrder.length) return;
    const tmp = traeOrder[i]; traeOrder[i] = traeOrder[j]; traeOrder[j] = tmp;
    b.disabled = true;
    try {
      await api('trae/accounts/order', { method: 'POST', body: JSON.stringify({ order: traeOrder }) });
      toast('使用顺序已保存：选号按面板顺序优先（排前者先用）', 'ok');
    } catch (e) {
      toast('保存顺序失败：' + e.message, 'err');
    } finally {
      loadTrae(true);
    }
    return;
  }
  if (act === 'trae-on' || act === 'trae-off') {
    b.disabled = true;
    try {
      await api('trae/accounts/' + enc, { method: 'PATCH', body: JSON.stringify({ enabled: act === 'trae-on' }) });
      toast(act === 'trae-on' ? '已启用' : '已停用', 'ok');
      loadTrae(true);
    } catch (e) { toast('操作失败：' + e.message, 'err'); b.disabled = false; }
    return;
  }
  if (act === 'trae-refresh') {
    b.disabled = true; b.textContent = '刷新中…';
    try {
      await api('trae/accounts/' + enc + '/refresh', { method: 'POST' });
      toast('Token 已刷新', 'ok');
      loadTrae(true);
    } catch (e) { toast('刷新失败：' + e.message, 'err'); }
    finally { b.disabled = false; b.textContent = '刷新'; }
    return;
  }
  if (act === 'trae-credits') {
    b.disabled = true;
    try {
      const r = await api('trae/accounts/' + enc + '/credits', { method: 'POST' });
      toast('剩余积分 ' + r.remain + (r.limit >= 0 ? ' / ' + r.limit : ''), 'ok');
    } catch (e) { toast('查询失败：' + e.message, 'err'); }
    finally { b.disabled = false; }
    return;
  }
  if (act === 'trae-checkin') {
    // 单账号签到：单次上游调用，同步返回；批量任务占用闸门时后端 409。
    const old = b.textContent;
    b.disabled = true; b.textContent = '签到中…';
    try {
      const r = await api('trae/accounts/' + enc + '/checkin', { method: 'POST' });
      toast(r.already ? '今天已签到' : (r.rate_limited || r.msg || '签到完成'), r.ok || r.already ? 'ok' : 'err');
      loadTrae(true);
    } catch (e) { toast('签到失败：' + e.message, 'err'); }
    finally { b.disabled = false; b.textContent = old; }
    return;
  }
  if (act === 'trae-del') {
    if (!confirm('移除 TRAE 账号 ' + uid + '？将删除 auths/ 下的凭证文件，不可恢复。')) return;
    b.disabled = true;
    try {
      await api('trae/accounts/' + enc, { method: 'DELETE' });
      toast('已移除', 'ok');
      loadTrae(true);
    } catch (e) { toast('移除失败：' + e.message, 'err'); b.disabled = false; }
  }
};

/* Web 登录：生成回调端口登录链接 → 3s 轮询结果 → success 后刷新列表 */
function traeSetLoginUI(on) {
  $('traeLoginPad').hidden = !on;
  $('btnTraeLogin').disabled = on;
}
function stopTraeLogin() { if (traeLoginTimer) { clearInterval(traeLoginTimer); traeLoginTimer = null; } }
$('btnTraeLogin').onclick = async () => {
  stopTraeLogin();
  traeSetLoginUI(true);
  $('traeLoginMsg').textContent = '正在生成登录链接…';
  $('traeLoginUrl').textContent = '';
  try {
    const r = await api('trae/login', { method: 'POST', body: '{}' });
    traeLoginPending = r.pending_id;
    $('traeLoginMsg').textContent = '请在打开的页面完成 TRAE 登录，回调捕获后自动导入';
    $('traeLoginUrl').textContent = r.login_url;
    traeLoginTimer = setInterval(pollTraeLogin, 3000);
  } catch (e) {
    traeSetLoginUI(false);
    toast('发起登录失败：' + e.message, 'err');
  }
};
async function pollTraeLogin() {
  if (!traeLoginPending) { stopTraeLogin(); return; }
  try {
    const r = await api('trae/login/result?pending_id=' + encodeURIComponent(traeLoginPending));
    if (r.state === 'success' || r.state === 'failed' || r.state === 'canceled') {
      stopTraeLogin();
      traeSetLoginUI(false);
      traeLoginPending = null;
      if (r.state === 'success') { toast('TRAE 账号已添加：' + (r.nickname || r.uid), 'ok'); loadTrae(true); }
      else if (r.state === 'failed') toast('登录失败：' + (r.error || '未知错误'), 'err');
    }
  } catch (e) {
    // pending 过期/不存在（404）→ 结束轮询；瞬时网络错误 → 下轮再试
    if (String(e.message).includes('404')) {
      stopTraeLogin();
      traeSetLoginUI(false);
      traeLoginPending = null;
      toast('登录会话已过期，请重试', 'err');
    }
  }
}
$('btnTraeCancelLogin').onclick = async () => {
  if (traeLoginPending) {
    try { await api('trae/login/cancel', { method: 'POST', body: JSON.stringify({ pending_id: traeLoginPending }) }); }
    catch (e) { /* 会话可能已过期：忽略 */ }
  }
  stopTraeLogin();
  traeSetLoginUI(false);
  traeLoginPending = null;
};
$('btnTraeOpenUrl').onclick = () => open($('traeLoginUrl').textContent, '_blank');
$('btnTraeCopyUrl').onclick = () => navigator.clipboard.writeText($('traeLoginUrl').textContent)
  .then(() => toast('链接已复制', 'ok'), () => toast('复制失败，请手动选择复制', 'err'));

/* 凭证导入：{ 开头当账号 JSON，否则当登录回调链接 */
$('btnTraeImportToggle').onclick = () => { $('traeImportPad').hidden = !$('traeImportPad').hidden; };
$('btnTraeImport').onclick = async () => {
  const t = $('traeImportText').value.trim();
  const note = $('traeImportNote');
  if (!t) { note.textContent = '请先粘贴内容'; return; }
  note.textContent = '导入中…';
  try {
    const body = t.startsWith('{') ? { json: t } : { callback_url: t };
    const r = await api('trae/accounts/import', { method: 'POST', body: JSON.stringify(body) });
    note.textContent = '';
    $('traeImportText').value = '';
    toast('已' + (r.action === 'updated' ? '更新' : '添加') + '账号 ' + (r.nickname || r.uid), 'ok');
    loadTrae(true);
  } catch (e) { note.textContent = '导入失败：' + e.message; }
};

/* 全量签到：异步执行，结果看运行日志；忙时后端 409，toast 显示占用方与是否需重新触发 */
$('btnTraeCheckin').onclick = async () => {
  const b = $('btnTraeCheckin');
  b.disabled = true;
  try {
    await api('trae/checkin', { method: 'POST' });
    toast('签到已发起，结果见运行日志', 'ok');
  } catch (e) { toast('签到未发起：' + e.message, 'err'); }
  finally { b.disabled = false; }
};

/* ── 渠道分组（COSY 协议族）─────────────────────────────────────────
   阿里渠道 = qoder / qodercn / aiwork / qwenwork；
   华为渠道 = codearts / officeace；
   其他渠道 = autoclaw / loomy / comate。
   每渠道一个 box：状态探测 404 = 渠道未装配（隐藏 box）；全 404 = 显示「未启用」整卡。
   账号行操作对齐 TRAE 视图（启停/刷新/移除），aiwork 另有额度列/签到。 */
const COSY_CHANNELS = ['qoder', 'qodercn', 'aiwork', 'qwenwork'];
const HW_CHANNELS = ['codearts', 'officeace'];
const OTHER_COSY_CHANNELS = ['autoclaw'];
let cosyLoginPending = null, cosyLoginTimer = null, cosyLoginCh = null;
let cosyEnabled = { qoder: null, qodercn: null, aiwork: null, qwenwork: null, codearts: null, officeace: null, autoclaw: null }; // null=未知（未探测）

// probeChannel 探测单渠道状态；404（未装配）返回 null。
async function probeChannel(ch) {
  try { return await api(ch + '/status'); }
  catch (e) { if (String(e.message).includes('404')) return null; throw e; }
}

// probeGroup 并发探测一组渠道，逐 box 隐藏/显示并渲染账号表；返回是否有任一渠道装配。
async function probeGroup(channels, quiet) {
  const results = await Promise.all(channels.map(async ch => {
    try { return { ch, st: await probeChannel(ch) }; }
    catch (e) { throw e; }
  }));
  let any = false;
  for (const { ch, st } of results) {
    const box = $('cosyBox-' + ch);
    const on = !!st;
    cosyEnabled[ch] = on;
    if (box) box.hidden = !on;
    if (!on) continue;
    any = true;
    $('cosyNote-' + ch).textContent = st.servable ? '渠道可服务' : (st.has_accounts ? '账号均在冷却/禁用' : '暂无账号');
    await renderCosyAccounts(ch, quiet);
    if (ch === 'qoder') await loadQoderActivity();
  }
  return any;
}

async function loadCosy(quiet) {
  const any = await probeGroup(COSY_CHANNELS, quiet);
  $('cosyDisabled').hidden = any;
  $('cosyMain').style.display = any ? '' : 'none';
}

/* 华为渠道：CodeArts / OfficeAce */
async function loadHw(quiet) {
  const any = await probeGroup(HW_CHANNELS, quiet);
  $('hwDisabled').hidden = any;
  $('hwMain').style.display = any ? '' : 'none';
}

/* 其他渠道：AutoClaw（COSY 通用）+ Loomy / Comate（各自导入制） */
async function loadOther(quiet) {
  const anyCosy = await probeGroup(OTHER_COSY_CHANNELS, quiet);
  const anyLoomy = await loadLoomy(quiet);
  const anyComate = await loadComate(quiet);
  const any = anyCosy || anyLoomy || anyComate;
  $('otherDisabled').hidden = any;
  $('otherMain').style.display = any ? '' : 'none';
}

// reloadChannel 按渠道所属分组刷新对应视图（账号操作后调用）。
function reloadChannel(ch) {
  if (ch === 'doubao') loadTrae(true);
  else if (HW_CHANNELS.includes(ch)) loadHw(true);
  else if (ch === 'loomy') loadLoomy(true);
  else if (ch === 'comate') loadComate(true);
  else if (OTHER_COSY_CHANNELS.includes(ch)) loadOther(true);
  else loadCosy(true);
}

/* Qoder 活跃天数快照：纯本地状态，不触发上游请求，5s 轮询可安全调用。
   服务端按日离线结算，当天保活后数值通常次日才涨；这里同时显示今日保活状态。 */
async function loadQoderActivity() {
  const el = $('cosyNote-qoder');
  if (!el) return;
  let r;
  try { r = await api('qoder/activity'); } catch (e) { return; }
  const list = r.accounts || [];
  if (!list.length) return;
  const brief = list.map(a =>
    String(a.uid || '').slice(0, 8) + ' 累计' + (a.active_days || 0) + '天/连续' +
    (a.consecutive_days || 0) + '天' + (a.keepalive_today ? ' ✓今日' : '')
  ).join(' · ');
  el.textContent = '活跃 ' + brief;
  el.title = list.map(a =>
    a.uid + '\n累计活跃 ' + (a.active_days || 0) + ' 天 / 当前连续 ' +
    (a.consecutive_days || 0) + ' 天 / 最长 ' + (a.max_consecutive_days || 0) + ' 天\n' +
    '最近活跃日 ' + (a.last_active_date || '—') + '\n' +
    (a.keepalive_today ? '今日已保活' : '今日未保活') + (a.model ? '（模型 ' + a.model + '）' : '') +
    (a.last_keepalive_msg ? '\n' + a.last_keepalive_msg : '')
  ).join('\n\n');
}
/* ── Loomy 渠道（讯飞 Loomy：导入制，无登录流/无签到）────────────────
   归入「其他渠道」视图：登录态来自桌面端 auth-session.json 导入。
   账号行操作复用 cosy-* 事件委托（后端 handler 同形态），余额列展示可用积分。 */
let loomyEnabled = null; // null=未知（未探测）

async function loadLoomy(quiet) {
  const box = $('cosyBox-loomy');
  let st = null;
  try { st = await api('loomy/status'); }
  catch (e) {
    if (!String(e.message).includes('404')) {
      if (!quiet) toast('读取 Loomy 渠道状态失败：' + e.message, 'err');
      return false;
    }
  }
  loomyEnabled = !!st;
  box.hidden = !st;
  if (!st) return false;
  $('cosyNote-loomy').textContent = st.servable ? '渠道可服务' : (st.has_accounts ? '账号均在冷却/禁用' : '暂无账号');
  await renderLoomyAccounts(quiet);
  return true;
}

async function renderLoomyAccounts(quiet) {
  const tb = $('cosyBody-loomy');
  let list;
  try { list = (await api('loomy/accounts')).accounts || []; }
  catch (e) {
    if (!quiet) toast('读取 Loomy 账号失败：' + e.message, 'err');
    return;
  }
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="5"><div class="empty"><div class="big">Loomy 账号是空的</div>点右上角「导入凭证」粘贴桌面端 auth-session.json 内容（Windows 默认在 C:\\Users\\Public\\Loomy\\&lt;hash&gt;\\userData\\auth-session.json）</div></td></tr>';
    return;
  }
  tb.innerHTML = list.map(s => {
    let cls = '', tag;
    if (s.disabled) { cls = 'off'; tag = '<span class="tag bad">已禁用</span>'; }
    else if (s.cooling) { cls = 'cool'; tag = '<span class="tag warn">冷却中</span>'; }
    else tag = '<span class="tag ok">可用</span>';
    const note = s.reason ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' + esc(s.reason) + '</div>' : '';
    const name = s.nickname ? esc(s.nickname) : '<span class="hint">未命名</span>';
    const uidShort = s.uid.length > 12 ? s.uid.slice(0, 12) + '…' : s.uid;
    const err = s.err_count ? ' · 连败 ' + s.err_count : '';
    // 余额列：credits=可用积分（applyPoints 回写池）。从未查过积分（credits=0
    // 且未标记耗尽）显示 —，点「积分」查实时值；cosy.Pool.Status 的 Exhausted
    // 语义是 credits<=0，未查询时会误标，故这里以 credits>0 为主判据。
    const bal = s.credits > 0 ? s.credits
      : (s.exhausted && (s.reason || '').includes('积分') ? '<span class="tag bad">已耗尽</span>' : '—');
    // 导入时间：Cred.UpdatedAt（Unix 秒）。
    const imp = s.updated_at > 0 ? new Date(s.updated_at * 1000).toLocaleString() : '—';
    const toggle = s.disabled
      ? '<button class="xs" data-a="cosy-enable" data-ch="loomy" data-u="' + esc(s.uid) + '">启用</button>'
      : '<button class="xs" data-a="cosy-disable" data-ch="loomy" data-u="' + esc(s.uid) + '">禁用</button>';
    return '<tr class="' + cls + '" title="uid: ' + esc(s.uid) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td>' + name +
        '<div class="hint" style="font-size:11.5px;color:var(--ink-3)">' + esc(uidShort) + err + '</div>' + note + '</td>' +
      '<td>' + tag + '</td>' +
      '<td>' + bal + '</td>' +
      '<td>' + imp + '</td>' +
      '<td class="c-acts">' +
      '<button class="xs" data-a="cosy-credits" data-ch="loomy" data-u="' + esc(s.uid) + '" title="查实时积分（累计/今日/可用三桶）">积分</button>' +
      toggle +
      '<button class="xs" data-a="cosy-refresh" data-ch="loomy" data-u="' + esc(s.uid) + '">刷新</button>' +
      '<button class="xs ghost" data-a="cosy-json" data-ch="loomy" data-u="' + esc(s.uid) + '">凭证</button>' +
      '<button class="xs ghost danger" data-a="cosy-del" data-ch="loomy" data-u="' + esc(s.uid) + '">移除</button></td>' +
      '</tr>';
  }).join('');
}

/* Loomy 导入（auth-session.json 形态）与模型目录刷新 */
$('btnLoomyImportToggle').onclick = () => { $('loomyImportPad').hidden = !$('loomyImportPad').hidden; };
$('btnLoomyImport').onclick = async () => {
  const t = $('loomyImportText').value.trim();
  const note = $('loomyImportNote');
  if (!t) { note.textContent = '请先粘贴内容'; return; }
  note.textContent = '导入中…';
  try {
    const r = await api('loomy/accounts/import', { method: 'POST', body: JSON.stringify({ json: t }) });
    note.textContent = '';
    $('loomyImportText').value = '';
    $('loomyImportPad').hidden = true;
    toast('已添加 Loomy 账号 ' + (r.uid || ''), 'ok');
    loadLoomy(true);
  } catch (e) { note.textContent = '导入失败：' + e.message; }
};
$('btnLoomyModels').onclick = async () => {
  const b = $('btnLoomyModels');
  b.disabled = true;
  try { const r = await api('loomy/models/refresh', { method: 'POST' }); toast('模型目录已刷新：' + r.count + ' 个', 'ok'); }
  catch (e) { toast('刷新失败（无可用账号或上游异常）：' + e.message, 'err'); }
  finally { b.disabled = false; }
};

/* ── Comate 渠道（百度 Comate：license key 导入制，无登录流/无签到/无积分）──
   归入「其他渠道」视图：凭证就是 license key（UUID 形态），粘贴即导入。
   账号行操作复用 cosy-* 事件委托（后端 handler 同形态），无余额列/积分按钮。 */
let comateEnabled = null; // null=未知（未探测）

async function loadComate(quiet) {
  const box = $('cosyBox-comate');
  let st = null;
  try { st = await api('comate/status'); }
  catch (e) {
    if (!String(e.message).includes('404')) {
      if (!quiet) toast('读取 Comate 渠道状态失败：' + e.message, 'err');
      return false;
    }
  }
  comateEnabled = !!st;
  box.hidden = !st;
  if (!st) return false;
  $('cosyNote-comate').textContent = st.servable ? '渠道可服务' : (st.has_accounts ? '账号均在冷却/禁用' : '暂无账号');
  await renderComateAccounts(quiet);
  return true;
}

async function renderComateAccounts(quiet) {
  const tb = $('cosyBody-comate');
  let list;
  try { list = (await api('comate/accounts')).accounts || []; }
  catch (e) {
    if (!quiet) toast('读取 Comate 账号失败：' + e.message, 'err');
    return;
  }
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="4"><div class="empty"><div class="big">Comate 账号是空的</div>点右上角「导入 Key」粘贴 license key（UUID 形态，如 07523be7-8390-402e-840c-adfbbd1a8ed7，长期有效）</div></td></tr>';
    return;
  }
  tb.innerHTML = list.map(s => {
    let cls = '', tag;
    if (s.disabled) { cls = 'off'; tag = '<span class="tag bad">已禁用</span>'; }
    else if (s.cooling) { cls = 'cool'; tag = '<span class="tag warn">冷却中</span>'; }
    else tag = '<span class="tag ok">可用</span>';
    const note = s.reason ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' + esc(s.reason) + '</div>' : '';
    const name = s.nickname ? esc(s.nickname) : '<span class="hint">未命名</span>';
    const uidShort = s.uid.length > 12 ? s.uid.slice(0, 12) + '…' : s.uid;
    const err = s.err_count ? ' · 连败 ' + s.err_count : '';
    const imp = s.updated_at > 0 ? new Date(s.updated_at * 1000).toLocaleString() : '—';
    const toggle = s.disabled
      ? '<button class="xs" data-a="cosy-enable" data-ch="comate" data-u="' + esc(s.uid) + '">启用</button>'
      : '<button class="xs" data-a="cosy-disable" data-ch="comate" data-u="' + esc(s.uid) + '">禁用</button>';
    return '<tr class="' + cls + '" title="uid: ' + esc(s.uid) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td>' + name +
        '<div class="hint" style="font-size:11.5px;color:var(--ink-3)">' + esc(uidShort) + (s.key_tail ? ' · key ' + esc(s.key_tail) : '') + err + '</div>' + note + '</td>' +
      '<td>' + tag + '</td>' +
      '<td>' + imp + '</td>' +
      '<td class="c-acts">' +
      toggle +
      '<button class="xs" data-a="cosy-refresh" data-ch="comate" data-u="' + esc(s.uid) + '">探活</button>' +
      '<button class="xs ghost" data-a="cosy-json" data-ch="comate" data-u="' + esc(s.uid) + '">凭证</button>' +
      '<button class="xs ghost danger" data-a="cosy-del" data-ch="comate" data-u="' + esc(s.uid) + '">移除</button></td>' +
      '</tr>';
  }).join('');
}

/* Comate 导入（单行粘贴 license key 即可，也接受 {"key":...} JSON）与模型目录刷新 */
$('btnComateImportToggle').onclick = () => { $('comateImportPad').hidden = !$('comateImportPad').hidden; };
$('btnComateImport').onclick = async () => {
  const t = $('comateImportText').value.trim();
  const note = $('comateImportNote');
  if (!t) { note.textContent = '请先粘贴 license key'; return; }
  note.textContent = '导入中…';
  try {
    const r = await api('comate/accounts/import', { method: 'POST', body: JSON.stringify({ json: t }) });
    note.textContent = '';
    $('comateImportText').value = '';
    $('comateImportPad').hidden = true;
    toast('已添加 Comate 账号 ' + (r.uid || ''), 'ok');
    loadComate(true);
  } catch (e) { note.textContent = '导入失败：' + e.message; }
};
$('btnComateModels').onclick = async () => {
  const b = $('btnComateModels');
  b.disabled = true;
  try { const r = await api('comate/models/refresh', { method: 'POST' }); toast('模型目录已刷新：' + r.count + ' 个', 'ok'); }
  catch (e) { toast('刷新失败（无可用账号或上游异常）：' + e.message, 'err'); }
  finally { b.disabled = false; }
};

/* 账号表列数：qoder/qodercn/qwenwork/aiwork 有额度/余额列，其余无。 */
function cosyCols(ch) { return (ch === 'qoder' || ch === 'qodercn' || ch === 'qwenwork' || ch === 'aiwork') ? 6 : 5; }
async function renderCosyAccounts(ch, quiet) {
  const tb = $('cosyBody-' + ch);
  let list;
  try { list = (await api(ch + '/accounts')).accounts || []; }
  catch (e) {
    if (!quiet) toast('读取 ' + ch + ' 账号失败：' + e.message, 'err');
    return;
  }
  if (!list.length) {
    const tip = ch === 'qoder' ? '点右上角「设备流登录」添加账号，或粘贴凭证 JSON 导入'
      : ch === 'qodercn' ? '点右上角「导入凭证」粘贴账号 JSON（嵌套 auth/account 或扁平形态）'
      : ch === 'aiwork' ? '点右上角「导入凭证」粘贴 sk（sk-...），或凭证 JSON / 控制面 .env 文本'
      : ch === 'codearts' ? '点右上角「Web 登录」完成华为云授权（portal 自动回调落盘），或粘贴凭证 JSON 导入'
      : ch === 'doubao' ? '点右上角「导入凭证」粘贴 www.doubao.com 的 sessionid cookie 值（DevTools → Application → Cookies → sessionid）'
      : ch === 'officeace' ? '点右上角「Web 登录」完成华为云授权（云端轮询取码自动落盘），或粘贴凭证 JSON 导入'
      : ch === 'autoclaw' ? '点右上角「手机登录」完成验证码登录（发码 → 填验证码），或粘贴 token / 桌面端 auth.json 导入'
      : '从桌面端解密 auth-v2.dat 后点「导入凭证」粘贴 JSON';
    tb.innerHTML = '<tr><td colspan="' + cosyCols(ch) + '"><div class="empty"><div class="big">' + ch + ' 账号是空的</div>' + tip + '</div></td></tr>';
    return;
  }
  tb.innerHTML = list.map(s => {
    let cls = '', tag;
    // need_relogin：凭据已无法续期自愈（缺 RT / RT 已过期，上游 STS5.1806），
    // 任何保活都刷不回来，只能重新 Web 登录授权。
    if (s.disabled) { cls = 'off'; tag = '<span class="tag bad">已禁用</span>'; }
    else if (s.need_relogin) { cls = 'off'; tag = '<span class="tag bad">需重新登录</span>'; }
    else if (s.cooling) { cls = 'cool'; tag = '<span class="tag warn">冷却中</span>'; }
    else tag = '<span class="tag ok">可用</span>';
    const note = (s.reason || s.relogin_reason)
      ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' +
        esc(s.reason || s.relogin_reason) + '</div>'
      : '';
    // qoder：上次签到时间与结果（含「无活动/风控/凭证过期」等可读原因）。
    const ckNote = ch === 'qoder' && s.last_checkin_at
      ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3)">上次签到 ' +
        new Date(s.last_checkin_at * 1000).toLocaleString() + (s.last_checkin_msg ? '：' + esc(s.last_checkin_msg) : '') + '</div>'
      : '';
    const name = s.nickname ? esc(s.nickname) : '<span class="hint">未命名</span>';
    const sub = ch === 'qoder' ? (s.email || '')
      : ch === 'qodercn' ? (s.plan || '')
      : ch === 'aiwork' ? ''
      : ch === 'codearts' ? (s.user_name || '')
      : ch === 'doubao' ? ''
      : ch === 'officeace' ? (s.base_url || '')
      : ch === 'autoclaw' ? (s.email || s.user_id || '')
      : (s.email || s.username || '');
    const uidShort = s.uid.length > 12 ? s.uid.slice(0, 12) + '…' : s.uid;
    const err = s.err_count ? ' · 连败 ' + s.err_count : '';
    // Token/凭据到期列：qoder=dt_expires_at / qwenwork=token_expires_at（Unix 秒）；
    // codearts/officeace=expires_at_ms（毫秒）；doubao 的 sessionid 无到期时间，
    // 该列复用为「冷却至」。
    const expAtMs = s.expires_at_ms || 0;
    const expAt = s.dt_expires_at || s.token_expires_at || 0;
    let exp = '—';
    if (ch === 'doubao' || ch === 'aiwork') exp = s.until ? new Date(s.until).toLocaleString() : '—';
    else if (expAtMs > 0) exp = new Date(expAtMs).toLocaleString();
    else if (expAt > 0) exp = new Date(expAt * 1000).toLocaleString();
    const balance = (ch === 'qodercn' || ch === 'qwenwork' || ch === 'aiwork')
      ? '<td>' + (ch === 'aiwork'
          ? (s.credits > 0 ? s.credits : (s.credits === 0 ? '<span class="tag bad">已耗尽</span>' : '—'))
          : (s.credits > 0 || s.exhausted ? (s.exhausted ? '<span class="tag bad">已耗尽</span>' : s.credits) : (s.credits || '—'))) + '</td>'
      : ch === 'qoder'
      ? '<td>' + (!s.balance_known ? '—'
          : (s.exhausted ? '<span class="tag bad">已耗尽</span>' : (s.balance_remain > 0 ? s.balance_remain : '<span class="tag warn">0</span>'))) + '</td>'
      : '';
    const toggle = s.disabled
      ? '<button class="xs" data-a="cosy-enable" data-ch="' + ch + '" data-u="' + esc(s.uid) + '">启用</button>'
      : '<button class="xs" data-a="cosy-disable" data-ch="' + ch + '" data-u="' + esc(s.uid) + '">禁用</button>';
    // 按钮顺序固定两段：签到 → 积分余额 → （渠道特有 → 启停/刷新/凭证/移除）。
    const checkinBtn =
      (ch === 'qoder' || ch === 'qodercn' || ch === 'qwenwork' || ch === 'codearts' || ch === 'aiwork'
        ? '<button class="xs ghost" data-a="cosy-checkin" data-ch="' + ch + '" data-u="' + esc(s.uid) + '"' +
          (s.checkin_done ? ' title="今日已签到；点击可重新执行"' : ' title="只签这一个账号（单次上游调用，立即返回）"') + '>' +
          (s.checkin_done ? '已签' : '签到') + '</button>'
        : '');
    const creditsBtn =
      (ch === 'qoder' || ch === 'qodercn' || ch === 'qwenwork' || ch === 'aiwork'
        ? '<button class="xs" data-a="cosy-credits" data-ch="' + ch + '" data-u="' + esc(s.uid) + '">' + (ch === 'qoder' ? '余额' : '积分') + '</button>'
        : '') +
      (ch === 'codearts' ? '<button class="xs" data-a="cosy-balance" data-ch="' + ch + '" data-u="' + esc(s.uid) + '">查余额</button>' : '') +
      (ch === 'officeace' ? '<button class="xs" data-a="cosy-balance" data-ch="' + ch + '" data-u="' + esc(s.uid) + '">查余额</button>' : '');
    // Qoder 专属：单账号保活（发一次完整真实对话，累加服务端连续活跃天数）。
    const keepaliveBtn = ch === 'qoder'
      ? '<button class="xs ghost" data-a="cosy-keepalive" data-ch="qoder" data-u="' + esc(s.uid) + '"' +
        ' title="只保活这一个账号（一次极小真实对话，立即返回结果）">保活</button>'
      : '';
    const extraBtns = checkinBtn + creditsBtn + keepaliveBtn;
    return '<tr class="' + cls + '" title="uid: ' + esc(s.uid) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td>' + name + (sub ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3)">' + esc(sub) + '</div>' : '') +
        '<div class="hint" style="font-size:11.5px;color:var(--ink-3)">' + esc(uidShort) + err + '</div>' + note + ckNote + '</td>' +
      '<td>' + tag + '</td>' +
      balance +
      '<td>' + exp + '</td>' +
      '<td class="c-acts">' +
      extraBtns +
      toggle +
      '<button class="xs" data-a="cosy-refresh" data-ch="' + ch + '" data-u="' + esc(s.uid) + '">' +
        (ch === 'doubao' ? '检测' : '刷新') + '</button>' +
      (ch === 'doubao' ? '' : '<button class="xs ghost" data-a="cosy-json" data-ch="' + ch + '" data-u="' + esc(s.uid) + '">凭证</button>') +
      '<button class="xs ghost danger" data-a="cosy-del" data-ch="' + ch + '" data-u="' + esc(s.uid) + '">移除</button></td>' +
      '</tr>';
  }).join('');
}

/* 账号行操作（事件委托挂 document：表格 innerHTML 全量重渲染后仍有效） */
document.addEventListener('click', async ev => {
  const b = ev.target.closest('button[data-a^="cosy-"]');
  if (!b) return;
  const ch = b.dataset.ch, uid = b.dataset.u, act = b.dataset.a, enc = encodeURIComponent(uid);
  if (act === 'cosy-enable' || act === 'cosy-disable') {
    b.disabled = true;
    try {
      await api(ch + '/accounts/' + enc, { method: 'PATCH', body: JSON.stringify({ action: act === 'cosy-enable' ? 'enable' : 'disable' }) });
      toast(act === 'cosy-enable' ? '已启用' : '已禁用', 'ok');
      reloadChannel(ch);
    } catch (e) { toast('操作失败：' + e.message, 'err'); b.disabled = false; }
    return;
  }
  if (act === 'cosy-keepalive') {
    b.disabled = true;
    try {
      const r = await api('qoder/accounts/' + enc + '/keepalive', { method: 'POST' });
      if (r.already) toast('今日已保活', 'ok');
      else if (r.ok) toast('保活成功（模型 ' + (r.model || '—') + '，累计活跃 ' + (r.active_days || 0) + ' 天）', 'ok');
      else toast('保活失败：' + (r.msg || '未知原因'), 'err');
      reloadChannel(ch);
    } catch (e) { toast('保活失败：' + e.message, 'err'); }
    finally { b.disabled = false; }
    return;
  }
  if (act === 'cosy-refresh') {
    const idle = ch === 'doubao' ? '检测' : '刷新';
    b.disabled = true; b.textContent = ch === 'doubao' ? '检测中…' : '刷新中…';
    try {
      const r = await api(ch + '/accounts/' + enc + '/refresh', { method: 'POST' });
      // doubao 的 refresh 是 sessionid 有效性探测（返回 ok 布尔），不是续期；
      // loomy 的 refresh 是探活 + 积分回写（session 不存在续期概念）；
      // comate 的 refresh 是 license key 探活（无积分回写）。
      if (ch === 'doubao') toast(r.ok ? 'sessionid 有效' : 'sessionid 已失效，请重新导入', r.ok ? 'ok' : 'err');
      else toast(ch === 'loomy' ? '已刷新（探活通过，积分已回写）' : ch === 'comate' ? '已刷新（key 探活通过）' : ch === 'aiwork' ? '已刷新（sk 探活通过，额度已回写）' : 'Token 已刷新', 'ok');
      reloadChannel(ch);
    } catch (e) { toast('刷新失败：' + e.message, 'err'); }
    finally { b.disabled = false; b.textContent = idle; }
    return;
  }
  if (act === 'cosy-credits') {
    b.disabled = true;
    try {
      const r = await api(ch + '/accounts/' + enc + '/credits', { method: 'POST' });
      // qwenwork 可能返回 known=false（该套餐上游未下发 quota 端点，非故障）。
      if (r.known === false) {
        toast('上游未下发该账号的额度数据（免费/试用套餐常态）', 'warn');
        return;
      }
      let msg = '剩余额度 ' + r.credit + (r.exceeded ? '（已超限，冷却中）' : '');
      if (Array.isArray(r.buckets) && r.buckets.length) {
        msg += '\n' + r.buckets.map(x => x.name + ': ' + (x.remain ?? '—') + (x.total != null ? '/' + x.total : '')).join('，');
      }
      toast(msg, r.exceeded ? 'err' : 'ok');
      reloadChannel(ch);
    } catch (e) { toast('查询失败：' + e.message, 'err'); }
    finally { b.disabled = false; }
    return;
  }
  if (act === 'cosy-checkin') {
    // qoder/qodercn/qwenwork 单账号签到；codearts 单账号每日签到领积分
    // （活动福利：拉列表 → 领取 → 确认到账）。单次上游调用同步返回；
    // 批量任务占用闸门时后端 409（提示里带占用方名）。
    const old = b.textContent;
    b.disabled = true; b.textContent = '签到中…';
    try {
      const r = await api(ch + '/accounts/' + enc + '/checkin', { method: 'POST' });
      if (ch === 'aiwork') {
        // AiWork 返回面向日志的一行文本（line）；失败时同样带原因（如仅 sk 无控制面凭证）。
        const line = String(r.line || '');
        const bad = /失败|不支持|不存在/.test(line);
        toast(line || '签到完成', bad ? 'err' : 'ok');
      } else {
        // 阶段标签：直接看出卡在「列表请求失败 / 列表为空 / 缺风控头 / 领取被拒 / 凭证过期」。
        const stage = { ok: '成功', already: '已领过', list_empty: '列表为空', no_risk: '缺风控头', token_expired: '凭证过期', risk_limited: '风控限制', upstream_error: '上游异常', claim_rejected: '领取被拒', unknown_status: '状态未知' }[r.stage] || '';
        const pfx = stage && stage !== '成功' ? '[' + stage + '] ' : '';
        let msg;
        if (r.already) msg = '今天已签到';
        else if (r.reward > 0) msg = '签到成功，领取 ' + r.reward + ' credits' + (r.days > 0 ? '（' + r.days + ' 天有效）' : '');
        else if (r.no_claim) msg = pfx + (r.msg || '今日无可领取的签到活动');
        else if (r.credits > 0) msg = '签到成功，领取 ' + r.credits + ' 积分';
        else msg = pfx + (r.msg || '签到完成');
        toast(msg, (r.ok || r.already) ? 'ok' : (r.no_claim ? 'warn' : 'err'));
      }
      reloadChannel(ch);
    } catch (e) { toast('签到失败：' + e.message, 'err'); }
    finally { b.disabled = false; b.textContent = old; }
    return;
  }
  if (act === 'cosy-balance') {
    b.disabled = true;
    try {
      const r = await api(ch + '/accounts/' + enc + '/balance', { method: 'POST' });
      if (ch === 'codearts') {
        const parts = [];
        if (r.statistics && Array.isArray(r.statistics.meters)) {
          r.statistics.meters.forEach(m => {
            if (m.credit_remaining != null) parts.push(m.label + ' 余 ' + m.credit_remaining);
            else if (m.allowance_tokens) parts.push(m.label + ' 用 ' + m.used_tokens + '/' + m.allowance_tokens);
          });
        }
        if (r.benefit) parts.push('福利日池 ' + r.benefit.daily_tokens_used + '/' + (r.benefit.daily_token_limit > 0 ? r.benefit.daily_token_limit : '无上限'));
        else if (r.benefit_absent) parts.push('无福利池');
        toast(parts.length ? parts.join('，') : '已查询（无明细）', 'ok');
      } else {
        const sub = r.subscription || {};
        toast('可用 ' + sub.available + ' ' + (sub.unit || '积分') + '（套餐 ' + sub.remainQuota + ' + 奖励 ' + ((sub.available || 0) - (sub.remainQuota || 0)) + '）', 'ok');
      }
      reloadChannel(ch);
    } catch (e) { toast('查询失败：' + e.message, 'err'); }
    finally { b.disabled = false; }
    return;
  }
  if (act === 'cosy-json') {
    try {
      const r = await fetch('/panel/api/' + ch + '/accounts/' + enc + '/json', { headers: { 'Authorization': 'Bearer ' + (localStorage.getItem(LS_KEY) || '') } });
      const t = await r.text();
      if (!r.ok) throw new Error(t || ('HTTP ' + r.status));
      navigator.clipboard.writeText(t).then(
        () => toast('凭证 JSON 已复制到剪贴板', 'ok'),
        () => { prompt('复制失败，请手动复制：', t); });
    } catch (e) { toast('读取凭证失败：' + e.message, 'err'); }
    return;
  }
  if (act === 'cosy-del') {
    if (!confirm('移除 ' + ch + ' 账号 ' + uid + '？将删除 auths/ 下的凭证文件，不可恢复。')) return;
    b.disabled = true;
    try {
      await api(ch + '/accounts/' + enc, { method: 'DELETE' });
      toast('已移除', 'ok');
      reloadChannel(ch);
    } catch (e) { toast('移除失败：' + e.message, 'err'); b.disabled = false; }
  }
});

/* 凭证导入（每渠道独立 pad + 按钮；覆盖全部 COSY 形态渠道，含华为/其他分组） */
const COSY_IMPORT_CHANNELS = COSY_CHANNELS.concat(HW_CHANNELS, OTHER_COSY_CHANNELS, ['doubao']);
COSY_IMPORT_CHANNELS.forEach(ch => {
  $('btnCosyImportToggle-' + ch).onclick = () => { $('cosyImportPad-' + ch).hidden = !$('cosyImportPad-' + ch).hidden; };
  $('btnCosyImport-' + ch).onclick = async () => {
    const t = $('cosyImportText-' + ch).value.trim();
    const note = $('cosyImportNote-' + ch);
    if (!t) { note.textContent = '请先粘贴内容'; return; }
    note.textContent = '导入中…';
    try {
      const r = await api(ch + '/accounts/import', { method: 'POST', body: JSON.stringify({ json: t }) });
      note.textContent = '';
      $('cosyImportText-' + ch).value = '';
      toast('已添加 ' + ch + ' 账号 ' + (r.nickname || r.uid || r.name || ''), 'ok');
      reloadChannel(ch);
    } catch (e) { note.textContent = '导入失败：' + e.message; }
  };
});

/* COSY 设备流登录（qoder/qodercn/qwenwork/codearts/officeace 五渠道共用一套流程：
   POST {ch}/login → 打开 verify_url → 2s 轮询 {ch}/login/result → ok 收尾；
   codearts 的回调经本机 :18081/oauth/callback 自动完成（portal 只认 port），
   officeace 由服务端轮询云端取码，前端轮询 login/result 语义一致） */
const COSY_LOGIN_CHANNELS = ['qoder', 'qodercn', 'qwenwork', 'codearts', 'officeace'];
function cosySetLoginUI(ch, on) {
  $('cosyLoginPad-' + ch).hidden = !on;
  $('btnCosyLogin-' + ch).disabled = on;
}
function stopCosyLogin() { if (cosyLoginTimer) { clearInterval(cosyLoginTimer); cosyLoginTimer = null; } }
COSY_LOGIN_CHANNELS.forEach(ch => {
  $('btnCosyLogin-' + ch).onclick = async () => {
    stopCosyLogin();
    cosySetLoginUI(ch, true);
    cosyLoginCh = ch;
    $('cosyLoginMsg-' + ch).textContent = '正在生成登录链接…';
    $('cosyLoginUrl-' + ch).textContent = '';
    try {
      const r = await api(ch + '/login', { method: 'POST', body: '{}' });
      cosyLoginPending = r.nonce;
      $('cosyLoginMsg-' + ch).textContent = '请在打开的页面完成登录并确认授权，成功后自动导入';
      $('cosyLoginUrl-' + ch).textContent = r.verify_url;
      open(r.verify_url, '_blank');
      cosyLoginTimer = setInterval(pollCosyLogin, 2000);
    } catch (e) {
      cosySetLoginUI(ch, false);
      toast('发起登录失败：' + e.message, 'err');
    }
  };
  $('btnCosyCancelLogin-' + ch).onclick = async () => {
    if (cosyLoginPending) {
      try { await api(ch + '/login/cancel', { method: 'POST', body: JSON.stringify({ nonce: cosyLoginPending }) }); }
      catch (e) { /* 会话可能已过期：忽略 */ }
    }
    stopCosyLogin();
    cosySetLoginUI(ch, false);
    cosyLoginPending = null;
  };
  $('btnCosyOpenUrl-' + ch).onclick = () => open($('cosyLoginUrl-' + ch).textContent, '_blank');
  $('btnCosyCopyUrl-' + ch).onclick = () => navigator.clipboard.writeText($('cosyLoginUrl-' + ch).textContent)
    .then(() => toast('链接已复制', 'ok'), () => toast('复制失败，请手动选择复制', 'err'));
});
async function pollCosyLogin() {
  const ch = cosyLoginCh || 'qoder';
  if (!cosyLoginPending) { stopCosyLogin(); return; }
  try {
    const r = await api(ch + '/login/result?nonce=' + encodeURIComponent(cosyLoginPending));
    if (r.status === 'ok' || r.status === 'error' || r.status === 'expired') {
      stopCosyLogin();
      cosySetLoginUI(ch, false);
      cosyLoginPending = null;
      if (r.status === 'ok') { toast(ch + ' 账号已添加：' + (r.name || r.uid), 'ok'); reloadChannel(ch); }
      else toast('登录' + (r.status === 'expired' ? '会话已过期' : '失败') + '：' + (r.error || ''), 'err');
    }
  } catch (e) {
    if (String(e.message).includes('404')) {
      stopCosyLogin();
      cosySetLoginUI(ch, false);
      cosyLoginPending = null;
      toast('登录会话已过期，请重试', 'err');
    }
  }
}

/* COSY 渠道「全部签到」：qoder / qodercn / qwenwork（sash campaigns）、
   codearts（活动福利每日签到领积分：拉活动列表 → 领取 → 确认到账）后台执行，
   结果看运行日志；忙时后端 409，toast 显示占用方与是否需重新触发。
   officeace / autoclaw 保持各自绑定。 */
const COSY_CHECKIN_CHANNELS = ['qoder', 'qodercn', 'qwenwork', 'codearts', 'aiwork'];
COSY_CHECKIN_CHANNELS.forEach(ch => {
  $('btnCosyCheckin-' + ch).onclick = async () => {
    const b = $('btnCosyCheckin-' + ch);
    b.disabled = true;
    try {
      await api(ch + '/checkin', { method: 'POST' });
      toast('签到已发起，结果见运行日志', 'ok');
    } catch (e) { toast('签到未发起：' + e.message, 'err'); }
    finally { b.disabled = false; }
  };
});

/* Qoder「全部保活」：后台串行错峰执行（每账号一次完整真实对话），
   逐账号结果实时写运行日志；同一时刻只跑一个批量任务，忙时后端 409。 */
$('btnCosyKeepalive-qoder').onclick = async () => {
  const b = $('btnCosyKeepalive-qoder');
  b.disabled = true;
  try {
    await api('qoder/keepalive', { method: 'POST' });
    toast('保活已发起（账号间随机错峰，结果见运行日志）', 'ok');
    setTimeout(() => { loadQoderActivity(); }, 1500);
  } catch (e) { toast('保活未发起：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
$('btnCosyCheckin-officeace').onclick = async () => {
  const b = $('btnCosyCheckin-officeace');
  b.disabled = true;
  try {
    await api('officeace/checkin', { method: 'POST' });
    toast('签到已发起，结果见运行日志', 'ok');
  } catch (e) { toast('签到未发起：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
$('btnCosyModels-qodercn').onclick = async () => {
  const b = $('btnCosyModels-qodercn');
  b.disabled = true;
  try { const r = await api('qodercn/models/refresh', { method: 'POST' }); toast('模型目录已刷新：' + r.count + ' 个', 'ok'); }
  catch (e) { toast('刷新失败（静态兜底生效中）：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
$('btnCosyModels-qwenwork').onclick = async () => {
  const b = $('btnCosyModels-qwenwork');
  b.disabled = true;
  try { const r = await api('qwenwork/models/refresh', { method: 'POST' }); toast('模型目录已刷新：' + r.count + ' 个', 'ok'); }
  catch (e) { toast('刷新失败（静态兜底生效中）：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
$('btnCosyModels-aiwork').onclick = async () => {
  const b = $('btnCosyModels-aiwork');
  b.disabled = true;
  try { const r = await api('aiwork/models/refresh', { method: 'POST' }); toast('模型目录已刷新：' + (r.count || 0) + ' 个', 'ok'); }
  catch (e) { toast('刷新失败（静态兜底生效中）：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
$('btnCosyModels-autoclaw').onclick = async () => {
  const b = $('btnCosyModels-autoclaw');
  b.disabled = true;
  try { const r = await api('autoclaw/models/refresh', { method: 'POST' }); toast('模型目录已刷新：' + r.count + ' 个', 'ok'); }
  catch (e) { toast('刷新失败：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
$('btnCosyCheckin-autoclaw').onclick = async () => {
  const b = $('btnCosyCheckin-autoclaw');
  b.disabled = true;
  try {
    await api('autoclaw/checkin', { method: 'POST' });
    toast('签到已发起，结果见运行日志', 'ok');
  } catch (e) { toast('签到发起失败：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
/* AutoClaw「手机登录」按钮：只展开本地两步面板（发码/填码），不走设备流轮询 */
$('btnCosyLogin-autoclaw').onclick = () => {
  const pad = $('cosyLoginPad-autoclaw');
  pad.hidden = !pad.hidden;
  $('btnCosyLogin-autoclaw').disabled = !pad.hidden;
  if (!pad.hidden) $('cosyLoginMsg-autoclaw').textContent = '填手机号 → 点发验证码';
};
/* 两步：发码 → 验证码（不是设备流，不走 login/result 轮询） */
$('btnCosySend-autoclaw').onclick = async () => {
  const phone = $('cosyPhone-autoclaw').value.trim();
  if (!/^1\d{10}$/.test(phone)) { toast('手机号格式不对（要 11 位数字）', 'err'); return; }
  const b = $('btnCosySend-autoclaw');
  b.disabled = true;
  try {
    await api('autoclaw/login/send-code', { method: 'POST', body: JSON.stringify({ phone }) });
    $('cosyLoginMsg-autoclaw').textContent = '验证码已发送，填到下面点登录';
    toast('验证码已发送', 'ok');
  } catch (e) { toast('发码失败：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
$('btnCosyVerify-autoclaw').onclick = async () => {
  const code = $('cosyCode-autoclaw').value.trim();
  if (!/^\d+$/.test(code)) { toast('验证码要纯数字', 'err'); return; }
  const b = $('btnCosyVerify-autoclaw');
  b.disabled = true;
  try {
    const r = await api('autoclaw/login/verify', { method: 'POST', body: JSON.stringify({ code }) });
    $('cosyLoginMsg-autoclaw').textContent = '登录成功：' + (r.name || r.uid);
    $('cosyCode-autoclaw').value = '';
    toast('登录成功，账号已加入列表', 'ok');
    reloadChannel('autoclaw');
  } catch (e) { toast('登录失败：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
/* AutoClaw「导入桌面端登录态」：读本机 auth.json（DPAPI 解密），免手工拷贝 */
$('btnAcDesktop-autoclaw').onclick = async () => {
  const b = $('btnAcDesktop-autoclaw');
  b.disabled = true;
  try {
    const r = await api('autoclaw/desktop/import', { method: 'POST', body: JSON.stringify({}) });
    toast('已导入桌面端登录态：' + (r.name || r.uid), 'ok');
    reloadChannel('autoclaw');
  } catch (e) { toast('导入桌面端登录态失败：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
/* 可用性探测：桌面端登录态读不到时把按钮置灰并给出原因，避免用户点了才报错 */
(async () => {
  const btn = $('btnAcDesktop-autoclaw');
  if (!btn) return;
  try {
    const s = await api('autoclaw/desktop');
    if (!s.available) {
      btn.disabled = true;
      btn.title = s.reason || '桌面端登录态不可用';
      btn.classList.remove('primary');
    }
  } catch (e) { /* 探测失败就保持按钮可用，点了由后端给具体原因 */ }
})();
$('btnCosyModels-codearts').onclick = async () => {
  const b = $('btnCosyModels-codearts');
  b.disabled = true;
  try { const r = await api('codearts/models/refresh', { method: 'POST' }); toast('模型目录已刷新：' + r.count + ' 个', 'ok'); }
  catch (e) { toast('刷新失败：' + e.message, 'err'); }
  finally { b.disabled = false; }
};
$('btnCosyModels-officeace').onclick = async () => {
  const b = $('btnCosyModels-officeace');
  b.disabled = true;
  try { const r = await api('officeace/models/refresh', { method: 'POST' }); toast('模型目录已刷新：' + r.count + ' 个（不可用模型已探测隐藏）', 'ok'); }
  catch (e) { toast('刷新失败：' + e.message, 'err'); }
  finally { b.disabled = false; }
};

/* ── 顶部动作 ─────────────────────────────────────────────────────── */
$('btnAdd').onclick = openAdd;
$('btnRefresh').onclick = async () => {
  const b = $('btnRefresh');
  b.disabled = true; b.textContent = '刷新中…';
  try {
    await api('balance_all', { method: 'POST' });
    // 后台逐号错峰刷新（分钟级），overview 由 5s 轮询自动反映结果
    toast('余额刷新已开始（后台执行，结果稍后自动更新）', 'ok');
  } catch (e) { toast('刷新失败：' + e.message, 'err'); }
  finally { b.disabled = false; b.textContent = '刷新'; }
};

/* ── 轮询 ─────────────────────────────────────────────────────────── */
function refreshVisible() {
  if (view === 'accounts') loadOverview(true);
  else if (view === 'logs') loadLogs();
  else if (view === 'trae') loadTrae(true);
  else if (view === 'cosy') loadCosy(true);
  else if (view === 'hw') loadHw(true);
  else if (view === 'other') loadOther(true);
  else if (view === 'taskscenter') reattachQueueView();
}
function start() {
  loadOverview(true);
  if (refTimer) clearInterval(refTimer);
  refTimer = setInterval(refreshVisible, 5000);
  checkAuthGate();
}
async function checkAuthGate() {
  try { await api('overview'); }
  catch (e) { if (String(e.message).includes('密钥') || String(e.message).includes('api_key')) return; }
}
start();

/* ── 积分任务 ─────────────────────────────────────────────────────── */
let taskUID = null;

// 可自动完成的任务（与后端 autoActions 表一致）：判据为行为事件、可经网关复现。
// 其余任务需在官方客户端内交互，面板只展示指引（行 title 提示）。
// 注意：键含点号（Model_chat_GLM5.2）必须加引号，否则会被解析成属性访问 + 数字字面量。
const AUTO_TASKS = {
  'chat_5': '上报 5 条对话活跃事件（自动补足差额）',
  'first_buddy': '上报解锁 → 同意协议 → 领取第一只 Buddy',
  'Model_chat_GLM5.2': '接受任务 → glm-5.2 真实对话一次 → 对齐模型上报',
  'RichMeow_Chat': '桌面指纹事件链上报（已验证可点亮）',
  'Buddy_App': '上报「进入 Buddy 应用」事件链（已验证可点亮）',
  'Buddy_App_QQ': '上报「进入企鹅教师助手」事件链（已验证可点亮）',
  'automation_1': '上报「定时任务创建」事件（已验证可点亮）',
  'Library_read': '上报「读资料库介绍」事件（已验证可点亮）',
  'template_5': '上报「使用模板创建任务」事件组 ×5（三账号实测点亮）',
  'playbook_prompt': '上报「灵感案例做同款发送 Prompt」事件组（三账号实测点亮）',
  'create_canvas': '上报「设计创意画布创建」事件组（三账号实测点亮，+300 分）',
  'expert_5': '真实专家召唤+使用链 ×5（专家市场+真实 chat，三账号实测点亮）',
  'Expert_team_use_3': '真实专家团召唤+使用链 ×3（三账号实测点亮）',
  'Hp_Appearance': '设置主题 API + 皮肤生效事件（两账号实测点亮）',
  'black_cat': '夜猫子：23:00–08:00 窗口内 glm-5.2 对话补足（窗口外提示等 23 点排程）',
  'Expert_lighthouse': '真实轻量云专家召唤+使用链（真实对话 requestId，两账号实测点亮）',
  'expert_use_maidehao': '召唤指定专家「中国电商运营专家」并真实对话一次（指定专家体验任务）',
  'expert_use_douyinyin': '召唤指定专家「抖音策略师」并真实对话一次（指定专家体验任务）',
  'expert_use_shangjia_xuanchuan': '召唤指定专家「商家宣传页与海报设计师」并真实对话一次（指定专家体验任务）',
  'expert_use_bowangwang': '召唤指定专家「直播电商教练」并真实对话一次（指定专家体验任务）',
  'WorkBuddy_Valorant': '搜索定位「无畏契约拼豆专家」并召唤+真实对话一次（活动限定任务）',
  'skill_1': '真实对话 + skill_info 技能加载事件（实测点亮）',
  'skill_share': '创建技能分享链接 + 上报分享动作（+50c+5e，纯 HTTP 实测点亮）',
  'school_season': '校园日（小程序口径）：accept → mini 对话+activityId 上报 → 领奖（+100c+5e）',
  'Sequential_Tasks_1': '小程序首对话（小程序口径）：accept → mini 对话上报 → 领奖（+100c+5e）',
  'Sequential_Tasks_2': '小程序选专家对话（小程序口径）：市场专家 id → accept → expert_actual_use 上报 → 领奖（+200c+5e）',
  'Sequential_Tasks_3': '小程序五次对话（小程序口径）：accept → mini 对话上报 ×5（自动补差额）→ 领奖（+300c+5e）',
  'Sequential_Tasks_4': '小程序定时任务（预留，每日零点解锁一环）：accept → 定时任务创建事件 → 领奖（判据待解锁验证）',
  'Sequential_Tasks_5': '小程序使用 GLM5.2（预留）：accept → 带模型字段的 mini 对话上报 → 领奖（判据待解锁验证）',
  'Sequential_Tasks_6': '小程序十次对话（预留）：accept → mini 对话上报 ×target（自动补差额）→ 领奖',
  'Sequential_Tasks_7': '体验灵感功能（预留，疑 PC 口径）：accept → 灵感事件组（PC+mp 双形态）→ 领奖（判据待解锁验证）'
};

function openTasks(uid) {
  taskUID = uid;
  $('taskWho').textContent = uid.slice(0, 16);
  $('taskVeil').classList.add('on');
  $('btnTaskReload').hidden = false;
  loadTasks();
}
function closeTasks() { $('taskVeil').classList.remove('on'); taskUID = null; }
$('btnCloseTask').onclick = closeTasks;
$('btnTaskReload').onclick = loadTasks;

// 全部接受：把该账号未接受的任务一次性报名（幂等，跳过已接受/已领取）。
$('btnTaskAcceptAll').onclick = async () => {
  if (!taskUID) return;
  const btn = $('btnTaskAcceptAll');
  btn.disabled = true; btn.textContent = '接受中…';
  try {
    const r = await api('accounts/' + encodeURIComponent(taskUID) + '/tasks/accept_all', { method: 'POST' });
    const n = r.accepted || 0;
    if (r.failed && r.failed.length) {
      toast(`已接受 ${n} 个，${r.failed.length} 个被上游拒绝（可重试）`, 'err');
    } else {
      toast(n ? `已接受 ${n} 个任务` : (r.message || '所有任务均已接受'), 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '全部接受'; loadTasks(); }
};

// 一键完成全部可自动任务（耗时较长：含真实对话，逐项回读验证）。
$('btnTaskAutoAll').onclick = async () => {
  if (!taskUID) return;
  const btn = $('btnTaskAutoAll');
  if (!confirm('将只对未完成的任务执行：补报对话事件、领取 Buddy、glm-5.2 对话、尝试上报。\n已领取/达标/未解锁的任务自动跳过（不发任何请求）；过程约 1-2 分钟（含真实对话），确认继续？')) return;
  btn.disabled = true; btn.textContent = '执行中…';
  try {
    const r = await api('accounts/' + encodeURIComponent(taskUID) + '/tasks/auto_all', { method: 'POST' });
    const okN = (r.results || []).filter(x => x.status === 'done').length;
    const skipN = (r.results || []).filter(x => x.status === 'skipped').length;
    const errN = (r.results || []).filter(x => x.status === 'error').length;
    if (okN === 0 && errN === 0) {
      // 全部被跳过（已领取/达标/未解锁）：没有任何完成请求发出，如实说明。
      toast(`没有需要执行的任务（跳过 ${skipN} 项：均已领取、达标或未解锁）`, 'ok');
    } else {
      toast(`执行完成：实际执行 ${okN} 项，跳过 ${skipN} 项${errN ? '，失败 ' + errN + ' 项' : ''}`, errN ? 'err' : 'ok');
    }
    console.log('auto_all results:', r.results);
  } catch (e) { toast(e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '一键完成可自动任务'; loadTasks(); }
};

async function loadTasks() {
  if (!taskUID) return;
  const st = $('taskState'), tb = $('taskTable');
  st.hidden = false;
  st.className = 'state';
  st.innerHTML = '<span class="dots">查询中</span>';
  tb.hidden = true;
  try {
    const d = await api('accounts/' + encodeURIComponent(taskUID) + '/tasks');
    const list = d.tasks || [];
    if (!list.length) {
      st.className = 'state';
      st.textContent = '该账号暂无任务';
      return;
    }
    // 有进度或可领取的排前面，已领取沉底——一眼看到"现在该做什么"。
    list.sort((a, b) => (a.claimed - b.claimed) || (b.claimable - a.claimable) || String(a.task_code).localeCompare(String(b.task_code)));
    $('taskBody').innerHTML = list.map(t => {
      // 进度：current 可能缺失（0 或被上游省略）——用 ?? 兜底，避免渲染成 "undefined / N"
      const cur = t.current ?? 0, tgt = t.target ?? 0;
      const prog = tgt ? cur + ' / ' + tgt : (tgt === 0 && cur > 0 ? String(cur) : '—');
      const parts = [];
      if (t.credit) parts.push('+' + t.credit + ' 分');
      if (t.energy) parts.push('+' + t.energy + ' 能');
      if (t.reward_buddy) parts.push('Buddy');
      const reward = parts.length ? parts.join(' ') : '—';
      const badge = t.claimed ? '<span class="tag ok">已领取</span>'
        : t.claimable ? '<span class="tag warn">可领取</span>'
        : t.locked ? '<span class="tag mute">未解锁</span>'
        : t.accept_status === 'accepted' ? '<span class="tag mute">进行中</span>'
        : '<span class="tag mute">未接受</span>';
      // 操作按钮。**「进行中」也必须有入口**（2026-10-31 用户反馈：卡在 0/N 的
      // 进行中任务没有任何按钮，成了死胡同）：
      //   - 可自动化的任务：未接受→「一键完成」，已接受（进行中）→「重新执行」
      //     （后端 accountTaskAuto 对未领取任务每次都重跑动作，幂等，天然支持重试）
      //   - 不可自动化且进行中：给一个「刷新」+ 提示需在官方客户端完成，不留空白
      const canAuto = !!AUTO_TASKS[t.task_code];
      const acted = t.claimed || t.locked ? ''
        : t.claimable ? '<button class="xs primary" data-t="claim" data-c="' + esc(t.task_code) + '">领取</button>'
        : canAuto ? '<button class="xs primary" data-t="auto" data-c="' + esc(t.task_code) + '" title="' + esc(AUTO_TASKS[t.task_code]) + '">' +
          (t.accept_status === 'accepted' ? '重新执行' : '一键完成') + '</button>'
        : t.accept_status === 'accepted'
          ? '<button class="xs ghost" data-t="reload" title="重新拉取该任务进度">刷新</button>'
          + '<span class="hint" style="font-size:11.5px;margin-left:6px">需在官方客户端完成</span>'
          : '<button class="xs" data-t="accept" data-c="' + esc(t.task_code) + '">接受</button>';
      // 操作指引（description/task_desc）挂 title 提示：如何完成交给用户看
      const tip = [t.title, t.task_desc || t.description, t.jump_url ? '跳转：' + t.jump_url : ''].filter(Boolean).join('\n');
      return '<tr title="' + esc(tip) + '"><td class="mark" aria-hidden="true"><i></i></td>' +
        '<td class="who"><div class="nm">' + esc(t.title || t.task_code) + '</div><div class="id">' + esc(t.task_code) + (t.tag ? ' · ' + esc(t.tag) : '') + '</div></td>' +
        '<td class="num">' + esc(prog) + '</td>' +
        '<td class="num">' + esc(reward) + '</td>' +
        '<td>' + badge + '</td>' +
        '<td class="acts">' + acted + '</td></tr>';
    }).join('');
    st.hidden = true;
    tb.hidden = false;
  } catch (e) {
    st.className = 'state err';
    st.textContent = e.message;
  }
}

$('taskBody').addEventListener('click', async ev => {
  const b = ev.target.closest('button[data-t]');
  if (!b || !taskUID) return;
  const kind = b.dataset.t, code = b.dataset.c;
  b.disabled = true;
  try {
    if (kind === 'auto') {
      // 一键完成：后端执行动作 → 回读进度 → 汇报（耗时可到分钟级，含真实对话）
      b.textContent = '执行中…';
      const r = await api('accounts/' + encodeURIComponent(taskUID) + '/tasks/auto', {
        method: 'POST', body: JSON.stringify({ task_code: code })
      });
      if (r.skipped) {
        toast(r.message || '已跳过', 'ok');
      } else {
        const advanced = r.progress_before !== r.progress_after;
        let msg = r.message || '已执行';
        if (r.progress_after) msg += `（进度 ${r.progress_before} → ${r.progress_after}）`;
        if (r.claimed) msg += '，奖励已自动到账';
        else if (r.claimable) msg += r.claim_error ? '，可点「领取」重试' : '';
        else if (r.attempt && !advanced) msg += '；进度未动，该任务可能需要官方客户端';
        toast(msg, (r.claimed || advanced) ? 'ok' : 'err');
      }
      loadOverview(true);
    } else if (kind === 'reload') {
      // 纯刷新：只重拉进度，不发任何上游写请求（不可自动化任务用）。
      toast('已刷新进度', 'ok');
    } else {
      const path = 'accounts/' + encodeURIComponent(taskUID) + '/tasks/' + (kind === 'claim' ? 'claim' : 'accept');
      const body = kind === 'claim' ? { task_code: code } : { task_codes: [code] };
      await api(path, { method: 'POST', body: JSON.stringify(body) });
      toast(kind === 'claim' ? '已领取奖励' : '已接受任务', 'ok');
      if (kind === 'claim') loadOverview(true);
    }
  } catch (e) { toast(e.message, 'err'); }
  finally { loadTasks(); }
});

/* ── 任务中心：开学季 + 全账号扫描/队列 ──────────────────────────── */
// 开学季任务单元：✓ 已领（绿）｜◐ x/y 进行中（琥珀）｜○ 未做（灰）
function staskHTML(t) {
  if (!t) return '<span class="stask todo"><span class="mark">·</span>—</span>';
  if (t.status === 'claimed') return '<span class="stask ok"><span class="mark">✓</span>已领</span>';
  if (t.status === 'completed') return '<span class="stask warn"><span class="mark">◆</span>可领</span>';
  if (t.status === 'in_progress') {
    const fr = t.target_count ? '<span class="fr">' + t.progress + '/' + t.target_count + '</span>' : '';
    return '<span class="stask warn"><span class="mark">◐</span>' + fr + '</span>';
  }
  return '<span class="stask todo"><span class="mark">○</span>未做</span>';
}
const LUCK_SVG = '<svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4"><path d="M3.2 5.2 5 1.8l3 2.4 3-2.4 1.8 3.4-1.4 2.6 1.4 2.6-3.4 2.2H6l-3.4-2.2 1.4-2.6z" opacity=".9"/><circle cx="8" cy="9" r="1.1" fill="currentColor" stroke="none"/></svg>';
const SCHOOL_TITLES = {
  share_invite: '分享活动 +100c', desktop_chat_1_time: '桌面端体验 +100c（单次）',
  chat_3_times: '和 AI 对话 3 次 +50c', expert_use: '召唤开学季专家 +50c',
  task_student_verify: '学生认证 +100c（需真实认证，不做）',
};

/* ── 精简 QR 编码器（券码二维码用）────────────────────────────────────
   规格子集：byte 模式、ECC L、版本 1-5（全部单纠错块，免块交织）、固定掩码 0。
   完整性：规范允许任选掩码（解码器按格式信息位自行去掩码），固定掩码不影响
   可扫描性；已用 python qrcode 库对多输入多版本做逐像素交叉验证（强制 byte
   模式 + mask 0，5/5 全部 diff=0）。面板 CSP 只允许 self，外链 QR 服务不可用。 */
// qr_gen.js —— 精简 QR 编码器（浏览器用 + node 可跑交叉验证）
// 规格子集：byte 模式、ECC L、版本 1-5（全部单纠错块，免块交织）、固定掩码 0。
// 完整性说明：规范允许编码器任选掩码（解码器按格式信息位自行去掩码），
// 固定掩码不影响可扫描性；券码为短文本，v1-5（26 字节起）绰绰有余。

// GF(256) 对数/指数表（本原多项式 0x11d）
const QR_EXP = new Array(512), QR_LOG = new Array(256);
(() => {
  let x = 1;
  for (let i = 0; i < 255; i++) { QR_EXP[i] = x; QR_LOG[x] = i; x <<= 1; if (x & 0x100) x ^= 0x11d; }
  for (let i = 255; i < 512; i++) QR_EXP[i] = QR_EXP[i - 255];
})();
const gmul = (a, b) => (a && b) ? QR_EXP[QR_LOG[a] + QR_LOG[b]] : 0;

// 各版本参数（下标 = 版本-1）：[数据码字数, 纠错码字数]，ECC L 单块
const QR_V = [[19, 7], [34, 10], [55, 15], [80, 20], [108, 26]];
// 对齐图案中心坐标（v2+；与定位图案重叠的位置在放置时跳过）
const QR_ALIGN = [[], [6, 18], [6, 22], [6, 26], [6, 30]];
const QR_MASK = (r, c) => (r + c) % 2 === 0; // 掩码模式 0

// 生成多项式（最高次系数在前，g[0] 恒为 1）
function qrGenPoly(deg) {
  let g = [1];
  for (let i = 0; i < deg; i++) {
    const a = QR_EXP[i], ng = new Array(g.length + 1).fill(0);
    ng[0] = g[0];
    for (let j = 1; j < g.length; j++) ng[j] = g[j] ^ gmul(a, g[j - 1]);
    ng[g.length] = gmul(a, g[g.length - 1]);
    g = ng;
  }
  return g;
}

// Reed-Solomon 求余（综合除法），返回 deg 个纠错码字
function rsRem(data, deg) {
  const g = qrGenPoly(deg);
  const res = data.concat(new Array(deg).fill(0));
  for (let i = 0; i < data.length; i++) {
    const f = res[i];
    if (f) for (let j = 0; j < g.length; j++) res[i + j] ^= gmul(g[j], f);
  }
  return res.slice(data.length);
}

// 文本 → 码字流（byte 模式：0100 + 8 位计数 + 数据 + 终止符 + 0xEC/0x11 填充）
function qrDataCodewords(text, dataCap) {
  const bytes = Array.from(new TextEncoder().encode(text));
  const bits = [];
  const push = (val, n) => { for (let i = n - 1; i >= 0; i--) bits.push((val >> i) & 1); };
  push(4, 4);            // byte 模式
  push(bytes.length, 8); // v1-9 计数 8 位
  for (const b of bytes) push(b, 8);
  const cap = dataCap * 8;
  push(0, Math.min(4, cap - bits.length));   // 终止符
  while (bits.length % 8) bits.push(0);
  const out = [];
  for (let i = 0; i < bits.length; i += 8) {
    let v = 0; for (const b of bits.slice(i, i + 8)) v = (v << 1) | b;
    out.push(v);
  }
  for (let p = 0; out.length < dataCap; p ^= 1) out.push(p ? 0x11 : 0xEC);
  return out;
}

// 主入口：text → 布尔矩阵（true=深色模块）
function qrMatrix(text) {
  const bytes = Array.from(new TextEncoder().encode(text));
  // 版本选择：需求 ≈ 2 码字头 + 文本长度，取首个放得下的版本
  let ver = 0;
  for (let v = 0; v < QR_V.length; v++) { if (bytes.length + 2 <= QR_V[v][0]) { ver = v + 1; break; } }
  if (!ver) throw new Error('QR: text too long (>' + QR_V[4][0] + ' bytes)');
  const [dataCap, ecCap] = QR_V[ver - 1];
  const n = 17 + 4 * ver;

  const M = Array.from({ length: n }, () => new Array(n).fill(false));
  const F = Array.from({ length: n }, () => new Array(n).fill(false)); // 功能模块占位

  const setF = (r, c, v) => { M[r][c] = v; F[r][c] = true; };
  // 定位图案 + 分隔带
  const finder = (r0, c0) => {
    for (let r = -1; r <= 7; r++) for (let c = -1; c <= 7; c++) {
      const rr = r0 + r, cc = c0 + c;
      if (rr < 0 || cc < 0 || rr >= n || cc >= n) continue;
      const dark = r >= 0 && r <= 6 && c >= 0 && c <= 6 && (r === 0 || r === 6 || c === 0 || c === 6 || (r >= 2 && r <= 4 && c >= 2 && c <= 4));
      setF(rr, cc, dark);
    }
  };
  finder(0, 0); finder(0, n - 7); finder(n - 7, 0);
  // 校正图形（仅贯穿两定位图案之间：8..n-9，不得覆盖定位图案本体）
  for (let r = 8; r <= n - 9; r++) setF(r, 6, r % 2 === 0);
  for (let c = 8; c <= n - 9; c++) setF(6, c, c % 2 === 0);
  // 对齐图案（v2+，跳过与定位重叠处）
  const align = QR_ALIGN[ver - 1] || [];
  for (const ar of align) for (const ac of align) {
    if (F[ar][ac]) continue;
    for (let r = -2; r <= 2; r++) for (let c = -2; c <= 2; c++)
      setF(ar + r, ac + c, Math.max(Math.abs(r), Math.abs(c)) !== 1);
  }
  // 暗模块 + 格式信息（ECC L=01，掩码 0）——BCH(15,5) + 0x5412 异或。
  // 位序遵循规范（与 python qrcode 逐位对齐验证）：bit i 从 LSB 起数，
  // 副本一走左上角 L 形、副本二走右下 L 形。
  let fmt = (1 << 3) | 0; // L<<3 | mask
  let rem = fmt << 10;
  for (let i = 14; i >= 10; i--) if ((rem >> i) & 1) rem ^= 0x537 << (i - 10);
  fmt = ((fmt << 10) | rem) ^ 0x5412; // 15 位
  const fb = i => (fmt >> i) & 1;
  // 副本一（左上）：位 0..5 → (i,8)；6 → (7,8)；7 → (8,8)
  for (let i = 0; i <= 5; i++) setF(i, 8, !!fb(i));
  setF(7, 8, !!fb(6)); setF(8, 8, !!fb(7));
  // 副本一续 + 副本二（右下）：位 8..14 → (n-15+i, 8)；位 0..7 → (8, n-1-i)；8 → (8,7)；9..14 → (8,14-i)
  for (let i = 8; i <= 14; i++) setF(n - 15 + i, 8, !!fb(i));
  for (let i = 0; i <= 7; i++) setF(8, n - 1 - i, !!fb(i));
  setF(8, 7, !!fb(8));
  for (let i = 9; i <= 14; i++) setF(8, 14 - i, !!fb(i));
  // 暗模块（恒为深色，位于副本一垂直段末端）
  setF(n - 8, 8, true);


  // 数据码字 + 纠错码字 → 位流
  const dcw = qrDataCodewords(text, dataCap);
  const cw = dcw.concat(rsRem(dcw, ecCap));
  const bits = [];
  for (const b of cw) for (let i = 7; i >= 0; i--) bits.push((b >> i) & 1);

  // 蛇形放置（成对列，从右向左，跳过第 6 列），写数据时直接异或掩码
  let bi = 0, up = true;
  for (let x = n - 1; x > 0; x -= 2) {
    if (x === 6) x--;
    for (let i = 0; i < n; i++) {
      const r = up ? n - 1 - i : i;
      for (const c of [x, x - 1]) {
        if (F[r][c]) continue;
        const bit = bi < bits.length ? bits[bi++] : 0;
        M[r][c] = bit ? !QR_MASK(r, c) : QR_MASK(r, c);
      }
    }
    up = !up;
  }
  return M;
}

// 矩阵 → SVG（quiet zone 4 模块）
function qrSVG(M, px) {
  const n = M.length, q = 4, total = n + q * 2;
  let s = '<svg viewBox="0 0 ' + total + ' ' + total + '" width="' + px + '" height="' + px + '" shape-rendering="crispEdges" role="img" style="background:#fff">';
  for (let r = 0; r < n; r++) for (let c = 0; c < n; c++)
    if (M[r][c]) s += '<rect x="' + (c + q) + '" y="' + (r + q) + '" width="1" height="1"/>';
  return s + '</svg>';
}

/* ── 开学季券码查询（弹窗，仿活动页 #/prizes?tab=vouchers）──────────── */
/* copyText：clipboard API 只在 secure context（https/localhost）可用，
   远程 http 面板会拿不到 navigator.clipboard → 降级 execCommand。 */
function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) return navigator.clipboard.writeText(text);
  return new Promise((resolve, reject) => {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.cssText = 'position:fixed;opacity:0';
    document.body.appendChild(ta);
    ta.select();
    try { document.execCommand('copy') ? resolve() : reject(new Error('copy failed')); }
    catch (e) { reject(e); }
    finally { ta.remove(); }
  });
}

function vcCard(v) {
  const expired = v.valid_to && new Date(v.valid_to) < new Date();
  return '<div class="vc' + (expired ? ' expired' : '') + '">' +
    '<div class="hd"><span class="nm">' + esc(v.prize_name || v.sku_code || '券') + '</span>' +
    (expired ? '<span class="tag bad">已过期</span>' : '<span class="tag ok">可使用</span>') + '</div>' +
    '<div class="meta">' +
      (v.valid_to ? '有效期至 ' + esc(v.valid_to) : '长期有效') +
      (v.granted_at ? ' · ' + esc(v.granted_at.slice(0, 10)) + ' 抽中' : '') +
    '</div>' +
    '<div class="sep"></div>' +
    '<div class="ft"><span class="lab">券码</span><code>' + esc(v.code || '-') + '</code>' +
    '<span class="acts">' +
      (v.code ? '<button class="xs ghost" data-qr="' + esc(v.code) + '">二维码</button>' : '') +
      '<button class="xs ghost" data-copy="' + esc(v.code || '') + '">复制</button>' +
    '</span></div>' +
    '</div>';
}

async function loadSchoolVouchers() {
  const body = $('vcBody');
  $('vcVeil').classList.add('on');
  body.innerHTML = '<div class="state"><span class="dots">查询中（后台逐号采集，分钟级错峰）</span></div>';
  $('vcNote').textContent = '';
  try {
    // 两段式：无参=触发后台采集（可能 409 忙），collect=1=轮询取结果
    await api('school/vouchers');
    const d = await pollBg('school/vouchers?collect=1');
    const arr = d.accounts || [];
    const ok = arr.filter(a => !a.error);
    const total = ok.reduce((n, a) => n + (a.vouchers || []).length, 0);
    body.innerHTML = ok.filter(a => (a.vouchers || []).length).map(a =>
      '<div class="vc-acct"><span class="nm">' + esc(a.nickname || a.uid) + '</span>' +
      '<span>' + a.vouchers.length + ' 张</span></div>' +
      a.vouchers.map(vcCard).join('')
    ).join('') || '<div class="empty"><div class="big">🎟️</div>还没有抽到券</div>';
    $('vcNote').textContent = total ? total + ' 张券 · ' + ok.filter(a => !(a.vouchers || []).length).length + ' 个账号未抽中' : '';
    const errs = arr.filter(a => a.error);
    if (errs.length) {
      body.insertAdjacentHTML('beforeend', '<div class="note" style="color:var(--warn);margin-top:8px">查询失败：' +
        errs.map(a => esc(a.nickname || a.uid.slice(0, 8)) + '（' + esc(a.error) + '）').join('、') + '</div>');
    }
    body.querySelectorAll('button[data-copy]').forEach(b => b.onclick = async () => {
      try { await copyText(b.dataset.copy); toast('券码已复制', 'ok'); }
      catch (e) { toast('复制失败，请手动选择券码', 'err'); }
    });
    // 二维码：券码本体编码为 QR（到店出示扫描），点击切换显示/隐藏
    body.querySelectorAll('button[data-qr]').forEach(b => b.onclick = () => {
      const card = b.closest('.vc');
      const old = card.querySelector('.vc-qr');
      if (old) { old.remove(); return; }
      const box = document.createElement('div');
      box.className = 'vc-qr';
      try { box.innerHTML = qrSVG(qrMatrix(b.dataset.qr), 148); }
      catch (e) { box.innerHTML = '<span class="note">二维码生成失败：' + esc(e.message) + '</span>'; }
      card.appendChild(box);
    });
  } catch (e) {
    body.innerHTML = '<div class="state err">' + esc(e.message) + '</div>';
  }
}
$('btnSchoolVouchers').onclick = loadSchoolVouchers;
$('btnVcClose').onclick = () => $('vcVeil').classList.remove('on');
$('btnVcRefresh').onclick = loadSchoolVouchers;

/* 成长任务队列。lastQueueSeq 记录本页启动过的队列代次：执行结束后的残留 items
   （running=false 但 seq 停在旧值）不再回写视图——否则扫描结果 3 秒后被上一轮
   队列状态覆盖。 */
let queueTimer = null, lastQueueSeq = 0;
const GROWTH_TITLES = {}; // code → 展示名（扫描时从任务列表带出）
$('btnScanAll').onclick = async () => {
  const b = $('btnScanAll');
  // 停掉队列轮询：显式扫描 = 切到待办视图。否则在途队列的下一 tick 会把扫描
  // 结果冲掉重渲染回队列视图（服务端执行不受影响，只是不再实时回写本视图）。
  if (queueTimer) { clearInterval(queueTimer); queueTimer = null; }
  b.disabled = true; b.textContent = '扫描中…';
  try {
    // 两段式：POST 无参=触发后台扫描，collect=1=轮询取结果（账号间分钟级错峰）
    await api('tasks/scan_all', { method: 'POST' });
    const d = await pollBg('tasks/scan_all?collect=1');
    renderQueue(groupItems(d), null, '没有待办任务 🎉', '全部账号的成长任务与开学季活动都已完成，明日再来。');
  } catch (e) { toast(e.message, 'err'); }
  finally { b.disabled = false; b.textContent = '扫描待办'; }
};
$('btnRunQueue').onclick = async () => {
  const conc = Number($('qcConc').value) || 1;
  if (!confirm('扫描全部账号待办并排队执行（账号并发 ' + conc + '，账号内串行）。\n含真实对话的任务耗时较长，确认继续？')) return;
  const b = $('btnRunQueue');
  b.disabled = true; b.textContent = '启动中…';
  try {
    const r = await api('tasks/run_queue', { method: 'POST', body: JSON.stringify({ concurrency: conc }) });
    // 后台化：启动即返回 started（扫描+执行全在后台goroutine），结果经队列轮询回写
    lastQueueSeq = r.seq || 0;
    toast('队列已启动（后台扫描执行中，并发 ' + conc + '）', 'ok');
    startQueuePolling();
  } catch (e) { toast(e.message, 'err'); }
  finally { b.disabled = false; b.textContent = '执行全部待办'; }
};
// 扫描结果 → 分组条目（无执行状态）
function groupItems(d) {
  const groups = [];
  for (const a of (d.accounts || [])) {
    const rows = [];
    for (const t of (a.growth || [])) {
      GROWTH_TITLES[t.task_code] = t.title || t.task_code;
      rows.push({ kind: 'growth', code: t.task_code, prog: t.target ? t.current + '/' + t.target : '—', status: 'scan' });
    }
    if (rows.length) groups.push({ uid: a.uid, nick: a.nickname, rows });
  }
  return groups;
}
const ST_WORDS = { done: '完成', running: '执行中', error: '失败', skipped: '跳过', pending: '排队', scan: '待执行' };
function qrowHTML(it) {
  const isSchool = it.kind === 'school';
  const title = isSchool ? '开学季闭环' : (GROWTH_TITLES[it.code] || it.code);
  const dotCls = it.status === 'scan' ? 'wait' : it.status === 'running' ? 'run' : it.status === 'error' ? 'err' : it.status === 'skipped' ? 'skip' : it.status === 'done' ? 'done' : 'wait';
  const stWord = it.status === 'scan' ? '待执行' : (ST_WORDS[it.status] || it.status);
  return '<div class="qrow" title="' + esc(it.message || '') + '">' +
    '<span class="code">' + esc(it.code) + '</span>' +
    '<span class="name"><span class="t">' + esc(title) + '</span>' + (isSchool ? '<span class="tag mute">开学季</span>' : '') + '</span>' +
    '<span class="prog">' + esc(it.prog || '') + '</span>' +
    '<span class="st"><span class="qdot ' + dotCls + '"></span>' + stWord + '</span>' +
    '<span class="msg">' + esc(it.message || '') + '</span>' +
    '</div>';
}
function renderQueue(groups, progress, emptyTitle, emptyDesc) {
  const empty = $('tcEmpty'), list = $('qcList');
  if (!groups.length) {
    empty.style.display = '';
    if (emptyTitle) empty.querySelector('.t').textContent = emptyTitle;
    if (emptyDesc) empty.querySelector('.d').textContent = emptyDesc;
    list.innerHTML = '';
    $('qProg').hidden = true; $('qcSummary').textContent = '';
    return;
  }
  empty.style.display = 'none';
  empty.style.display = 'none';
  let total = 0;
  list.innerHTML = groups.map(g => {
    total += g.rows.length;
    return '<div class="qgroup"><header><span class="nm">' + esc(g.nick || g.uid.slice(0, 12)) + '</span><span class="cnt">' + g.rows.length + ' 项待办</span></header>' +
      g.rows.map(qrowHTML).join('') + '</div>';
  }).join('');
  $('qcSummary').textContent = total + ' 项';
  updateProgress(progress);
}
function updateProgress(q) {
  if (!q || !q.items) { $('qProg').hidden = true; return; }
  const total = q.items.length;
  const done = q.items.filter(it => it.status === 'done' || it.status === 'error' || it.status === 'skipped').length;
  $('qProg').hidden = false;
  $('qBarFill').style.width = (total ? Math.round(done / total * 100) : 0) + '%';
  $('qProgText').textContent = (q.running ? '执行中 ' : '已结束 ') + done + ' / ' + total;
}
// 队列状态 → 分组（执行时轮询）
function groupsFromQueue(items) {
  const by = new Map();
  for (const it of items) {
    if (!by.has(it.uid)) by.set(it.uid, { uid: it.uid, nick: it.nickname, rows: [] });
    by.get(it.uid).rows.push({
      kind: it.kind, code: it.code,
      prog: it.kind === 'school' ? '—' : '',
      status: it.status, message: it.message,
    });
  }
  return Array.from(by.values());
}
function startQueuePolling() {
  if (queueTimer) clearInterval(queueTimer);
  queueTimer = setInterval(async () => {
    let q;
    try { q = await api('tasks/queue'); } catch (e) { return; }
    if (!q.started) return;
    // 只渲染本页启动过的那轮队列（刷新页面后不再接管旧队列）。
    if (lastQueueSeq && q.seq !== lastQueueSeq) return;
    if (q.running) {
      // 扫描期（running=true 且 items 空）：显示扫描占位而非空态——空态文案
      // 「没有待办任务」会被误读为结论，实际是还没扫完。
      if (!(q.items || []).length) {
        renderQueue([], null, '后台扫描待办中…', '队列正在逐号扫描（分钟级错峰），扫到的待办将陆续出现在这里。');
      } else {
        renderQueue(groupsFromQueue(q.items || []), q);
      }
      return;
    }
    // 结束：终态只渲染这一次，随即停表。此后残留的 items（running=false）不再
    // 回写视图——曾把用户刚点开的「扫描待办」结果在下一个 tick 冲掉。
    // 空态文案显式带上：扫描期占位文案（「后台扫描待办中…」）会被 renderQueue
    // 残留在空态节点上，终态为空时必须覆盖回真实结论。
    renderQueue(groupsFromQueue(q.items || []), q, '没有待办任务 🎉', '全部账号的成长任务与开学季活动都已完成，明日再来。');
    clearInterval(queueTimer); queueTimer = null;
    toast('任务队列执行结束', 'ok');
  }, 3000);
}
// reattachQueueView 切回任务中心视图时恢复队列进度：仅当本页启动的队列仍在
// 执行才重新开轮询（残留态/别页队列不接管——视图不被旧结果冲掉）。
function reattachQueueView() {
  // 全程异步：go() 在顶层（app.js ~143 行）被调用时，本文件下方 let/const
  //（queueTimer/lastQueueSeq 等）尚未初始化——同步读取即 TDZ ReferenceError
  // 使整个脚本中断。await 之后才碰它们（旧 pollQueueOnce 正是靠开头的 await
  // 侥幸安全）。queueTimer 的"已在跑"判定也挪到 await 后，语义不变。
  (async () => {
    try {
      const q = await api('tasks/queue');
      if (queueTimer) return; // 轮询已在跑（跨视图不中断）
      if (q.started && q.running && (!lastQueueSeq || q.seq === lastQueueSeq)) startQueuePolling();
    } catch (e) { /* 静默 */ }
  })();
}

/* ── 用量 ─────────────────────────────────────────────────────────── */
/* 图表用原生 SVG 手绘：面板是 go:embed 单文件、无构建步骤，引入图表库
   就得带上打包器，得不偿失。这里只需要堆叠柱状图，二十行足够。 */

function fmtTok(n) {
  n = Number(n || 0);
  if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
  return String(n);
}
function fmtMs(ms) {
  ms = Number(ms || 0);
  if (!ms) return '—';
  if (ms >= 1000) return (ms / 1000).toFixed(2) + 's';
  return Math.round(ms) + 'ms';
}
function fmtRate(r) { return r ? Number(r).toFixed(1) + ' tok/s' : '—'; }
function trimFixed(s) {
  if (!String(s).includes('.')) return String(s);
  return String(s).replace(/0+$/, '').replace(/\.$/, '');
}
function fmtCredit(n) {
  const v = Number(n || 0);
  if (!Number.isFinite(v)) return '—';
  return trimFixed(v.toFixed(2));
}
function fmtCreditRatio(v, samples, tokens) {
  if (!samples || !tokens) return '—';
  const n = Number(v || 0);
  if (!Number.isFinite(n)) return '—';
  return trimFixed(n.toFixed(4)) + ' / 1M';
}
function fmtModelRate(rate) {
  const s = String(rate || '').trim();
  return s ? 'x' + s : '—';
}

function usStat(v, k, cls) {
  return '<div class="stat ' + (cls || '') + '"><div class="v">' + esc(v) +
         '</div><div class="k">' + esc(k) + '</div></div>';
}

/* usKpi 用量页的指标卡。比账号池的 .stat 多两样：语义色轨（cls）与副标题（sub，
   放"占比 / 均速率"这类解释性数字）；bar 是卡片内的构成条 HTML，只有需要时才传。 */
function usKpi(v, k, cls, sub, bar) {
  return '<div class="kpi ' + (cls || '') + '">' +
    '<div class="k">' + esc(k) + '</div>' +
    '<div class="v">' + esc(v) + '</div>' +
    (bar || '') +
    (sub ? '<div class="s">' + esc(sub) + '</div>' : '') +
    '</div>';
}

/* usMixBar prompt/completion 占比条。宽度按百分比而不是固定像素：表列宽随窗口变化，
   像素宽度在窄屏会溢出、宽屏又显得没信息。 */
function usMixBar(prompt, completion, total) {
  const t = Number(total || 0);
  if (!t) return '';
  const pp = Math.max(0, Math.min(100, Number(prompt || 0) / t * 100));
  const pc = Math.max(0, Math.min(100, Number(completion || 0) / t * 100));
  return '<span class="us-mix" title="prompt ' + pp.toFixed(1) + '% · completion ' + pc.toFixed(1) + '%">' +
    '<i class="p" style="width:' + pp.toFixed(2) + '%"></i>' +
    '<i class="c" style="width:' + pc.toFixed(2) + '%"></i>' +
    '</span>';
}

/* usPct 占比文案（0 值不显示 "0.0%"，直接 —，避免一行全是零）。 */
function usPct(part, total) {
  const t = Number(total || 0);
  if (!t) return '—';
  return (Number(part || 0) / t * 100).toFixed(1) + '%';
}

/* usRow 生成一行。mid 是插在「名称」之后、请求数之前的额外单元格（如「域」列）。
   withPerf 控制延迟/速率两列；列开关显式传入，避免调用方改动后与表头错列。 */
function usRow(name, sub, a, mid, withPerf) {
  return '<tr>' +
    '<td class="mark" aria-hidden="true"></td>' +
    '<td>' + esc(name) + (sub ? '<div class="note">' + esc(sub) + '</div>' : '') + '</td>' +
    (mid || '') +
    '<td class="num">' + fmtTok(a.requests) + '</td>' +
    '<td class="num">' + (a.errors ? '<span style="color:var(--warn)">' + fmtTok(a.errors) + '</span>' : '—') + '</td>' +
    '<td class="num">' + fmtTok(a.prompt_tokens) + '</td>' +
    '<td class="num">' + fmtTok(a.completion_tokens) + '</td>' +
    '<td class="num">' + fmtTok(a.total_tokens) +
      usMixBar(a.prompt_tokens, a.completion_tokens, a.total_tokens) + '</td>' +
    (withPerf
      ? '<td class="num">' + fmtMs(a.avg_latency_ms) + '</td>' +
        '<td class="num">' + fmtRate(a.avg_tokens_per_second) + '</td>'
      : '') +
    '</tr>';
}

/* ── 用量明细：三个维度共用一张表 + 页内切换 ──────────────────────────
   账号 / 模型 / 域三张表此前各自占一个 box，页面纵向拉得很长且表头结构几乎一样。
   现在合成一个 box：表头由维度定义生成，行渲染复用 usRow，切换零请求。 */
const US_DIMS = {
  account: { key: 'by_account', title: '账号', withRealm: true, withPerf: true, span: 10 },
  model: { key: 'by_model', title: '模型', withRealm: false, withPerf: false, span: 7 },
  realm: { key: 'by_realm', title: 'realm', withRealm: false, withPerf: false, span: 7 },
};

// usSortRows 按当前排序字段降序（默认合计 Token，最大者最相关）。
function usSortRows(rows, sort) {
  const out = rows.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  const val = a => sort === 'requests' ? num(a.requests)
    : sort === 'errors' ? num(a.errors)
    : sort === 'latency' ? num(a.avg_latency_ms)
    : num(a.total_tokens);
  out.sort((a, b) => val(b) - val(a));
  return out;
}

function usDimHead(dim) {
  const m = US_DIMS[dim] || US_DIMS.account;
  return '<tr><th class="mark" aria-hidden="true"></th><th>' + esc(m.title) + '</th>' +
    (m.withRealm ? '<th>域</th>' : '') +
    '<th class="num">请求</th><th class="num">失败</th>' +
    '<th class="num">Prompt</th><th class="num">Completion</th><th class="num">合计</th>' +
    (m.withPerf ? '<th class="num">均延迟</th><th class="num">均速率</th>' : '') +
    '</tr>';
}

/* usTabsHtml 维度切换按钮（带条数徽标）。整段 innerHTML 重写而不是逐个改 class：
   容器的 click 监听是委托式的，换掉子节点不会丢事件，代码也更短。 */
function usTabsHtml(dims, active, counts) {
  return dims.map(([k, label]) => {
    const n = counts ? counts[k] : null;
    return '<button data-dim="' + k + '"' + (k === active ? ' class="on"' : '') + '>' +
      esc(label) + (n == null ? '' : '<span class="cnt">' + n + '</span>') + '</button>';
  }).join('');
}

const US_DIM_TABS = [['account', '按账号'], ['model', '按模型'], ['realm', '按域']];

function renderUsageDim() {
  const d = usageData || {};
  const m = US_DIMS[usDim] || US_DIMS.account;
  const rows = usSortRows(d[m.key] || [], usSort);
  $('usDimTabs').innerHTML = usTabsHtml(US_DIM_TABS, usDim, {
    account: (d.by_account || []).length,
    model: (d.by_model || []).length,
    realm: (d.by_realm || []).length,
  });
  $('usDimHead').innerHTML = usDimHead(usDim);
  $('usDimBody').innerHTML = rows.map(x =>
    usRow(usDim === 'account' ? String(x.key || '').slice(0, 8) : x.key,
      usDim === 'account' ? (x.extra || '') : '',
      x,
      usDim === 'account' ? '<td class="num">' + esc(x.realm || '') + '</td>' : '',
      m.withPerf)
  ).join('') || '<tr><td colspan="' + m.span + '" class="empty">暂无数据</td></tr>';
  $('usDimNote').textContent = rows.length + ' 行 · 请求数含失败尝试';
}

/* 积分扣除：按账号 / 按模型两个维度共用一张表（同上，两个 box 合成一个）。 */
function usCreditHead(dim) {
  return dim === 'model'
    ? '<tr><th class="mark" aria-hidden="true"></th><th>模型</th><th>积分倍率</th>' +
      '<th class="num">请求</th><th class="num">扣除积分</th>' +
      '<th class="num">有效样本 Token</th><th class="num">积分 / 1M Token</th><th class="num">缓存命中率</th></tr>'
    : '<tr><th class="mark" aria-hidden="true"></th><th>账号</th>' +
      '<th class="num">请求</th><th class="num">扣除积分</th>' +
      '<th class="num">有效样本 Token</th><th class="num">积分 / 1M Token</th><th class="num">缓存命中率</th></tr>';
}

/* 缓存命中率（issue #92）：颜色即健康度——≥90% 绿 / 80–90% 黄 / <80% 红，
   样本不足灰。title 带命中/未命中绝对量，供逐项核对。 */
function cacheRateCell(hit, miss) {
  const h = Number(hit || 0), m = Number(miss || 0), total = h + m;
  if (!total) return '<span class="muted">—</span>';
  const pct = h / total * 100;
  const color = pct >= 90 ? 'var(--ok)' : (pct >= 80 ? 'var(--warn)' : 'var(--bad)');
  const txt = trimFixed(pct.toFixed(1)) + '%';
  return '<span style="color:' + color + '" title="命中 ' + fmtTok(h) + ' / 未命中 ' + fmtTok(m) + ' tok">' + txt + '</span>';
}

function renderCreditDim() {
  const d = usageData || {};
  $('usCreditHead').innerHTML = usCreditHead(usCreditDim);
  const empty = '暂无积分扣除记录；升级前仅含 Token 的历史不会伪造积分。';
  if (usCreditDim === 'model') {
    const models = d.credit_by_model || [];
    $('usCreditBody').innerHTML = models.map(row =>
      '<tr>' +
        '<td class="mark" aria-hidden="true"></td>' +
        '<td>' + esc(row.key || '—') + '</td>' +
        '<td>' + esc(fmtModelRate(row.rate)) + '</td>' +
        '<td class="num">' + fmtTok(row.requests) + '</td>' +
        '<td class="num">' + fmtCredit(row.credits) + '</td>' +
        '<td class="num">' + fmtTok(row.credit_tokens) + '</td>' +
        '<td class="num">' + fmtCreditRatio(row.credits_per_1m_tokens, row.credit_samples, row.credit_tokens) + '</td>' +
        '<td class="num">' + cacheRateCell(row.cache_hit_tokens, row.cache_miss_tokens) + '</td>' +
      '</tr>'
    ).join('') || '<tr><td colspan="8" class="empty">' + empty + '</td></tr>';
  } else {
    const accounts = d.credit_by_account || [];
    $('usCreditBody').innerHTML = accounts.map(row => {
      const uid = String(row.key || '');
      const account = row.nickname || uid.slice(0, 8) || '—';
      return '<tr>' +
        '<td class="mark" aria-hidden="true"></td>' +
        '<td>' + esc(account) + '<div class="note">' + esc(row.realm || '') + ' · ' + esc(uid.slice(0, 8)) + '</div></td>' +
        '<td class="num">' + fmtTok(row.requests) + '</td>' +
        '<td class="num">' + fmtCredit(row.credits) + '</td>' +
        '<td class="num">' + fmtTok(row.credit_tokens) + '</td>' +
        '<td class="num">' + fmtCreditRatio(row.credits_per_1m_tokens, row.credit_samples, row.credit_tokens) + '</td>' +
        '<td class="num">' + cacheRateCell(row.cache_hit_tokens, row.cache_miss_tokens) + '</td>' +
        '</tr>';
    }).join('') || '<tr><td colspan="7" class="empty">' + empty + '</td></tr>';
  }
  $('usCreditTabs').innerHTML = usTabsHtml([['account', '按账号'], ['model', '按模型']], usCreditDim, {
    account: (d.credit_by_account || []).length,
    model: (d.credit_by_model || []).length,
  });
}

function renderUsage(d) {
  usageData = d || {};
  const t = usageData.totals || {};
  const total = Number(t.total_tokens || 0);
  const pt = Number(t.prompt_tokens || 0);
  const ct = Number(t.completion_tokens || 0);
  const reqs = Number(t.requests || 0);
  const errs = Number(t.errors || 0);
  const okRate = reqs ? (reqs - errs) / reqs * 100 : null;
  // 构成条要的是合法 CSS 宽度，usPct 在无样本时返回 "—"，不能直接拼进 style。
  const pctW = (part) => total ? Math.max(0, Math.min(100, Number(part || 0) / total * 100)).toFixed(2) + '%' : '0%';
  // 六张卡：主指标用强调色，completion 用成功色（与图表里的绿柱呼应），
  // 失败/延迟只在有值时上语义色——全绿全黄的仪表盘等于没有重点。
  $('usStats').innerHTML =
    usKpi(fmtTok(reqs), '请求数', 'c-accent',
      errs ? '其中失败 ' + errs + ' 次' : '全部成功') +
    usKpi(fmtTok(total), '总 token', 'c-accent',
      'prompt ' + usPct(pt, total) + ' · completion ' + usPct(ct, total),
      '<div class="kbar"><i style="width:' + pctW(pt) + ';background:var(--accent)"></i>' +
      '<i style="width:' + pctW(ct) + ';background:var(--ok)"></i></div>') +
    usKpi(fmtTok(pt), 'prompt', 'c-soft', '占比 ' + usPct(pt, total)) +
    usKpi(fmtTok(ct), 'completion', 'c-ok', '占比 ' + usPct(ct, total)) +
    usKpi(String(errs), '失败尝试', errs ? 'c-warn' : 'c-mute',
      okRate == null ? '—' : (errs ? '成功率 ' + okRate.toFixed(1) + '%' : '成功率 100%')) +
    usKpi(fmtMs(t.avg_latency_ms), '平均延迟', 'c-soft',
      t.avg_tokens_per_second ? '吐字 ' + fmtRate(t.avg_tokens_per_second) : '无速率样本');

  // 卡片、明细表与时序图全部按所选窗口统计（切窗口数字随之变化）；
  // 「全部历史」含 90 天前折叠出的日桶。这里标注当前口径与数据起点。
  const winLabel = trangeLabel('usRange');
  // 服务端回显的实际区间优先（自定义区间下它就是权威口径）；滚动窗口没有回显，
  // 用控件自己的标签。
  const rangeEcho = usageData.window_from
    ? String(usageData.window_from).replace('T', ' ').slice(0, 16) +
      (usageData.window_to ? ' → ' + String(usageData.window_to).replace('T', ' ').slice(0, 16) : ' → 现在')
    : '';
  const note = (rangeEcho || winLabel ? (rangeEcho || winLabel) + ' · ' : '') +
    (usageData.buckets || 0) + ' 个分桶' +
    (usageData.since ? ' · 数据自 ' + usageData.since.replace('T', ' ') : '') +
    (usageData.file_bytes ? ' · 文件 ' + (usageData.file_bytes / 1024).toFixed(1) + ' KB' : '');
  $('usNote').textContent = note;
  $('usNote').title = note; // 窄屏单行截断时靠悬停看全

  // 积分扣除的四张卡片与说明。
  $('usCreditStats').innerHTML =
    usKpi(fmtCredit(t.credits), '扣除积分', 'c-accent', '按上游 usage.credit 累计') +
    usKpi(fmtTok(t.credit_tokens), '匹配 Token', 'c-mute', '与积分同时观测到的 Token') +
    usKpi(fmtCreditRatio(t.credits_per_1m_tokens, t.credit_samples, t.credit_tokens),
      '平均积分 / 1M Token', 'c-ok', '越低越划算') +
    usKpi(String(t.credit_samples || 0), '有效积分样本', 'c-mute', '缺字段的历史不参与折算') +
    usKpi(cacheRateText(t.cache_hit_tokens, t.cache_miss_tokens), '缓存命中率', 'c-mute',
      '上游前缀缓存命中 / (命中+未命中)；低命中意味着费用数倍放大');
  $('usCreditNote').textContent =
    (usageData.credit_by_account || []).length + ' 个账号 · ' +
    (usageData.credit_by_model || []).length + ' 个模型倍率分组 · 仅统计与积分同时观测到的 Token';

  renderUsageDim();
  renderCreditDim();
  renderUsageChart(usageData.series || []);
}

// 维度切换 / 排序控件。
if ($('usDimTabs')) $('usDimTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-dim]');
  if (!b) return;
  usDim = b.dataset.dim;
  renderUsageDim();
});
if ($('usCreditTabs')) $('usCreditTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-dim]');
  if (!b) return;
  usCreditDim = b.dataset.dim;
  renderCreditDim();
});
if ($('usSort')) $('usSort').onchange = () => {
  usSort = $('usSort').value;
  renderUsageDim();
};

/* renderUsageChart 画堆叠柱状图。
 *
 * x 轴是**真实时间轴**，不是按序号等距。这一点很重要：数据里存在 1 小时的
 * 间隔，也存在 6~8 小时的断档（没请求的时段不产生桶），等距排布会把 8 小时
 * 画得和 1 小时一样宽，让「什么时候用的」完全失真。
 *
 * 另外不再用 preserveAspectRatio="none"：那会把 viewBox 横向拉伸到容器宽度，
 * 柱子和文字都变形。改为固定比例、按容器宽度自适应高度。
 *
 * viewBox 取 1200×200（原 760×180）：SVG 以 width:100% 渲染，高宽比决定实际
 * 高度——旧比例在 1500px 宽的主区里会撑到 ~355px，只有一两根柱子时整块几乎是
 * 空白。宽 viewBox 把同宽度下的高度压到 ~250px，与下方表格的视觉重量相当。
 *
 * 时间轴用本地时间解析（后端返回的就是本地时区），day 点按当天 00:00 参与定位，
 * 与 hour 点在同一个连续轴上——日桶本来就是他那天所有小时的聚合。
 */

/* parsePointTime 把后端的 t 解析成毫秒时间戳。 */
function parsePointTime(p) {
  // hour: "2026-09-16T13"  day: "2026-09-16"
  const s = p.t.length === 13 ? p.t + ':00:00' : p.t + 'T00:00:00';
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d.getTime();
}

/* fmtTokTimeLabel 时间桶的短标签，与 x 轴刻度同一口径（日桶 MM-DD，小时桶 HH:00）。 */
function fmtTokTimeLabel(p) {
  const d = new Date(p.t);
  return p.scope === 'day'
    ? (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0')
    : String(d.getHours()).padStart(2, '0') + ':00';
}

function renderUsageChart(series) {
  const host = $('usChart');

  // 丢掉时间解析不出来的点，而不是让 NaN 传染整张图。
  const pts = [];
  for (const p of series) {
    const t = parsePointTime(p);
    if (t === null) continue;
    const pt = Number(p.prompt_tokens || 0);
    const ct = Number(p.completion_tokens || 0);
    pts.push({ t, scope: p.scope, raw: p.t, pt, ct, tt: Number(p.total_tokens || 0) || (pt + ct),
               req: p.requests || 0 });
  }
  if (!pts.length) {
    host.innerHTML = '<div class="us-empty">暂无用量数据。发起一次对话后再刷新。</div>';
    $('usChartNote').textContent = '—';
    return;
  }

  const W = 1200, H = 200, PL = 58, PR = 14, PT = 18, PB = 30;
  const iw = W - PL - PR, ih = H - PT - PB;

  const t0 = pts[0].t;
  const t1 = pts[pts.length - 1].t;
  const span = Math.max(1, t1 - t0);

  const max = Math.max(1, ...pts.map(p => p.tt));
  const peak = pts.reduce((a, b) => (b.tt > a.tt ? b : a), pts[0]);
  const avg = pts.reduce((s, p) => s + p.tt, 0) / pts.length;
  $('usChartNote').textContent =
    pts.length + ' 个点 · 峰值 ' + fmtTok(peak.tt) + ' @ ' + fmtTokTimeLabel(peak) +
    ' · 均值 ' + fmtTok(avg);

  // 柱宽取「最小真实间隔」的 70%，并夹在合理区间内——窗口拉到 30 天时柱子会
  // 变细，但不会细到看不见。
  let minGap = Infinity;
  for (let i = 1; i < pts.length; i++) minGap = Math.min(minGap, pts[i].t - pts[i - 1].t);
  if (!isFinite(minGap) || minGap <= 0) minGap = span;
  const slot = iw * (minGap / span);
  const bw = Math.max(2, Math.min(30, slot * 0.7));

  // 首尾各让出半个柱宽：否则第一个点和最后一个点的柱子会各有一半跑到绘图区外
  // （末点柱子贴着卡片右边缘被切掉），刻度仍用同一个 xOf，标签与柱子始终对齐。
  const xOf = t => PL + bw / 2 + (t - t0) / span * Math.max(1, iw - bw);
  const yOf = v => PT + ih - ih * (v / max);

  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" role="img" ' +
            'preserveAspectRatio="xMidYMid meet">';

  // 柱体渐变：顶部实、底部略透，堆叠时两段仍能一眼分清（纯色块并排会糊成一片）。
  // 注意 stop-color 必须走 style 而不是 presentation 属性——Blink/WebKit 不解析
  // 属性里的 var()，写成 stop-color="var(--accent)" 会整条渐变失效（柱子全透明）。
  out += '<defs>' +
    '<linearGradient id="usGradP" x1="0" y1="0" x2="0" y2="1">' +
    '<stop offset="0" style="stop-color:var(--accent);stop-opacity:1"/>' +
    '<stop offset="1" style="stop-color:var(--accent);stop-opacity:.6"/></linearGradient>' +
    '<linearGradient id="usGradC" x1="0" y1="0" x2="0" y2="1">' +
    '<stop offset="0" style="stop-color:var(--ok);stop-opacity:1"/>' +
    '<stop offset="1" style="stop-color:var(--ok);stop-opacity:.6"/></linearGradient>' +
    '</defs>';

  // y 轴网格 + 刻度
  for (let i = 0; i <= 4; i++) {
    const y = PT + ih - (ih * i / 4);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) +
           '" text-anchor="end">' + fmtTok(max * i / 4) + '</text>';
  }

  // 均值参考线：一眼看出"这根是不是异常高"，比只给刻度省心。
  // 标签放左侧：右侧常被峰值柱占用（峰值柱往往就是最后一根），贴左不会被压住。
  if (avg > 0 && avg < max) {
    const y = yOf(avg);
    out += '<line class="avg" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk-avg" x="' + (PL + 5) + '" y="' + (y - 4).toFixed(1) +
           '" text-anchor="start">均值 ' + fmtTok(avg) + '</text>';
  }

  // 柱子
  const yBase = PT + ih;
  for (const p of pts) {
    const x = xOf(p.t) - bw / 2;
    const hTot = ih * (p.tt / max);
    const hP = p.tt ? hTot * (p.pt / p.tt) : 0;
    const hC = Math.max(p.tt && p.ct ? 1 : 0, hTot - hP);
    // 每根柱子包一个 <g>，把 <title> 放进去。
    //
    // 为什么必须包裹：SVG 里 <title> 描述的是它的**父元素**。此前 <title> 是
    // <rect> 的兄弟节点（rect 自闭合，无法包含子节点），于是全部平铺在 <svg>
    // 根下 —— 整张图只有一个 tooltip（浏览器取第一个），悬停任何柱子都显示同一
    // 份数据（issue #128）。包进 <g> 后 tooltip 跟随该柱，且堆叠的两段
    //（prompt + completion）共用同一个提示。
    out += '<g><title>' + esc(p.raw) + '  ' + fmtTok(p.pt) + ' prompt / ' +
           fmtTok(p.ct) + ' completion / ' + p.req + ' 次</title>';
    // 圆角只给堆叠顶端（贴轴的底边保持方角，柱子才像"立"在基线上）。
    // 类名用 usbar 而不是 bar：账号池的积分条是 .bar{height:3px}，而 SVG2 里
    // height 是 rect 的 CSS 几何属性，同名类会把每根柱子压成 3px 高（踩过）。
    if (hP > 0) out += '<rect class="usbar" x="' + x.toFixed(2) + '" y="' + (yBase - hP).toFixed(2) +
      '" width="' + bw.toFixed(2) + '" height="' + hP.toFixed(2) +
      '" fill="url(#usGradP)"' + (hC > 0 ? '' : ' rx="1.5"') + '/>';
    if (hC > 0) out += '<rect class="usbar" x="' + x.toFixed(2) + '" y="' + (yBase - hP - hC).toFixed(2) +
      '" width="' + bw.toFixed(2) + '" height="' + hC.toFixed(2) +
      '" fill="url(#usGradC)" rx="1.5"/>';
    out += '</g>';
  }

  // 峰值标注：柱子够窄时文字压在柱顶，够宽时贴右侧避免和柱体重叠。
  {
    const px = xOf(peak.t);
    const py = yOf(peak.tt);
    const anchor = px > W - PR - 90 ? 'end' : 'middle';
    out += '<text class="tk-peak" x="' + Math.max(PL, Math.min(W - PR, px)).toFixed(1) +
           '" y="' + Math.max(10, py - 5).toFixed(1) + '" text-anchor="' + anchor + '">' +
           '峰值 ' + fmtTok(peak.tt) + '</text>';
  }

  // x 轴基线画在柱子之后，避免压在柱底
  out += '<line class="ax" x1="' + PL + '" y1="' + yBase + '" x2="' + (W - PR) +
         '" y2="' + yBase + '"/>';

  // x 轴刻度：按真实时间等距取 6 个位置，取该位置**最近的实际柱子**做标签，
  // 所以标签永远落在有数据的点上，不会指到空档里。
  const TICKS = Math.min(6, pts.length);
  const usedLabel = new Set();
  for (let k = 0; k < TICKS; k++) {
    const target = t0 + span * (TICKS === 1 ? 0.5 : k / (TICKS - 1));
    let bi = 0, best = Infinity;
    for (let i = 0; i < pts.length; i++) {
      const d = Math.abs(pts[i].t - target);
      if (d < best) { best = d; bi = i; }
    }
    if (usedLabel.has(bi)) continue;
    usedLabel.add(bi);
    const p = pts[bi];
    // 首尾标签靠边对齐，避免被裁掉
    const cx = xOf(p.t);
    const anchor = cx < PL + 14 ? 'start' : (cx > W - PR - 14 ? 'end' : 'middle');
    out += '<text class="tk" x="' + Math.max(PL, Math.min(W - PR, cx)).toFixed(1) +
           '" y="' + (PT + ih + 15) + '" text-anchor="' + anchor + '">' + esc(fmtTokTimeLabel(p)) + '</text>';
  }

  // 跨天时补一条日期分隔线，让「日界」在长窗口里可见
  let prevDay = null;
  for (const p of pts) {
    const d = new Date(p.t).getDate();
    if (prevDay !== null && d !== prevDay) {
      const x = xOf(p.t).toFixed(1);
      out += '<line class="gl" x1="' + x + '" y1="' + PT + '" x2="' + x + '" y2="' +
             (PT + ih) + '" style="opacity:.45"/>';
    }
    prevDay = d;
  }

  out += '</svg>';
  host.innerHTML = out;
}

function fmtTokTip(v) { return fmtTok(v); }

let usageRateWarmAt = 0;
async function warmUsageModelRates() {
  if (Date.now() - usageRateWarmAt < 10 * 60 * 1000) return;
  try {
    await api('models');
  } catch (e) {
    // 倍率回填是可选增强；失败不阻塞用量统计，10 分钟后再试。
  }
  usageRateWarmAt = Date.now();
}

async function loadUsage() {
  const q = trangeQuery('usRange', true);
  try {
    await warmUsageModelRates();
    const d = await api('usage?' + q.toString());
    renderUsage(d);
  } catch (e) {
    // 失败时三块都要清干净：只改图表会留下上一次窗口的数字，看起来像"刷新成功"。
    usageData = null;
    $('usChart').innerHTML = '<div class="us-empty">读取用量失败：' + esc(e.message) + '</div>';
    $('usChartNote').textContent = '—';
    $('usStats').innerHTML = '';
    $('usCreditStats').innerHTML = '';
    $('usNote').textContent = '—';
    $('usCreditNote').textContent = '—';
    $('usDimNote').textContent = '—';
    $('usDimHead').innerHTML = '';
    $('usCreditHead').innerHTML = '';
    $('usDimTabs').innerHTML = usTabsHtml(US_DIM_TABS, usDim, null);
    $('usCreditTabs').innerHTML = usTabsHtml([['account', '按账号'], ['model', '按模型']], usCreditDim, null);
    $('usDimBody').innerHTML = '<tr><td colspan="10" class="empty">读取用量失败</td></tr>';
    $('usCreditBody').innerHTML = '<tr><td colspan="7" class="empty">读取用量失败</td></tr>';
  }
}

if ($('btnUsage')) $('btnUsage').onclick = loadUsage;
// 时间范围控件绑定：任何改动（预设切换 / 自定义起止）都重新拉一次用量。
if ($('usRange')) trangeBind('usRange', loadUsage);

/* ── 积分构成 ─────────────────────────────────────────────────────── */
/* 一个账号的余额是若干积分包之和。包按来源命名（「国内运营裂变包」「拉新权益包」
   「个人体验版」…），面额从 6 到 1500 不等，且**按次发放**。所以两个任务完成度
   完全一致的账号，余额可能差上千——差别只在包里。这里把逐包明细摊开，并给每个
   包名一个稳定配色，跨账号对比时同色即同类。 */

const PK_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6', '#e2607a',
                   '#5aa9e6', '#8fbf3f', '#b58b5a', '#7d8fa8', '#d4785c'];
const PK_ACCOUNT_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6',
                           '#e2607a', '#20a4a4', '#8fbf3f', '#d4785c',
                           '#7c83db', '#c48a2f', '#b45f8c', '#5aa9e6'];

function pkColor(i) { return PK_COLORS[i % PK_COLORS.length]; }

// pkAccountColorMap 按 UID 稳定分配颜色：排序后分配，账号刷新/重排不会换色。
function pkAccountColorMap(list) {
  const uids = (list || [])
    .filter(a => a && !a.error && a.uid)
    .map(a => String(a.uid))
    .sort();
  const colors = new Map();
  uids.forEach((uid, i) => colors.set(uid, PK_ACCOUNT_COLORS[i % PK_ACCOUNT_COLORS.length]));
  return colors;
}

/* pkBySource 把包按名称归并，得到「来源 → 面额/余额/个数」。这是对比的关键视图：
   两个号的差异一定体现在某几个来源的面额上。 */
function pkBySource(packs) {
  const m = new Map();
  for (const p of packs) {
    // 分组键用 code + name，而不是只 name：上游给「首登赠送」和普通活动包用了
    // **同一个 PackageName 和同一个 PackageCode**，只按 name 会把两类混成一类，
    // 那正是当初「两个号为何差 1500」看不出来的原因。这里至少把 code 带进键里，
    // 并在卡片上显示最早的发放时间。
    const k = (p.package_code || '') + '|' + (p.name || '(未命名)');
    const e = m.get(k) || {
      key: k, name: p.name || '(未命名)', code: p.package_code || '',
      n: 0, remain: 0, size: 0, used: 0, minEnd: '', minCreated: '',
    };
    e.n += 1;
    e.remain += Number(p.remain || 0);
    e.size += Number(p.size || 0);
    e.used += Number(p.used || 0);
    const t = (p.end_time || '').slice(0, 10);
    if (t && (!e.minEnd || t < e.minEnd)) e.minEnd = t;
    const c = (p.created_at || '').slice(0, 10);
    if (c && (!e.minCreated || c < e.minCreated)) e.minCreated = c;
    m.set(k, e);
  }
  return [...m.values()].sort((a, b) => b.size - a.size);
}

const PK_DEFAULT_DETAIL_LIMIT = 5;

function pkDetailLimitValue(raw) {
  const n = Number(raw);
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : PK_DEFAULT_DETAIL_LIMIT;
}

function pkDetailLimit(cfg) {
  return pkDetailLimitValue(cfg && cfg.panel && cfg.panel.package_detail_limit);
}

const PK_DAY_MS = 24 * 3600 * 1000;

function pkExpiryMs(p) {
  const raw = Number(p && p.expires_at);
  if (Number.isFinite(raw) && raw > 0) return raw;
  const text = String((p && p.end_time) || '').trim();
  if (!text) return null;
  let iso = text.includes('T') ? text : text.replace(' ', 'T');
  if (!/(?:Z|[+-]\d\d:\d\d)$/.test(iso)) iso += '+08:00';
  const parsed = Date.parse(iso);
  return Number.isFinite(parsed) ? parsed : null;
}

// pkDetailCompare 只服务单账号逐包明细：正余额包先按到期时间挑选默认展示项，
// 其余正余额包与已用完包分别折叠；同一到期时间按面额降序。主键跟随视图排序
// 模式（pkSortMode，声明在本区块末尾的绑定块）：end_asc 到期升序、size_desc
// 面额降序（同面额按到期升序）。typeof 守卫：前端 harness 的区域切片求值里
// 没有该全局，回落 end_asc（= 上游原有语义，切片测试的期望序不受影响）。
function pkDetailCompare(a, b) {
  const sizeOf = p => {
    const n = Number(p && p.size);
    return Number.isFinite(n) ? n : 0;
  };
  const mode = (typeof pkSortMode === 'string' && pkSortMode) || 'end_asc';
  if (mode === 'size_desc') {
    const d = sizeOf(b) - sizeOf(a);
    if (d !== 0) return d;
  }
  const ea = pkExpiryMs(a), eb = pkExpiryMs(b);
  if (ea == null && eb != null) return 1;
  if (ea != null && eb == null) return -1;
  if (ea != null && eb != null && ea !== eb) return ea - eb;
  return sizeOf(b) - sizeOf(a);
}

function pkDetailGroups(packs, limit) {
  const active = [], used = [];
  let usedSize = 0, restSize = 0, restRemain = 0;
  for (const p of packs || []) {
    const remain = Number(p && p.remain);
    if (remain > 0) {
      active.push(p);
      continue;
    }
    used.push(p);
    const size = Number(p && p.size);
    if (Number.isFinite(size)) usedSize += size;
  }
  active.sort(pkDetailCompare);
  used.sort(pkDetailCompare);
  const visible = active.slice(0, pkDetailLimitValue(limit));
  const rest = active.slice(visible.length);
  for (const p of rest) {
    const size = Number(p && p.size);
    if (Number.isFinite(size)) restSize += size;
    const remain = Number(p && p.remain);
    if (Number.isFinite(remain)) restRemain += remain;
  }
  return { visible, rest, used, restSize, restRemain, usedSize };
}

function pkCreditOpacity(days) {
  if (days == null || !Number.isFinite(Number(days))) return 1;
  return 0.25 + 0.75 * Math.max(0, Math.min(29, Number(days) - 1)) / 29;
}

function pkExpiryText(expiresAt) {
  if (!expiresAt) return '无到期时间';
  const diff = expiresAt - Date.now();
  if (diff <= 0) return '已到期';
  const minutes = Math.max(1, Math.ceil(diff / 60000));
  if (minutes < 60) return '剩余 ' + minutes + ' 分钟';
  const hours = Math.ceil(diff / 3600000);
  if (hours < 24) return '剩余 ' + hours + ' 小时';
  return '剩余 ' + Math.ceil(diff / PK_DAY_MS) + ' 天';
}

function pkExpiryDateTime(expiresAt) {
  if (!expiresAt) return '—';
  return new Date(expiresAt).toLocaleString('zh-CN', {
    timeZone: 'Asia/Shanghai', hour12: false,
    year: 'numeric', month: '2-digit', day: '2-digit',
    hour: '2-digit', minute: '2-digit', second: '2-digit',
  });
}

function pkAccountSegments(a, now) {
  let balance = Math.max(0, Number(a.remain || 0));
  const out = [];
  for (const p of a.packages || []) {
    const remain = Number(p.remain || 0);
    if (!Number.isFinite(remain) || remain <= 0 || balance <= 0) continue;
    const amount = Math.min(balance, remain);
    const expiresAt = pkExpiryMs(p);
    out.push({
      amount,
      expiresAt,
      days: expiresAt == null ? null : Math.max(0, Math.ceil((expiresAt - now) / PK_DAY_MS)),
      source: p.name || '积分',
      uid: String(a.uid || ''),
      accountName: a.nickname || String(a.uid || '').slice(0, 8) || '未命名账号',
    });
    balance -= amount;
  }
  return out.sort((x, y) => {
    if (x.expiresAt == null && y.expiresAt != null) return 1;
    if (x.expiresAt != null && y.expiresAt == null) return -1;
    return (x.expiresAt || 0) - (y.expiresAt || 0);
  });
}

// summarizeCreditDays 对齐 WorkDaddy：按精确剩余天数逐行聚合，无有效到期时间的余额
// 不进入图表，也不猜测到期日。账号内先按总余额约束逐包金额，避免上游重复记录膨胀。
function summarizeCreditDays(list, now) {
  const buckets = new Map();
  let unavailable = 0;
  for (const a of list || []) {
    if (a.error || !Number.isFinite(Number(a.remain))) {
      unavailable++;
      continue;
    }
    for (const segment of pkAccountSegments(a, now)) {
      if (segment.days == null) continue;
      let row = buckets.get(segment.days);
      if (!row) {
        row = { days: segment.days, credits: 0, segments: [] };
        buckets.set(segment.days, row);
      }
      row.credits += segment.amount;
      row.segments.push(segment);
    }
  }
  const rows = [...buckets.values()].sort((a, b) => a.days - b.days);
  for (const row of rows) {
    row.segments.sort((a, b) =>
      (a.expiresAt || Infinity) - (b.expiresAt || Infinity) ||
      a.accountName.localeCompare(b.accountName) ||
      a.source.localeCompare(b.source));
  }
  return { rows, accountCount: (list || []).length, unavailable };
}

function renderExpiryDistribution(list, now) {
  const summary = summarizeCreditDays(list, now);
  const colors = pkAccountColorMap(list);
  const rows = summary.rows.map(row => {
    const total = row.credits || 1;
    const nodes = row.segments.map(segment => {
      const color = colors.get(segment.uid) || 'var(--accent)';
      const title = segment.source + '\n' + fmtTok(segment.amount) + ' 积分\n到期时间 ' +
        pkExpiryDateTime(segment.expiresAt) + '（' + pkExpiryText(segment.expiresAt) + '）\n' +
        segment.accountName;
      return '<span class="pk-expiry-seg" style="--seg-color:' + color +
        ';opacity:' + pkCreditOpacity(segment.days).toFixed(5) +
        ';flex:' + Math.max(0.008, segment.amount / total).toFixed(4) +
        ' 1 0" title="' + esc(title) + '" aria-label="' + esc(title) + '"></span>';
    }).join('');
    return '<div class="pk-expiry-row"><span>' + esc(row.days === 0 ? '已到期' : row.days + ' 天') +
      '</span><div class="pk-expiry-track">' + nodes + '</div><b>' + esc(fmtTok(row.credits)) +
      '</b></div>';
  }).join('');
  const foot = summary.accountCount + ' 个账号' +
    (summary.unavailable ? ' · ' + summary.unavailable + ' 个未获取余额' : '');
  const legend = (list || []).filter(a =>
    a && !a.error && a.uid && pkAccountSegments(a, now).some(s => s.days != null)
  ).map(a => '<span><i style="background:' + (colors.get(String(a.uid)) || 'var(--accent)') +
    '"></i>' + esc(a.nickname || String(a.uid).slice(0, 8)) + '</span>').join('');
  const hdr = '<div class="pk-expiry-hdr"><span>剩余天数</span><span style="text-align:center">各账号该批剩余</span><b>剩余积分</b></div>';
  $('pkExpiry').innerHTML = (rows
    ? hdr + '<div class="pk-expiry-chart">' + rows + '</div>'
    : '<div class="pk-expiry-empty">暂无可汇总积分</div>') +
    (legend ? '<div class="pk-expiry-legend">' + legend + '</div>' : '') +
    '<div class="pk-expiry-foot">' + esc(foot) + '</div>';
}

function renderPackages(d, detailLimit) {
  const list = (d.accounts || []);
  const now = Date.now();
  const expiryColors = pkAccountColorMap(list);
  renderExpiryDistribution(list, now);
  if (!list.length) {
    $('pkSummary').innerHTML = '<div class="empty">没有账号</div>';
    return;
  }

  // 包名 → 稳定色号（跨账号一致，方便肉眼对齐）
  const names = [];
  for (const a of list) for (const s of pkBySource(a.packages || [])) {
    if (!names.includes(s.key)) names.push(s.key);
  }
  names.sort((x, y) => {
    const sz = n => Math.max(...list.map(a => {
      const f = pkBySource(a.packages || []).find(s => s.key === n);
      return f ? f.size : 0;
    }));
    return sz(y) - sz(x);
  });
  const colorOf = n => pkColor(names.indexOf(n));
  // 键 → 展示名，供卡片与明细表共用（同一来源必然同色同名）。
  const labelOf = {};
  for (const a of list) for (const s of pkBySource(a.packages || [])) labelOf[s.key] = s;

  const maxRemain = Math.max(1, ...list.map(a => Number(a.remain || 0)));

  $('pkSummary').innerHTML = list.map(a => {
    if (a.error) {
      return '<div class="pk-card"><div class="who"><span class="nm">' +
        esc((a.nickname || a.uid.slice(0, 8))) + '</span>' +
        '<span class="realm">' + esc(a.realm || '') + '</span></div>' +
        '<div class="err">查询失败：' + esc(a.error) + '</div></div>';
    }
    const srcs = pkBySource(a.packages || []);
    const total = Math.max(1, Number(a.size || 0));
    const bar = srcs.map(s =>
      '<i style="width:' + (s.size / total * 100).toFixed(2) + '%;background:' +
      colorOf(s.key) + '" title="' + esc(s.name) + ' ' + fmtTok(s.size) + '"></i>'
    ).join('');
    const legend = srcs.map(s =>
      '<span><i style="background:' + colorOf(s.key) + '"></i>' +
      esc(s.name.replace(/^CodeBuddy/, '')) + ' x' + s.n + ' · ' + fmtTok(s.size) +
      (s.minCreated ? ' · 首发 ' + esc(s.minCreated.slice(5)) : '') + '</span>'
    ).join('');
    const expiry = pkAccountSegments(a, now);
    const expiryTotal = Math.max(1, expiry.reduce((sum, s) => sum + s.amount, 0));
    const expiryColor = expiryColors.get(String(a.uid)) || 'var(--accent)';
    const expiryBar = expiry.length ? '<div class="expirybar" role="img" aria-label="积分到期分布">' +
      expiry.map(s => {
        const title = s.source + '\n' + fmtTok(s.amount) + ' 积分\n到期时间 ' +
          pkExpiryDateTime(s.expiresAt) + '（' + pkExpiryText(s.expiresAt) + '）';
        return '<i style="background:' + expiryColor +
          ';opacity:' + pkCreditOpacity(s.days).toFixed(5) +
          ';flex:' + Math.max(0.008, s.amount / expiryTotal).toFixed(4) +
          ' 1 0" title="' + esc(title) + '"></i>';
      }).join('') + '</div>' : '';
    return '<div class="pk-card">' +
      '<div class="who"><span class="nm">' + esc(a.nickname || a.uid.slice(0, 8)) + '</span>' +
      '<span class="realm">' + esc(a.realm || '') + '</span></div>' +
      '<div class="big">' + fmtTok(a.remain) + '</div>' +
      '<div class="sub">共 ' + fmtTok(a.size) + ' · ' + (a.packages || []).length +
      ' 个包 · 占最高 ' + (Number(a.remain || 0) / maxRemain * 100).toFixed(0) + '%</div>' +
      '<div class="mixbar">' + bar + '</div>' +
      expiryBar +
      '<div class="pk-legend">' + legend + '</div>' +
      '</div>';
  }).join('');

  $('pkNote').textContent = list.length + ' 个账号 · 实时查询上游';

  // 逐包明细：每个账号一个表，排序规则由视图顶部的选择器决定（默认到期近的在前）
  $('pkDetail').innerHTML = list.map(a => {
    if (a.error) return '';
    const groups = pkDetailGroups(a.packages || [], detailLimit);
    const rowOf = (p, rowGroup) => {
      const k = (p.package_code || '') + '|' + (p.name || '(未命名)');
      const sub = (p.sub_product_code || '').replace(/^sp_tcaca_codebuddyide_?/, '') ||
                  (p.package_code || '').replace(/^TCACA_/, '');
      return '<tr' + (rowGroup ? ' class="pk-hidden-row pk-' + rowGroup +
        '-row" data-pk-row="' + rowGroup + '" hidden' : '') +
        '><td class="mark" aria-hidden="true"><i style="background:' +
        colorOf(k) + '"></i></td>' +
      '<td>' + esc(p.name || '(未命名)') +
        (sub ? '<div class="note">' + esc(sub) + '</div>' : '') + '</td>' +
      '<td class="num">' + fmtTok(p.size) + '</td>' +
      '<td class="num">' + fmtTok(p.remain) + '</td>' +
      '<td class="num">' + fmtTok(p.used) + '</td>' +
      '<td class="num">' + esc((p.created_at || '').slice(0, 16).replace('T', ' ') || '—') + '</td>' +
      '<td class="num">' + esc((p.end_time || '').slice(0, 10) || '—') + '</td>' +
      '</tr>';
    };
    const groupSummary = (group, label, count, size, remain) =>
      '<tr class="pk-group-summary"><td colspan="7"><button type="button" class="pk-group-toggle"' +
      ' data-pk-group="' + group + '" data-count="' + count + '" data-size="' + size +
      '" data-remain="' + remain + '" aria-expanded="false">' + label + '，展开</button></td></tr>';
    const rows = groups.visible.map(p => rowOf(p, '')).join('');
    const restSummary = groups.rest.length
      ? groupSummary('rest', '其余未用完 ' + groups.rest.length + ' 个包（面额合计 ' +
          fmtTok(groups.restSize) + ' · 剩余 ' + fmtTok(groups.restRemain) + '）',
          groups.rest.length, groups.restSize, groups.restRemain) +
        groups.rest.map(p => rowOf(p, 'rest')).join('')
      : '';
    const usedSummary = groups.used.length
      ? groupSummary('used', '已用完 ' + groups.used.length + ' 个包（面额合计 ' +
          fmtTok(groups.usedSize) + '）', groups.used.length, groups.usedSize, 0) +
        groups.used.map(p => rowOf(p, 'used')).join('')
      : '';
    return '<div class="box"><header><h3>' +
      esc(a.nickname || a.uid.slice(0, 8)) + ' · ' + esc(a.realm || '') +
      '</h3><span class="grow"></span><span class="note">余额 ' + fmtTok(a.remain) +
      ' / 总额 ' + fmtTok(a.size) + ' · 可用 ' + (groups.visible.length + groups.rest.length) + ' 个包' +
      (groups.used.length ? ' / 已用完 ' + groups.used.length + ' 个' : '') +
      ' · 默认展示最早到期 ' + pkDetailLimitValue(detailLimit) + ' 条（' +
      esc(PK_SORT_LABELS[pkSortMode] || '') + '）</span>' +
      '</header><div class="tbl-wrap"><table class="acc"><thead><tr>' +
      '<th class="mark" aria-hidden="true"></th><th>包名 / 来源</th>' +
      '<th class="num">面额</th><th class="num">剩余</th><th class="num">已用</th>' +
      '<th class="num">发放</th><th class="num">到期</th>' +
      '</tr></thead><tbody>' + rows + restSummary + usedSummary + '</tbody></table></div></div>';
  }).join('');
}

if ($('pkDetail')) $('pkDetail').addEventListener('click', ev => {
  const btn = ev.target.closest('button[data-pk-group]');
  if (!btn) return;
  const body = btn.closest('tbody');
  if (!body) return;
  const group = btn.dataset.pkGroup;
  const expanded = btn.getAttribute('aria-expanded') === 'true';
  body.querySelectorAll('tr[data-pk-row="' + group + '"]').forEach(row => { row.hidden = expanded; });
  const count = btn.dataset.count || '0';
  const size = btn.dataset.size || '0';
  const remain = btn.dataset.remain || '0';
  btn.setAttribute('aria-expanded', String(!expanded));
  if (group === 'rest') {
    btn.textContent = expanded
      ? '其余未用完 ' + count + ' 个包（面额合计 ' + fmtTok(size) + ' · 剩余 ' +
        fmtTok(remain) + '），展开'
      : '收起其余未用完 ' + count + ' 个包';
  } else {
    btn.textContent = expanded
      ? '已用完 ' + count + ' 个包（面额合计 ' + fmtTok(size) + '），展开'
      : '收起已用完 ' + count + ' 个包';
  }
});

/* ── 逐包明细排序模式 ─────────────────────────────────────────────── */
/* 逐包明细的排序规则（选择持久化在 localStorage，跨会话记住）：
   end_asc   到期升序（默认）——快过期的包排最前，提醒优先消耗；无到期时间的
             包（上游没下发 end_time）没有可比的日期，统一垫底，不掺进日期序里；
   size_desc 面额降序——原来的展示口径，看「钱从哪来」。
   行序统一由 pkDetailCompare 实现（明细折叠分组共用同一比较器，切换模式时
   折叠组内行序同步跟随）。本块整体放在 renderPackages / renderExpiryDistribution
   之后：前端 harness 按区域切片求值（[PK_ACCOUNT_COLORS, renderExpiryDistribution)
   与 [PK_DEFAULT_DETAIL_LIMIT, renderPackages)），顶层 localStorage/$ 语句落进
   切片区会让无 DOM 桩的求值环境 ReferenceError——上游测试的切片边界不动。 */
const LS_PK_SORT = 'pkSortMode';
let pkSortMode = localStorage.getItem(LS_PK_SORT) || 'end_asc';
const PK_SORT_LABELS = { end_asc: '按到期升序 · 近的在前', size_desc: '按面额降序' };
// 排序切换时重排明细需要 detailLimit（上游折叠配置），loadPackages 拉到后缓存。
let lastDetailLimit = PK_DEFAULT_DETAIL_LIMIT;

// 排序规则控件：恢复上次选择并绑定切换。
if ($('pkSort')) {
  $('pkSort').value = pkSortMode;
  if ($('pkSort').value !== pkSortMode) {        // localStorage 里存了废弃值：回落默认
    pkSortMode = 'end_asc';
    localStorage.setItem(LS_PK_SORT, pkSortMode);   // 不用 removeItem：harness 桩无此方法
  }
  $('pkSort').onchange = () => {
    pkSortMode = $('pkSort').value;
    localStorage.setItem(LS_PK_SORT, pkSortMode);
    if (lastPackages) renderPackages(lastPackages, lastDetailLimit);   // 数据在内存，直接重排
  };
}

// loadPackages 按需拉取：有缓存（上次任意入口拉到的 packages 数据）先直接渲染，
// 不再「切进积分构成页就打一次上游」——逐账号实时查询在账号多时既慢又压上游。
// 无缓存（首次进入）才自动查一次；显式刷新（force=true，点「刷新」按钮）始终实时查。
// fetchPackagesData 两段式取积分构成：无参 GET=触发后台采集（忙时 409 抛错），
// refresh=1=轮询采集结果（逐号分钟级错峰，账号多时可达十几分钟，pollBg 自带 30 分钟兜底）。
async function fetchPackagesData() {
  await api('packages');
  return await pollBg('packages?refresh=1');
}
async function loadPackages(force) {
  if (!force && lastPackages) {
    renderPackages(lastPackages, lastDetailLimit);
    const ageMin = Math.floor((Date.now() - lastPackagesAt) / 60000);
    if (ageMin > 0) $('pkNote').textContent = lastPackages.accounts.length + ' 个账号 · ' + ageMin + ' 分钟前的数据，点「刷新」更新';
    return;
  }
  $('pkSummary').innerHTML = '<div class="empty">查询中…（后台逐号采集，分钟级错峰）</div>';
  $('pkDetail').innerHTML = '';
  $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">查询中…</div>';
  try {
    const [d, c] = await Promise.all([
      fetchPackagesData(),
      api('config').catch(() => null),
    ]);
    lastPackages = d;                            // 缓存供首页到期卡片与排序切换复用
    lastPackagesAt = Date.now();
    lastDetailLimit = pkDetailLimit(c && c.config);
    renderPackages(d, lastDetailLimit);
  } catch (e) {
    $('pkSummary').innerHTML = '<div class="empty">读取失败：' + esc(e.message) + '</div>';
    $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">读取失败：' + esc(e.message) + '</div>';
  }
}

/* ── 积分到期提醒（首页卡片）────────────────────────────────────────── */
/* 积分不是永久的：签到/任务发的裂变包约一个月失效。只看「剩余积分 ÷ 日消耗」
   会系统性偏乐观——用不完的部分到期直接蒸发。这里把「最近要过期的是哪批、
   有多少、到期前每天要至少消耗多少」顶到首页，数据源与「积分构成」共用
   （lastPackages 缓存，EXP_FRESH_MS 内复用，不重复打上游）。 */

// expBatches 把某账号的包聚合成「到期日 → 该日作废积分」升序列表。
// 只统计 remain>0 且有到期时间的包——没余额/长期包到期没有任何影响。
function expBatches(packs) {
  const byDay = new Map();
  for (const p of packs || []) {
    const r = Number(p.remain || 0);
    const t = (p.end_time || '').slice(0, 10);
    if (r <= 0 || !t) continue;
    byDay.set(t, (byDay.get(t) || 0) + r);
  }
  return [...byDay.entries()]
    .map(([date, remain]) => ({ date, remain }))
    .sort((a, b) => (a.date < b.date ? -1 : 1));
}

function expDaysLeft(dateStr, today) {
  return Math.round((new Date(dateStr + 'T00:00:00') - today) / 86400000);
}

function renderExpiry(d) {
  const list = (d.accounts || []);
  const today = new Date(); today.setHours(0, 0, 0, 0);
  // 统计窗口跟随后端下发的快过期路由窗口（pool.expiring_soon，如 24h），与选号
  // 「快过期硬优先」同源——不再写死 7 天。缺字段（旧后端/测试桩）回落 168h 旧行为。
  const winHours = Number(d.expiring_window_hours) > 0 ? Number(d.expiring_window_hours) : 168;
  const winDays = winHours / 24; // 到期日按天粒度，窗口折算成天（可为小数）
  const winLabel = winHours % 24 === 0 ? (winHours / 24) + ' 天' : winHours + ' 小时';
  // 按「最近到期」升序排（issue #125）。
  //
  // 后端 /panel/api/packages 是按**余额降序**返回的，恰好把 CN 账号都排在前面、
  // global 排在末尾，看起来像"按域分组"，其实只是余额顺序。这里再排一次，让
  // "最快过期的排最前"这个唯一重要的顺序成立，且不分域。
  //
  // 排序键用最早到期批次的日期（expBatches 已按日期升序，故 [0] 即最早）。
  // 查询失败的账号、以及没有未到期批次的账号没有可比较的到期时间，统一排在最后，
  // 保持它们原本的相对顺序（稳定排序）。
  const keyed = list.map(a => {
    let key = null;
    if (!a.error) {
      const bs = expBatches(a.packages).filter(b => expDaysLeft(b.date, today) >= 0);
      if (bs.length) key = bs[0].date;
    }
    return { a, key };
  });
  keyed.sort((x, y) => {
    if (x.key === y.key) return 0;
    if (x.key === null) return 1;
    if (y.key === null) return -1;
    return x.key < y.key ? -1 : 1;
  });
  const rows = keyed.map(({ a }) => {
    if (a.error) {
      return '<div class="exp-row"><span class="exp-dot" style="background:var(--ink-3)"></span>' +
        '<span class="exp-nm">' + esc(a.nickname || a.uid.slice(0, 8)) + '</span>' +
        '<span class="exp-main err">查询失败：' + esc(a.error) + '</span></div>';
    }
    const bs = expBatches(a.packages).filter(b => expDaysLeft(b.date, today) >= 0);
    if (!bs.length) {
      return '<div class="exp-row"><span class="exp-dot" style="background:var(--ok)"></span>' +
        '<span class="exp-nm">' + esc(a.nickname || a.uid.slice(0, 8)) + '</span>' +
        '<span class="exp-main">' + esc(winLabel) + '内无到期积分</span></div>';
    }
    const first = bs[0];
    const days = expDaysLeft(first.date, today);
    const daily = Math.ceil(first.remain / Math.max(1, days));
    const week = bs.filter(b => expDaysLeft(b.date, today) <= winDays)
      .reduce((s, b) => s + b.remain, 0);
    // 危险度：≤3 天红（不抓紧就真没了）、路由窗口内琥珀（正是会被优先消耗的层）、
    // 更远绿。窗口 <3 天时琥珀层被红覆盖属正常（窗口内的号更紧急）。
    // 上游扣包是 FEFO（按失效时刻升序，实测两号口径一致）：这些快过期批次正是
    // 被消耗得最快的，日均需耗给的是「哪怕单靠这个账号的自然流量也能对齐」的参照。
    const cls = days <= 3 ? 'var(--bad)' : days <= winDays ? 'var(--warn)' : 'var(--ok)';
    const dayWord = days === 0 ? '今天到期' : days === 1 ? '明天到期' : days + ' 天后到期';
    const more = bs.length > 4 ? '　等 ' + bs.length + ' 批' : '';
    const rest = bs.slice(1, 4).map(b =>
      '随后 ' + esc(b.date.slice(5)) + ' · ' + fmtTok(b.remain)).join('　') + more;
    return '<div class="exp-row"><span class="exp-dot" style="background:' + cls + '"></span>' +
      '<span class="exp-nm">' + esc(a.nickname || a.uid.slice(0, 8)) + '</span>' +
      '<span class="exp-main">最近到期 <b>' + esc(first.date) + '</b>（' + dayWord +
      '）· 该批 <b>' + fmtTok(first.remain) + '</b> 积分 · 到期前日均需耗 ≥<b>' +
      fmtTok(daily) + '</b>' +
      (week > first.remain ? ' · ' + esc(winLabel) + '内合计 ' + fmtTok(week) : '') +
      (rest ? '<div class="note">' + rest + '</div>' : '') +
      '</span></div>';
  }).join('');
  $('expList').innerHTML = rows || '<div class="empty">没有账号</div>';
  // 数据新鲜度透明化：走缓存时标注年龄，免得把旧数据误当实时。
  const ageMin = lastPackages ? Math.floor((Date.now() - lastPackagesAt) / 60000) : 0;
  $('expNote').textContent = (lastPackagesAt && ageMin > 0)
    ? list.length + ' 个账号 · ' + ageMin + ' 分钟前的数据，可点「检查」刷新'
    : list.length + ' 个账号 · 实时查询上游';
  $('expBox').hidden = false;
}

async function loadExpiry(force) {
  if (!$('expBox')) return;
  if (expFetching) return;
  const fresh = lastPackages && (Date.now() - lastPackagesAt) < EXP_FRESH_MS;
  if (fresh && !force) { renderExpiry(lastPackages); return; }
  expFetching = true;
  $('expBox').hidden = false;
  if (!$('expList').children.length) $('expList').innerHTML = '<div class="empty">查询中…（后台逐号采集，分钟级错峰）</div>';
  $('expNote').textContent = '查询中…';
  try {
    const d = await fetchPackagesData();
    lastPackages = d;                            // 与「积分构成」视图共用同一份缓存
    lastPackagesAt = Date.now();
    renderExpiry(d);
  } catch (e) {
    $('expNote').textContent = '查询失败：' + esc(e.message);
  }
  expFetching = false;
}

if ($('btnExp')) $('btnExp').onclick = () => loadExpiry(true);

// 「刷新」始终实时查（显式 force，不依赖事件对象真值）
if ($('btnPk')) $('btnPk').onclick = () => loadPackages(true);

/* ── 模型组：事件绑定 ──────────────────────────────────────────────── */
if ($('mgBody')) {
  $('mgBody').addEventListener('click', e => {
    const b = e.target.closest('button[data-a]');
    if (!b) return;
    const i = Number(b.dataset.i);
    if (b.dataset.a === 'mg-edit') {
      mgOpenEditor(i);
    } else if (b.dataset.a === 'mg-del') {
      if (confirm('删除模型组「' + mgGroups[i].name + '」？其 /' + mgGroups[i].name + '/v1 路由将立即失效。')) {
        mgPost(mgGroups.filter((_, j) => j !== i));
      }
    }
  });
}
if ($('btnMgAdd')) $('btnMgAdd').onclick = () => mgOpenEditor(-1);
if ($('btnMgSave')) $('btnMgSave').onclick = mgSave;
if ($('btnMgCancel')) $('btnMgCancel').onclick = () => { $('mgEditor').hidden = true; mgEditing = -1; };
if ($('mgName')) $('mgName').oninput = mgUpdatePreview;
if ($('mgModels')) $('mgModels').oninput = mgRenderChips;
if ($('mgAccounts')) $('mgAccounts').oninput = mgRenderChips;
if ($('mgModelChips')) {
  $('mgModelChips').addEventListener('click', e => {
    const chip = e.target.closest('[data-mg-model]');
    if (chip) mgAppendLine('mgModels', chip.dataset.mgModel);
  });
}
if ($('mgAcctChips')) {
  $('mgAcctChips').addEventListener('click', e => {
    const chip = e.target.closest('[data-mg-acct]');
    if (chip) mgAppendLine('mgAccounts', chip.dataset.mgAcct);
  });
}

/* ── API 渠道（用户自添加的通用 OpenAI 兼容第三方） ─────────────────── */
// 渠道 = {名称, API URL, API Key, 模型名称}；调用模型名 api:<模型>。
// 多条渠道填同一模型名 = 同一模型的轮换候选池（失败自动切换 + 短期冷却）。
// Key 安全口径：列表只回显脱敏形态；编辑时 Key 留空 = 不修改（后端按 ID 沿用旧值）。
let apiChanList = [];
let apiChanEditing = null; // null=非编辑态；对象=正在编辑的渠道（含真实 key 之外的字段）

async function loadApiChan() {
  try {
    const d = await api('apichannels');
    apiChanList = d.channels || [];
    renderApiChan();
  } catch (e) {
    toast('API 渠道加载失败：' + e.message, 'err');
  }
}

function renderApiChan() {
  const tb = $('apichanBody');
  tb.innerHTML = '';
  if (!apiChanList.length) {
    tb.innerHTML = '<tr><td colspan="7"><div class="empty"><div class="big">还没有 API 渠道</div>点「新增渠道」添加：名称 / API URL / API Key / 模型名称，保存后用 api:&lt;模型&gt; 调用；把 api:&lt;模型&gt; 写进模型组条目即可并入组路由。</div></td></tr>';
    return;
  }
  for (const c of apiChanList) {
    const tr = document.createElement('tr');
    const refs = (c.groups && c.groups.length)
      ? c.groups.map(g => '<span class="tag">' + esc(g) + '</span>').join(' ')
      : '—';
    tr.innerHTML =
      '<td>' + esc(c.name) + (c.enabled ? '' : ' <span class="tag">停用</span>') + '</td>' +
      '<td class="mg-mono">' + esc(c.base_url) + '</td>' +
      '<td class="mg-mono">' + (c.has_key ? esc(c.api_key_masked) : '—') + '</td>' +
      '<td class="mg-mono">api:' + esc(c.model) + '</td>' +
      '<td>' + refs + '</td>' +
      '<td class="note" data-act="state">—</td>' +
      '<td class="c-acts">' +
        '<button class="xs" data-act="edit">编辑</button>' +
        '<button class="xs" data-act="test">测试连接</button>' +
        '<button class="xs ghost" data-act="del">删除</button>' +
      '</td>';
    tr.querySelector('[data-act="edit"]').onclick = () => apiChanOpenForm(c);
    tr.querySelector('[data-act="test"]').onclick = async () => {
      const st = tr.querySelector('[data-act="state"]');
      st.textContent = '测试中…';
      try {
        const d = await api('apichannels/test', { method: 'POST', body: JSON.stringify({ id: c.id, name: c.name, base_url: c.base_url, api_key: '', model: c.model }) });
        const r = d.result || {};
        st.textContent = (r.ok ? '✓ ' : '✗ ') + r.endpoint + ' HTTP ' + r.status + ' · ' + r.elapsed_ms + 'ms' + (r.detail ? ' · ' + r.detail : '');
        st.style.color = r.ok ? 'var(--ok, #2da44e)' : 'var(--err, #cf222e)';
      } catch (e) {
        st.textContent = '✗ ' + e.message;
        st.style.color = 'var(--err, #cf222e)';
      }
    };
    tr.querySelector('[data-act="del"]').onclick = async () => {
      if (!confirm('删除渠道「' + c.name + '」？（api:' + c.model + ' 将不再可用）')) return;
      const next = apiChanList.filter(x => x.id !== c.id).map(x => ({ id: x.id, name: x.name, base_url: x.base_url, api_key: '', model: x.model, enabled: x.enabled }));
      await apiChanSave(next, '已删除');
    };
    tb.appendChild(tr);
  }
}

function apiChanOpenForm(c) {
  apiChanEditing = c || null;
  $('apichanName').value = c ? c.name : '';
  $('apichanURL').value = c ? c.base_url : '';
  $('apichanKey').value = '';
  $('apichanKey').placeholder = c ? ('留空 = 不修改（当前 ' + (c.api_key_masked || '无密钥') + '）') : 'sk-…（免费端点可留空）';
  $('apichanModel').value = c ? c.model : '';
  $('apichanEnabled').checked = c ? c.enabled : true;
  $('apichanTestNote').textContent = '';
  $('apichanFormPad').hidden = false;
  $('apichanName').focus();
}

async function apiChanSave(channels, okMsg) {
  try {
    await api('apichannels', { method: 'POST', body: JSON.stringify({ channels }) });
    toast(okMsg || '已保存');
    $('apichanFormPad').hidden = true;
    apiChanEditing = null;
    await loadApiChan();
  } catch (e) {
    toast('保存失败：' + e.message, 'err');
  }
}

$('btnApiChanAdd').onclick = () => apiChanOpenForm(null);
$('btnApiChanCancel').onclick = () => { $('apichanFormPad').hidden = true; apiChanEditing = null; };
$('btnApiChanToggleKey').onclick = () => {
  const el = $('apichanKey');
  el.type = el.type === 'password' ? 'text' : 'password';
  $('btnApiChanToggleKey').textContent = el.type === 'password' ? '显示' : '隐藏';
};
$('btnApiChanTest').onclick = async () => {
  const st = $('apichanTestNote');
  st.textContent = '测试中…';
  st.style.color = '';
  const draft = {
    id: apiChanEditing ? apiChanEditing.id : '',
    name: $('apichanName').value.trim() || 'draft',
    base_url: $('apichanURL').value.trim(),
    api_key: $('apichanKey').value.trim(), // 空 = 草稿沿用已保存密钥（后端按 ID 补）
    model: $('apichanModel').value.trim() || 'test',
  };
  try {
    const d = await api('apichannels/test', { method: 'POST', body: JSON.stringify(draft) });
    const r = d.result || {};
    st.textContent = (r.ok ? '✓ ' : '✗ ') + r.endpoint + ' HTTP ' + r.status + ' · ' + r.elapsed_ms + 'ms' + (r.detail ? ' · ' + r.detail : '');
    st.style.color = r.ok ? 'var(--ok, #2da44e)' : 'var(--err, #cf222e)';
  } catch (e) {
    st.textContent = '✗ ' + e.message;
    st.style.color = 'var(--err, #cf222e)';
  }
};
$('btnApiChanSave').onclick = async () => {
  const name = $('apichanName').value.trim();
  const url = $('apichanURL').value.trim();
  const model = $('apichanModel').value.trim();
  if (!name || !url || !model) { toast('名称 / API URL / 模型名称 均必填', 'err'); return; }
  const entry = {
    id: apiChanEditing ? apiChanEditing.id : '', // 空 = 新增（后端生成）
    name, base_url: url, model,
    api_key: $('apichanKey').value.trim(),        // 空 = 不修改/无密钥
    enabled: $('apichanEnabled').checked,
  };
  // 整体替换语义：其他渠道 api_key 传空串 = 后端按 ID 沿用旧密钥。
  const next = apiChanList.filter(x => x.id !== entry.id).map(x => ({ id: x.id, name: x.name, base_url: x.base_url, api_key: '', model: x.model, enabled: x.enabled }));
  next.push(entry);
  await apiChanSave(next, apiChanEditing ? '已更新' : '已添加');
};
