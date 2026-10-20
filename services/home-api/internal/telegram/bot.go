package telegram

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"homenode/services/home-api/internal/aniliberty"
	"homenode/services/home-api/internal/store"
	"homenode/services/home-api/internal/transmission"
)

type Config struct {
	Token             string
	APIBaseURL        string
	AppURL            string
	InternalURL       string
	APIUser           string
	APIPassword       string
	BindAddress       string
	MusicDir          string
	MacFilesPrefix    string
	RouterFilesPrefix string
}

type Status struct {
	Configured    bool   `json:"configured"`
	Connected     bool   `json:"connected"`
	Paired        bool   `json:"paired"`
	BotUsername   string `json:"bot_username"`
	OwnerUsername string `json:"owner_username"`
}

type Pairing struct {
	Code      string `json:"code"`
	ExpiresAt string `json:"expires_at"`
}

type Bot struct {
	cfg    Config
	api    *apiClient
	local  *localClient
	store  *store.Store
	logger *slog.Logger

	mu              sync.RWMutex
	connected       bool
	botUsername     string
	pairingCode     string
	pairingExpires  time.Time
	pairingAttempts int
	awaitingSearch  bool
	titleCache      map[string]string
}

func New(cfg Config, database *store.Store, logger *slog.Logger) *Bot {
	return &Bot{
		cfg: cfg, api: newAPIClient(cfg.APIBaseURL, cfg.Token, cfg.BindAddress, cfg.MacFilesPrefix, cfg.RouterFilesPrefix),
		local: newLocalClient(cfg.InternalURL, cfg.APIUser, cfg.APIPassword),
		store: database, logger: logger, titleCache: make(map[string]string),
	}
}

func (b *Bot) Status(ctx context.Context) Status {
	owner, paired, _ := b.store.TelegramOwner(ctx)
	b.mu.RLock()
	defer b.mu.RUnlock()
	return Status{
		Configured: b.cfg.Token != "", Connected: b.connected, Paired: paired,
		BotUsername: b.botUsername, OwnerUsername: owner.Username,
	}
}

func (b *Bot) CreatePairingCode(ctx context.Context) (Pairing, error) {
	if b.cfg.Token == "" {
		return Pairing{}, errors.New("Telegram-бот не настроен")
	}
	if _, paired, err := b.store.TelegramOwner(ctx); err != nil {
		return Pairing{}, err
	} else if paired {
		return Pairing{}, errors.New("Telegram уже привязан; сначала отключите текущего владельца")
	}
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Pairing{}, err
	}
	code := fmt.Sprintf("%06d", binary.BigEndian.Uint32(raw[:])%1000000)
	expires := time.Now().Add(10 * time.Minute)
	b.mu.Lock()
	b.pairingCode, b.pairingExpires, b.pairingAttempts = code, expires, 0
	b.mu.Unlock()
	return Pairing{Code: code, ExpiresAt: expires.UTC().Format(time.RFC3339)}, nil
}

func (b *Bot) Unpair(ctx context.Context) error {
	if err := b.store.ClearTelegramOwner(ctx); err != nil {
		return err
	}
	b.mu.Lock()
	b.awaitingSearch, b.pairingCode = false, ""
	b.mu.Unlock()
	return nil
}

func (b *Bot) SendTestMessage(ctx context.Context) error {
	owner, paired, err := b.store.TelegramOwner(ctx)
	if err != nil {
		return err
	}
	if !paired {
		return errors.New("Telegram-владелец ещё не привязан")
	}
	return b.api.sendRichMessage(ctx, owner.ChatID,
		"<h1>✅ Home Node на связи</h1><p>Бот подключён и готов к работе.</p><hr/><p>Можно искать медиа, открывать медиатеку и управлять загрузками.</p>",
		"✅ <b>Home Node на связи</b>\nБот подключён и готов к работе. Можно искать медиа, открывать медиатеку и управлять загрузками.", InlineKeyboardMarkup{})
}

func (b *Bot) SendReport(ctx context.Context, message string) error {
	owner, paired, err := b.store.TelegramOwner(ctx)
	if err != nil {
		return err
	}
	if !paired {
		return errors.New("Telegram-владелец ещё не привязан")
	}
	message = strings.TrimSpace(message)
	if message == "" || len([]rune(message)) > 3000 {
		return errors.New("текст отчёта должен содержать от 1 до 3000 символов")
	}
	return b.api.sendMessage(ctx, owner.ChatID, "📋 <b>Home Node — отчёт</b>\n\n"+html.EscapeString(message), InlineKeyboardMarkup{})
}

