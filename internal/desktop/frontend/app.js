// HLSGo 网页界面。
//
// 和 Go 后端的约定很简单：
//   - 每隔半秒 GET /api/state 拿一次完整状态，然后把页面更新成和状态一致；
//   - 用户的每个操作都是一次 POST /api/...，请求体和返回值都是 JSON，
//     失败时返回 {"error": "..."}，这里直接把文字显示给用户。
// 页面更新时尽量只改变化的部分（进度条宽度、文字），不整块重建，
// 这样鼠标悬停和点击不会因为频繁刷新而“丢掉”。
'use strict';

const $ = (sel, el = document) => el.querySelector(sel);
const $$ = (sel, el = document) => Array.from(el.querySelectorAll(sel));

const ICON = {
  pause: '<svg viewBox="0 0 24 24"><rect x="6" y="5" width="4" height="14" rx="1"/><rect x="14" y="5" width="4" height="14" rx="1"/></svg>',
  play: '<svg viewBox="0 0 24 24"><path d="M7 5l12 7-12 7z"/></svg>',
  x: '<svg viewBox="0 0 24 24"><path d="M6 6l12 12M18 6L6 18"/></svg>',
  folder: '<svg viewBox="0 0 24 24"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/></svg>',
  trash: '<svg viewBox="0 0 24 24"><path d="M4 7h16M10 11v6M14 11v6M6 7l1 12a2 2 0 0 0 2 2h6a2 2 0 0 0 2-2l1-12M9 7V4h6v3"/></svg>',
  retry: '<svg viewBox="0 0 24 24"><path d="M20 11a8 8 0 1 0-2.3 5.7M20 4v7h-7"/></svg>',
  log: '<svg viewBox="0 0 24 24"><path d="M14 3H6a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V9z"/><path d="M14 3v6h6M8 13h8M8 17h5"/></svg>',
};

const HISTORY = new Set(['已完成', '失败', '已取消']);

// 输出格式的说明文字。打个比方：视频文件是快递，格式是盒子，这几种都只是换盒子，不重新编码。
const FORMAT_HINT = {
  mp4: '兼容性最好，手机、电视、剪辑软件都能直接打开',
  mkv: '什么编码都能装，最不容易出问题；部分手机和剪辑软件不认',
  ts: '直播流的原始格式，下载中断也能播放已下好的部分；需要 FFmpeg',
  m4a: '只保存声音，适合音乐、讲座；清晰度选择不影响音质',
};
const FORMAT_LABEL = { mp4: 'MP4', mkv: 'MKV', ts: 'TS', m4a: 'M4A 仅音频' };

// taskFormat 返回任务的输出格式；旧记录没有 output_format 时按文件扩展名判断。
function taskFormat(t) {
  if (t.output_format) return t.output_format;
  const m = /\.([a-z0-9]+)$/i.exec(t.output || '');
  return m ? m[1].toLowerCase() : 'mp4';
}

let state = null;          // 最近一次拿到的完整状态
let settingsFilled = false; // 设置页输入框是否已经用服务器的值填过一次

// ---------------------------------------------------------------------------
// 工具函数
// ---------------------------------------------------------------------------

function esc(s) {
  return String(s ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}

async function api(path, body) {
  const opts = body === undefined ? {} : {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  };
  const res = await fetch(path, opts);
  let data = {};
  try { data = await res.json(); } catch (_) { /* 没有返回内容 */ }
  if (!res.ok) throw new Error(data.error || ('请求失败：HTTP ' + res.status));
  return data;
}

// call 调用接口；失败时弹出提示并返回 null，调用方不用每次都写 try/catch。
async function call(path, body = {}) {
  try {
    const data = await api(path, body);
    refresh();
    return data;
  } catch (e) {
    toast(e.message, true);
    return null;
  }
}

function formatBytes(n) {
  if (!n || n < 1024) return (n || 0) + ' B';
  const units = ['KB', 'MB', 'GB', 'TB'];
  let v = n, i = -1;
  do { v /= 1024; i++; } while (v >= 1024 && i < units.length - 1);
  return v.toFixed(1) + ' ' + units[i];
}

function formatTime(iso) {
  const d = new Date(iso);
  if (isNaN(d)) return '';
  const p = x => String(x).padStart(2, '0');
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}

function debounce(fn, ms) {
  let timer = null;
  return (...args) => { clearTimeout(timer); timer = setTimeout(() => fn(...args), ms); };
}

let toastTimer = null;
function toast(text, bad = false) {
  const el = $('#toast');
  el.textContent = text;
  el.classList.toggle('bad', bad);
  el.classList.add('on');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => el.classList.remove('on'), bad ? 5000 : 2500);
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
  } catch (_) {
    const ta = document.createElement('textarea');
    ta.value = text;
    document.body.appendChild(ta);
    ta.select();
    document.execCommand('copy');
    ta.remove();
  }
  toast('已复制');
}

