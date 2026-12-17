/* 移动云盘同步 —— 套件页面脚本 */
const $ = (s) => document.querySelector(s);

// ---------- 接口地址 ----------
// 页面由守护进程自己提供（http://nas:8199）；若被放到子路径下也按前缀再试一遍。
var API_BASE = '';
var BASES = (function () {
  const here = location.pathname.replace(/\/[^/]*$/, '');
  const list = [];
  if (here && here !== '/') { list.push(here); }
  if (location.protocol === 'http:') { list.push('http://' + location.hostname + ':8199'); }
  list.push('');
  return list;
})();

async function api(path, method = 'GET', body) {
  const opt = { method, headers: {} };
  if (body !== undefined) {
    opt.headers['Content-Type'] = 'application/json';
    opt.body = JSON.stringify(body);
  }
  const bases = API_BASE ? [API_BASE, ...BASES.filter((b) => b !== API_BASE)] : BASES;
  let lastErr = null;
  for (const b of bases) {
    let res;
    try {
      res = await fetch(b + path, opt);
    } catch (e) { lastErr = e; continue; }
    if (res.status === 404) { continue; }
    API_BASE = b;
    const data = await res.json().catch(() => ({}));
    if (res.status === 401 && path.indexOf('/api/auth/') !== 0) {
      // 会话过期或被别的端改了密码：直接退回登录框
      showGate();
      const err = new Error('需要重新登录');
      err.needLogin = true;
      throw err;
    }
    if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
    return data;
  }
  throw new Error('连不上同步服务' + (lastErr ? '：' + lastErr.message : ''));
}

// ---------- 提示 ----------
let toastTimer = null;
function toast(msg, type) {
  const el = $('#toast');
  el.textContent = msg;
  el.className = 'toast show' + (type ? ' ' + type : '');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { el.className = 'toast'; }, 2600);
}
function fail(e) { toast(e && e.message ? e.message : String(e), 'err'); }

// ---------- 同步目录 ----------
function pairRow(p = {}) {
  const tr = document.createElement('tr');
  tr.innerHTML = `
    <td><input type="checkbox" class="e" ${p.enabled !== false ? 'checked' : ''}></td>
    <td><input class="l" value="${(p.local || '').replace(/"/g, '&quot;')}" placeholder="/volume1/homes/xxx/移动云盘"></td>
    <td><div class="pair-remote"><input class="r" value="${(p.remote || '/').replace(/"/g, '&quot;')}" placeholder="/"><button class="link pick" type="button">选择</button></div></td>
    <td>
      <select class="m">
        <option value="two-way">双向</option>
        <option value="upload">仅上传</option>
        <option value="download">仅下载</option>
      </select>
    </td>
    <td><input type="checkbox" class="d" ${p.deletePropagate ? 'checked' : ''}></td>
    <td><button class="link">删除</button></td>`;
  tr.querySelector('.m').value = p.mode || 'two-way';
  tr.querySelector('.link:not(.pick)').onclick = () => tr.remove();
  const pk = tr.querySelector('.pick');
  if (pk) {
    pk.onclick = () => openPicker((path) => {
      tr.querySelector('.r').value = path;
      if (!tr.querySelector('.l').value.trim()) {
        toast('已填入云端目录，本地目录还要填一下', '');
      }
      toast('云端目录：' + path, 'ok');
    });
  }
  return tr;
}

function showEmptyPairs() {
  const tbody = $('#pairs tbody');
  tbody.innerHTML = '<tr class="empty"><td colspan="6">还没有同步目录，点「+ 添加目录」新增一条，或直接登录让套件自动建好默认目录。</td></tr>';
}

function collectPairs() {
  return [...document.querySelectorAll('#pairs tbody tr')].map((tr) => ({
    enabled: tr.querySelector('.e').checked,
    local: tr.querySelector('.l').value.trim(),
    remote: tr.querySelector('.r').value.trim() || '/',
    mode: tr.querySelector('.m').value,
    deletePropagate: tr.querySelector('.d').checked,
  })).filter((p) => p.local);
}

// ---------- 状态 ----------
let wasLogged = false;
function applyLoginState(v, acct) {
  const lp = $('#loginPane'), hp = $('#homePane'), sync = $('#btnSync');
  if (!lp || !hp) { return; }
  lp.classList.toggle('hide', !!v);
  hp.classList.toggle('hide', !v);
  if (sync) { sync.classList.toggle('hide', !v); }
  ['tabCloud', 'tabTasks', 'tabLogs', 'tabSettings'].forEach((id) => {
    const b = $('#' + id);
    if (b) { b.disabled = !v; b.title = v ? '' : '登录后可用'; }
  });
  if (v && !wasLogged) { wasLogged = true; loadAccount(); }
  if (!v) {
    wasLogged = false;
    if (!$('#tabHome').classList.contains('on')) { switchView('home'); }
  }
}

function renderStatus(st) {
  applyLoginState(!!st.loggedIn, st.account || '');
  $('#account').textContent = st.loggedIn ? `已登录 ${st.account || ''}` : '未登录';
  if ($('#tagAuth')) {
    const au = st.authUser || '';
    $('#tagAuth').textContent = st.authOn ? ('已设置 · ' + au) : '未设置';
    if ($('#authUser') && document.activeElement !== $('#authUser') && au) { $('#authUser').value = au; }
  }
  if (st.dataDir) {
    if ($('#dataDirInput') && document.activeElement !== $('#dataDirInput')) { $('#dataDirInput').value = st.dataDir; }
    if ($('#dataDirTag')) {
      $('#dataDirTag').innerHTML = st.dataDirOK
        ? '<span style="color:var(--ok)">可写</span>'
        : '<span style="color:var(--danger)">不可写</span>（当前临时用 ' + (st.statePath || 'var 目录') + '）';
    }
  }
  if (st.version && $('#ver')) { $('#ver').textContent = 'v' + st.version; }
  if ($('#maxParallel') && st.maxParallel) {
    $('#maxParallel').value = String(st.maxParallel);
    if ($('#parallelHint')) { $('#parallelHint').textContent = '当前同时进行 ' + st.maxParallel + ' 个文件'; }
  }
  $('#dot').className = 'dot ' + (st.loggedIn ? 'ok' : '');

  const s = st.stats || {};
  const running = !!s.running;
  $('#tagRunning').className = 'tag ' + (running ? 'run' : 'ok');
  $('#tagRunning').textContent = running ? '同步中'
    : (s.lastResult === 'fail' ? '上次失败' : (s.lastResult === 'canceled' ? '已取消' : '空闲'));
  // 跑的时候只给「取消同步」，空闲时只给「立即同步」，避免两个按钮都在
  if ($('#btnCancel')) { $('#btnCancel').classList.toggle('hide', !running); }
  if ($('#btnSync')) { $('#btnSync').classList.toggle('hide', running); }

  $('#stats').innerHTML = `
    <div class="item"><div class="k">上次同步</div><div class="v small">${s.lastRun ? new Date(s.lastRun * 1000).toLocaleString() : '—'}</div></div>
    <div class="item"><div class="k">上传</div><div class="v">${s.uploaded || 0}</div></div>
    <div class="item"><div class="k">下载</div><div class="v">${s.downloaded || 0}</div></div>
    <div class="item"><div class="k">失败</div><div class="v" style="color:${s.errors ? 'var(--danger)' : 'inherit'}">${s.errors || 0}</div></div>
    <div class="item"><div class="k">运行身份</div><div class="v small">${(st.runAs && (st.runAs.user || 'uid ' + st.runAs.uid)) || '—'}</div></div>`;

  const parts = [];
  if (st.baseDir) { parts.push(`<div>同步根目录：<code>${st.baseDir}</code></div>`); }
  if (st.accountDir) {
    parts.push(`<div>账号目录：<code id="acctDirPath">${st.accountDir}</code> ${st.accountDirExists ? '' : '<span style="color:var(--warn)">（尚未创建）</span>'} <button id="btnCopyPath" style="padding:2px 8px;font-size:12px">复制</button></div>`);
  }
  if (s.message) { parts.push(`<div style="color:var(--danger)">${s.message}</div>`); }
  (st.pairs || []).filter((p) => p.enabled && p.writable === false)
    .forEach((p) => parts.push(`<div style="color:var(--danger)">目录不可写：${p.local} ${p.issue || ''}</div>`));
  $('#dirRow').innerHTML = parts.join('');

  const cp = $('#btnCopyPath');
  if (cp) {
    cp.onclick = () => {
      navigator.clipboard.writeText($('#acctDirPath').textContent).then(
        () => toast('路径已复制', 'ok'), () => toast('复制失败，请手动选中', 'err'));
    };
  }

  if (!$('#baseUrl').value) { $('#baseUrl').value = st.baseUrl || ''; }
  if (!$('#interval').value) { $('#interval').value = st.interval || 300; }
  if (!$('#conflict').value) { $('#conflict').value = st.conflict || 'newest'; }
  if ($('#uploadOrder') && !$('#uploadOrder').dataset.touched) { $('#uploadOrder').value = st.uploadOrder || 'name'; }

  // 单文件上限：每次刷新都跟服务端对齐（用户可能在另一台设备上改过）
  if ($('#maxSizeOn')) {
    const on = st.maxUploadOn !== false;
    const gb = st.maxUploadGB || 20;
    $('#maxSizeOn').checked = on;
    if (document.activeElement !== $('#maxSizeGB')) { $('#maxSizeGB').value = gb; }
    $('#maxSizeGB').disabled = !on;
    if ($('#tagMaxSize')) { $('#tagMaxSize').textContent = on ? gb + ' GB' : '不限'; }
    if ($('#maxSizeNow')) { $('#maxSizeNow').textContent = on ? ('超过 ' + gb + ' GB 的文件跳过') : '不限制（全部尝试上传）'; }
  }
  if ($('#pairs tbody').children.length === 0) {
    (st.pairs || []).forEach((p) => $('#pairs tbody').appendChild(pairRow(p)));
    if ($('#pairs tbody').children.length === 0) { showEmptyPairs(); }
  }
}