func (b *Bot) Run(ctx context.Context) {
	if b.cfg.Token == "" {
		b.logger.Info("Telegram bot disabled: token is not configured")
		return
	}
	var me User
	startupBackoff := time.Second
	for ctx.Err() == nil {
		if err := b.api.call(ctx, "getMe", map[string]any{}, &me); err != nil {
			b.mu.Lock()
			b.connected = false
			b.mu.Unlock()
			b.logger.Warn("Telegram bot authentication failed", "error", err)
			if !wait(ctx, startupBackoff) {
				return
			}
			if startupBackoff < 30*time.Second {
				startupBackoff *= 2
			}
			continue
		}
		break
	}
	if ctx.Err() != nil {
		return
	}
	b.mu.Lock()
	b.connected, b.botUsername = true, me.Username
	b.mu.Unlock()
	_ = b.api.call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": false}, nil)
	_ = b.api.call(ctx, "setMyCommands", map[string]any{"commands": []map[string]string{
		{"command": "start", "description": "Главное меню"},
		{"command": "search", "description": "Найти аниме или фильм"},
		{"command": "downloads", "description": "Управление загрузками"},
		{"command": "library", "description": "Медиатека"},
		{"command": "music", "description": "Музыка из Telegram"},
		{"command": "app", "description": "Открыть Home Node"},
		{"command": "help", "description": "Справка"},
	}}, nil)
	b.logger.Info("Telegram bot started", "username", me.Username)
	go b.watchDownloads(ctx)
	go b.watchAnimeEpisodes(ctx)

	offset, _ := b.store.TelegramOffset(ctx)
	backoff := time.Second
	for ctx.Err() == nil {
		var updates []Update
		err := b.api.call(ctx, "getUpdates", map[string]any{
			"offset": offset, "timeout": 25,
			"allowed_updates": []string{"message", "callback_query"},
		}, &updates)
		if err != nil {
			b.mu.Lock()
			b.connected = false
			b.mu.Unlock()
			b.logger.Warn("Telegram polling failed", "error", err)
			if !wait(ctx, backoff) {
				return
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		b.mu.Lock()
		b.connected = true
		b.mu.Unlock()
		backoff = time.Second
		for _, update := range updates {
			b.handleUpdate(ctx, update)
			if update.ID >= offset {
				offset = update.ID + 1
			}
		}
		if len(updates) > 0 {
			_ = b.store.SetTelegramOffset(ctx, offset)
		}
	}
}

func (b *Bot) watchAnimeEpisodes(ctx context.Context) {
	check := func() {
		enabled, err := b.store.TelegramAnimeWatcherEnabled(ctx)
		if err != nil {
			b.logger.Warn("load anime episode watcher setting", "error", err)
			return
		}
		if !enabled {
			b.logger.Debug("anime episode watcher is disabled")
			return
		}
		items, err := b.local.library(ctx)
		if err != nil {
			b.logger.Warn("load library for anime episode updates", "error", err)
			return
		}
		owner, paired, err := b.store.TelegramOwner(ctx)
		if err != nil {
			b.logger.Warn("load Telegram owner for anime episode updates", "error", err)
			return
		}
		for _, item := range items {
			if item.Category != "anime" || item.ReleaseID <= 0 {
				continue
			}
			details, err := b.local.animeRelease(ctx, item.ReleaseID)
			if err != nil {
				b.logger.Warn("check anime episode updates", "release_id", item.ReleaseID, "error", err)
				continue
			}
			if strings.TrimSpace(details.Name.Main) != "" && !strings.EqualFold(strings.TrimSpace(details.Name.Main), strings.TrimSpace(item.Title)) {
				b.logger.Warn("skip mismatched anime release", "release_id", item.ReleaseID)
				continue
			}
			latest, ok := latestEpisode(details.Episodes)
			if !ok {
				continue
			}
			previous, known, err := b.store.TelegramAnimeEpisode(ctx, item.ReleaseID)
			if err != nil {
				b.logger.Warn("load anime episode state", "release_id", item.ReleaseID, "error", err)
				continue
			}
			if !known {
				if err := b.store.SetTelegramAnimeEpisode(ctx, store.TelegramAnimeEpisodeState{ReleaseID: item.ReleaseID, EpisodeID: latest.ID, Ordinal: latest.Ordinal, Name: latest.Name}); err != nil {
					b.logger.Warn("save anime episode baseline", "release_id", item.ReleaseID, "error", err)
				}
				continue
			}
			filesUnderstandable := false
			for _, file := range item.Files {
				if mediaEpisodeNumber.MatchString(file.Name) {
					filesUnderstandable = true
					break
				}
			}
			if !filesUnderstandable {
				continue
			}
			torrents, err := b.local.animeTorrents(ctx, item.ReleaseID)
			if err != nil {
				b.logger.Warn("load torrents for new anime episode", "release_id", item.ReleaseID, "error", err)
				continue
			}
			for _, episode := range details.Episodes {
				if episode.Ordinal < previous.Ordinal {
					continue
				}
				present, _ := episodeFilePresent(item.Files, episode.Ordinal)
				if present {
					continue
				}
				choices := selectAnimeTorrentChoices(torrents, episode.Ordinal, 3)
				encoded, err := json.Marshal(choices)
				if err != nil {
					continue
				}
				if len(choices) == 0 {
					existing, lookupErr := b.store.TelegramAnimeOffer(ctx, item.ReleaseID, episode.ID)
					if lookupErr == nil && existing.Status != "pending" {
						continue
					}
					if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
						b.logger.Warn("load waiting anime episode offer", "release_id", item.ReleaseID, "error", lookupErr)
						continue
					}
					if lookupErr == nil {
						continue
					}
				}
				offer, err := b.store.CreateTelegramAnimeOffer(ctx, store.TelegramAnimeOffer{
					ReleaseID: item.ReleaseID, EpisodeID: episode.ID, Ordinal: episode.Ordinal,
					Name: episode.Name, Title: item.Title, Options: string(encoded),
				})
				if err != nil {
					b.logger.Warn("save anime episode offer", "release_id", item.ReleaseID, "error", err)
					continue
				}
				if offer.Status != "pending" {
					continue
				}
				if !paired {
					continue
				}
				if err := b.sendAnimeEpisodeOffer(ctx, owner.ChatID, offer, choices); err != nil {
					b.logger.Warn("send anime episode offer", "release_id", item.ReleaseID, "episode_id", episode.ID, "error", err)
					continue
				}
				status := "offered"
				if len(choices) == 0 {
					status = "waiting"
				}
				if err := b.store.SetTelegramAnimeOfferStatus(ctx, offer.ID, status); err != nil {
					b.logger.Warn("mark anime episode offer as sent", "offer_id", offer.ID, "error", err)
				}
			}
			if latest.Ordinal > previous.Ordinal {
				if err := b.store.SetTelegramAnimeEpisode(ctx, store.TelegramAnimeEpisodeState{ReleaseID: item.ReleaseID, EpisodeID: latest.ID, Ordinal: latest.Ordinal, Name: latest.Name}); err != nil {
					b.logger.Warn("advance anime release cursor", "release_id", item.ReleaseID, "error", err)
				}
			}
		}
	}
	check()
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

type animeTorrentChoice struct {
	ID      int64  `json:"id"`
	Hash    string `json:"hash"`
	Label   string `json:"label"`
	Quality string `json:"quality"`
	Codec   string `json:"codec"`
	Size    int64  `json:"size"`
	Seeders int    `json:"seeders"`
}

func selectAnimeTorrentChoices(torrents []aniliberty.Torrent, episode float64, limit int) []animeTorrentChoice {
	choices := make([]animeTorrentChoice, 0, limit)
	seen := make(map[string]bool)
	for len(choices) < limit {
		torrent, ok := selectNextAnimeTorrent(torrents, episode, seen)
		if !ok {
			break
		}
		hash, _ := aniliberty.MagnetInfoHash(torrent.Magnet)
		seen[hash] = true
		quality := strings.TrimSpace(torrent.Quality.Description)
		if quality == "" {
			quality = strings.TrimSpace(torrent.Quality.Value)
		}
		codec := strings.TrimSpace(torrent.Codec.Label)
		if codec == "" {
			codec = strings.TrimSpace(torrent.Codec.Value)
		}
		choices = append(choices, animeTorrentChoice{ID: torrent.ID, Hash: hash, Label: torrent.Label, Quality: quality, Codec: codec, Size: torrent.Size, Seeders: torrent.Seeders})
	}
	return choices
}

func selectNextAnimeTorrent(torrents []aniliberty.Torrent, episode float64, excluded map[string]bool) (aniliberty.Torrent, bool) {
	filtered := make([]aniliberty.Torrent, 0, len(torrents))
	for _, torrent := range torrents {
		hash, valid := aniliberty.MagnetInfoHash(torrent.Magnet)
		if valid && !excluded[hash] && torrentIncludesEpisode(torrent.Label, episode) {
			filtered = append(filtered, torrent)
		}
	}
	return selectAnimeTorrent(filtered, episode)
}

func (b *Bot) sendAnimeEpisodeOffer(ctx context.Context, chatID int64, offer store.TelegramAnimeOffer, choices []animeTorrentChoice) error {
	label := fmt.Sprintf("Серия %s", strconv.FormatFloat(offer.Ordinal, 'f', -1, 64))
	if strings.TrimSpace(offer.Name) != "" {
		label += " · " + offer.Name
	}
	rows := make([][]InlineKeyboardButton, 0, len(choices)+1)
	for i, choice := range choices {
		text := strings.TrimSpace(choice.Quality + " " + choice.Codec)
		if text == "" {
			text = "Раздача"
		}
		if choice.Size > 0 {
			text += fmt.Sprintf(" · %.0f МБ", float64(choice.Size)/(1024*1024))
		}
		text += fmt.Sprintf(" · %d↑", choice.Seeders)
		rows = append(rows, []InlineKeyboardButton{{Text: short(text, 55), CallbackData: fmt.Sprintf("ep:%d:%d", offer.ID, i)}})
	}
	rows = append(rows, []InlineKeyboardButton{{Text: "Пропустить", CallbackData: fmt.Sprintf("ei:%d", offer.ID)}})
	message := fmt.Sprintf("🆕 <b>Вышла новая серия</b>\n%s\n%s", html.EscapeString(offer.Title), html.EscapeString(label))
	if len(choices) > 0 {
		message += "\n\nВыбери раздачу для загрузки или пропусти уведомление."
	} else {
		message += "\n\nПока доступен только торрент с несколькими сериями — чтобы не скачать дубли, я его не добавляю. Проверю снова завтра и пришлю варианты, когда появится отдельная серия."
	}
	_, err := b.api.sendPersistentMessage(ctx, chatID, message, InlineKeyboardMarkup{Rows: rows})
	return err
}

func latestEpisode(episodes []aniliberty.Episode) (aniliberty.Episode, bool) {
	if len(episodes) == 0 {
		return aniliberty.Episode{}, false
	}
	latest := episodes[0]
	for _, episode := range episodes[1:] {
		if episode.Ordinal > latest.Ordinal {
			latest = episode
		}
	}
	return latest, true
}

var torrentEpisodeRange = regexp.MustCompile(`\[(\d+(?:\.\d+)?)(?:\s*-\s*(\d+(?:\.\d+)?))?\]\s*$`)
var mediaEpisodeNumber = regexp.MustCompile(`\[(\d+(?:\.\d+)?)\]`)

func episodeFilePresent(files []libraryFile, ordinal float64) (bool, bool) {
	understood := false
	for _, file := range files {
		match := mediaEpisodeNumber.FindStringSubmatch(file.Name)
		if len(match) != 2 {
			continue
		}
		number, err := strconv.ParseFloat(match[1], 64)
		if err != nil {
			continue
		}
		understood = true
		if number == ordinal {
			return true, true
		}
	}
	return false, understood
}

func activeTorrentWithHash(downloads []transmission.Torrent, expectedHash string) bool {
	expectedHash, ok := aniliberty.NormalizeInfoHash(expectedHash)
	if !ok {
		return false
	}
	for _, download := range downloads {
		hash, valid := aniliberty.NormalizeInfoHash(download.Hash)
		if valid && hash == expectedHash && download.PercentDone < 1 {
			return true
		}
	}
	return false
}

func selectAnimeTorrentByHash(torrents []aniliberty.Torrent, episode float64, expectedHash string) (aniliberty.Torrent, bool) {
	expectedHash, ok := aniliberty.NormalizeInfoHash(expectedHash)
	if !ok {
		return aniliberty.Torrent{}, false
	}
	for _, torrent := range torrents {
		hash, valid := aniliberty.MagnetInfoHash(torrent.Magnet)
		if torrent.ID <= 0 || !valid || hash != expectedHash || !torrentIncludesEpisode(torrent.Label, episode) {
			continue
		}
		if torrent.Hash != "" {
			apiHash, valid := aniliberty.NormalizeInfoHash(torrent.Hash)
			if !valid || apiHash != expectedHash {
				continue
			}
		}
		return torrent, true
	}
	return aniliberty.Torrent{}, false
}

func selectAnimeTorrent(torrents []aniliberty.Torrent, episode float64) (aniliberty.Torrent, bool) {
	bestRank, bestSeeders := -1, -1
	var best aniliberty.Torrent
	for _, torrent := range torrents {
		magnetHash, validHash := aniliberty.MagnetInfoHash(torrent.Magnet)
		if torrent.ID <= 0 || !validHash || !torrentIncludesEpisode(torrent.Label, episode) {
			continue
		}
		if torrent.Hash != "" {
			apiHash, validAPIHash := aniliberty.NormalizeInfoHash(torrent.Hash)
			if !validAPIHash || apiHash != magnetHash {
				continue
			}
		}
		if !strings.HasPrefix(torrent.Magnet, "magnet:?") {
			continue
		}
		quality := strings.ToLower(torrent.Quality.Value + " " + torrent.Quality.Description + " " + torrent.Codec.Value + " " + torrent.Codec.Label)
		rank := 0
		switch {
		case strings.Contains(quality, "1080") && (strings.Contains(quality, "hevc") || strings.Contains(quality, "x265") || strings.Contains(quality, "h.265")):
			rank = 4
		case strings.Contains(quality, "1080") && strings.Contains(quality, "av1"):
			rank = 5
		case strings.Contains(quality, "1080"):
			rank = 3
		case strings.Contains(quality, "720") && (strings.Contains(quality, "hevc") || strings.Contains(quality, "x265") || strings.Contains(quality, "h.265")):
			rank = 2
		case strings.Contains(quality, "720"):
			rank = 1
		case strings.Contains(quality, "480"):
			rank = 0
		}
		if rank > bestRank ||
			(rank == bestRank && torrent.Size > 0 && (best.Size == 0 || torrent.Size < best.Size)) ||
			(rank == bestRank && (torrent.Size == 0 || best.Size == 0 || torrent.Size == best.Size) && torrent.Seeders > bestSeeders) {
			best, bestRank, bestSeeders = torrent, rank, torrent.Seeders
		}
	}
	return best, bestRank >= 0
}

func torrentIncludesEpisode(label string, episode float64) bool {
	match := torrentEpisodeRange.FindStringSubmatch(strings.TrimSpace(label))
	if len(match) < 2 {
		return false
	}
	first, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return false
	}
	last := first
	if len(match) > 2 && match[2] != "" {
		last, err = strconv.ParseFloat(match[2], 64)
		if err != nil {
			return false
		}
	}
	// Automatic updates must only enqueue a torrent for this exact episode.
	// A season pack such as [1-12] contains the episode but duplicates older ones.
	return first == episode && last == episode
}

func (b *Bot) watchDownloads(ctx context.Context) {
	// The first snapshot becomes the baseline, so already completed torrents do
	// not produce a burst of old notifications after an update or reboot.
	states, err := b.store.TelegramDownloadStates(ctx)
	if err != nil {
		b.logger.Warn("load Telegram download states", "error", err)
		states = make(map[int64]store.TelegramDownloadState)
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		items, err := b.local.downloads(ctx)
		if err != nil {
			continue
		}
		owner, paired, ownerErr := b.store.TelegramOwner(ctx)
		for _, item := range items {
			previous, known := states[item.ID]
			current := store.TelegramDownloadState{PercentDone: item.PercentDone, Error: item.Error, ErrorString: item.ErrorString}
			completed, failed, shouldStop := classifyDownload(previous, known, item)
			stopped := false
			if shouldStop {
				if err := b.local.control(ctx, item.ID, "stop"); err != nil {
					b.logger.Warn("stop completed torrent", "id", item.ID, "error", err)
				} else {
					stopped = true
				}
			}
			if ownerErr == nil && paired && completed {
				status := "Торрент остановлен и больше не раздаётся."
				if !stopped && item.Status != 0 {
					status = "Файлы готовы, но автоматически остановить торрент не удалось."
				}
				_ = b.api.sendMessage(ctx, owner.ChatID,
					"✅ <b>Загрузка завершена</b>\n"+html.EscapeString(item.Name)+"\n\n"+status,
					InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{{{Text: "🎞 Медиатека", CallbackData: "menu:library"}}}})
			}
			if ownerErr == nil && paired && failed {
				_ = b.api.sendMessage(ctx, owner.ChatID,
					"⚠️ <b>Ошибка загрузки</b>\n"+html.EscapeString(item.Name)+"\n"+html.EscapeString(item.ErrorString),
					downloadsKeyboard())
			}
			if !known || previous != current {
				states[item.ID] = current
				_ = b.store.SetTelegramDownloadState(ctx, item.ID, current)
			}
		}
	}
}