// ---------------------------------------------------------------------------
// 通用弹窗
// ---------------------------------------------------------------------------

// showModal 显示一个弹窗。actions 是按钮列表：{label, primary, danger, onClick}；
// 传了 copy 会多一个“复制内容”按钮。点任何按钮都会先关闭弹窗。
function showModal(title, text, actions = [], copy = null) {
  $('#modal-title').textContent = title;
  $('#modal-text').textContent = text;
  $('#modal-text').classList.remove('log');
  $('#modal-dlg').classList.remove('wide');
  const box = $('#modal-actions');
  box.innerHTML = '';
  if (copy !== null) {
    const b = document.createElement('button');
    b.className = 'btn text spacer';
    b.textContent = '复制内容';
    b.onclick = () => copyText(copy);
    box.appendChild(b);
  } else {
    const s = document.createElement('span');
    s.className = 'spacer';
    box.appendChild(s);
  }
  if (!actions.length) actions = [{ label: '关闭', primary: true }];
  for (const a of actions) {
    const b = document.createElement('button');
    b.className = 'btn' + (a.primary ? ' primary' : '') + (a.danger ? ' danger' : '');
    b.textContent = a.label;
    b.onclick = () => { closeModal(); if (a.onClick) a.onClick(); };
    box.appendChild(b);
  }
  $('#modal-mask').classList.add('on');
}
function closeModal() { $('#modal-mask').classList.remove('on'); }

// ---------------------------------------------------------------------------
// 页签
// ---------------------------------------------------------------------------

function showTab(name) {
  $$('.tab').forEach(t => t.classList.toggle('on', t.dataset.tab === name));
  $$('.view').forEach(v => v.classList.toggle('on', v.id === 'view-' + name));
  $('main').scrollTop = 0;
}
$$('.tab').forEach(t => t.addEventListener('click', () => showTab(t.dataset.tab)));

// ---------------------------------------------------------------------------
// 任务列表
// ---------------------------------------------------------------------------

// STAGE_TEXT 是下载中的收尾阶段要显示的文字。
const STAGE_TEXT = { merging: '正在合并视频', converting: '正在转换格式' };

function statusClass(s) {
  return { '下载中': 'dl', '等待中': 'wait', '暂停中': 'pause', '已完成': 'done', '失败': 'fail', '已取消': 'cancel' }[s] || 'wait';
}

function taskProgress(t) {
  if (t.status === '已完成') return 1;
  return t.total > 0 ? Math.min(1, t.done / t.total) : 0;
}

function taskMeta(t, inHistory) {
  const parts = [];
  if (t.format_name && taskFormat(t) !== 'm4a') parts.push(t.format_name);
  if (t.use_yt_dlp) parts.push('yt-dlp');
  if (t.total > 0 && t.status !== '已完成') {
    parts.push(t.use_yt_dlp ? `${formatBytes(t.done)} / ${formatBytes(t.total)}` : `分片 ${t.done} / ${t.total}`);
  }
  if (t.speed && t.status === '下载中' && !t.stage) parts.push(t.speed);
  if (inHistory) parts.push(formatTime(t.updated_at));
  return parts.join(' · ');
}