async function loadRunNow() {
  const box = $('#runNow');
  if (!box) { return; }
  try {
    const d = await api('/api/tasks');
    const t = d.tasks || {};
    if (!t.running && !d.running) { box.classList.add('hide'); return; }
    box.classList.remove('hide');
    const it = (t.items || []).find((x) => x.rel === (t.current || ''));
    if (it) {
      const pct = it.size ? Math.min(100, Math.round(it.done * 100 / it.size)) : 0;
      $('#runNowName').textContent = it.rel;
      $('#runNowPct').textContent = pct + '%';
      $('#runNowBar').style.width = pct + '%';
      $('#runNowBytes').textContent = fmtBytes(it.done) + ' / ' + fmtBytes(it.size);
    } else {
      const pct = t.bytesTotal ? Math.round(t.bytesDone * 100 / t.bytesTotal) : 0;
      $('#runNowName').textContent = '正在扫描 / 准备上传…';
      $('#runNowPct').textContent = pct + '%';
      $('#runNowBar').style.width = pct + '%';
      $('#runNowBytes').textContent = t.bytesTotal ? (fmtBytes(t.bytesDone) + ' / ' + fmtBytes(t.bytesTotal)) : '—';
    }
  } catch (e) {
    box.classList.add('hide');
  }
}

async function refreshLogs() {
  try {
    const lg = await api('/api/logs');
    const box = $('#logs');
    if (!box) { return; }
    const atBottom = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
    box.textContent = (lg.lines || []).slice(-200).join('\n') || '（暂无日志）';
    if (atBottom) { box.scrollTop = box.scrollHeight; }
  } catch (e) {
    const box = $('#logs');
    if (box) { box.textContent = '读取日志失败：' + (e.message || e); }
  }
}

async function refresh() {
  try {
    const st = await api('/api/status');
    renderStatus(st);
    cloud.pairs = st.pairs || [];
    cloud.accountDir = st.accountDir || '';
    if (curView === 'cloud' && st.loggedIn && !cloud.q && !cloud.loading) { loadCloud({ silent: true }); }
    refreshLogs();
    if (st.loggedIn && st.stats && st.stats.running) { loadRunNow(); } else { const rn = $('#runNow'); if (rn) { rn.classList.add('hide'); } }
  } catch (e) {
    $('#account').textContent = '连不上同步服务';
    $('#dot').className = 'dot';
  }
}

// 日志一键复制：复制的是完整日志（不止面板里那 60 行）
async function copyLogs() {
  try {
    const lg = await api('/api/logs');
    const text = (lg.lines || []).join('\n');
    if (!text) { toast('日志是空的', ''); return; }
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
    } else {
      const ta = document.createElement('textarea');
      ta.value = text;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      document.execCommand('copy');
      document.body.removeChild(ta);
    }
    toast('日志已复制（' + (lg.lines || []).length + ' 行）', 'ok');
  } catch (e) {
    fail(e);
  }
}

// ---------- HTTPS ----------
function fmtTime(ts) { return ts ? new Date(ts * 1000).toLocaleString() : '—'; }

async function loadTLS() {
  try {
    const d = await api('/api/tls');
    $('#tagTLS').className = 'tag ' + (d.running ? 'ok' : '');
    $('#tagTLS').textContent = d.running ? '已开启' : '未开启';
    if (!$('#tlsListen').value) { $('#tlsListen').value = d.listen || '0.0.0.0:8443'; }
    const rows = [];
    if (d.running) {
      rows.push(`<div>访问地址：<code>https://${location.hostname}:${String(d.listen || '').split(':').pop()}</code></div>`);
    }
    if (d.subject) {
      rows.push(`<div>证书主体：<code>${d.subject}</code>${d.selfSigned ? '（自签名）' : '（CA 签发）'}</div>`);
      rows.push(`<div>有效期：${fmtTime(d.notBefore)} ~ ${fmtTime(d.notAfter)}</div>`);
      if ((d.dnsNames || []).length) { rows.push(`<div>域名：${d.dnsNames.join(', ')}</div>`); }
      if ((d.ips || []).length) { rows.push(`<div>IP：${d.ips.join(', ')}</div>`); }
      rows.push('<div><a href="/api/tls/cert" download="mcloud-sync-cert.pem">下载当前证书（导入系统信任区用）</a></div>');
    } else {
      rows.push('<div>还没有证书。点「生成自签证书并启用」即可用 https 访问，或粘贴自己的证书。</div>');
    }
    $('#tlsInfo').innerHTML = rows.join('');
  } catch (e) {
    $('#tlsInfo').textContent = '读取失败：' + e.message;
  }
}

// ---------- 事件 ----------
// ---------- 账户信息 ----------
function fmtBytes(n) {
  if (!n && n !== 0) { return '—'; }
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let i = 0; let v = Number(n);
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i += 1; }
  return (v >= 100 ? v.toFixed(0) : v.toFixed(1)) + ' ' + units[i];
}

async function loadAccount() {
  const av = $('#acctAvatar'), nm = $('#acctName'), sub = $('#acctSub');
  const fill = $('#quotaFill'), qtext = $('#quotaText');
  try {
    const d = await api('/api/account');
    const label = d.nickname || d.accountMask || d.account || '已登录';
    nm.textContent = label;
    const subs = [d.accountMask, d.userDomainId ? 'userDomainId ' + d.userDomainId : ''].filter(Boolean);
    sub.textContent = subs.join(' · ') || '已登录';
    if (d.avatar) { av.innerHTML = '<img alt="">'; av.querySelector('img').src = d.avatar; }
    else { av.textContent = String(label).slice(0, 1).toUpperCase(); }

    const q = d.quota || {};
    const pct = Number(q.percent) || 0;
    fill.style.width = Math.min(100, pct) + '%';
    fill.className = pct >= 90 ? 'hot' : '';
    if (q.total) {
      qtext.textContent = '已用 ' + fmtBytes(q.used) + ' / 共 ' + fmtBytes(q.total) + '（' + pct + '%）';
    } else if (d.quotaError) {
      qtext.textContent = '空间用量读取失败：' + d.quotaError;
    } else {
      qtext.textContent = '空间用量暂不可用' + (d.quotaKeys && d.quotaKeys.length ? '（字段：' + d.quotaKeys.slice(0, 8).join(', ') + '）' : '');
    }
  } catch (e) {
    nm.textContent = '未登录';
    sub.textContent = '登录后可查看空间用量';
    av.textContent = '—';
    fill.style.width = '0';
    qtext.textContent = '—';
  }
}
$('#btnAcctRefresh').onclick = () => loadAccount();

// ---------- 令牌导出 / 导入 ----------
const btnExp = $('#btnTokenExport');
const btnImp = $('#btnTokenImport');
if (btnExp) {
  btnExp.onclick = async () => {
    try {
      const d = await api('/api/token/export');
      const blob = new Blob([JSON.stringify(d, null, 2)], { type: 'application/json' });
      const a = document.createElement('a');
      a.href = URL.createObjectURL(blob);
      a.download = 'mcloud-token-' + (d.account || 'account') + '.json';
      a.click();
      setTimeout(() => URL.revokeObjectURL(a.href), 2000);
      toast('已导出令牌文件', 'ok');
    } catch (e) { fail(e); }
  };
}
if (btnImp) {
  btnImp.onclick = async () => {
    const text = prompt('粘贴令牌（导出的整段 JSON，或 手机号:令牌 / Basic xxx）');
    if (!text) { return; }
    try {
      const r = await api('/api/token/import', 'POST', { raw: text });
      toast('令牌验证通过：' + r.account, 'ok');
      refresh(); loadAccount(); loadCloud();
    } catch (e) { fail(e); }
  };
}

// ---------- 云端文件 ----------
const cloud = {
  id: '/', path: '/', crumbs: [{ name: '全部文件', id: '/' }], items: [], sel: new Set(),
  sig: '', loading: false, again: false, spinnerTimer: 0,
  mode: 'files',   // files | bookmark | recycle
  q: '',           // 非空时列表展示搜索结果
};

