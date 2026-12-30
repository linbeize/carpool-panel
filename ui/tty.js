// 网页终端：二进制帧是终端数据，文本帧是窗口大小。
(() => {
  const box = document.getElementById('term'), status = document.getElementById('status'), again = document.getElementById('again');
  const root = document.documentElement, themeBtn = document.querySelector('[data-theme-toggle]');
  const themes = {
    light: { background: '#ffffff', foreground: '#0f172a', cursor: '#0284c7', selectionBackground: '#bae6fd',
      black: '#0f172a', red: '#dc2626', green: '#0f9d58', yellow: '#b45309', blue: '#0284c7', magenta: '#7c3aed', cyan: '#0891b2', white: '#e2e8f0',
      brightBlack: '#64748b', brightRed: '#ef4444', brightGreen: '#10b981', brightYellow: '#d97706', brightBlue: '#0ea5e9', brightMagenta: '#8b5cf6', brightCyan: '#06b6d4', brightWhite: '#f8fafc' },
    dark: { background: '#0c1418', foreground: '#dce7eb', cursor: '#56b7d0', selectionBackground: '#2f5563' },
  };
  let curTheme = 'light';
  try { if (localStorage.getItem('carpool-theme') === 'dark') curTheme = 'dark'; } catch {}
  if (curTheme === 'dark') root.dataset.theme = 'dark';
  let fontSize = 14;
  try {
    const n = Number(localStorage.getItem('carpool-tty-font'));
    if (n >= 11 && n <= 24) fontSize = n;
  } catch {}
  const term = new Terminal({ cursorBlink: true, scrollback: 5000, fontSize, fontFamily: 'ui-monospace, "SF Mono", Menlo, Consolas, "Noto Sans Mono CJK SC", monospace',
    theme: themes[curTheme] });
  const syncTheme = () => {
    root.dataset.theme = curTheme;
    term.options.theme = themes[curTheme];
    if (themeBtn) {
      themeBtn.textContent = curTheme === 'dark' ? '☀' : '☾';
      themeBtn.title = curTheme === 'dark' ? '切换到亮色主题' : '切换到深色主题';
    }
  };
  syncTheme();
  if (themeBtn) themeBtn.addEventListener('click', () => {
    curTheme = curTheme === 'dark' ? 'light' : 'dark';
    try { localStorage.setItem('carpool-theme', curTheme); } catch {}
    syncTheme();
    term.focus();
  });
  const fit = new FitAddon.FitAddon(), enc = new TextEncoder(), ctrl = document.querySelector('[data-k=ctrl]');
  let ws = null, run = box.dataset.run ? '&run=' + box.dataset.run : '';
  term.loadAddon(fit);
  term.open(box);
  fit.fit();
  const open = () => ws && ws.readyState === WebSocket.OPEN;
  const send = (bytes) => { // 大段粘贴分块发送
    if (!open()) return;
    for (let i = 0; i < bytes.length; i += 16384) ws.send(bytes.slice(i, i + 16384));
  };
  const size = () => { if (open()) ws.send(JSON.stringify({ cols: term.cols, rows: term.rows })); };
  const setStatus = (text, state) => { status.textContent = text; status.dataset.state = state; };
  const connect = () => {
    again.hidden = true;
    setStatus('正在连接', 'wait');
    const me = ws = new WebSocket(`${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}${box.dataset.ws}?cols=${term.cols}&rows=${term.rows}${run}`);
    me.binaryType = 'arraybuffer';
    me.onmessage = (e) => {
      if (status.dataset.state !== 'ok') { setStatus('已连接', 'ok'); size(); }
      run = ''; // 重新连接时只开终端，不再运行一遍
      term.write(new Uint8Array(e.data));
    };
    me.onclose = (e) => {
      if (ws !== me) return;
      setStatus('已断开', 'off');
      term.write(`\r\n\x1b[0m\x1b[33m${(e.reason || '连接已断开，请确认登录没有过期').replace(/[\x00-\x1f\x7f]/g, ' ')}\x1b[0m\r\n`);
      again.hidden = false;
    };
  };
  const setCtrl = (on) => ctrl.setAttribute('aria-pressed', on);
  term.onData((d) => {
    if (ctrl.getAttribute('aria-pressed') === 'true' && d.length === 1) {
      const c = d.toUpperCase().charCodeAt(0);
      if (c >= 64 && c < 96) d = String.fromCharCode(c & 31);
      setCtrl(false);
    }
    send(enc.encode(d));
  });
  term.onBinary((d) => send(Uint8Array.from(d, (c) => c.charCodeAt(0))));
  term.onResize(size);
  let timer;
  new ResizeObserver(() => { clearTimeout(timer); timer = setTimeout(() => fit.fit(), 60); }).observe(box);
  const arrow = (c) => `\x1b${term.modes.applicationCursorKeysMode ? 'O' : '['}${c}`;
  const keys = { esc: () => '\x1b', tab: () => '\t', int: () => '\x03', up: () => arrow('A'), down: () => arrow('B'), right: () => arrow('C'), left: () => arrow('D') };
  document.getElementById('keys').addEventListener('pointerdown', (e) => {
    e.preventDefault(); // 不让按钮抢走焦点，手机键盘保持打开
  });
  document.getElementById('keys').addEventListener('click', (e) => {
    const k = e.target.dataset.k;
    if (k === 'ctrl') setCtrl(ctrl.getAttribute('aria-pressed') !== 'true');
    else if (keys[k]) send(enc.encode(keys[k]()));
    term.focus();
  });
  document.querySelectorAll('[data-font]').forEach((b) => b.addEventListener('click', () => {
    fontSize = Math.min(24, Math.max(11, fontSize + Number(b.dataset.font)));
    term.options.fontSize = fontSize;
    try { localStorage.setItem('carpool-tty-font', String(fontSize)); } catch {}
    fit.fit();
    term.focus();
  }));
  again.addEventListener('click', () => { connect(); term.focus(); });
  connect();
  term.focus();
})();