function taskActions(t, inHistory) {
  const b = (act, icon, title, extra = '') => `<button class="ib ${extra}" data-act="${act}" title="${title}">${ICON[icon]}</button>`;
  let h = '';
  if (!inHistory) {
    // 合并、转换格式时不能暂停（下次也要从头合并），只能取消。
    if (t.status === '下载中' && !t.stage) h += b('pause', 'pause', '暂停');
    if (t.status === '暂停中') h += b('resume', 'play', '继续');
    h += b('cancel', 'x', '取消');
  } else if (t.status === '失败' || t.status === '已取消') {
    h += b('retry', 'retry', '重新下载');
  }
  h += b('open', 'folder', '打开所在文件夹');
  h += b('log', 'log', '查看这个任务的日志');
  if (inHistory) h += b('delete', 'trash', '删除记录（不删除视频文件）', 'danger');
  return h;
}

function newTaskRow(id) {
  const row = document.createElement('div');
  row.className = 'task';
  row.dataset.id = id;
  row.innerHTML = '<div class="main"><div class="t"></div><div class="meta"><div class="bar"><i></i></div>' +
    '<span class="st"></span><span class="fmt"></span><span class="m"></span></div><div class="noteline" hidden></div>' +
    '<div class="leftline" hidden><span></span><button class="btn text" data-act="open-left">打开文件夹</button></div>' +
    '<div class="errline" hidden><span></span>' +
    '<button class="btn text" data-act="detail">详情</button></div></div><div class="acts"></div>';
  return row;
}

// renderList 把 tasks 同步到容器里：按 ID 复用已有的行，只更新变化的内容。
function renderList(container, tasks, inHistory) {
  const existing = new Map($$('.task', container).map(r => [r.dataset.id, r]));
  const keep = new Set();
  let prev = null;
  for (const t of tasks) {
    let row = existing.get(t.id);
    if (!row) row = newTaskRow(t.id);
    keep.add(t.id);
    const title = t.title || t.source;
    const tEl = $('.t', row);
    if (tEl.textContent !== title) { tEl.textContent = title; tEl.title = title; }
    const bar = $('.bar', row);
    const busy = t.status === '下载中' && !!t.stage;
    const barCls = 'bar ' + (busy ? 'busy' : t.status === '下载中' ? '' : t.status === '已完成' ? 'green' : t.status === '失败' ? 'red' : 'gray');
    if (bar.className !== barCls.trim()) bar.className = barCls.trim();
    $('i', bar).style.width = (taskProgress(t) * 100).toFixed(1) + '%';
    const st = $('.st', row);
    st.className = 'st ' + (busy ? 'merge' : statusClass(t.status));
    st.textContent = busy ? (STAGE_TEXT[t.stage] || '正在处理') : t.status;
    const meta = taskMeta(t, inHistory);
    const mEl = $('.m', row);
    if (mEl.textContent !== meta) mEl.textContent = meta;
    const fmt = FORMAT_LABEL[taskFormat(t)] || taskFormat(t).toUpperCase();
    const fEl = $('.fmt', row);
    if (fEl.textContent !== fmt) fEl.textContent = fmt;
    const note = $('.noteline', row);
    note.hidden = !t.note;
    if (t.note && note.textContent !== t.note) { note.textContent = t.note; note.title = t.note; }
    const left = $('.leftline', row);
    const nLeft = (t.leftovers || []).length;
    left.hidden = !nLeft;
    if (nLeft) {
      const txt = `有 ${nLeft} 个临时文件没删掉（可能被杀毒软件占用），可以手动删除`;
      const span = $('span', left);
      if (span.textContent !== txt) { span.textContent = txt; span.title = t.leftovers.join('\n'); }
    }
    const err = $('.errline', row);
    err.hidden = !t.error;
    if (t.error) $('span', err).textContent = t.error_summary || t.error;
    const actKey = t.status + '/' + (t.stage || '') + (inHistory ? '/h' : '');
    if (row.dataset.act !== actKey) {
      $('.acts', row).innerHTML = taskActions(t, inHistory);
      row.dataset.act = actKey;
    }
    // 保持和数据一致的顺序
    const want = prev ? prev.nextSibling : container.firstChild;
    if (row !== want) container.insertBefore(row, want);
    prev = row;
  }
  for (const [id, row] of existing) if (!keep.has(id)) row.remove();
}