function escapeHTML(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

const TASK_TAB = { home: 'tabHome', cloud: 'tabCloud', tasks: 'tabTasks', logs: 'tabLogs', settings: 'tabSettings' };
const TASK_VIEW = { home: 'viewHome', cloud: 'viewCloud', tasks: 'viewTasks', logs: 'viewLogs', settings: 'viewSettings' };
let taskTimer = 0;

let curView = 'home';

function switchView(v) {
  const key = TASK_VIEW[v] ? v : 'home';
  curView = key;
  Object.keys(TASK_VIEW).forEach((k) => {
    const el = $('#' + TASK_VIEW[k]);
    if (el) { el.classList.toggle('hide', k !== key); }
    const tab = $('#' + TASK_TAB[k]);
    if (tab) { tab.classList.toggle('on', k === key); }
  });
  if (key === 'cloud') { loadCloud(); }
  if (key === 'tasks') { loadTasks(); startTaskTimer(); } else { stopTaskTimer(); }
  if (key === 'logs') { refreshLogs(); }
  if (key === 'settings') { loadTLS(); loadDiag(); loadDAV(); }
}
function startTaskTimer() {
  stopTaskTimer();
  taskTimer = setInterval(loadTasks, 1000);
}
function stopTaskTimer() {
  if (taskTimer) { clearInterval(taskTimer); taskTimer = 0; }
}

$('#tabHome').onclick = () => { switchView('home'); history.replaceState(null, '', '#home'); };
$('#tabCloud').onclick = () => { switchView('cloud'); history.replaceState(null, '', '#cloud'); };
$('#tabTasks').onclick = () => { switchView('tasks'); history.replaceState(null, '', '#tasks'); };
$('#tabLogs').onclick = () => { switchView('logs'); history.replaceState(null, '', '#logs'); };
$('#tabSettings').onclick = () => { switchView('settings'); history.replaceState(null, '', '#settings'); };

// ---------- 上传任务 ----------
function fmtSpeed(bps) {
  if (!bps || bps < 1) { return '—'; }
  if (bps < 1024) { return bps + ' B/s'; }
  if (bps < 1024 * 1024) { return (bps / 1024).toFixed(0) + ' KB/s'; }
  return (bps / 1024 / 1024).toFixed(1) + ' MB/s';
}
const TASK_ST = { pending: ['待上传', 'st'], uploading: ['上传中', 'st st-run'], done: ['完成', 'st st-done'], failed: ['失败', 'st st-fail'] };

function renderTasks(d) {
  const t = d.tasks || {};
  const items = t.items || [];
  $('#taskBadge').className = 'tag ' + (t.running ? 'ok' : '');
  $('#taskBadge').textContent = t.running ? '同步中' : (t.startedAt ? '已结束' : '空闲');
  $('#tsTotal').textContent = t.total || 0;
  $('#tsDone').textContent = t.done || 0;
  $('#tsFail').textContent = t.failed || 0;
  $('#tsPending').textContent = Math.max(0, t.pending || 0);
  $('#tsSpeed').textContent = fmtSpeed(t.speed);

  // 超过单文件上限被跳过的文件：单列一条，不混进「失败」
  const big = $('#taskBig');
  if (big) {
    if ((t.skippedBig || 0) > 0) {
      const lim = t.skippedLimit ? fmtBytes(t.skippedLimit) : '上限';
      const names = (t.bigFiles || []).slice(0, 3).join('、');
      big.classList.remove('hide');
      big.innerHTML = '';
      const b = document.createElement('strong');
      b.textContent = '跳过 ' + t.skippedBig + ' 个超大文件';
      big.appendChild(b);
      const sp = document.createElement('span');
      sp.textContent = '（超过单文件上限 ' + lim + (names ? '：' + names + ((t.bigFiles || []).length > 3 ? ' 等' : '') : '') + '）—— 可在「设置 → 单文件上限」调整';
      big.appendChild(sp);
    } else {
      big.classList.add('hide');
    }
  }

  const cur = t.running ? (t.current || '') : '';
  const curItem = items.find((x) => x.rel === cur) || null;
  if (curItem) {
    $('#taskNowName').textContent = curItem.rel;
    const pct = curItem.size ? Math.min(100, Math.round(curItem.done * 100 / curItem.size)) : 0;
    $('#taskNowPct').textContent = pct + '%';
    $('#taskNowBar').style.width = pct + '%';
    $('#taskNowBytes').textContent = fmtBytes(curItem.done) + ' / ' + fmtBytes(curItem.size);
  } else {
    $('#taskNowName').textContent = t.running ? '正在扫描 / 准备上传…' : '当前没有上传任务';
    $('#taskNowPct').textContent = '—';
    $('#taskNowBar').style.width = '0%';
    $('#taskNowBytes').textContent = t.bytesTotal ? (fmtBytes(t.bytesDone) + ' / ' + fmtBytes(t.bytesTotal)) : '—';
  }

  const body = $('#taskBody');
  if (!items.length) {
    body.textContent = t.running ? '正在扫描本地目录…' : '还没有执行过同步。点右上角「立即同步」开始。';
    return;
  }
  body.innerHTML = '';
  items.forEach((it, i) => {
    const row = document.createElement('div');
    row.className = 'cloud-row';
    const pct = it.size ? Math.min(100, Math.round(it.done * 100 / it.size)) : (it.status === 'done' ? 100 : 0);
    const barCls = it.status === 'done' ? 'mini-bar done' : (it.status === 'failed' ? 'mini-bar fail' : 'mini-bar');
    const st = TASK_ST[it.status] || TASK_ST.pending;
    let note = '—';
    if (it.status === 'failed' && it.error) { note = it.error; }
    else if (it.startedAt && it.endedAt) { note = (it.endedAt - it.startedAt) + ' 秒'; }
    else if (it.status === 'uploading') { note = '进行中'; }
    row.innerHTML = `
      <span class="c-name" title="${escapeHTML(it.rel)}"><span class="q-idx">${i + 1}</span>${escapeHTML(it.rel.split('/').pop())}</span>
      <span class="c-size">${fmtBytes(it.size)}</span>
      <span class="c-prog"><span class="${barCls}"><i style="width:${pct}%"></i></span>${pct}%</span>
      <span class="c-state"><span class="${st[1]}">${st[0]}</span></span>
      <span class="c-note" title="${escapeHTML(note)}">${escapeHTML(note)}</span>`;
    body.appendChild(row);
  });
}

async function loadTasks() {
  try {
    const d = await api('/api/tasks');
    renderTasks(d);
  } catch (e) {
    $('#taskBody').textContent = '读取任务状态失败：' + (e.message || e);
  }
}

function fmtTime(ts) {
  if (!ts) { return '—'; }
  const d = new Date(ts * (ts > 1e12 ? 1 : 1000));
  const p = (n) => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
}

function renderCrumbs() {
  const el = $('#cloudCrumbs');
  if (!el) { return; }
  el.innerHTML = '';
  cloud.crumbs.forEach((c, i) => {
    if (i) { const sp = document.createElement('span'); sp.className = 'sep'; sp.textContent = '/'; el.appendChild(sp); }
    const a = document.createElement('a');
    a.href = 'javascript:void 0';
    a.textContent = c.name;
    a.onclick = () => {
      cloud.crumbs = cloud.crumbs.slice(0, i + 1);
      cloud.id = c.id;
      cloud.path = '/' + cloud.crumbs.slice(1).map((x) => x.name).join('/');
      if (cloud.path === '/') { cloud.path = '/'; }
      loadCloud();
    };
    el.appendChild(a);
  });
}


// ---------- 线性图标（菜单用，比 emoji 更整齐） ----------
const ICONS = {
  open: 'M7 17 17 7M9 7h8v8',
  download: 'M12 4v11m0 0 4-4m-4 4-4-4M5 19h14',
  rename: 'M12 20h9M16.6 3.4a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z',
  move: 'M4 12h12m0 0-3.5-3.5M16 12l-3.5 3.5M20 5v14',
  copy: 'M9 9h9a1 1 0 0 1 1 1v9a1 1 0 0 1-1 1H9a1 1 0 0 1-1-1v-9a1 1 0 0 1 1-1ZM15 6V5a1 1 0 0 0-1-1H5a1 1 0 0 0-1 1v9a1 1 0 0 0 1 1h1',
  trash: 'M4 7h16M9.5 7V5h5v2M6.5 7l1 13h9l1-13M10 11v6M14 11v6',
  sync: 'M20 12a8 8 0 1 1-2.4-5.7M20 5v6h-6',
  plus: 'M12 5v14M5 12h14',
  upload: 'M12 20V9m0 0 4 4m-4-4-4 4M5 4h14',
  checkall: 'M4 12.5 8 17 20 5M4 19h9',
  x: 'M6 6l12 12M18 6 6 18',
  star: 'M12 4.5l2.4 4.9 5.4.8-3.9 3.8.9 5.4-4.8-2.6-4.8 2.6.9-5.4L4.2 10.2l5.4-.8L12 4.5Z',
  search: 'M11 4a7 7 0 1 0 0 14 7 7 0 0 0 0-14ZM20 20l-4.2-4.2',
};

function iconEl(name) {
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('width', '15');
  svg.setAttribute('height', '15');
  svg.setAttribute('fill', 'none');
  svg.setAttribute('stroke', 'currentColor');
  svg.setAttribute('stroke-width', '1.7');
  svg.setAttribute('stroke-linecap', 'round');
  svg.setAttribute('stroke-linejoin', 'round');
  const path = document.createElementNS(ns, 'path');
  path.setAttribute('d', ICONS[name] || '');
  svg.appendChild(path);
  return svg;
}

function cloudRow(it) {
  const row = document.createElement('div');
  row.className = 'cloud-row' + (cloud.sel.has(it.id) ? ' sel' : '');
  row.innerHTML = `
    <span class="c-check"><input type="checkbox" ${cloud.sel.has(it.id) ? 'checked' : ''}></span>
    <span class="nm"></span>
    <span class="c-size">${it.isDir ? '文件夹' : fmtBytes(it.size)}</span>
    <span class="c-time">${it.isDir ? '—' : fmtTime(it.mtime)}</span>
    <span class="c-more"><button class="more" title="更多操作">⋯</button></span>`;
  const nm = row.querySelector('.nm');
  const ico = document.createElement('span'); ico.className = 'ico'; ico.textContent = it.isDir ? '📁' : '📄';
  nm.appendChild(ico);
  if (it.isDir && cloud.mode === 'files' && !cloud.q) {
    const a = document.createElement('a');
    a.href = 'javascript:void 0';
    a.textContent = it.name;
    a.onclick = (e) => { e.stopPropagation(); enterCloud(it); };
    nm.appendChild(a);
  } else {
    const sp = document.createElement('span');
    sp.textContent = it.name;
    sp.title = it.name;
    nm.appendChild(sp);
  }
  // 搜索结果 / 回收站条目不在当前目录里，用路径标签说明它原来在哪
  if (it.path) {
    const pth = document.createElement('span');
    pth.className = 'map-tag';
    pth.textContent = it.path;
    pth.title = '所在位置 ' + it.path;
    nm.appendChild(pth);
  }
  if (it.isDir && cloud.mode === 'files' && !cloud.q) {
    const mp = mappedPair((cloud.path === '/' ? '' : cloud.path) + '/' + it.name);
    if (mp) {
      const tag = document.createElement('span');
      tag.className = 'map-tag';
      tag.textContent = '→ ' + mp.local;
      tag.title = '已映射到本地 ' + mp.local + '（' + modeText(mp.mode) + '）';
      nm.appendChild(tag);
    }
  }

  const box = row.querySelector('input');
  box.onclick = (e) => e.stopPropagation();
  box.onchange = (e) => {
    if (e.target.checked) { cloud.sel.add(it.id); } else { cloud.sel.delete(it.id); }
    row.classList.toggle('sel', e.target.checked);
    updateSel();
  };

  // 点行选中（文件管理器习惯）；文件夹双击进入
  row.onclick = (e) => {
    if (e.target.closest('a,button,input')) { return; }
    box.checked = !box.checked;
    box.onchange({ target: box });
  };
  if (it.isDir && cloud.mode === 'files' && !cloud.q) {
    row.ondblclick = (e) => { if (!e.target.closest('a,button,input')) { enterCloud(it); } };
  }

  // 右键：命中的行若不在选中集里，就把选中集换成这一行
  row.oncontextmenu = (e) => {
    e.preventDefault();
    e.stopPropagation();
    if (!cloud.sel.has(it.id)) {
      cloud.sel.clear();
      cloud.sel.add(it.id);
      paintSel();
    }
    showCtx(e.clientX, e.clientY, rowMenu(it));
  };
  row.querySelector('.more').onclick = (e) => {
    e.stopPropagation();
    if (!cloud.sel.has(it.id)) { cloud.sel.clear(); cloud.sel.add(it.id); paintSel(); }
    const r = e.currentTarget.getBoundingClientRect();
    showCtx(r.right - 4, r.bottom + 4, rowMenu(it));
  };
  return row;
}

// 单行菜单：选中多项时自动换成批量菜单
function rowMenu(it) {
  if (cloud.sel.size > 1 && cloud.sel.has(it.id)) { return bulkMenu(); }
  if (cloud.mode === 'recycle') {
    return [
      { icon: 'sync', label: '恢复到原位置', fn: () => recycleRestore([it.id]) },
      { sep: true },
      { label: it.path ? '原位置：' + it.path : '回收站条目', disabled: true },
      { icon: 'checkall', label: '刷新', fn: () => loadCloud() },
    ];
  }
  if (cloud.mode === 'bookmark') {
    const m2 = [{ icon: 'x', label: '取消收藏', fn: () => bookmarkSet([it.id], false) }];
    if (!it.isDir) { m2.unshift({ icon: 'download', label: '下载', fn: () => downloadCloud(it) }); }
    return m2;
  }
  const m = [];
  if (it.isDir) {
    m.push({ icon: 'open', label: '打开', fn: () => enterCloud(it) });
    const mp = mappedPair((cloud.path === '/' ? '' : cloud.path) + '/' + it.name);
    if (mp) {
      m.push({ icon: 'sync', label: '映射设置：' + mp.local, disabled: true });
      m.push({ icon: 'x', label: '取消映射', danger: true, fn: () => unmapPair(it, mp) });
    } else {
      m.push({ icon: 'sync', label: '映射到 NAS 文件夹…', fn: () => openMap(it) });
    }
  } else {
    m.push({ icon: 'download', label: '下载', fn: () => downloadCloud(it) });
  }
  m.push({ icon: 'star', label: '加入收藏', fn: () => bookmarkSet([it.id], true) });
  m.push({ sep: true });
  m.push({ icon: 'rename', label: '重命名', fn: () => renameCloud(it) });
  m.push({ icon: 'move', label: '移动到…', fn: () => moveCloud('move') });
  m.push({ icon: 'copy', label: '复制到…', fn: () => moveCloud('copy') });
  m.push({ sep: true });
  m.push({ icon: 'trash', label: '删除', danger: true, fn: () => deleteCloud(it) });
  return m;
}

function bulkMenu() {
  const n = cloud.sel.size;
  const ids = [...cloud.sel];
  if (cloud.mode === 'recycle') {
    return [
      { label: '已选 ' + n + ' 项', disabled: true },
      { sep: true },
      { icon: 'sync', label: '恢复选中（' + n + '）', fn: () => recycleRestore(ids) },
      { sep: true },
      { label: '取消选择', fn: () => { cloud.sel.clear(); paintSel(); } },
    ];
  }
  if (cloud.mode === 'bookmark') {
    return [
      { label: '已选 ' + n + ' 项', disabled: true },
      { sep: true },
      { icon: 'x', label: '取消收藏（' + n + '）', fn: () => bookmarkSet(ids, false) },
      { sep: true },
      { label: '取消选择', fn: () => { cloud.sel.clear(); paintSel(); } },
    ];
  }
  return [
    { label: '已选 ' + n + ' 项', disabled: true },
    { sep: true },
    { icon: 'move', label: '移动到…', fn: () => moveCloud('move') },
    { icon: 'copy', label: '复制到…', fn: () => moveCloud('copy') },
    { icon: 'star', label: '加入收藏', fn: () => bookmarkSet(ids, true) },
    { icon: 'trash', label: '删除', danger: true, fn: () => bulk('delete') },
    { sep: true },
    { label: '取消选择', fn: () => { cloud.sel.clear(); paintSel(); } },
  ];
}

function blankMenu() {
  return [
    { icon: 'plus', label: '新建文件夹', fn: () => $('#btnCloudMkdir').click() },
    { icon: 'upload', label: '上传文件', fn: () => $('#cloudFile').click() },
    { sep: true },
    { icon: 'sync', label: '刷新', fn: () => loadCloud() },
    { icon: 'checkall', label: '全选', fn: () => { cloud.items.forEach((x) => cloud.sel.add(x.id)); paintSel(); } },
  ];
}

// ---------- 右键菜单 ----------
let ctxAnchor = null;

function showCtx(x, y, items) {
  const el = $('#ctxMenu');
  if (!el) { return; }
  el.innerHTML = '';
  items.forEach((it) => {
    if (it.sep) {
      const d = document.createElement('div');
      d.className = 'ctx-sep';
      el.appendChild(d);
      return;
    }
    const b = document.createElement('button');
    b.className = 'ctx-item' + (it.danger ? ' danger' : '') + (it.disabled ? ' muted' : '');
    if (it.disabled) { b.disabled = true; }
    if (it.icon) {
      const i = document.createElement('span');
      i.className = 'ctx-ico';
      i.appendChild(iconEl(it.icon));
      b.appendChild(i);
    }
    const t = document.createElement('span');
    t.className = 'ctx-label';
    t.textContent = it.label;
    b.appendChild(t);
    if (!it.disabled && it.fn) {
      b.onclick = (ev) => { ev.stopPropagation(); hideCtx(); it.fn(); };
    }
    el.appendChild(b);
  });

  el.classList.remove('hide');
  el.style.left = '0px';
  el.style.top = '0px';
  const r = el.getBoundingClientRect();
  const left = Math.max(8, Math.min(x, window.innerWidth - r.width - 10));
  const top = Math.max(8, Math.min(y, window.innerHeight - r.height - 10));
  el.style.left = left + 'px';
  el.style.top = top + 'px';
  requestAnimationFrame(() => el.classList.add('on'));
  ctxAnchor = el;
}

function hideCtx() {
  const el = $('#ctxMenu');
  if (!el || el.classList.contains('hide')) { return; }
  el.classList.remove('on');
  el.classList.add('hide');
  el.innerHTML = '';
  ctxAnchor = null;
}

document.addEventListener('click', (e) => {
  if (ctxAnchor && !e.target.closest('#ctxMenu')) { hideCtx(); }
});
document.addEventListener('contextmenu', (e) => {
  if (!e.target.closest('.cloud-table')) { hideCtx(); }
}, true);
window.addEventListener('scroll', () => hideCtx(), true);
window.addEventListener('resize', () => hideCtx());
document.addEventListener('keydown', (e) => { if (e.key === 'Escape') { hideCtx(); } });

function updateSel() {
  const n = cloud.sel.size;
  if ($('#cloudAll')) {
    const total = cloud.items.length;
    $('#cloudAll').checked = n > 0 && n === total;
  }
  const bar = $('#selBar');
  // 只选一项时不弹批量条：右键菜单已经能搞定，条子反而吵
  if (bar) { bar.classList.toggle('hide', n < 2); }
  if ($('#selCount')) { $('#selCount').textContent = '已选 ' + n + ' 项'; }
  document.querySelectorAll('.cloud-row').forEach((row, i) => {
    const it = cloud.items[i];
    if (!it) { return; }
    row.classList.toggle('sel', cloud.sel.has(it.id));
    const cb = row.querySelector('input');
    if (cb) { cb.checked = cloud.sel.has(it.id); }
  });
}

// 只重画选中态（右键选中后立刻高亮，不重载列表）
function paintSel() {
  cloud.items.forEach((it) => {
    const idx = cloud.items.indexOf(it);
    const row = document.querySelectorAll('.cloud-row')[idx];
    if (!row) { return; }
    row.classList.toggle('sel', cloud.sel.has(it.id));
    const cb = row.querySelector('input');
    if (cb) { cb.checked = cloud.sel.has(it.id); }
  });
  updateSel();
}

function enterCloud(it) {
  cloud.crumbs.push({ name: it.name, id: it.id });
  cloud.path = '/' + cloud.crumbs.slice(1).map((x) => x.name).join('/');
  cloud.id = it.id;
  cloud.sel.clear();
  loadCloud();
}

// cloud.pairs 来自 /api/status，用来在列表上标出「已映射到哪个本地目录」
function mappedPair(dirPath) {
  const norm = (x) => (x || '/').replace(/\/+$/, '') || '/';
  return (cloud.pairs || []).find((p) => norm(p.remote) === norm(dirPath)) || null;
}

// 当前视图对应的接口：搜索结果优先，其次收藏/回收站，最后才是普通目录
function cloudURL() {
  if (cloud.q) { return '/api/cloud/search?q=' + encodeURIComponent(cloud.q); }
  if (cloud.mode === 'bookmark') { return '/api/cloud/bookmark'; }
  if (cloud.mode === 'recycle') { return '/api/cloud/recycle'; }
  return '/api/cloud/list?parent=' + encodeURIComponent(cloud.id) + '&withFiles=1';
}

function cloudEmptyText() {
  if (cloud.q) { return '没有匹配「' + cloud.q + '」的文件。'; }
  if (cloud.mode === 'bookmark') { return '收藏夹是空的。在文件上点右键 →「加入收藏」。'; }
  if (cloud.mode === 'recycle') { return '回收站是空的（删除云端文件后会先来到这里）。'; }
  return '这个目录还是空的，可以上传文件或新建文件夹。';
}

// 列表内容指纹：只有真正变了才重画，避免轮询时整片闪一下
function cloudSignature(items) {
  return [cloud.mode, cloud.q, cloud.id].join(':') + '#' +
    items.map((it) => [it.id, it.name, it.size, it.isDir, it.updatedAt].join('~')).join('|');
}

function setCloudBusy(on, dim) {
  const sp = $('#cloudSpin'), body = $('#cloudBody');
  if (!sp) { return; }
  if (on) {
    // 请求很快时不显示转圈，免得眼睛被闪；后台轮询也不压暗列表
    clearTimeout(cloud.spinnerTimer);
    cloud.spinnerTimer = setTimeout(() => { sp.classList.remove('hide'); }, 200);
    if (body && dim) { body.classList.add('busy'); }
  } else {
    clearTimeout(cloud.spinnerTimer);
    sp.classList.add('hide');
    if (body) { body.classList.remove('busy'); }
  }
}

// opts.silent = 后台轮询：不显示“读取中”、不动面包屑、内容没变就完全不动 DOM
async function loadCloud(opts) {
  const silent = !!(opts && opts.silent);
  const box = $('#cloudBody');
  if (!box) { return; }
  if (cloud.loading) {
    // 正在读，别再叠一个请求；后台刷新记一笔，等这轮结束补一次
    if (silent) { cloud.again = true; }
    return;
  }
  const recClear = $('#btnCloudRecycleClear');
  if (recClear) { recClear.classList.toggle('hide', cloud.mode !== 'recycle' || !!cloud.q); }
  cloud.loading = true;
  const empty = !cloud.items.length;
  if (!silent) { renderCrumbs(); }
  if (!silent && empty) { box.textContent = '读取中…'; }
  setCloudBusy(true, !silent);
  try {
    const d = await api(cloudURL());
    const items = (d.items || []).slice().sort(
      (a, b) => (Number(b.isDir) - Number(a.isDir)) || String(a.name).localeCompare(String(b.name), 'zh'),
    );
    const sig = cloudSignature(items);
    if ($('#cloudTag')) { $('#cloudTag').textContent = items.length + ' 项'; }
    const same = sig === cloud.sig && box.querySelector('.cloud-row, .cloud-empty');
    cloud.items = items;
    cloud.sel.forEach((id) => { if (!items.some((x) => x.id === id)) { cloud.sel.delete(id); } });
    if (!same) {
      box.innerHTML = '';
      if (!items.length) {
        box.innerHTML = '<div class="cloud-empty">' + cloudEmptyText() + '</div>';
      } else {
        items.forEach((it) => box.appendChild(cloudRow(it)));
      }
      cloud.sig = sig;
      updateSel();
    }
  } catch (e) {
    const msg = e.message || '读取失败';
    // 后台轮询失败时保留已有内容，只有确实空着才显示错误
    if (!silent || !box.querySelector('.cloud-row')) {
      box.innerHTML = '<div class="cloud-empty">' + (msg === '尚未登录' ? '登录后这里会显示云端目录。' : msg) + '</div>';
      cloud.sig = '';
    }
  } finally {
    cloud.loading = false;
    setCloudBusy(false);
    if (cloud.again) { cloud.again = false; setTimeout(() => loadCloud({ silent: true }), 600); }
  }
}

// 回收站恢复
async function recycleRestore(ids) {
  if (!ids || !ids.length) { return; }
  toast('正在恢复 ' + ids.length + ' 项…', '');
  try {
    await api('/api/cloud/recycle/restore', 'POST', { ids });
    toast('已恢复 ' + ids.length + ' 项', 'ok');
    cloud.sel.clear();
    loadCloud();
  } catch (e) { fail(e); }
}

// 清空回收站（二次确认，真要命）
async function recycleClearAll() {
  const n = cloud.items.length;
  if (!confirm('清空回收站会永久删除其中的 ' + n + ' 项，且无法恢复。继续？')) { return; }
  try {
    await api('/api/cloud/recycle/clear', 'POST', {});
    toast('回收站已清空', 'ok');
    loadCloud();
  } catch (e) { fail(e); }
}

// 收藏 / 取消收藏
async function bookmarkSet(ids, add) {
  if (!ids || !ids.length) { return; }
  try {
    await api('/api/cloud/bookmark/set', 'POST', { ids, add });
    toast(add ? '已加入收藏' : '已取消收藏', 'ok');
    if (cloud.mode === 'bookmark') { cloud.sel.clear(); }
    loadCloud();
  } catch (e) { fail(e); }
}

// 切换视图：文件 / 收藏 / 回收站
function setCloudMode(mode) {
  cloud.mode = mode;
  cloud.q = '';
  cloud.sel.clear();
  const q = $('#cloudSearch');
  if (q) { q.value = ''; }
  document.querySelectorAll('#cloudModes .cm').forEach((b) => {
    b.classList.toggle('on', b.dataset.mode === mode);
  });
  const isFiles = mode === 'files';
  ['#btnCloudUp', '#btnCloudMkdir', '#btnCloudUpload'].forEach((sel) => {
    const el = $(sel);
    if (el) { el.classList.toggle('hide', !isFiles); }
  });
  const crumbs = $('#cloudCrumbs');
  if (crumbs) { crumbs.classList.toggle('hide', !isFiles); }
  const clear = $('#btnCloudSearchClear');
  if (clear) { clear.classList.add('hide'); }
  cloud.sig = '';
  loadCloud();
}

// 搜索：回车或点按钮触发
function runCloudSearch() {
  const q = ($('#cloudSearch').value || '').trim();
  if (!q) { return; }
  cloud.q = q;
  cloud.sel.clear();
  const clear = $('#btnCloudSearchClear');
  if (clear) { clear.classList.remove('hide'); }
  cloud.sig = '';
  loadCloud();
}

$('#cloudModes').onclick = (e) => {
  const b = e.target.closest('.cm');
  if (!b) { return; }
  setCloudMode(b.dataset.mode);
};
$('#btnCloudSearch').onclick = runCloudSearch;
$('#cloudSearch').addEventListener('keydown', (e) => { if (e.key === 'Enter') { runCloudSearch(); } });
$('#btnCloudSearchClear').onclick = () => {
  $('#cloudSearch').value = '';
  cloud.q = '';
  $('#btnCloudSearchClear').classList.add('hide');
  cloud.sig = '';
  loadCloud();
};
$('#btnCloudRecycleClear').onclick = recycleClearAll;

$('#btnCloudRefresh').onclick = () => loadCloud();
$('#btnCloudUp').onclick = () => {
  if (cloud.crumbs.length <= 1) { return; }
  cloud.crumbs.pop();
  const top = cloud.crumbs[cloud.crumbs.length - 1];
  cloud.id = top.id;
  cloud.path = cloud.crumbs.length === 1 ? '/' : '/' + cloud.crumbs.slice(1).map((x) => x.name).join('/');
  cloud.sel.clear();
  loadCloud();
};

$('#cloudAll').onchange = (e) => {
  cloud.sel.clear();
  if (e.target.checked) { cloud.items.forEach((it) => cloud.sel.add(it.id)); }
  paintSel();
};

// 表格空白处右键：新建 / 上传 / 刷新 / 全选
(() => {
  const t = document.querySelector('.cloud-table');
  if (!t) { return; }
  t.addEventListener('contextmenu', (e) => {
    if (e.target.closest('.cloud-row')) { return; }
    e.preventDefault();
    showCtx(e.clientX, e.clientY, blankMenu());
  });
})();

$('#btnCloudMkdir').onclick = async () => {
  const name = prompt('新建文件夹名称');
  if (!name) { return; }
  try {
    await api('/api/cloud/mkdir', 'POST', { parent: cloud.id, name: name.trim() });
    toast('已创建：' + name, 'ok');
    loadCloud();
  } catch (e) { fail(e); }
};

$('#btnCloudUpload').onclick = () => $('#cloudFile').click();
$('#cloudFile').onchange = async (e) => {
  const files = [...e.target.files];
  e.target.value = '';
  if (!files.length) { return; }
  const fd = new FormData();
  fd.append('parent', cloud.id);
  files.forEach((f) => fd.append('file', f, f.name));
  toast('正在上传 ' + files.length + ' 个文件…', '');
  try {
    const res = await fetch('/api/cloud/upload', { method: 'POST', body: fd });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) { throw new Error(data.error || ('HTTP ' + res.status)); }
    toast('已上传 ' + (data.files || []).length + ' 个文件', 'ok');
    loadCloud(); loadAccount();
  } catch (err) { fail(err); }
};