func classifyDownload(previous store.TelegramDownloadState, known bool, item transmission.Torrent) (completed, failed, shouldStop bool) {
	completed = known && previous.PercentDone < 1 && item.PercentDone >= 1
	// Tracker errors after 100% do not affect downloaded files and should not
	// produce alarming notifications. Completed active torrents are stopped so
	// they cannot keep uploading or contacting an obsolete tracker.
	// Transmission error codes 1 and 2 are tracker warnings/errors and often
	// change during normal retries. Only a transition into code 3 (local disk or
	// permission failure) warrants a push notification; persist the code so a
	// changing message cannot generate another alert every polling cycle.
	failed = known && item.PercentDone < 1 && item.Error == 3 && previous.Error != 3 && item.ErrorString != ""
	shouldStop = item.PercentDone >= 1 && item.Status != 0
	return completed, failed, shouldStop
}

func (b *Bot) handleUpdate(ctx context.Context, update Update) {
	if update.Message != nil && update.Message.From != nil {
		b.handleMessage(ctx, update.Message)
		return
	}
	if update.Callback != nil && update.Callback.Message != nil {
		b.handleCallback(ctx, update.Callback)
	}
}

func (b *Bot) handleMessage(ctx context.Context, message *Message) {
	if message.Chat.Type != "private" {
		return
	}
	text := strings.TrimSpace(message.Text)
	if strings.HasPrefix(text, "/pair ") {
		b.pair(ctx, message, strings.TrimSpace(strings.TrimPrefix(text, "/pair ")))
		return
	}
	if !b.authorized(ctx, message.From.ID, message.Chat.ID) {
		_ = b.api.sendMessage(ctx, message.Chat.ID,
			"🔒 <b>Home Node не привязан</b>\n\nОткройте локальный интерфейс Home Node → Telegram и получите одноразовый код.", InlineKeyboardMarkup{})
		return
	}
	if message.Audio != nil || message.Document != nil {
		if err := b.importMusic(ctx, message); err != nil {
			b.sendError(ctx, message.Chat.ID, err)
		}
		return
	}
	command, argument := splitCommand(text)
	switch command {
	case "/start", "/help", "":
		b.mu.RLock()
		awaiting := b.awaitingSearch
		b.mu.RUnlock()
		if command == "" && awaiting {
			b.mu.Lock()
			b.awaitingSearch = false
			b.mu.Unlock()
			b.search(ctx, message.Chat.ID, text)
			return
		}
		b.mainMenu(ctx, message.Chat.ID)
	case "/search":
		if argument == "" {
			b.mu.Lock()
			b.awaitingSearch = true
			b.mu.Unlock()
			_ = b.api.sendMessage(ctx, message.Chat.ID, "🔍 Напишите название аниме, фильма или сериала.", cancelKeyboard())
			return
		}
		b.search(ctx, message.Chat.ID, argument)
	case "/downloads":
		b.showDownloads(ctx, message.Chat.ID)
	case "/library":
		b.showLibrary(ctx, message.Chat.ID)
	case "/music":
		b.showMusic(ctx, message.Chat.ID, 0)
	case "/app":
		b.openApp(ctx, message.Chat.ID)
	default:
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Не понял команду. Используйте меню ниже.", b.mainKeyboard())
	}
}