function onListClick(e) {
  const btn = e.target.closest('[data-act]');
  if (!btn) return;
  const row = btn.closest('.task');
  if (!row || !state) return;
  const id = row.dataset.id;
  const act = btn.dataset.act;
  const t = state.tasks.find(x => x.id === id);
  if (act === 'detail') {
    if (t) showModal('错误详情', t.error, [], `链接：${t.source}\n\n${t.error}`);
    return;
  }
  if (act === 'log') {
    if (t) showLog(t.id, `任务日志：${t.title || t.source}`);
    return;
  }
  if (act === 'open-left') {
    if (t && t.leftovers && t.leftovers.length) call('/api/open', { path: t.leftovers[0] });
    return;
  }
  if (act === 'cancel') {
    showModal('取消任务', '确定取消这个任务吗？已下载的分片会保留，之后可以在下载历史里重新下载。', [
      { label: '不取消' },
      { label: '取消任务', danger: true, onClick: () => call('/api/task', { id, action: 'cancel' }) },
    ]);
    return;
  }
  call('/api/task', { id, action: act });
}
$('#queue-list').addEventListener('click', onListClick);
$('#history-list').addEventListener('click', onListClick);

function renderTasks() {
  const active = [], history = [];
  for (const t of state.tasks) (HISTORY.has(t.status) ? history : active).push(t);
  history.sort((a, b) => new Date(b.updated_at) - new Date(a.updated_at));
  renderList($('#queue-list'), active, false);
  renderList($('#history-list'), history, true);

  const downloading = active.filter(t => t.status === '下载中');
  const waiting = active.filter(t => t.status === '等待中').length;
  const paused = active.filter(t => t.status === '暂停中').length;
  const rate = downloading.reduce((s, t) => s + (t.stage ? 0 : (t.rate || 0)), 0);
  const parts = [];
  if (downloading.length) parts.push(`${downloading.length} 个下载中`);
  if (waiting) parts.push(`${waiting} 个等待`);
  if (paused) parts.push(`${paused} 个暂停`);
  let summary = parts.join(' · ');
  if (downloading.length) summary += ` · 总速度 <b>${esc(formatBytes(rate))}/s</b>`;
  setHTML($('#queue-summary'), summary);
  $('#queue-count').textContent = active.length ? String(active.length) : '';

  const done = history.filter(t => t.status === '已完成').length;
  const failed = history.filter(t => t.status === '失败').length;
  $('#history-summary').textContent = history.length ? `共 ${history.length} 条 · 已完成 ${done} · 失败 ${failed}` : '';
  $('#btn-clear-history').hidden = !history.length;
}

// setHTML 只在内容真的变化时才替换，避免无谓的重绘。
function setHTML(el, html) {
  if (el._html !== html) { el.innerHTML = html; el._html = html; }
}

$('#btn-clear-history').addEventListener('click', () => {
  showModal('清空下载历史', '确定删除所有已完成、失败和已取消的记录吗？这不会删除已下载的视频文件。', [
    { label: '取消' },
    { label: '清空', danger: true, onClick: () => call('/api/history/clear') },
  ]);
});

// ---------------------------------------------------------------------------
// 日志
// ---------------------------------------------------------------------------

// showLog 打开日志窗口：taskID 为空时显示最近的全部日志。警告标黄，错误标红。
async function showLog(taskID, title) {
  let data;
  try {
    data = await api('/api/logs' + (taskID ? '?task=' + encodeURIComponent(taskID) : ''));
  } catch (e) {
    toast(e.message, true);
    return;
  }
  const lines = data.lines || [];
  const text = lines.join('\n');
  showModal(title, '', [
    { label: '打开日志文件夹', onClick: () => call('/api/logs/open') },
    { label: '关闭', primary: true },
  ], text || '');
  const box = $('#modal-text');
  box.classList.add('log');
  $('#modal-dlg').classList.add('wide');
  if (!lines.length) {
    box.textContent = taskID ? '这个任务还没有日志记录。' : '还没有日志记录。';
    return;
  }
  box.innerHTML = lines.map(l => {
    const cls = /^\S+ \S+\s+警告/.test(l) ? 'lv-warn' : /^\S+ \S+\s+错误/.test(l) ? 'lv-error' : '';
    return cls ? `<span class="${cls}">${esc(l)}</span>` : esc(l);
  }).join('\n');
  box.scrollTop = box.scrollHeight;
}
$('#btn-view-log').addEventListener('click', () => showLog('', '最近日志'));
$('#btn-open-log').addEventListener('click', () => call('/api/logs/open'));