function downloadCloud(it) {
  window.location.href = '/api/cloud/download?id=' + encodeURIComponent(it.id) + '&name=' + encodeURIComponent(it.name);
}

async function renameCloud(it) {
  const name = prompt('新的名称', it.name);
  if (!name || name === it.name) { return; }
  try {
    await api('/api/cloud/rename', 'POST', { id: it.id, name: name.trim() });
    toast('已改名', 'ok');
    loadCloud();
  } catch (e) { fail(e); }
}

async function deleteCloud(it) {
  if (!confirm('删除「' + it.name + '」？会移到云盘回收站。')) { return; }
  try {
    await api('/api/cloud/delete', 'POST', { id: it.id });
    toast('已删除', 'ok');
    cloud.sel.delete(it.id);
    loadCloud();
  } catch (e) { fail(e); }
}

async function bulk(kind) {
  const ids = [...cloud.sel];
  if (!ids.length) { toast('先勾选文件或文件夹', 'err'); return; }
  if (kind === 'delete') {
    if (!confirm('删除选中的 ' + ids.length + ' 项？会移到云盘回收站。')) { return; }
    try {
      await api('/api/cloud/delete', 'POST', { ids: ids });
      toast('已删除 ' + ids.length + ' 项', 'ok');
      cloud.sel.clear();
      loadCloud();
    } catch (e) { fail(e); }
    return;
  }
  openPicker(async (path) => {
    try {
      await api('/api/cloud/' + kind, 'POST', { ids: ids, to: path });
      toast((kind === 'move' ? '已移动 ' : '已复制 ') + ids.length + ' 项 → ' + path, 'ok');
      cloud.sel.clear();
      loadCloud();
    } catch (e) { fail(e); }
  });
}

