// ==UserScript==
// @name         M3U8 嗅探器（移植自 MediaGo 扩展）
// @namespace    local.hlsgo.sniffer
// @version      1.0.0
// @description  抓取当前页面加载过的 m3u8 / 直链媒体地址，一键复制后粘进 HLSGo。
// @author       -
// @match        *://*/*
// @grant        none
// @run-at       document-idle
// @noframes
// ==/UserScript==

(function () {
  'use strict';

  /* ------------------------------------------------------------------ *
   * 过滤规则 —— 直接移植自 mediago/packages/common/src/sniff/filter-rules.ts
   *
   * 原版两套规则：
   *   - matches：拿请求 URL 的 pathname 去测，用于 m3u8 / 直链媒体；
   *   - hosts  ：拿整页 URL 去测，用于 B站/YouTube 这类没有媒体后缀的站。
   *
   * 这里只保留 pathname 那部分。hosts 规则在原版里是把页面 URL 丢给
   * yt-dlp / BBDown 去解析，而 HLSGo 也一样能接这些页面链接，不需要脚本
   * 帮忙判断 —— 用户直接粘网页地址即可。
   * ------------------------------------------------------------------ */

  var RULES = [
    // m3u8：原版第一条规则，没加锚点，带查询串的地址也能命中。
    { pattern: /\.m3u8/, label: 'HLS' },
    // 直链媒体：原版最后一条，负向前瞻避免 .mp4abc 这种误匹配。
    {
      pattern: /\.(mp4|flv|mov|avi|mkv|wmv|m4a|ogg|m4b|m4p|m4r)(?![a-zA-Z])/,
      label: '直链',
    },
  ];

  // 原版用 URL().pathname 去测，这样查询串里的 ".m3u8" 不会误判，
  // 但路径里的能命中。保持一致。
  function matchRequestUrl(rawUrl) {
    var pathname;
    try {
      pathname = new URL(rawUrl).pathname;
    } catch (e) {
      return null;
    }
    for (var i = 0; i < RULES.length; i++) {
      if (RULES[i].pattern.test(pathname)) return RULES[i];
    }
    return null;
  }

  /* ------------------------------------------------------------------ *
   * 采集
   *
   * 油猴拿不到 chrome.webRequest，改用 Resource Timing API：
   * 浏览器会把页面加载过的所有资源记在 performance 里，脚本可读。
   *
   * 三个已知局限（原扩展没有）：
   *   1. 拿不到请求头，所以无法把 Referer 一起给 HLSGo —— 遇到防盗链
   *      的站，需要在 HLSGo 里手工填 Referer；
   *   2. 拿不到响应状态码，404 的资源也会被列出来；
   *   3. 只覆盖当前页面会话，刷新后清空（原扩展也是刷新即清）。
   * ------------------------------------------------------------------ */

  var found = new Map(); // url -> { url, label }
  var dismissed = false;

  function scan() {
    var entries = performance.getEntriesByType('resource');
    var changed = false;
    for (var i = 0; i < entries.length; i++) {
      var url = entries[i].name;
      if (found.has(url)) continue;
      var rule = matchRequestUrl(url);
      if (!rule) continue;
      found.set(url, { url: url, label: rule.label });
      changed = true;
    }
    if (changed) render();
  }

  /* ------------------------------------------------------------------ *
   * 界面
   *
   * 右下角一个可折叠的小面板。用 Shadow DOM 隔离样式，避免被目标站
   * 的 CSS 影响，也避免污染目标站的样式。
   * ------------------------------------------------------------------ */

  var host, root, listEl, countEl, panel;

  function buildUI() {
    host = document.createElement('div');
    host.style.cssText = 'position:fixed;right:16px;bottom:16px;z-index:2147483647;';
    root = host.attachShadow({ mode: 'open' });
    root.innerHTML = [
      '<style>',
      '  .wrap{font:13px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;color:#e6e6e6;}',
      '  .tab{background:#1f6feb;color:#fff;border:0;border-radius:8px;padding:8px 14px;cursor:pointer;box-shadow:0 2px 8px rgba(0,0,0,.3);font-size:13px;}',
      '  .tab:hover{background:#2f81f7;}',
      '  .box{display:none;width:460px;max-height:60vh;background:#161b22;border:1px solid #30363d;border-radius:10px;box-shadow:0 8px 24px rgba(0,0,0,.5);overflow:hidden;flex-direction:column;}',
      '  .box.open{display:flex;}',
      '  .hd{display:flex;align-items:center;gap:8px;padding:10px 12px;border-bottom:1px solid #30363d;}',
      '  .hd b{flex:1;font-weight:600;}',
      '  .x{background:transparent;border:0;color:#8b949e;cursor:pointer;font-size:16px;padding:2px 6px;}',
      '  .x:hover{color:#e6e6e6;}',
      '  .list{overflow:auto;padding:6px;}',
      '  .row{display:flex;gap:8px;align-items:center;padding:6px 8px;border-radius:6px;}',
      '  .row:hover{background:#21262d;}',
      '  .tag{background:#238636;color:#fff;border-radius:4px;padding:1px 6px;font-size:11px;flex:none;}',
      '  .u{flex:1;color:#7d8590;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-family:ui-monospace,Consolas,monospace;font-size:12px;}',
      '  .cp{background:#21262d;color:#e6e6e6;border:1px solid #30363d;border-radius:4px;padding:3px 8px;cursor:pointer;font-size:11px;flex:none;}',
      '  .cp:hover{background:#30363d;}',
      '  .cp.ok{background:#238636;border-color:#238636;}',
      '  .empty{padding:20px;text-align:center;color:#7d8590;}',
      '  .ft{padding:8px 12px;border-top:1px solid #30363d;display:flex;gap:8px;}',
      '  .ft button{flex:1;background:#21262d;color:#e6e6e6;border:1px solid #30363d;border-radius:6px;padding:6px;cursor:pointer;font-size:12px;}',
      '  .ft button:hover{background:#30363d;}',
      '</style>',
      '<div class="wrap">',
      '  <button class="tab" id="tab">嗅探 0</button>',
      '  <div class="box" id="box">',
      '    <div class="hd"><b>媒体地址</b><button class="x" id="close">&times;</button></div>',
      '    <div class="list" id="list"></div>',
      '    <div class="ft">',
      '      <button id="rescan">重新扫描</button>',
      '      <button id="copyall">复制全部 m3u8</button>',
      '    </div>',
      '  </div>',
      '</div>',
    ].join('');

    document.documentElement.appendChild(host);

    tab = root.getElementById('tab');
    panel = root.getElementById('box');
    listEl = root.getElementById('list');
    countEl = tab;

    tab.addEventListener('click', function () {
      panel.classList.toggle('open');
      if (panel.classList.contains('open')) scan();
    });
    root.getElementById('close').addEventListener('click', function () {
      panel.classList.remove('open');
    });
    root.getElementById('rescan').addEventListener('click', function () {
      scan();
    });
    root.getElementById('copyall').addEventListener('click', function () {
      var urls = [];
      found.forEach(function (v) {
        if (v.label === 'HLS') urls.push(v.url);
      });
      copyText(urls.join('\n'));
      flash(this);
    });
  }

  var tab;

  function render() {
    if (!root) return;
    var items = [];
    found.forEach(function (v) {
      items.push(v);
    });
    // m3u8 排前面，其余保持发现顺序
    items.sort(function (a, b) {
      return (a.label === 'HLS' ? 0 : 1) - (b.label === 'HLS' ? 0 : 1);
    });
    tab.textContent = '嗅探 ' + found.size;
    if (!items.length) {
      listEl.innerHTML = '<div class="empty">还没有抓到媒体地址。<br>让视频开始播放，然后点「重新扫描」。</div>';
      return;
    }
    listEl.innerHTML = '';
    items.forEach(function (item) {
      var row = document.createElement('div');
      row.className = 'row';

      var tag = document.createElement('span');
      tag.className = 'tag';
      tag.textContent = item.label;

      var u = document.createElement('span');
      u.className = 'u';
      u.textContent = item.url;
      u.title = item.url;

      var btn = document.createElement('button');
      btn.className = 'cp';
      btn.textContent = '复制';
      btn.addEventListener('click', function () {
        copyText(item.url);
        flash(btn);
      });

      row.appendChild(tag);
      row.appendChild(u);
      row.appendChild(btn);
      listEl.appendChild(row);
    });
  }

  function flash(btn) {
    var old = btn.textContent;
    btn.textContent = '已复制';
    btn.classList.add('ok');
    setTimeout(function () {
      btn.textContent = old === '已复制' ? '复制' : old;
      btn.classList.remove('ok');
    }, 1200);
  }

  function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).catch(fallbackCopy.bind(null, text));
    } else {
      fallbackCopy(text);
    }
  }

  // 剪贴板 API 在非 HTTPS 或没有用户手势时会失败，退回到 textarea 方案。
  function fallbackCopy(text) {
    var ta = document.createElement('textarea');
    ta.value = text;
    ta.style.cssText = 'position:fixed;opacity:0;';
    document.body.appendChild(ta);
    ta.select();
    try {
      document.execCommand('copy');
    } catch (e) {
      /* 复制失败就让用户手动选，总比报错好 */
    }
    document.body.removeChild(ta);
  }

  /* ------------------------------------------------------------------ *
   * 生命周期
   * ------------------------------------------------------------------ */

  function boot() {
    buildUI();
    scan();

    // 视频往往是用户点播放后才加载的，定时扫描比 MutationObserver 可靠：
    // <video> 的 src 变更是属性，但 m3u8 是网络请求，DOM 上看不到。
    setInterval(scan, 2000);

    // 单页应用切换视频后地址会变，留一份旧结果反而是干扰，
    // 这里只在 URL 真的换了时提示用户重新扫描。
    var lastHref = location.href;
    setInterval(function () {
      if (location.href === lastHref) return;
      lastHref = location.href;
      found.clear();
      render();
      scan();
    }, 1000);
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', boot);
  } else {
    boot();
  }
})();