// ---------------------------------------------------------------------------
// 外部工具：状态、下载、更新
// ---------------------------------------------------------------------------

function toolRow(name, kind, tv, checking) {
  let dot = 'dot', head;
  if (checking && !tv.found) {
    dot += ' wait';
    head = `<b>${name}</b><span class="ver">正在检查…</span>`;
  } else if (!tv.found) {
    dot += ' bad';
    head = `<b>${name}</b><span class="ver">未找到</span>`;
  } else {
    head = `<b>${name}</b>${tv.version ? `<span class="ver">${esc(tv.version)}</span>` : ''}<span class="pill">${esc(tv.source)}</span>`;
  }
  const path = tv.found ? `<div class="path" title="${esc(tv.path)}">${esc(tv.path)}</div>` : '';
  let ctl = '';
  if (kind === 'yt-dlp' && tv.found) ctl += '<button class="btn" data-tool-act="update">更新</button>';
  ctl += `<button class="btn text" data-tool-act="choose" data-tool="${kind}">更改位置…</button>`;
  if (tv.override) ctl += `<button class="btn text" data-tool-act="auto" data-tool="${kind}">恢复自动查找</button>`;
  return `<div class="row"><div class="txt"><div class="tool"><span class="${dot}"></span>${head}</div>${path}</div><div class="ctl">${ctl}</div></div>`;
}

// installNotice 生成工具下载的提示条：缺少工具时提示下载，下载中显示进度，结束后显示结果。
function installNotice(where) {
  const t = state.tools, ins = state.install;
  const missing = [];
  if (!t.ytdlp.found) missing.push('yt-dlp');
  if (!t.ffmpeg.found) missing.push('FFmpeg');

  if (ins.running) {
    const pct = ins.total > 0 ? Math.round(ins.downloaded / ins.total * 100) : 0;
    const size = ins.total > 0 ? `${formatBytes(ins.downloaded)} / ${formatBytes(ins.total)}` : (ins.downloaded ? formatBytes(ins.downloaded) : '');
    const stalled = ins.stalled ? `<div class="hint">网络暂时没有进展，可能连接超时或被拦截。可以复制下载地址，用浏览器下载后在设置里“更改位置…”。</div>
      <div class="hint mono" style="user-select:text">${esc(ins.direct_url)}</div>` : '';
    return `<div class="notice${ins.stalled ? ' warn' : ''}"><div class="txt"><div class="title">${esc(ins.tool || '工具')}：${esc(ins.stage)} ${esc(size)}</div>
      <div class="bar" style="width:100%;margin-top:8px"><i style="width:${pct}%"></i></div>${stalled}</div>
      <div class="ctl">${ins.stalled && ins.direct_url ? `<button class="btn text" data-copy="${esc(ins.direct_url)}">复制地址</button>` : ''}<button class="btn" data-tool-act="install-cancel">取消</button></div></div>`;
  }
  if (ins.error) {
    return `<div class="notice bad"><div class="txt"><div class="title">${esc(ins.tool || '工具')} 自动下载失败</div><div class="hint">${esc(ins.error)}</div>
      <div class="hint">可以用浏览器从下面的地址下载，完成后在设置里点“更改位置…”选择所在文件夹。</div>
      ${ins.direct_url ? `<div class="hint mono" style="user-select:text">${esc(ins.direct_url)}</div>` : ''}</div>
      <div class="ctl">${ins.direct_url ? `<button class="btn text" data-copy="${esc(ins.direct_url)}">复制地址</button>` : ''}
      ${ins.page_url ? `<button class="btn text" data-url="${esc(ins.page_url)}">打开发布页</button>` : ''}
      <button class="btn" data-tool-act="install">重试</button><button class="btn text" data-tool-act="install-dismiss">关闭</button></div></div>`;
  }
  if (ins.finished && where === 'settings') {
    return `<div class="notice"><div class="txt"><div class="title">工具已准备好</div></div><div class="ctl"><button class="btn text" data-tool-act="install-dismiss">关闭</button></div></div>`;
  }
  if (missing.length && !t.checking) {
    return `<div class="notice warn"><div class="txt"><div class="title">未找到 ${missing.join('、')}</div>
      <div class="hint">解析网页链接和合并音视频需要它们。可以自动下载到项目的 bin 文件夹，也可以在设置里指定已有的位置。</div></div>
      <div class="ctl"><button class="btn primary" data-tool-act="install">自动下载</button>${where === 'queue' ? '<button class="btn text" data-goto="settings">去设置</button>' : ''}</div></div>`;
  }
  return '';
}