// 右键菜单里的「移动到 / 复制到」：复用目录选择弹窗
function moveCloud(kind) {
  bulk(kind);
}

$('#btnBulkMove').onclick = () => bulk('move');
$('#btnBulkCopy').onclick = () => bulk('copy');
$('#btnBulkDel').onclick = () => bulk('delete');
$('#btnSelClear').onclick = () => { cloud.sel.clear(); paintSel(); };


// ---------- 映射到 NAS 文件夹 ----------
const mapDlg = { remote: '', dir: '/', path: '' };

function modeText(m) {
  return { 'download': '仅下载', 'upload': '仅上传', 'two-way': '双向' }[m] || m;
}

function openMap(it) {
  mapDlg.remote = ((cloud.path === '/' ? '' : cloud.path) + '/' + it.name) || '/';
  $('#mapRemote').textContent = mapDlg.remote;
  const st = $('#mapLocal');
  const guess = ((cloud.accountDir || '/volume1') + '/' + it.name).replace(/\/+/g, '/');
  st.value = guess;
  mapDlg.path = '/volume1';
  $('#mapFs').classList.add('hide');
  $('#mapDialog').classList.remove('hide');
}
function closeMap() { $('#mapDialog').classList.add('hide'); }
$('#mapClose').onclick = closeMap;
$('#mapCancel').onclick = closeMap;
$('#mapBrowse').onclick = () => {
  const box = $('#mapFs');
  const show = box.classList.contains('hide');
  box.classList.toggle('hide', !show);
  if (show) {
    const cur = $('#mapLocal').value.trim();
    mapDlg.path = /^\/volume/.test(cur) ? cur : '/volume1';
    loadFs();
  }
};
$('#mapFsUp').onclick = () => {
  if (mapDlg.path === '/volume1' || mapDlg.path === '/volume') { return; }
  mapDlg.path = mapDlg.path.replace(/\/[^/]+$/, '') || '/volume1';
  loadFs();
};

