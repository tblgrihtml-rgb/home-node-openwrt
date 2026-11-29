# Карта проекта

- `services/home-api/cmd/homenode-api` — запуск сервиса.
- `services/home-api/cmd/homenode-adblock-agent` — отдельный ограниченный root-помощник OpenWrt для состояния и переключения Adblock-Fast; запускается procd-скриптом `scripts/homenode-adblock-agent.init`.
- `services/home-api/internal/telegram` — Bot API, музыка, команды бота, ограниченная viewer-роль (`access.go`), ручное добавление magnet/`.torrent` и периодическая сверка новых серий; `access.go` создаёт приглашения и отзывает viewer-доступ как из Telegram, так и из защищённой страницы сайта.
- `services/home-api/internal/telegram/widget.go` — самодостаточная HTML-карточка главного меню Telegram; её запросы и действия обрабатываются в `bot.go`, транспорт и проверки лимитов находятся в `api.go`.
- `services/home-api/internal/store` — SQLite, включая владельца/ограниченных Telegram-пользователей, настройку включения watcher и выбранный торрент по последней серии каждого AniLiberty-релиза.
- `services/home-api/internal/server` — HTTP API, поток и скачивание медиа; Telegram-управление пользователями опубликовано в `telegram.go` и защищено авторизацией сайта и middleware мутаций. `manual_download.go` принимает защищённые magnet и `.torrent` добавления; также сохраняет настройки watcher и подтверждает хеш торрента до добавления. `anime_episode_download.go` добавляет пакетный торрент на паузе, выбирает точный файл эпизода через Transmission и только после этого запускает загрузку. `manga.go` индексирует EPUB и отдаёт страницы, `devices.go` объединяет DHCP и ARP для панели устройств, `torrent_cleanup.go` очищает AppleDouble sidecar-файлы и только опустевшие каталоги после удаления данных торрента.
- Папки медиатеки на SSD задаются в окружении: аниме (`HOMENODE_ANIME_DIR`), фильмы (`HOMENODE_MOVIES_DIR`), манга (`HOMENODE_MANGA_DIR`) и музыка (`HOMENODE_MUSIC_DIR`).
- `services/home-api/internal/store` — SQLite, включая историю видео и страниц манги.
- `services/home-api/internal/webui/static` — интерфейс и плееры: `index.html` содержит вкладки «Видео», «Манга» и «Музыка», `app.js` управляет библиотеками и читалкой, `styles.css` задаёт адаптивную раскладку и экран чтения.
- `services/home-api/deploy` — пример переменных и OpenWrt-службы; реальные файлы `/etc/homenode.env` не публикуются.
- `scripts` — необязательные сетевые скрипты; запускать только после проверки своей конфигурации.
- `scripts/homenode-vpn-policy` — выборочная и полная VPN-маршрутизация LAN-клиентов по MAC-адресу с kill-switch.
- `scripts/import-windows-music.py` — разовый перенос аудио с Windows по SFTP прямо на смонтированный SSD, с SHA-256-проверкой, пропуском точных дублей и раскладкой по тегам.
- `docs` — состояние, настройка, безопасность и журнал изменений.