function updateNotice() {
  const u = state.update;
  if (u.running) return '<div class="notice"><div class="txt"><div class="title">正在检查并下载最新版 yt-dlp…</div><div class="hint">可能需要几十秒。</div></div></div>';
  if (!u.finished) return '';
  return `<div class="notice${u.error ? ' bad' : ''}"><div class="txt"><div class="title">${u.error ? '更新 yt-dlp 失败' : 'yt-dlp 更新完成'}</div>
    ${u.error ? `<div class="hint">${esc(u.error)}</div>` : ''}<pre>${esc(u.output)}</pre></div>
    <div class="ctl"><button class="btn text" data-copy="${esc((u.error ? u.error + '\n\n' : '') + u.output)}">复制</button><button class="btn text" data-tool-act="update-dismiss">关闭</button></div></div>`;
}

function renderTools() {
  const t = state.tools;
  setHTML($('#tools-panel'), toolRow('yt-dlp', 'yt-dlp', t.ytdlp, t.checking) + toolRow('FFmpeg', 'ffmpeg', t.ffmpeg, t.checking));
  setHTML($('#tools-extra'), installNotice('settings') + updateNotice());
  setHTML($('#tool-banner'), installNotice('queue'));
  $('#btn-recheck').disabled = t.checking;
}

document.addEventListener('click', e => {
  const copy = e.target.closest('[data-copy]');
  if (copy) { copyText(copy.dataset.copy); return; }
  const link = e.target.closest('[data-url]');
  if (link) { e.preventDefault(); call('/api/open-url', { url: link.dataset.url }); return; }
  const go = e.target.closest('[data-goto]');
  if (go) { showTab(go.dataset.goto); return; }
  const b = e.target.closest('[data-tool-act]');
  if (!b) return;
  const act = b.dataset.toolAct;
  const routes = {
    'update': ['/api/tools/update'],
    'update-dismiss': ['/api/tools/update/dismiss'],
    'install': ['/api/tools/install'],
    'install-cancel': ['/api/tools/install/cancel'],
    'install-dismiss': ['/api/tools/install/dismiss'],
    'choose': ['/api/tools/choose', { tool: b.dataset.tool }],
    'auto': ['/api/tools/auto', { tool: b.dataset.tool }],
  };
  if (routes[act]) call(...routes[act]);
});
$('#btn-recheck').addEventListener('click', () => call('/api/tools/check'));

// ---------------------------------------------------------------------------
// 设置
// ---------------------------------------------------------------------------

// saveSetting 提交一项设置；格式不对时把错误显示在对应输入框下方，并给输入框标红。
async function saveSetting(key, value, input) {
  const errEl = $(`[data-err="${key}"]`);
  try {
    await api('/api/settings', { [key]: value });
    if (errEl) errEl.textContent = '';
    if (input) input.classList.remove('bad');
    refresh();
  } catch (e) {
    if (errEl) errEl.textContent = e.message; else toast(e.message, true);
    if (input) input.classList.add('bad');
  }
}

function bindText(id, key) {
  const el = $(id);
  const save = debounce(() => saveSetting(key, el.value.trim(), el), 800);
  el.addEventListener('input', save);
}
bindText('#set-proxy', 'proxy_url');
bindText('#set-ua', 'user_agent');
bindText('#set-referer', 'referer');
$('#set-concurrent').addEventListener('change', e => saveSetting('max_concurrent', +e.target.value));
$('#set-workers').addEventListener('change', e => saveSetting('segment_workers', +e.target.value));
$('#set-retries').addEventListener('change', e => saveSetting('retries', +e.target.value));
$('#set-browser').addEventListener('change', e => saveSetting('browser_cookies', e.target.value));
$('#set-format').addEventListener('change', e => { $('#set-format-hint').textContent = FORMAT_HINT[e.target.value] || ''; saveSetting('output_format', e.target.value); });
$('#btn-pick-cookies').addEventListener('click', () => call('/api/pick/cookies'));
$('#btn-clear-cookies').addEventListener('click', () => saveSetting('cookies_file', ''));
$('#btn-pick-output').addEventListener('click', async () => {
  const r = await call('/api/pick/folder', { title: '选择视频保存目录' });
  if (r && r.path) saveSetting('output_dir', r.path);
});
$('#btn-open-output').addEventListener('click', () => call('/api/open', { path: state ? state.settings.output_dir : '' }));