async function loadFs() {
  const list = $('#mapFsList');
  $('#mapFsPath').textContent = mapDlg.path;
  list.textContent = '读取中…';
  try {
    const d = await api('/api/fs/list?path=' + encodeURIComponent(mapDlg.path));
    mapDlg.path = d.path || mapDlg.path;
    $('#mapFsPath').textContent = d.path;
    list.innerHTML = '';
    const self = document.createElement('button');
    self.className = 'fs-row on';
    self.textContent = '✓ 用这个文件夹';
    self.onclick = () => { $('#mapLocal').value = d.path; $('#mapFs').classList.add('hide'); };
    list.appendChild(self);
    (d.dirs || []).forEach((x) => {
      const b = document.createElement('button');
      b.className = 'fs-row';
      b.innerHTML = '<span>📁 ' + escapeHTML(x.name) + '</span>';
      b.onclick = () => { mapDlg.path = x.path; loadFs(); };
      list.appendChild(b);
    });
    if (!(d.dirs || []).length) {
      const e = document.createElement('div');
      e.className = 'hint';
      e.textContent = '这里没有子文件夹';
      list.appendChild(e);
    }
  } catch (err) {
    list.textContent = err.message || '读取失败';
  }
}

$('#mapOk').onclick = async () => {
  const local = $('#mapLocal').value.trim();
  const mode = $('#mapMode').value;
  if (!/^\/volume/.test(local)) { toast('NAS 文件夹要填 /volume 下的绝对路径', 'err'); return; }
  const btn = $('#mapOk');
  btn.disabled = true;
  try {
    const r = await api('/api/pair/map', 'POST', { local: local, remote: mapDlg.remote, mode: mode });
    closeMap();
    toast((r.added ? '已创建映射：' : '映射已存在：') + local, 'ok');
    await refresh();
    if ($('#mapSyncNow').checked && (mode === 'download' || mode === 'two-way')) {
      await api('/api/sync', 'POST', {});
      toast('已开始同步，稍等片刻文件会出现在 NAS 上', 'ok');
    }
  } catch (e) { fail(e); }
  finally { btn.disabled = false; }
};

async function unmapPair(it, mp) {
  if (!confirm('取消「' + it.name + '」到 ' + mp.local + ' 的映射？\n（只删这条同步关系，两边的文件都不动）')) { return; }
  try {
    await api('/api/pair/map', 'POST', { remove: true, remote: mp.remote, local: mp.local });
    toast('已取消映射', 'ok');
    refresh();
  } catch (e) { fail(e); }
}

// 把云端的某个文件夹加成一条同步目录
async function useAsPair(it) {
  const st = await api('/api/status').catch(() => ({}));
  const base = (st.accountDir || st.baseDir || '/volume1').replace(/\/$/, '');
  const local = base + '/' + it.name;
  const tbody = $('#pairs tbody');
  const empty = tbody.querySelector('tr.empty');
  if (empty) { empty.remove(); }
  const tr = pairRow({ local: local, remote: cloud.path + '/' + it.name, mode: 'two-way', enabled: true });
  tbody.appendChild(tr);
  toast('已加入同步目录，记得点「保存配置」', 'ok');
  tr.scrollIntoView({ block: 'nearest', behavior: 'smooth' });
}

// ---------- 云端目录选择弹窗 ----------
const pick = { id: '/', path: '/', crumbs: [{ name: '全部文件', id: '/' }], cb: null };

function openPicker(cb) {
  pick.id = '/'; pick.path = '/'; pick.crumbs = [{ name: '全部文件', id: '/' }];
  pick.cb = cb;
  $('#pickDialog').classList.remove('hide');
  loadPick();
}
function closePicker() { $('#pickDialog').classList.add('hide'); }
$('#pickClose').onclick = closePicker;
$('#pickCancel').onclick = closePicker;
$('#pickUse').onclick = () => {
  const cb = pick.cb; const p = pick.path;
  closePicker();
  if (cb) { cb(p === '' ? '/' : p, pick.id); }
};

function renderPickCrumbs() {
  const el = $('#pickCrumbs');
  el.innerHTML = '';
  pick.crumbs.forEach((c, i) => {
    if (i) { const sp = document.createElement('span'); sp.className = 'sep'; sp.textContent = '/'; el.appendChild(sp); }
    const a = document.createElement('a');
    a.href = 'javascript:void 0';
    a.textContent = c.name;
    a.onclick = () => {
      pick.crumbs = pick.crumbs.slice(0, i + 1);
      pick.id = c.id;
      pick.path = pick.crumbs.length === 1 ? '/' : '/' + pick.crumbs.slice(1).map((x) => x.name).join('/');
      loadPick();
    };
    el.appendChild(a);
  });
}

async function loadPick() {
  renderPickCrumbs();
  const box = $('#pickList');
  box.textContent = '读取中…';
  try {
    const d = await api('/api/cloud/list?parent=' + encodeURIComponent(pick.id));
    const dirs = (d.items || []).filter((x) => x.isDir);
    box.innerHTML = '';
    if (!dirs.length) { box.innerHTML = '<div class="cloud-empty">这里没有子文件夹</div>'; return; }
    dirs.sort((a, b) => String(a.name).localeCompare(String(b.name), 'zh')).forEach((it) => {
      const row = document.createElement('div');
      row.className = 'cloud-item dir';
      row.innerHTML = '<span class="ico">📁</span><span class="nm" title="' + it.name + '">' + it.name + '</span>';
      row.onclick = () => {
        pick.crumbs.push({ name: it.name, id: it.id });
        pick.id = it.id;
        pick.path = '/' + pick.crumbs.slice(1).map((x) => x.name).join('/');
        loadPick();
      };
      box.appendChild(row);
    });
  } catch (e) {
    box.innerHTML = '<div class="cloud-empty">' + (e.message || '读取失败') + '</div>';
  }
}
// ---------- 短信验证码 ----------
let smsTimer = null;
function smsShow(show) { $('#smsBox').classList.toggle('hide', !show); }
function smsReset() {
  if (smsTimer) { clearInterval(smsTimer); smsTimer = null; }
  $('#btnSmsSend').disabled = false;
  $('#btnSmsSend').textContent = '获取验证码';
}

function smsCountdown(sec) {
  if (smsTimer) { clearInterval(smsTimer); smsTimer = null; }
  const btn = $('#btnSmsSend');
  let left = sec;
  btn.disabled = true;
  btn.textContent = left + 's 后重发';
  smsTimer = setInterval(() => {
    left -= 1;
    if (left <= 0) {
      clearInterval(smsTimer); smsTimer = null;
      btn.disabled = false;
      btn.textContent = '重新发送';
    } else {
      btn.textContent = left + 's 后重发';
    }
  }, 1000);
}

async function sendSmsCode() {
  const account = $('#acct').value.trim();
  if (!account) { toast('请先填手机号', 'err'); return; }
  const btn = $('#btnSmsSend');
  const old = btn.textContent;
  btn.disabled = true; btn.textContent = '发送中…';
  try {
    const r = await api('/api/sms/send', 'POST', { account });
    $('#smsBox').classList.remove('err');
    $('#smsTip').textContent = '验证码已发送至 ' + (r.phone || account);
    $('#smsHint').textContent = '没收到？看下短信拦截，或点右上角重新发送。';
    toast('短信验证码已发送，请查收', 'ok');
    smsCountdown(60);
    $('#smsCode').focus();
  } catch (e) {
    btn.disabled = false; btn.textContent = '获取验证码';
    $('#smsBox').classList.add('err');
    $('#smsTip').textContent = '验证码发送失败';
    $('#smsHint').textContent = (e && e.message) ? e.message : '发送失败，请稍后重试';
    fail(e);
  }
}