func (b *Bot) pair(ctx context.Context, message *Message, code string) {
	if _, paired, _ := b.store.TelegramOwner(ctx); paired {
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Бот уже привязан к владельцу.", InlineKeyboardMarkup{})
		return
	}
	b.mu.Lock()
	valid := time.Now().Before(b.pairingExpires) && b.pairingAttempts < 5 &&
		len(code) == len(b.pairingCode) && subtle.ConstantTimeCompare([]byte(code), []byte(b.pairingCode)) == 1
	b.pairingAttempts++
	if valid {
		b.pairingCode = ""
	}
	b.mu.Unlock()
	if !valid {
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Код неверный или устарел. Создайте новый код в Home Node.", InlineKeyboardMarkup{})
		return
	}
	username := message.From.Username
	if username == "" {
		username = message.From.FirstName
	}
	err := b.store.SetTelegramOwner(ctx, store.TelegramOwner{
		UserID: message.From.ID, ChatID: message.Chat.ID, Username: username,
		PairedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		b.logger.Error("save Telegram owner", "error", err)
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Не удалось сохранить привязку.", InlineKeyboardMarkup{})
		return
	}
	_ = b.api.sendMessage(ctx, message.Chat.ID, "✅ <b>Home Node подключён</b>\n\nТеперь можно искать медиа и управлять загрузками.", b.mainKeyboard())
}

func (b *Bot) handleCallback(ctx context.Context, callback *CallbackQuery) {
	chatID := callback.Message.Chat.ID
	if !b.authorized(ctx, callback.From.ID, chatID) {
		b.api.answerCallback(ctx, callback.ID, "Нет доступа")
		return
	}
	b.api.answerCallback(ctx, callback.ID, "")
	parts := strings.Split(callback.Data, ":")
	switch parts[0] {
	case "menu":
		if len(parts) != 2 {
			return
		}
		switch parts[1] {
		case "search":
			b.mu.Lock()
			b.awaitingSearch = true
			b.mu.Unlock()
			_ = b.api.sendMessage(ctx, chatID, "🔍 Напишите название аниме, фильма или сериала.", cancelKeyboard())
		case "downloads":
			b.showDownloads(ctx, chatID)
		case "library":
			b.showLibrary(ctx, chatID)
		case "music":
			b.showMusic(ctx, chatID, 0)
		case "app":
			b.openApp(ctx, chatID)
		case "home":
			b.mainMenu(ctx, chatID)
		}
	case "a":
		if id, ok := callbackInt(parts, 1); ok {
			b.showAnimeTorrents(ctx, chatID, id)
		}
	case "t":
		if releaseID, ok := callbackInt(parts, 1); ok {
			if torrentID, ok := callbackInt(parts, 2); ok {
				b.downloadAnime(ctx, chatID, releaseID, torrentID)
			}
		}
	case "ep":
		if len(parts) == 3 {
			offerID, offerErr := strconv.ParseInt(parts[1], 10, 64)
			slot, slotErr := strconv.Atoi(parts[2])
			if offerErr == nil && slotErr == nil && offerID > 0 && slot >= 0 {
				messageID := int64(0)
				if callback.Message != nil {
					messageID = callback.Message.ID
				}
				b.downloadAnimeOffer(ctx, chatID, messageID, offerID, slot)
			}
		}
	case "ei":
		if offerID, err := strconv.ParseInt(strings.TrimPrefix(callback.Data, "ei:"), 10, 64); err == nil && offerID > 0 {
			if err := b.store.SetTelegramAnimeOfferStatus(ctx, offerID, "dismissed"); err != nil {
				b.logger.Warn("dismiss anime episode offer", "offer_id", offerID, "error", err)
				b.api.answerCallback(ctx, callback.ID, "Не удалось пропустить")
				return
			}
			if callback.Message != nil {
				_ = b.api.deleteMessage(ctx, chatID, callback.Message.ID)
			}
		}
	case "r":
		if id, ok := callbackInt(parts, 1); ok {
			b.downloadTracker(ctx, chatID, id)
		}
	case "d":
		if id, ok := callbackInt(parts, 1); ok {
			b.showDownload(ctx, chatID, id)
		}
	case "dl":
		if offset, ok := callbackIntAllowZero(parts, 1); ok {
			b.showDownloadsPage(ctx, chatID, int(offset))
		}
	case "c":
		if len(parts) == 3 {
			if id, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
				b.controlDownload(ctx, chatID, parts[1], id)
			}
		}
	case "music":
		if id, ok := callbackIntAllowZero(parts, 1); ok {
			b.showMusic(ctx, chatID, int(id))
		}
	case "lib":
		if len(parts) == 1 {
			b.showLibrary(ctx, chatID)
			return
		}
		if len(parts) == 3 {
			if offset, ok := callbackIntAllowZero(parts, 2); ok {
				b.showLibraryCategory(ctx, chatID, parts[1], int(offset))
			}
		}
	case "track":
		if id, ok := callbackInt(parts, 1); ok {
			b.showMusicTrack(ctx, chatID, id)
		}
	case "listen":
		if id, ok := callbackInt(parts, 1); ok {
			b.sendMusicTrack(ctx, chatID, id, false)
		}
	case "get":
		if id, ok := callbackInt(parts, 1); ok {
			b.sendMusicTrack(ctx, chatID, id, true)
		}
	}
}

