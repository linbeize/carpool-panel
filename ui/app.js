// 主题切换、表格排序、局部刷新与表单交互。
(() => {
  const root = document.documentElement;
  const themeBtn = document.querySelector('[data-theme-toggle]');
  const effectiveTheme = () => root.dataset.theme || (matchMedia('(prefers-color-scheme:dark)').matches ? 'dark' : 'light');
  const syncThemeBtn = () => {
    if (!themeBtn) return;
    const dark = effectiveTheme() === 'dark';
    themeBtn.textContent = dark ? '☀' : '☾';
    themeBtn.title = dark ? '切换到浅色模式' : '切换到深色模式';
  };
  try {
    const saved = localStorage.getItem('carpool-theme');
    if (saved === 'light' || saved === 'dark') root.dataset.theme = saved;
  } catch {}
  syncThemeBtn();
  if (themeBtn) themeBtn.addEventListener('click', () => {
    const next = effectiveTheme() === 'dark' ? 'light' : 'dark';
    root.dataset.theme = next;
    try { localStorage.setItem('carpool-theme', next); } catch {}
    syncThemeBtn();
  });

  const url = document.body.dataset.liveUrl;
  const dot = document.getElementById('live-dot');
  let sortState = null;
  const applySort = () => {
    if (!sortState) return;
    const tbody = document.getElementById('live-users');
    if (!tbody) return;
    const { col, type, dir } = sortState;
    const rows = Array.from(tbody.rows);
    rows.sort((a, b) => {
      const av = a.cells[col]?.dataset.v ?? '';
      const bv = b.cells[col]?.dataset.v ?? '';
      const cmp = type === 'num' ? (Number(av) - Number(bv)) : av.localeCompare(bv);
      return dir === 'asc' ? cmp : -cmp;
    });
    tbody.append(...rows);
  };
  const applyFilters = () => {
    for (const inp of document.querySelectorAll('[data-filter]')) {
      const q = inp.value.trim().toLowerCase();
      for (const item of document.querySelectorAll(inp.dataset.filter)) {
        item.hidden = !!q && !item.textContent.toLowerCase().includes(q);
      }
    }
  };
  let busy = false;
  const refresh = async () => {
    if (document.hidden || busy) return;
    busy = true;
    if (dot) dot.classList.add('syncing');
    try {
      const r = await fetch(url, { credentials: 'same-origin', headers: { 'X-Live': '1' } });
      if (!r.ok || new URL(r.url).pathname !== url) return;
      const doc = new DOMParser().parseFromString(await r.text(), 'text/html');
      for (const el of document.querySelectorAll('[data-live]')) {
        const next = doc.getElementById(el.id);
        if (next && !el.contains(document.activeElement) && el.innerHTML !== next.innerHTML) el.innerHTML = next.innerHTML;
      }
      applySort();
      applyFilters();
      if (dot) {
        const d = new Date(), p = (n) => String(n).padStart(2, '0');
        dot.textContent = `实时 ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
      }
    } catch { /* 网络断开时保留旧数据，下次再试 */ }
    finally {
      busy = false;
      if (dot) dot.classList.remove('syncing');
    }
  };
  if (url && document.querySelector('[data-live]')) {
    setInterval(refresh, 15000);
    document.addEventListener('visibilitychange', refresh);
  }
  document.addEventListener('input', (e) => {
    if (e.target.matches('[data-filter]')) applyFilters();
  });
  document.addEventListener('click', async (e) => {
    const dis = e.target.closest('[data-dismiss]');
    if (dis) { dis.closest('.note')?.remove(); return; }
    const srt = e.target.closest('[data-sort]');
    if (srt) {
      const col = Number(srt.dataset.sort), type = srt.dataset.type || 'str';
      const cur = srt.dataset.dir;
      const dir = cur ? (cur === 'asc' ? 'desc' : 'asc') : (type === 'num' ? 'desc' : 'asc');
      document.querySelectorAll('[data-sort]').forEach((b) => {
        delete b.dataset.dir;
        b.closest('th')?.removeAttribute('aria-sort');
      });
      srt.dataset.dir = dir;
      srt.closest('th')?.setAttribute('aria-sort', dir === 'asc' ? 'ascending' : 'descending');
      sortState = { col, type, dir };
      applySort();
      return;
    }
    const ext = e.target.closest('[data-extend]');
    if (ext) {
      const inp = ext.closest('div').parentElement.querySelector('input[type="date"]');
      if (!inp) return;
      const now = new Date();
      now.setHours(0, 0, 0, 0);
      let base = now;
      if (/^\d{4}-\d{2}-\d{2}$/.test(inp.value)) {
        const [y, m, d] = inp.value.split('-').map(Number);
        const cur = new Date(y, m - 1, d);
        if (cur > now) base = cur;
      }
      const day = base.getDate();
      base.setMonth(base.getMonth() + Number(ext.dataset.extend));
      if (base.getDate() !== day) base.setDate(0); // 1 月 31 日加一个月是 2 月底，不是 3 月初
      const pad = (n) => String(n).padStart(2, '0');
      inp.value = `${base.getFullYear()}-${pad(base.getMonth() + 1)}-${pad(base.getDate())}`;
      return;
    }
    const b = e.target.closest('[data-copy]');
    if (!b) return;
    const text = document.getElementById(b.dataset.copy).textContent.trim();
    try { await navigator.clipboard.writeText(text); b.textContent = '已复制'; }
    catch { b.textContent = '请手动复制'; }
    setTimeout(() => { b.textContent = '复制'; }, 1800);
  });
  // 提交后禁用按钮，避免重复开通
  document.addEventListener('submit', (e) => {
    const b = e.submitter;
    if (b) setTimeout(() => {
      b.disabled = true;
      if (b.dataset.busy) { b.dataset.label = b.textContent; b.textContent = b.dataset.busy; }
    }, 0);
  });
  window.addEventListener('pageshow', () => document.querySelectorAll('button:disabled').forEach((b) => {
    b.disabled = false;
    if (b.dataset.label) b.textContent = b.dataset.label;
  }));
  // 登录页：显示密码、大写锁定提示、验证码填满后自动提交
  const reveal = document.querySelector('[data-reveal]');
  if (reveal) {
    const pw = document.getElementById(reveal.dataset.reveal), caps = document.getElementById('caps');
    const show = (on) => {
      pw.type = on ? 'text' : 'password';
      reveal.textContent = on ? '隐藏' : '显示';
      reveal.setAttribute('aria-pressed', on);
    };
    reveal.hidden = false;
    reveal.addEventListener('click', () => { show(pw.type === 'password'); pw.focus(); });
    pw.form.addEventListener('submit', () => show(false)); // 让浏览器按密码框保存
    for (const t of ['keydown', 'keyup']) pw.addEventListener(t, (e) => {
      if (e.getModifierState) caps.textContent = e.getModifierState('CapsLock') ? '大写锁定已打开' : '';
    });
    pw.addEventListener('blur', () => { caps.textContent = ''; });
  }
  const otp = document.querySelector('[data-otp]');
  if (otp) otp.addEventListener('input', () => {
    const btn = otp.form.querySelector('button');
    if (/^\d{6}$/.test(otp.value.replace(/\s/g, '')) && !btn.disabled) otp.form.requestSubmit(btn);
  });
})();