async function verifySmsCode() {
  const account = $('#acct').value.trim();
  const code = $('#smsCode').value.trim();
  if (!account) { toast('请先填手机号', 'err'); return; }
  if (!/^\d{4,8}$/.test(code)) { toast('请输入短信里的数字验证码', 'err'); return; }
  const btn = $('#btnSmsVerify');
  btn.disabled = true; btn.textContent = '校验中…';
  try {
    const r = await api('/api/sms/verify', 'POST', { account, code });
    smsShow(false);
    smsReset();
    $('#smsCode').value = '';
    loginSucceeded(r);
  } catch (e) {
    $('#smsBox').classList.add('err');
    $('#smsHint').textContent = e && e.message ? e.message : '校验失败，请重试';
    fail(e);
  } finally {
    btn.disabled = false; btn.textContent = '验证并登录';
  }
}

$('#btnSmsSend').onclick = () => sendSmsCode();
$('#btnSmsVerify').onclick = () => verifySmsCode();
$('#smsCode').addEventListener('keydown', (e) => { if (e.key === 'Enter') { verifySmsCode(); } });

// ---------- 滑动验证码 ----------
// 滑块坐标换算：imageCode = round(滑块位移 / 40 * puzzleWidth)
const CAP_PIECE_W = 40; // 必须与 CSS 中拼图块显示宽度一致
const capState = { puzzleWidth: 40, picWidth: 280, px: 0, loaded: false };

function capShow(show) { $('#captchaBox').classList.toggle('hide', !show); }
function capMax() { return Math.max(0, ($('#capTrack').clientWidth || 280) - CAP_PIECE_W); }

function capApply(px) {
  capState.px = px;
  $('#capPiece').style.left = px + 'px';
  $('#capHandle').style.left = px + 'px';
  $('#capFill').style.width = (px + CAP_PIECE_W / 2) + 'px';
}

function capReset() {
  capApply(0);
  $('#capTip').textContent = '拖动滑块完成拼图';
  $('#captchaBox').classList.remove('ok', 'err', 'busy');
}

async function loadCaptcha() {
  const account = $('#acct').value.trim();
  if (!account) { toast('请先填手机号，验证码按账号下发', 'err'); return; }
  capShow(true);
  capReset();
  $('#capBg').removeAttribute('src');
  $('#capPiece').removeAttribute('src');
  $('#capTip').textContent = '正在获取验证码…';
  capState.loaded = false;
  try {
    const r = await api('/api/captcha', 'POST', { account });
    $('#capBg').src = r.background;   // 后端已补好 data:image/...;base64,
    $('#capPiece').src = r.puzzle;
    capState.puzzleWidth = Number(r.puzzleWidth) || 40;
    capState.picWidth = Number(r.picWidth) || 280;
    capState.loaded = true;
    $('#capTip').textContent = '拖动滑块完成拼图';
  } catch (e) {
    $('#captchaBox').classList.add('err');
    $('#capTip').textContent = '验证码获取失败，点「换一张」重试';
    fail(e);
  }
}

async function doLogin(imageCode) {
  const body = { account: $('#acct').value.trim(), password: $('#pwd').value };
  if (imageCode !== undefined && imageCode !== null) { body.imageCode = String(imageCode); }
  return api('/api/login', 'POST', body);
}

function loginSucceeded(r) {
  capShow(false);
  smsShow(false);
  smsReset();
  toast(r && r.localDir ? '登录成功，目录已就绪' : '登录成功', 'ok');
  $('#pwd').value = '';
  refresh();
  loadAccount();
  loadCloud();
}

async function submitCaptcha() {
  if (!capState.loaded) { return; }
  const box = $('#captchaBox');
  box.classList.add('busy');
  $('#capTip').textContent = '正在校验…';
  const imageCode = Math.round(capState.px / CAP_PIECE_W * capState.puzzleWidth);
  try {
    const r = await doLogin(imageCode);
    if (r && r.needCaptcha) {
      box.classList.remove('busy');
      box.classList.add('err');
      $('#capTip').textContent = '验证未通过，已换一张，请再试';
      loadCaptcha();
      return;
    }
    loginSucceeded(r);
  } catch (e) {
    box.classList.remove('busy');
    box.classList.add('err');
    $('#capTip').textContent = '校验失败，已换一张，请再试';
    fail(e);
    loadCaptcha();
  }
}

$('#capHandle').addEventListener('pointerdown', (ev) => {
  if (!capState.loaded || capState.dragging) { return; }
  const handle = $('#capHandle');
  const startX = ev.clientX;
  const startPx = capState.px;
  capState.dragging = true;
  try { handle.setPointerCapture(ev.pointerId); } catch (e) { /* 老浏览器忽略 */ }
  const move = (e) => capApply(Math.max(0, Math.min(capMax(), startPx + (e.clientX - startX))));
  const up = () => {
    handle.removeEventListener('pointermove', move);
    handle.removeEventListener('pointerup', up);
    handle.removeEventListener('pointercancel', up);
    capState.dragging = false;
    if (capState.px >= 4) { submitCaptcha(); } else { capReset(); }
  };
  handle.addEventListener('pointermove', move);
  handle.addEventListener('pointerup', up);
  handle.addEventListener('pointercancel', up);
});

$('#btnCapReload').onclick = () => loadCaptcha();

$('#btnLogin').onclick = async () => {
  const btn = $('#btnLogin');
  if (!$('#acct').value.trim() || !$('#pwd').value) { toast('请填写手机号和密码', 'err'); return; }
  // 已经在等验证码了：再点登录只会白白再发一条短信，提示用户去填
  if (!$('#smsBox').classList.contains('hide')) {
    toast('请先在下方填写短信验证码', '');
    $('#smsCode').focus();
    return;
  }
  try {
    btn.disabled = true;
    const r = await doLogin();
    if (r && r.needCaptcha) {
      toast('需要安全验证，请拖动滑块', '');
      await loadCaptcha();
      return;
    }
    if (r && r.needSms) {
      // 风控要求短信验证：先把输入框摆出来，再主动请求下发验证码（服务端不会自动发）
      smsShow(true);
      $('#smsBox').classList.remove('err');
      $('#smsTip').textContent = r.message || '安全验证：需要短信验证码';
      $('#smsHint').textContent = '验证码 5 分钟内有效；没收到就点右上角重发。';
      $('#smsCode').value = '';
      $('#smsCode').focus();
      toast('正在发送短信验证码…', '');
      await sendSmsCode();
      return;
    }
    loginSucceeded(r);
  } catch (e) { fail(e); } finally { btn.disabled = false; }
};

// ---------- 登录卡：密码 / 导入令牌 两个面板 ----------
function loginTab(mode) {
  const pwd = mode !== 'token';
  $('#ltPwd').classList.toggle('on', pwd);
  $('#ltToken').classList.toggle('on', !pwd);
  $('#panePwd').classList.toggle('hide', !pwd);
  $('#paneToken').classList.toggle('hide', pwd);
  if (pwd) {
    if ($('#acct') && !$('#acct').value) { $('#acct').value = $('#impAcct').value.trim(); }
  } else {
    if ($('#impAcct') && !$('#impAcct').value) { $('#impAcct').value = $('#acct').value.trim(); }
    setTimeout(() => $('#impRaw').focus(), 30);
  }
}
$('#ltPwd').onclick = () => loginTab('pwd');
$('#ltToken').onclick = () => loginTab('token');

$('#btnImport').onclick = async () => {
  const raw = $('#impRaw').value.trim();
  const acct = $('#impAcct').value.trim();
  if (!raw) { toast('请先粘贴令牌', 'err'); $('#impRaw').focus(); return; }
  const btn = $('#btnImport');
  try {
    btn.disabled = true;
    btn.textContent = '验证中…';
    const r = await api('/api/token/import', 'POST', { raw, account: acct });
    $('#impRaw').value = '';
    toast('令牌验证通过：' + (r.account || acct), 'ok');
    loginSucceeded(r);
  } catch (e) {
    toast(e && e.message ? e.message : '令牌无效', 'err');
  } finally {
    btn.disabled = false;
    btn.textContent = '验证并进入';
  }
};

// ---------- 注销移动云盘账号 ----------
const btnOut = $('#btnCloudLogout');
if (btnOut) {
  btnOut.onclick = async () => {
    if (!confirm('注销后需要重新登录才能同步，确认注销当前云盘账号？')) { return; }
    try {
      btnOut.disabled = true;
      const r = await api('/api/logout', 'POST', {});
      toast('已注销' + (r.account ? '：' + r.account : ''), 'ok');
      cloud.items = []; cloud.sel.clear(); cloud.sig = ''; cloud.path = '/';
      refresh();
    } catch (e) { fail(e); } finally { btnOut.disabled = false; }
  };
}

$('#maxSizeOn').onchange = () => {
  $('#maxSizeGB').disabled = !$('#maxSizeOn').checked;
};

$('#btnSaveMax').onclick = async () => {
  const on = $('#maxSizeOn').checked;
  const gb = Number($('#maxSizeGB').value) || 20;
  if (on && (gb < 1 || gb > 10240)) { toast('上限请填 1–10240 GB', 'err'); return; }
  try {
    await api('/api/config', 'POST', { maxUploadOn: on, maxUploadGB: gb });
    toast(on ? ('已设为 ' + gb + ' GB，超过的文件将跳过') : '已取消单文件上限', 'ok');
    refresh();
  } catch (e) { fail(e); }
};


// ---------- WebDAV ----------
function davAddr() {
  const host = location.hostname || 'NAS';
  const port = location.port ? ':' + location.port : '';
  return 'http://' + host + port + '/dav';
}

async function loadDAV() {
  const url = davAddr();
  if ($('#davUrl')) { $('#davUrl').textContent = url; }
  try {
    const d = await api('/api/dav');
    if ($('#davOn')) { $('#davOn').checked = !!d.enabled; }
    if ($('#davAcct')) { $('#davAcct').textContent = d.user || '—'; }
    if ($('#tagDAV')) { $('#tagDAV').textContent = d.enabled ? '已启用' : '未启用'; }
    if ($('#davHint')) { $('#davHint').textContent = d.hasPass ? '' : '还没设访问账号，启用前先去「访问账号」设一个'; }
  } catch (e) { /* 老版本没有这个接口，忽略 */ }
}