function setSelect(el, value) {
  const v = String(value);
  if (![...el.options].some(o => o.value === v)) {
    const o = document.createElement('option');
    o.value = o.textContent = v;
    el.appendChild(o);
  }
  el.value = v;
}

let logDirShown = false;
function renderSettings() {
  const s = state.settings;
  if (!logDirShown) {
    logDirShown = true;
    api('/api/logs?task=__none__').then(d => { $('#log-dir').textContent = d.dir || ''; }).catch(() => {});
  }
  // 输入框只在第一次拿到状态时填值：之后用户正在输入的内容不能被轮询覆盖。
  if (!settingsFilled) {
    $('#set-proxy').value = s.proxy_url;
    $('#set-ua').value = s.user_agent;
    $('#set-referer').value = s.referer;
    settingsFilled = true;
  }
  // 下拉框和只读显示每次都同步（它们没有“正在输入”的问题）。
  if (document.activeElement !== $('#set-concurrent')) setSelect($('#set-concurrent'), s.max_concurrent);
  if (document.activeElement !== $('#set-workers')) setSelect($('#set-workers'), s.segment_workers);
  if (document.activeElement !== $('#set-retries')) setSelect($('#set-retries'), s.retries);
  if (document.activeElement !== $('#set-browser')) $('#set-browser').value = s.browser_cookies;
  if (document.activeElement !== $('#set-format')) $('#set-format').value = s.output_format || 'mp4';
  $('#set-format-hint').textContent = FORMAT_HINT[$('#set-format').value] || '';
  $('#set-output').value = s.output_dir;
  const cp = $('#set-cookies-path');
  cp.textContent = s.cookies_file || '未选择';
  cp.title = s.cookies_file || '';
  $('#btn-clear-cookies').hidden = !s.cookies_file;
}

// ---------------------------------------------------------------------------
// 新建任务窗口
// ---------------------------------------------------------------------------

let selections = {};  // 用户为每条链接选的清晰度：原始链接 → 格式 ID
let parseShownKey = '';

function openNewTask() {
  if (state) {
    $('#new-output').value = state.settings.output_dir;
    setSelect($('#new-height'), state.settings.max_height);
    $('#new-format').value = state.settings.output_format || 'mp4';
  }
  $('#new-format-hint').textContent = FORMAT_HINT[$('#new-format').value] || '';
  $('#new-mask').classList.add('on');
  setTimeout(() => $('#new-links').focus(), 30);
}
function closeNewTask() { $('#new-mask').classList.remove('on'); }

$('#btn-new').addEventListener('click', openNewTask);
$('#btn-new-close').addEventListener('click', closeNewTask);
$('#new-format').addEventListener('change', e => { $('#new-format-hint').textContent = FORMAT_HINT[e.target.value] || ''; });
$('#btn-new-pick').addEventListener('click', async () => {
  const r = await call('/api/pick/folder', { title: '选择视频保存目录' });
  if (r && r.path) $('#new-output').value = r.path;
});
$('#btn-new-parse').addEventListener('click', async () => {
  const links = $('#new-links').value;
  if (!links.trim()) { toast('请先粘贴至少一个视频链接。', true); $('#new-links').focus(); return; }
  selections = {};
  parseShownKey = '';
  await call('/api/parse', { links, max_height: +$('#new-height').value });
});
$('#btn-new-add').addEventListener('click', async () => {
  const r = await call('/api/add', { selections, output_dir: $('#new-output').value.trim(), output_format: $('#new-format').value });
  if (!r) return;
  $('#new-links').value = '';
  selections = {};
  parseShownKey = '';
  closeNewTask();
  showTab('queue');
  toast(`已加入 ${r.added} 个任务`);
});
$('#new-results').addEventListener('change', e => {
  const sel = e.target.closest('select[data-source]');
  if (sel) selections[sel.dataset.source] = sel.value;
});
$('#new-results').addEventListener('click', e => {
  const b = e.target.closest('[data-parse-err]');
  if (!b || !state) return;
  const item = state.parse.items[+b.dataset.parseErr];
  if (item) showModal('解析错误详情', item.error, [], `链接：${item.source}\n\n${item.error}`);
});

