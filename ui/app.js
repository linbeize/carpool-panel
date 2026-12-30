// 每 15 秒刷新标了 data-live 的区域；正在操作的区域不动，表单内容不会丢。
(() => {
  const url = document.body.dataset.liveUrl;
  const refresh = async () => {
    if (document.hidden) return;
    try {
      const r = await fetch(url, { credentials: 'same-origin', headers: { 'X-Live': '1' } });
      if (!r.ok || new URL(r.url).pathname !== url) return;
      const doc = new DOMParser().parseFromString(await r.text(), 'text/html');
      for (const el of document.querySelectorAll('[data-live]')) {
        const next = doc.getElementById(el.id);
        if (next && !el.contains(document.activeElement) && el.innerHTML !== next.innerHTML) el.innerHTML = next.innerHTML;
      }
    } catch { /* 网络断开时保留旧数据，下次再试 */ }
  };
  if (url && document.querySelector('[data-live]')) {
    setInterval(refresh, 15000);
    document.addEventListener('visibilitychange', refresh);
  }
  document.addEventListener('click', async (e) => {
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
