// 主题：默认跟随系统，手动切换后记住。放在样式之前同步执行，打开页面时不会先闪一下另一种颜色。
(() => {
  const root = document.documentElement, sys = matchMedia('(prefers-color-scheme: dark)');
  let saved = null;
  try { saved = localStorage.getItem('carpool-theme'); } catch {}
  const apply = () => {
    const dark = saved ? saved === 'dark' : sys.matches;
    root.dataset.theme = dark ? 'dark' : 'light';
    for (const b of document.querySelectorAll('[data-theme-toggle]')) {
      b.textContent = dark ? '☀' : '☾';
      b.title = dark ? '切换到浅色' : '切换到深色';
      b.setAttribute('aria-label', b.title);
    }
    document.dispatchEvent(new Event('themechange'));
  };
  apply();
  sys.addEventListener('change', apply);
  addEventListener('storage', (e) => { // 其他标签页切换时一起变
    if (e.key === 'carpool-theme') { saved = e.newValue; apply(); }
  });
  document.addEventListener('DOMContentLoaded', apply);
  document.addEventListener('click', (e) => {
    if (!e.target.closest('[data-theme-toggle]')) return;
    saved = root.dataset.theme === 'dark' ? 'light' : 'dark';
    try { localStorage.setItem('carpool-theme', saved); } catch {}
    apply();
  });
})();