func (b *Bot) downloadAnimeOffer(ctx context.Context, chatID, messageID, offerID int64, slot int) {
	offer, err := b.store.TelegramAnimeOfferByID(ctx, offerID)
	if err != nil || (offer.Status != "offered" && offer.Status != "pending") {
		return
	}
	var choices []animeTorrentChoice
	if err := json.Unmarshal([]byte(offer.Options), &choices); err != nil || slot >= len(choices) {
		return
	}
	choice := choices[slot]
	if err := b.store.SetTelegramAnimeOfferStatus(ctx, offer.ID, "downloading"); err != nil {
		return
	}
	if err := b.local.downloadAnime(ctx, offer.ReleaseID, choice.ID, offer.Title, choice.Hash); err != nil {
		_ = b.store.SetTelegramAnimeOfferStatus(ctx, offer.ID, "offered")
		b.logger.Warn("queue anime episode from Telegram offer", "offer_id", offer.ID, "torrent_id", choice.ID, "error", err)
		_ = b.api.sendMessage(ctx, chatID, "Не удалось добавить выбранную раздачу: "+html.EscapeString(err.Error()), InlineKeyboardMarkup{})
		return
	}
	if err := b.store.SetTelegramAnimeOfferStatus(ctx, offer.ID, "queued"); err != nil {
		b.logger.Warn("mark anime episode offer queued", "offer_id", offer.ID, "error", err)
	}
	if err := b.store.SetTelegramAnimeEpisode(ctx, store.TelegramAnimeEpisodeState{
		ReleaseID: offer.ReleaseID, EpisodeID: offer.EpisodeID, Ordinal: offer.Ordinal,
		Name: offer.Name, TorrentID: choice.ID, TorrentHash: choice.Hash,
	}); err != nil {
		b.logger.Warn("save selected anime torrent identity", "offer_id", offer.ID, "error", err)
	}
	if messageID > 0 {
		_ = b.api.deleteMessage(ctx, chatID, messageID)
	}
	_ = b.api.sendMessage(ctx, chatID, fmt.Sprintf("⬇️ Выбранная раздача серии %s добавлена в загрузки.", html.EscapeString(strconv.FormatFloat(offer.Ordinal, 'f', -1, 64))), InlineKeyboardMarkup{})
}

func (b *Bot) mainMenu(ctx context.Context, chatID int64) {
	b.mu.Lock()
	b.awaitingSearch = false
	b.mu.Unlock()
	_ = b.api.sendRichMessage(ctx, chatID,
		"<h1>🏠 Home Node</h1><p>Ваш домашний медиацентр</p><hr/><ul><li>Поиск аниме и фильмов</li><li>Медиатека и музыка</li><li>Управление загрузками</li></ul>",
		"🏠 <b>Home Node</b>\n\nПоиск аниме и фильмов, медиатека, музыка и управление загрузками.", b.mainKeyboard())
}

