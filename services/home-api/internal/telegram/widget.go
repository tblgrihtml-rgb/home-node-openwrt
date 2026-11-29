package telegram

// homeWidgetHTML is intentionally self-contained: Telegram Widgets run offline
// in a sandbox and do not load external scripts, styles, fonts, or images.
const homeWidgetHTML = `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><style>
:root{color-scheme:light dark}*{box-sizing:border-box}body{margin:0;padding:14px;font:15px system-ui,-apple-system,sans-serif;color:var(--tg-theme-text-color,#222);background:var(--tg-theme-bg-color,#fff)}
.card{padding:14px;border:1px solid var(--tg-theme-section-separator-color,#ddd);border-radius:16px;background:var(--tg-theme-secondary-bg-color,#f5f5f5)}
h2{margin:0 0 4px;font-size:18px}.sub{margin:0 0 14px;color:var(--tg-theme-hint-color,#777);font-size:13px}.grid{display:grid;grid-template-columns:1fr 1fr;gap:8px}
button{min-height:48px;padding:9px 8px;border:0;border-radius:12px;background:var(--tg-theme-button-color,#7453d6);color:var(--tg-theme-button-text-color,#fff);font:600 14px system-ui,-apple-system,sans-serif;cursor:pointer}button:active{filter:brightness(.92)}#status{min-height:18px;margin:10px 2px 0;color:var(--tg-theme-hint-color,#777);font-size:12px}
</style></head><body><section class="card"><h2>🏠 Home Node</h2><p class="sub">Домашний медиацентр · выберите раздел</p><div class="grid">
<button data-action="search">🔎 Поиск</button><button data-action="downloads">⬇️ Загрузки</button><button data-action="library">🎞 Медиатека</button><button data-action="music">🎵 Музыка</button><button data-action="disk">💾 Место на SSD</button>
</div><p id="status" aria-live="polite">Работает прямо в чате</p></section><script>
const W=window.TelegramWidget,s=document.getElementById('status');document.querySelectorAll('button[data-action]').forEach(b=>b.addEventListener('click',()=>{if(!W){s.textContent='Обновите Telegram, чтобы использовать быстрые кнопки.';return}s.textContent='Открываю раздел…';W.request(JSON.stringify({action:b.dataset.action})).then(r=>{s.textContent=r&&r.result?'Готово':'Запрос отправлен';}).catch(e=>{s.textContent='Не удалось выполнить: '+(e.code||'ошибка сети')})}));W&&W.ready&&W.ready();
</script></body></html>`