function renderParse() {
  const p = state.parse;
  const items = p.items || [];
  // 只有解析结果的条数或状态变了才重建列表，避免正在操作的下拉框被重置。
  const key = `${p.running}|${p.total}|${items.length}`;
  if (key !== parseShownKey) {
    parseShownKey = key;
    let html = '';
    items.forEach((it, i) => {
      const title = esc(it.title || it.source);
      if (it.error) {
        html += `<div class="res"><div class="txt"><div class="t" title="${title}">${title}</div>
          <div class="errline"><span>${esc(it.error.replace(/\s+/g, ' '))}</span><button class="btn text" data-parse-err="${i}">详情</button></div></div></div>`;
        return;
      }
      const chosen = selections[it.source] || it.selected;
      const opts = (it.choices || []).map(c => `<option value="${esc(c.id)}"${c.id === chosen ? ' selected' : ''}>${esc(c.label)}</option>`).join('');
      html += `<div class="res"><div class="txt"><div class="t" title="${title}">${title}</div>${it.title ? `<div class="src">${esc(it.source)}</div>` : ''}</div>
        <select class="select" data-source="${esc(it.source)}">${opts}</select></div>`;
    });
    for (let i = items.length; p.running && i < p.total; i++) {
      html += `<div class="res pending"><div class="txt"><div class="t">${i === items.length ? '正在解析…' : '等待解析'}</div></div></div>`;
    }
    $('#new-results').innerHTML = html || '<div class="res-empty">解析完成后，在这里为每条链接选择清晰度。</div>';
  }
  const okCount = items.filter(it => !it.error).length;
  const failCount = items.length - okCount;
  $('#new-res-h').textContent = p.total ? `解析结果 · ${items.length} / ${p.total}` : '解析结果';
  $('#btn-new-parse').disabled = p.running;
  $('#btn-new-parse').textContent = items.length && !p.running ? '重新解析' : '解析链接';
  $('#btn-new-add').disabled = p.running || okCount === 0;
  const note = $('#new-status');
  if (p.running) { note.textContent = `正在解析 ${Math.min(items.length + 1, p.total)} / ${p.total}…`; note.className = 'note'; }
  else if (failCount && !okCount) { note.textContent = '全部解析失败，可以点“详情”查看原因'; note.className = 'note bad'; }
  else if (failCount) { note.textContent = `${failCount} 条解析失败，会跳过它们`; note.className = 'note'; }
  else { note.textContent = '请仅下载你有权保存的视频内容'; note.className = 'note'; }
}

// ---------------------------------------------------------------------------
// 键盘与轮询
// ---------------------------------------------------------------------------

document.addEventListener('keydown', e => {
  if (e.key === 'Escape') {
    if ($('#modal-mask').classList.contains('on')) closeModal();
    else if ($('#new-mask').classList.contains('on')) closeNewTask();
  }
  if (e.key === 'Enter' && e.ctrlKey && $('#new-mask').classList.contains('on')) {
    const add = $('#btn-new-add');
    if (!add.disabled) add.click(); else if (!$('#btn-new-parse').disabled) $('#btn-new-parse').click();
  }
});

let refreshing = false, offline = false;
async function refresh() {
  if (refreshing) return;
  refreshing = true;
  try {
    state = await api('/api/state');
    if (offline) { offline = false; toast('已重新连接'); }
    renderTasks();
    renderTools();
    renderSettings();
    renderParse();
  } catch (e) {
    if (!offline) { offline = true; toast('无法连接到程序后台：' + e.message, true); }
  } finally {
    refreshing = false;
  }
}
refresh();
setInterval(refresh, 500);