func (b *Bot) mainKeyboard() InlineKeyboardMarkup {
	return InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{
		{{Text: "🔍 Поиск", CallbackData: "menu:search"}},
		{{Text: "⬇️ Загрузки", CallbackData: "menu:downloads"}, {Text: "🎞 Медиатека", CallbackData: "menu:library"}},
		{{Text: "🎵 Музыка", CallbackData: "menu:music"}},
		{{Text: "📱 Открыть Home Node", CallbackData: "menu:app"}},
	}}
}

func (b *Bot) openApp(ctx context.Context, chatID int64) {
	_ = b.api.sendMessage(ctx, chatID,
		"📱 <b>Home Node</b>\n\nОткройте адрес внутри домашней сети:\n"+html.EscapeString(b.cfg.AppURL),
		InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{{{Text: "← Меню", CallbackData: "menu:home"}}}})
}

func (b *Bot) search(ctx context.Context, chatID int64, query string) {
	query = strings.TrimSpace(query)
	if utf8.RuneCountInString(query) < 2 || utf8.RuneCountInString(query) > 100 {
		_ = b.api.sendMessage(ctx, chatID, "Запрос должен содержать от 2 до 100 символов.", b.mainKeyboard())
		return
	}
	_ = b.api.sendMessage(ctx, chatID, "Ищу «"+html.EscapeString(query)+"»…", InlineKeyboardMarkup{})
	type animeResult struct {
		items []struct {
			id    int64
			title string
		}
		err error
	}
	animeCh := make(chan animeResult, 1)
	type trackerResult struct {
		items []struct {
			id, seeds int64
			title     string
		}
		err error
	}
	trackerCh := make(chan trackerResult, 1)
	go func() {
		items, err := b.local.searchAnime(ctx, query)
		result := animeResult{err: err}
		for _, item := range items {
			result.items = append(result.items, struct {
				id    int64
				title string
			}{item.ID, item.Name.Main})
		}
		animeCh <- result
	}()
	go func() {
		items, err := b.local.searchTracker(ctx, query)
		result := trackerResult{err: err}
		for _, item := range items {
			result.items = append(result.items, struct {
				id, seeds int64
				title     string
			}{item.TopicID, int64(item.Seeders), item.Title})
		}
		trackerCh <- result
	}()
	anime, tracker := <-animeCh, <-trackerCh
	rows := make([][]InlineKeyboardButton, 0, 11)
	lines := []string{"<h1>🔍 Результаты поиска</h1><p>Запрос: <b>«" + html.EscapeString(query) + "»</b></p>"}
	b.mu.Lock()
	for i, item := range anime.items {
		if i >= 5 {
			break
		}
		key := "a:" + strconv.FormatInt(item.id, 10)
		b.titleCache[key] = item.title
		rows = append(rows, []InlineKeyboardButton{{Text: "AniLiberty · " + short(item.title, 40), CallbackData: key}})
	}
	for i, item := range tracker.items {
		if i >= 5 {
			break
		}
		key := "r:" + strconv.FormatInt(item.id, 10)
		b.titleCache[key] = item.title
		rows = append(rows, []InlineKeyboardButton{{Text: fmt.Sprintf("RuTracker · %s · %d↑", short(item.title, 31), item.seeds), CallbackData: key}})
	}
	b.mu.Unlock()
	if len(anime.items) > 0 {
		lines = append(lines, fmt.Sprintf("<p><b>AniLiberty</b> · %d найдено</p>", len(anime.items)))
	}
	if len(tracker.items) > 0 {
		lines = append(lines, fmt.Sprintf("<p><b>RuTracker</b> · %d найдено</p>", len(tracker.items)))
	}
	if anime.err != nil {
		lines = append(lines, "<p><b>AniLiberty:</b> "+html.EscapeString(anime.err.Error())+"</p>")
	}
	if tracker.err != nil {
		lines = append(lines, "<p><b>RuTracker:</b> "+html.EscapeString(tracker.err.Error())+"</p>")
	}
	if len(rows) == 0 {
		lines = append(lines, "<blockquote>Ничего не найдено. Попробуйте изменить запрос.</blockquote>")
	}
	rows = append(rows, []InlineKeyboardButton{{Text: "← Меню", CallbackData: "menu:home"}})
	legacy := fmt.Sprintf("🔍 <b>Результаты поиска</b>\nЗапрос: «%s»", html.EscapeString(query))
	if len(rows) == 1 {
		legacy += "\nНичего не найдено."
	} else {
		legacy += fmt.Sprintf("\nНайдено: %d", len(rows)-1)
	}
	_ = b.api.sendRichMessage(ctx, chatID, strings.Join(lines, ""), legacy, InlineKeyboardMarkup{Rows: rows})
}

func (b *Bot) showAnimeTorrents(ctx context.Context, chatID, releaseID int64) {
	items, err := b.local.animeTorrents(ctx, releaseID)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	rows := make([][]InlineKeyboardButton, 0, 9)
	for i, item := range items {
		if i >= 8 {
			break
		}
		label := item.Quality.Description
		if label == "" {
			label = item.Quality.Value
		}
		rows = append(rows, []InlineKeyboardButton{{
			Text:         fmt.Sprintf("%s · %s · %d↑ · %s", short(label, 14), short(item.Codec.Label, 10), item.Seeders, humanBytes(item.Size)),
			CallbackData: fmt.Sprintf("t:%d:%d", releaseID, item.ID),
		}})
	}
	rows = append(rows, []InlineKeyboardButton{{Text: "← Меню", CallbackData: "menu:home"}})
	_ = b.api.sendMessage(ctx, chatID, "Выберите качество и раздачу:", InlineKeyboardMarkup{Rows: rows})
}

func (b *Bot) downloadAnime(ctx context.Context, chatID, releaseID, torrentID int64) {
	title := b.cachedTitle("a:" + strconv.FormatInt(releaseID, 10))
	if title == "" {
		title = "Аниме " + strconv.FormatInt(releaseID, 10)
	}
	if err := b.local.downloadAnime(ctx, releaseID, torrentID, title, ""); err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	_ = b.api.sendMessage(ctx, chatID, "✅ «"+html.EscapeString(title)+"» добавлено в загрузки.", downloadsKeyboard())
}

func (b *Bot) downloadTracker(ctx context.Context, chatID, topicID int64) {
	title := b.cachedTitle("r:" + strconv.FormatInt(topicID, 10))
	if title == "" {
		_ = b.api.sendMessage(ctx, chatID, "Результат поиска устарел. Повторите поиск.", b.mainKeyboard())
		return
	}
	if err := b.local.downloadTracker(ctx, topicID, title); err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	_ = b.api.sendMessage(ctx, chatID, "✅ «"+html.EscapeString(title)+"» добавлено в загрузки.", downloadsKeyboard())
}

func (b *Bot) showDownloads(ctx context.Context, chatID int64) {
	b.showDownloadsPage(ctx, chatID, 0)
}