$('#btnCopyDAV').onclick = () => {
  const t = davAddr();
  navigator.clipboard.writeText(t).then(
    () => toast('已复制：' + t, 'ok'),
    () => toast('复制失败，手动选中地址即可', 'err'));
};

$('#btnSaveDAV').onclick = async () => {
  const on = $('#davOn').checked;
  try {
    await api('/api/dav', 'POST', { enabled: on });
    toast(on ? 'WebDAV 已开启：' + davAddr() : 'WebDAV 已关闭', 'ok');
    loadDAV();
  } catch (e) { fail(e); }
};

$('#btnProvision').onclick = async () => {
  try {
    const r = await api('/api/provision', 'POST', {});
    toast('已创建：' + r.path, 'ok');
    refresh();
  } catch (e) { fail(e); }
};

$('#btnAdd').onclick = () => {
  const tbody = $('#pairs tbody');
  const empty = tbody.querySelector('tr.empty');
  if (empty) { empty.remove(); }
  tbody.appendChild(pairRow({}));
};

$('#btnSaveCfg').onclick = async () => {
  try {
    await api('/api/config', 'POST', {
      interval: Number($('#interval').value) || 300,
      conflict: $('#conflict').value,
      baseUrl: $('#baseUrl').value.trim(),
      uploadOrder: $('#uploadOrder').value,
      maxParallel: Number($('#maxParallel').value) || 2,
    });
    toast('已保存：' + ({ name: '按名称', time: '按修改时间', size: '按大小' }[$('#uploadOrder').value] || '') + ' 顺序上传，并发 ' + ($('#maxParallel').value || '2') + ' 个', 'ok');
    refresh();
  } catch (e) { fail(e); }
};

$('#btnSave').onclick = async () => {
  try {
    await api('/api/config', 'POST', {
      pairs: collectPairs(),
      interval: Number($('#interval').value) || 300,
      conflict: $('#conflict').value,
      baseUrl: $('#baseUrl').value.trim(),
      uploadOrder: $('#uploadOrder') ? $('#uploadOrder').value : undefined,
      maxParallel: $('#maxParallel') ? (Number($('#maxParallel').value) || 2) : undefined,
    });
    toast('配置已保存', 'ok');
    refresh();
  } catch (e) { fail(e); }
};

$('#btnCancel').onclick = async () => {
  const btn = $('#btnCancel');
  try {
    btn.disabled = true;
    const r = await api('/api/sync/cancel', 'POST', {});
    toast(r.ok ? '已请求取消，正在停止…' : (r.message || '当前没有正在进行的同步'), r.ok ? 'ok' : '');
    refresh();
  } catch (e) { fail(e); } finally { btn.disabled = false; }
};

$('#btnSync').onclick = async () => {
  try {
    await api('/api/sync', 'POST', {});
    toast('已触发同步');
    switchView('tasks');
    setTimeout(refresh, 800);
  } catch (e) { fail(e); }
};

$('#btnSelfSigned').onclick = async () => {
  try {
    const r = await api('/api/tls/selfsigned', 'POST', {
      listen: $('#tlsListen').value.trim(),
      host: $('#tlsHost').value.trim(),
    });
    toast('已启用 https://' + location.hostname + ':' + String(r.listen).split(':').pop(), 'ok');
    loadTLS();
  } catch (e) { fail(e); }
};

$('#btnUploadCert').onclick = async () => {
  try {
    await api('/api/tls/upload', 'POST', {
      listen: $('#tlsListen').value.trim(),
      cert: $('#certPem').value,
      key: $('#keyPem').value,
    });
    toast('证书已生效', 'ok');
    $('#certPem').value = '';
    $('#keyPem').value = '';
    loadTLS();
  } catch (e) { fail(e); }
};

$('#btnTLSOff').onclick = async () => {
  try {
    await api('/api/tls/off', 'POST', {});
    toast('已关闭 https 监听', 'ok');
    loadTLS();
  } catch (e) { fail(e); }
};

// 快捷方式：复制本页地址
$('#btnCopyUrl').onclick = () => {
  navigator.clipboard.writeText(location.origin).then(
    () => toast('地址已复制', 'ok'), () => toast('复制失败', 'err'));
};

async function loadDiag() {
  try {
    const d = await api('/api/diag');
    $('#diag').textContent = [
      'DSM 版本：' + (d.dsmVersion || '（非群晖环境）'),
      'UI 目录：' + d.targetUi + ' —— ' + (d.targetOk ? '存在' : '不存在'),
      'Web 注册软链：' + d.link + ' —— ' + (d.linkOk ? '→ ' + d.linkTarget : '不存在（正常，本套件不注册）'),
      'nginx 片段：' + d.nginxConf + ' —— ' + (d.nginxOk ? '存在（异常）' : '不存在（正常）'),
    ].join('\n');
  } catch (e) {
    $('#diag').textContent = '诊断失败：' + e.message;
  }
}
$('#btnDiag').onclick = loadDiag;
$('#btnCopyLogs').onclick = copyLogs;

// ---------- 访问账号（页面登录 / WebDAV 同一套） ----------
let appStarted = false;

function showGate() {
  const g = $('#gate');
  if (!g) { return; }
  g.classList.remove('hide');
  document.body.classList.add('gated');
}

function hideGate() {
  const g = $('#gate');
  if (g) { g.classList.add('hide'); }
  document.body.classList.remove('gated');
}

function gateMode(initialized) {
  $('#gateSetup').classList.toggle('hide', !!initialized);
  $('#gateLogin').classList.toggle('hide', !initialized);
  if (initialized) { setTimeout(() => { const el = $('#gateUser'); if (el) { el.focus(); } }, 60); }
}

async function gateCheck() {
  try {
    const s = await api('/api/auth/state');
    if ($('#dataDirInput') && s.dataDir && !$('#dataDirInput').value) { $('#dataDirInput').value = s.dataDir; }
    if (s.authed) { hideGate(); return true; }
    gateMode(!!s.initialized);
  } catch (e) {
    gateMode(true); // 拿不到状态时按「要登录」处理，别把页面晾在空白
  }
  showGate();
  return false;
}

async function doGateLogin() {
  const user = $('#gateUser').value.trim();
  const pass = $('#gatePass').value;
  const err = $('#gateErr');
  if (err) { err.textContent = ''; }
  if (!user || !pass) { if (err) { err.textContent = '用户名和密码都要填'; } return; }
  const btn = $('#btnGateLogin');
  btn.disabled = true;
  try {
    await api('/api/auth/login', 'POST', { user, pass });
    $('#gatePass').value = '';
    hideGate();
    if (appStarted) { location.reload(); return; } // 会话过期后重新登录，整页刷一遍最稳
    startApp();
  } catch (e) {
    if (err) { err.textContent = e.message || '登录失败'; }
  } finally { btn.disabled = false; }
}

async function doGateSetup() {
  const user = $('#setupUser').value.trim() || 'admin';
  const p1 = $('#setupPass').value;
  const p2 = $('#setupPass2').value;
  const err = $('#gateErr');
  if (p1.length < 6) { toast('密码至少 6 位', 'err'); return; }
  if (p1 !== p2) { toast('两次输入的密码不一样', 'err'); return; }
  const btn = $('#btnSetup');
  btn.disabled = true;
  try {
    await api('/api/auth/setup', 'POST', { user, pass: p1 });
    $('#setupPass').value = '';
    $('#setupPass2').value = '';
    hideGate();
    startApp();
    toast('账号已创建：' + user, 'ok');
  } catch (e) { fail(e); } finally { btn.disabled = false; }
}

$('#btnGateLogin').onclick = doGateLogin;
$('#gatePass').addEventListener('keydown', (e) => { if (e.key === 'Enter') { doGateLogin(); } });
$('#gateUser').addEventListener('keydown', (e) => { if (e.key === 'Enter') { $('#gatePass').focus(); } });
$('#setupPass2').addEventListener('keydown', (e) => { if (e.key === 'Enter') { doGateSetup(); } });
$('#btnSetup').onclick = doGateSetup;

$('#btnSaveAuth').onclick = async () => {
  const user = $('#authUser').value.trim();
  const oldPass = $('#authOld').value;
  const p1 = $('#authNew').value;
  const p2 = $('#authNew2').value;
  if (!oldPass) { toast('先填当前密码', 'err'); return; }
  if (p1 && p1.length < 6) { toast('新密码至少 6 位', 'err'); return; }
  if (p1 !== p2) { toast('两次输入的新密码不一样', 'err'); return; }
  if (!p1 && !user) { toast('用户名不能为空', 'err'); return; }
  try {
    await api('/api/auth/account', 'POST', { oldPass, username: user, newPass: p1 || undefined });
    $('#authOld').value = '';
    $('#authNew').value = '';
    $('#authNew2').value = '';
    toast(p1 ? '密码已更新，其他浏览器需要重新登录' : '账号已更新', 'ok');
    refresh();
    loadDAV();
  } catch (e) { fail(e); }
};

$('#btnSaveDataDir').onclick = async () => {
  const dir = ($('#dataDirInput').value || '').trim().replace(/\/+$/, '');
  if (!dir) { toast('先填一个目录', 'err'); return; }
  if (dir.indexOf('/volume') !== 0) { toast('目录要填 /volume 下的路径', 'err'); return; }
  try {
    await api('/api/config', 'POST', { dataDir: dir });
    toast('已保存，重启套件后生效', 'ok');
    refresh();
  } catch (e) { fail(e); }
};

$('#btnLogout').onclick = async () => {
  try { await api('/api/auth/logout', 'POST', {}); } catch (e) { /* 忽略 */ }
  location.reload();
};

// ---------- 启动 ----------
function startApp() {
  if (appStarted) { return; }
  appStarted = true;
  const startView = (location.hash || '').replace('#', '');
  if (startView && startView !== 'home' && TASK_VIEW[startView]) { switchView(startView); }
  refresh();
  loadTLS();
  loadDiag();
  loadAccount();
  loadCloud();
  setInterval(() => {
    if (document.hidden) { return; }   // 页面在后台就不折腾
    refresh();
  }, 5000);
}

gateCheck().then((ok) => { if (ok) { startApp(); } });