const downloadListPageSize = 8

func newestDownloadsFirst(items []transmission.Torrent) []transmission.Torrent {
	ordered := append([]transmission.Torrent(nil), items...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].AddedDate == ordered[j].AddedDate {
			return ordered[i].ID > ordered[j].ID
		}
		return ordered[i].AddedDate > ordered[j].AddedDate
	})
	return ordered
}

func downloadStateLabel(item transmission.Torrent) string {
	if item.PercentDone >= 1 {
		return "готово"
	}
	switch item.Status {
	case 4:
		return "скачивается"
	case 6:
		return "раздаётся"
	case 0:
		return "пауза"
	default:
		return "в очереди"
	}
}

func (b *Bot) showDownloadsPage(ctx context.Context, chatID int64, offset int) {
	items, err := b.local.downloads(ctx)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	if len(items) == 0 {
		_ = b.api.sendMessage(ctx, chatID, "⬇️ Загрузок пока нет.", b.mainKeyboard())
		return
	}
	items = newestDownloadsFirst(items)
	pageCount := (len(items) + downloadListPageSize - 1) / downloadListPageSize
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		offset = (pageCount - 1) * downloadListPageSize
	}
	end := min(offset+downloadListPageSize, len(items))
	rows := make([][]InlineKeyboardButton, 0, downloadListPageSize+2)
	for _, item := range items[offset:end] {
		label := fmt.Sprintf("#%d · %d%% · %s · %s", item.ID, int(item.PercentDone*100), humanBytes(item.TotalSize), short(item.Name, 30))
		rows = append(rows, []InlineKeyboardButton{{
			Text:         short(label, 60),
			CallbackData: "d:" + strconv.FormatInt(item.ID, 10),
		}})
	}
	nav := make([]InlineKeyboardButton, 0, 2)
	if offset > 0 {
		nav = append(nav, InlineKeyboardButton{Text: "← Назад", CallbackData: fmt.Sprintf("dl:%d", max(0, offset-downloadListPageSize))})
	}
	if end < len(items) {
		nav = append(nav, InlineKeyboardButton{Text: "Дальше →", CallbackData: fmt.Sprintf("dl:%d", end)})
	}
	if len(nav) > 0 {
		rows = append(rows, nav)
	}
	rows = append(rows, []InlineKeyboardButton{{Text: "↻ Обновить", CallbackData: fmt.Sprintf("dl:%d", offset)}, {Text: "← Меню", CallbackData: "menu:home"}})
	_ = b.api.sendRichMessage(ctx, chatID,
		fmt.Sprintf("<h1>⬇️ Загрузки</h1><p>Задач: <b>%d</b> · страница %d из %d</p><p>Обновлено сейчас. Новые задачи сверху; # и размер различают одинаковые названия.</p>", len(items), offset/downloadListPageSize+1, pageCount),
		fmt.Sprintf("⬇️ <b>Загрузки</b>\nЗадач: %d · страница %d из %d\nОбновлено сейчас. Новые задачи сверху; # и размер различают одинаковые названия.", len(items), offset/downloadListPageSize+1, pageCount), InlineKeyboardMarkup{Rows: rows})
}

func (b *Bot) showDownload(ctx context.Context, chatID, id int64) {
	items, err := b.local.downloads(ctx)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	var item *transmission.Torrent
	for i := range items {
		if items[i].ID == id {
			item = &items[i]
			break
		}
	}
	if item == nil {
		_ = b.api.sendMessage(ctx, chatID, "Загрузка уже удалена.", downloadsKeyboard())
		return
	}
	action, label := "p", "⏸ Пауза"
	if item.Status == 0 {
		action, label = "s", "▶️ Продолжить"
	}
	text := fmt.Sprintf("⬇️ <b>%s</b>\n\nСостояние: %s\nГотово: %d%%\nСкорость: %s/с\nПиры: %d\nРазмер: %s\nID задачи: #%d",
		html.EscapeString(item.Name), downloadStateLabel(*item), int(item.PercentDone*100), humanBytes(item.RateDownload), item.PeersConnected, humanBytes(item.TotalSize), item.ID)
	if item.ErrorString != "" {
		text += "\nОшибка: " + html.EscapeString(item.ErrorString)
	}
	keyboard := InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{
		{{Text: label, CallbackData: fmt.Sprintf("c:%s:%d", action, id)}},
		{{Text: "🗑 Убрать задачу", CallbackData: fmt.Sprintf("c:r:%d", id)}},
		{{Text: "❌ Удалить вместе с файлами", CallbackData: fmt.Sprintf("c:x:%d", id)}},
		{{Text: "← Загрузки", CallbackData: "menu:downloads"}},
	}}
	_ = b.api.sendMessage(ctx, chatID, text, keyboard)
}

func (b *Bot) controlDownload(ctx context.Context, chatID int64, action string, id int64) {
	if action == "x" {
		_ = b.api.sendMessage(ctx, chatID,
			"⚠️ <b>Удалить задачу и все скачанные файлы?</b>\nЭто действие нельзя отменить.",
			InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{
				{{Text: "Да, удалить файлы", CallbackData: fmt.Sprintf("c:y:%d", id)}},
				{{Text: "Отмена", CallbackData: fmt.Sprintf("d:%d", id)}},
			}})
		return
	}
	apiAction, message := map[string]string{
		"s": "start", "p": "stop", "r": "remove", "y": "remove-data",
	}[action], map[string]string{
		"s": "Загрузка продолжена.", "p": "Загрузка приостановлена.",
		"r": "Задача удалена, файлы сохранены.", "y": "Задача и файлы удалены.",
	}[action]
	if apiAction == "" {
		return
	}
	if err := b.local.control(ctx, id, apiAction); err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	_ = b.api.sendMessage(ctx, chatID, "✅ "+message, downloadsKeyboard())
}

func (b *Bot) showLibrary(ctx context.Context, chatID int64) {
	items, err := b.local.library(ctx)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	if len(items) == 0 {
		b.sendLibraryMessage(ctx, chatID, "<h1>🎞 Медиатека</h1><p>Пока здесь нет файлов.</p>", "🎞 <b>Медиатека</b>\nПока здесь нет файлов.", b.mainKeyboard())
		return
	}
	counts := map[string]int{}
	for _, item := range items {
		counts[item.Category]++
	}
	categories := []struct{ key, label, icon string }{
		{"movies", "Фильмы", "🎬"}, {"anime", "Аниме", "🌸"}, {"music", "Музыка", "🎵"},
	}
	rows := make([][]InlineKeyboardButton, 0, len(categories)+2)
	var richRows, legacyRows []string
	for _, category := range categories {
		count := counts[category.key]
		if count == 0 {
			continue
		}
		rows = append(rows, []InlineKeyboardButton{{Text: fmt.Sprintf("%s %s · %d", category.icon, category.label, count), CallbackData: "lib:" + category.key + ":0"}})
		richRows = append(richRows, fmt.Sprintf("<li><b>%s</b> · %d тайтлов</li>", category.label, count))
		legacyRows = append(legacyRows, fmt.Sprintf("• <b>%s</b> — %d тайтлов", category.label, count))
	}
	rows = append(rows,
		[]InlineKeyboardButton{{Text: "📱 Открыть медиатеку на сайте", CallbackData: "menu:app"}},
		[]InlineKeyboardButton{{Text: "← Меню", CallbackData: "menu:home"}},
	)
	rich := "<h1>🎞 Медиатека</h1><p>Выберите раздел</p><ul>" + strings.Join(richRows, "") + "</ul>"
	legacy := "🎞 <b>Медиатека</b>\nВыберите раздел:\n" + strings.Join(legacyRows, "\n")
	b.sendLibraryMessage(ctx, chatID, rich, legacy, InlineKeyboardMarkup{Rows: rows})
}

const libraryPageSize = 8

func (b *Bot) showLibraryCategory(ctx context.Context, chatID int64, category string, offset int) {
	labels := map[string]string{"movies": "Фильмы", "anime": "Аниме", "music": "Музыка"}
	label, ok := labels[category]
	if !ok {
		b.showLibrary(ctx, chatID)
		return
	}
	items, err := b.local.library(ctx)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	filtered := make([]libraryTitle, 0)
	for _, item := range items {
		if item.Category == category {
			filtered = append(filtered, item)
		}
	}
	if len(filtered) == 0 {
		b.sendLibraryMessage(ctx, chatID, "<h1>"+label+"</h1><p>В разделе пока нет файлов.</p>", "<b>"+label+"</b>\nВ разделе пока нет файлов.", InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{{{Text: "← Разделы", CallbackData: "lib"}}}})
		return
	}
	if offset >= len(filtered) {
		offset = ((len(filtered) - 1) / libraryPageSize) * libraryPageSize
	}
	end := min(offset+libraryPageSize, len(filtered))
	page := filtered[offset:end]
	rowsHTML := make([]string, 0, len(page))
	legacy := fmt.Sprintf("🎞 <b>%s</b> · %d–%d из %d\n", label, offset+1, end, len(filtered))
	for _, item := range page {
		rowsHTML = append(rowsHTML, fmt.Sprintf("<tr><td><b>%s</b></td><td>%d</td><td>%s</td></tr>",
			html.EscapeString(item.Title), item.FileCount, humanBytes(item.Size)))
		legacy += fmt.Sprintf("\n• <b>%s</b> — %d файл(ов), %s", html.EscapeString(item.Title), item.FileCount, humanBytes(item.Size))
	}
	rich := fmt.Sprintf("<h1>%s</h1><p>Показано %d–%d из %d</p><table><thead><tr><th>Название</th><th>Файлы</th><th>Объём</th></tr></thead><tbody>%s</tbody></table>", label, offset+1, end, len(filtered), strings.Join(rowsHTML, ""))
	keyboardRows := make([][]InlineKeyboardButton, 0, 3)
	nav := make([]InlineKeyboardButton, 0, 2)
	if offset > 0 {
		nav = append(nav, InlineKeyboardButton{Text: "← Назад", CallbackData: fmt.Sprintf("lib:%s:%d", category, max(0, offset-libraryPageSize))})
	}
	if end < len(filtered) {
		nav = append(nav, InlineKeyboardButton{Text: "Дальше →", CallbackData: fmt.Sprintf("lib:%s:%d", category, end)})
	}
	if len(nav) > 0 {
		keyboardRows = append(keyboardRows, nav)
	}
	keyboardRows = append(keyboardRows,
		[]InlineKeyboardButton{{Text: "← Разделы", CallbackData: "lib"}},
		[]InlineKeyboardButton{{Text: "🏠 Меню", CallbackData: "menu:home"}},
	)
	b.sendLibraryMessage(ctx, chatID, rich, legacy, InlineKeyboardMarkup{Rows: keyboardRows})
}

func (b *Bot) sendLibraryMessage(ctx context.Context, chatID int64, richHTML, legacyHTML string, keyboard InlineKeyboardMarkup) {
	if err := b.api.sendRichMessage(ctx, chatID, richHTML, legacyHTML, keyboard); err != nil {
		b.logger.Warn("send Telegram library message", "error", err)
	}
}

func (b *Bot) authorized(ctx context.Context, userID, chatID int64) bool {
	owner, ok, err := b.store.TelegramOwner(ctx)
	return err == nil && ok && owner.UserID == userID && owner.ChatID == chatID
}

func (b *Bot) cachedTitle(key string) string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.titleCache[key]
}

func (b *Bot) sendError(ctx context.Context, chatID int64, err error) {
	b.logger.Warn("Telegram command failed", "error", err)
	_ = b.api.sendMessage(ctx, chatID, "Не удалось выполнить действие: "+html.EscapeString(err.Error()), b.mainKeyboard())
}

func splitCommand(text string) (string, string) {
	if !strings.HasPrefix(text, "/") {
		return "", ""
	}
	parts := strings.SplitN(text, " ", 2)
	command := strings.SplitN(parts[0], "@", 2)[0]
	if len(parts) == 2 {
		return command, strings.TrimSpace(parts[1])
	}
	return command, ""
}

func callbackInt(parts []string, index int) (int64, bool) {
	if index >= len(parts) {
		return 0, false
	}
	value, err := strconv.ParseInt(parts[index], 10, 64)
	return value, err == nil && value > 0
}

func callbackIntAllowZero(parts []string, index int) (int64, bool) {
	if index >= len(parts) {
		return 0, false
	}
	value, err := strconv.ParseInt(parts[index], 10, 64)
	return value, err == nil && value >= 0
}

func short(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return strings.TrimSpace(string(runes[:limit-1])) + "…"
}

func humanBytes(value int64) string {
	units := []string{"Б", "КБ", "МБ", "ГБ", "ТБ"}
	number, unit := float64(value), 0
	for number >= 1024 && unit < len(units)-1 {
		number /= 1024
		unit++
	}
	if unit >= 2 {
		return fmt.Sprintf("%.1f %s", number, units[unit])
	}
	return fmt.Sprintf("%.0f %s", number, units[unit])
}

func downloadsKeyboard() InlineKeyboardMarkup {
	return InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{
		{{Text: "⬇️ Открыть загрузки", CallbackData: "menu:downloads"}},
		{{Text: "← Меню", CallbackData: "menu:home"}},
	}}
}

func cancelKeyboard() InlineKeyboardMarkup {
	return InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{{{Text: "Отмена", CallbackData: "menu:home"}}}}
}

func wait(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
