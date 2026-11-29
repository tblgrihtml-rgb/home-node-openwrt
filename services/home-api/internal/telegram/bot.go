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
	"path/filepath"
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
	MovieDir          string
	AnimeDir          string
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

type animeSearchItem struct {
	id, year, episodes                int64
	title, english, alternative, kind string
	ongoing                           bool
}

type trackerSearchItem struct {
	id              int64
	seeds, leechers int
	title, forum    string
	size            string
}

type searchSnapshot struct {
	query        string
	anime        []animeSearchItem
	tracker      []trackerSearchItem
	animeError   string
	trackerError string
	expiresAt    time.Time
}

type Bot struct {
	cfg    Config
	api    *apiClient
	local  *localClient
	store  *store.Store
	logger *slog.Logger

	mu                   sync.RWMutex
	connected            bool
	botUsername          string
	pairingCode          string
	pairingExpires       time.Time
	pairingAttempts      int
	viewerInviteCode     string
	viewerInviteExpires  time.Time
	viewerInviteAttempts int
	awaitingSearch       map[int64]bool
	titleCache           map[string]string
	searchCache          map[uint32]searchSnapshot
	searchSequence       uint32
}

func New(cfg Config, database *store.Store, logger *slog.Logger) *Bot {
	return &Bot{
		cfg: cfg, api: newAPIClient(cfg.APIBaseURL, cfg.Token, cfg.BindAddress, cfg.MacFilesPrefix, cfg.RouterFilesPrefix),
		local: newLocalClient(cfg.InternalURL, cfg.APIUser, cfg.APIPassword),
		store: database, logger: logger, titleCache: make(map[string]string), searchCache: make(map[uint32]searchSnapshot), awaitingSearch: make(map[int64]bool),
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
	owner, paired, _ := b.store.TelegramOwner(ctx)
	viewers, _ := b.store.TelegramViewers(ctx)
	if err := b.store.ClearTelegramOwner(ctx); err != nil {
		return err
	}
	if paired {
		if err := b.api.setCommandsForChat(ctx, owner.ChatID, true); err != nil {
			b.logger.Warn("reset unpaired Telegram commands", "error", err)
		}
	}
	for _, viewer := range viewers {
		if err := b.api.setCommandsForChat(ctx, viewer.ChatID, true); err != nil {
			b.logger.Warn("reset cleared viewer Telegram commands", "error", err)
		}
	}
	b.mu.Lock()
	b.awaitingSearch = make(map[int64]bool)
	b.pairingCode, b.viewerInviteCode = "", ""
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
		{"command": "search", "description": "Найти фильм в RuTracker"},
		{"command": "downloads", "description": "Управление загрузками"},
		{"command": "music", "description": "Музыка"},
		{"command": "disk", "description": "Занятое место на SSD"},
		{"command": "join", "description": "Ввести код приглашения"},
		{"command": "help", "description": "Справка"},
	}}, nil)
	if owner, paired, err := b.store.TelegramOwner(ctx); err == nil && paired {
		if err := b.api.setCommandsForChat(ctx, owner.ChatID, false); err != nil {
			b.logger.Warn("set owner Telegram commands", "error", err)
		}
	}
	if viewers, err := b.store.TelegramViewers(ctx); err == nil {
		for _, viewer := range viewers {
			if err := b.api.setCommandsForChat(ctx, viewer.ChatID, true); err != nil {
				b.logger.Warn("set restricted Telegram commands", "error", err)
			}
		}
	}
	b.logger.Info("Telegram bot started", "username", me.Username)
	go b.watchDownloads(ctx)
	go b.watchAnimeEpisodes(ctx)

	offset, _ := b.store.TelegramOffset(ctx)
	backoff := time.Second
	widgetUpdatesSupported := true
	for ctx.Err() == nil {
		var updates []Update
		allowedUpdates := []string{"message", "callback_query"}
		if widgetUpdatesSupported {
			allowedUpdates = append(allowedUpdates, "widget_query")
		}
		err := b.api.call(ctx, "getUpdates", map[string]any{
			"offset": offset, "timeout": 25, "allowed_updates": allowedUpdates,
		}, &updates)
		if err != nil {
			message := strings.ToLower(err.Error())
			if widgetUpdatesSupported && strings.Contains(message, "widget_query") && strings.Contains(message, "allowed_updates") {
				widgetUpdatesSupported = false
				b.logger.Warn("Telegram API does not support widget_query updates; continuing without widget interactions")
				continue
			}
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
					// Keep checking offers that were waiting for a usable torrent.
					// The release cursor may have advanced past them meanwhile.
					existing, lookupErr := b.store.TelegramAnimeOffer(ctx, item.ReleaseID, episode.ID)
					if lookupErr != nil || (existing.Status != "waiting" && existing.Status != "pending") {
						continue
					}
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
					_, lookupErr := b.store.TelegramAnimeOffer(ctx, item.ReleaseID, episode.ID)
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
	matcher := torrentIncludesEpisode
	if _, ok := selectAnimeTorrentMatching(torrents, episode, matcher); !ok {
		matcher = torrentCoversEpisode
	}
	for len(choices) < limit {
		torrent, ok := selectNextAnimeTorrent(torrents, episode, seen, matcher)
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

func selectNextAnimeTorrent(torrents []aniliberty.Torrent, episode float64, excluded map[string]bool, matcher func(string, float64) bool) (aniliberty.Torrent, bool) {
	filtered := make([]aniliberty.Torrent, 0, len(torrents))
	for _, torrent := range torrents {
		hash, valid := aniliberty.MagnetInfoHash(torrent.Magnet)
		if valid && !excluded[hash] && matcher(torrent.Label, episode) {
			filtered = append(filtered, torrent)
		}
	}
	return selectAnimeTorrentMatching(filtered, episode, matcher)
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
		if !torrentIncludesEpisode(choice.Label, offer.Ordinal) {
			text = "Пакет · " + text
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
		message += "\n\nВыбери раздачу для загрузки или пропусти уведомление. Из пакета будет загружен только файл этой серии."
	} else {
		message += "\n\nПока нет подходящей раздачи. Проверю снова завтра и пришлю варианты, когда они появятся."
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
	return selectAnimeTorrentMatching(torrents, episode, torrentIncludesEpisode)
}

func selectAnimeTorrentMatching(torrents []aniliberty.Torrent, episode float64, matcher func(string, float64) bool) (aniliberty.Torrent, bool) {
	bestRank, bestSeeders := -1, -1
	var best aniliberty.Torrent
	for _, torrent := range torrents {
		magnetHash, validHash := aniliberty.MagnetInfoHash(torrent.Magnet)
		if torrent.ID <= 0 || !validHash || !matcher(torrent.Label, episode) {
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
	first, last, ok := torrentEpisodeBounds(label)
	return ok && first == episode && last == episode
}

func torrentCoversEpisode(label string, episode float64) bool {
	first, last, ok := torrentEpisodeBounds(label)
	return ok && first <= episode && episode <= last
}

func torrentEpisodeBounds(label string) (float64, float64, bool) {
	match := torrentEpisodeRange.FindStringSubmatch(strings.TrimSpace(label))
	if len(match) < 2 {
		return 0, 0, false
	}
	first, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0, 0, false
	}
	last := first
	if len(match) > 2 && match[2] != "" {
		last, err = strconv.ParseFloat(match[2], 64)
		if err != nil {
			return 0, 0, false
		}
	}
	return first, last, true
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
	if update.WidgetQuery != nil {
		b.handleWidgetQuery(ctx, update.WidgetQuery)
		return
	}
	if update.Message != nil && update.Message.From != nil {
		b.handleMessage(ctx, update.Message)
		return
	}
	if update.Callback != nil && update.Callback.Message != nil {
		b.handleCallback(ctx, update.Callback)
	}
}

type widgetActionRequest struct {
	Action string `json:"action"`
	Query  string `json:"query,omitempty"`
}

func (b *Bot) handleWidgetQuery(ctx context.Context, query *WidgetQuery) {
	if query == nil {
		return
	}
	// In production Home Node widgets are only sent to the paired owner's DM.
	// Reject inline/group queries before any action is dispatched.
	if query.Chat == nil || query.Chat.Type != "private" || query.From.ID == 0 ||
		query.Chat.ID == 0 || !b.authorized(ctx, query.From.ID, query.Chat.ID) {
		_ = b.api.answerWidgetQuery(ctx, query.ID, `{"ok":false,"error":"forbidden"}`)
		return
	}
	if query.ID == "" || len(query.Data) == 0 || len(query.Data) > 64 {
		_ = b.api.answerWidgetQuery(ctx, query.ID, `{"ok":false,"error":"invalid_request"}`)
		return
	}
	request := widgetActionRequest{}
	if err := json.Unmarshal([]byte(query.Data), &request); err != nil || request.Action == "" {
		parts := strings.SplitN(query.Data, ":", 2)
		request.Action = parts[0]
		if len(parts) == 2 {
			request.Query = parts[1]
		}
	}
	if !validWidgetAction(request.Action) {
		_ = b.api.answerWidgetQuery(ctx, query.ID, `{"ok":false,"error":"unsupported_action"}`)
		return
	}
	if b.accessRole(ctx, query.From.ID, query.Chat.ID) == telegramRoleViewer && request.Action == "library" {
		_ = b.api.answerWidgetQuery(ctx, query.ID, `{"ok":false,"error":"forbidden"}`)
		return
	}
	response, _ := json.Marshal(map[string]any{"ok": true, "action": request.Action})
	// Acknowledge first: Telegram requires the query to be answered within 15s;
	// some allowed actions (notably search) perform network requests.
	if err := b.api.answerWidgetQuery(ctx, query.ID, string(response)); err != nil {
		b.logger.Warn("answer Telegram widget query", "error", err)
	}
	b.dispatchWidgetAction(ctx, query.Chat.ID, request)
}

func validWidgetAction(action string) bool {
	switch action {
	case "home", "search", "downloads", "library", "music", "disk":
		return true
	default:
		return false
	}
}

func (b *Bot) dispatchWidgetAction(ctx context.Context, chatID int64, request widgetActionRequest) {
	role := b.accessRole(ctx, chatID, chatID)
	if role == "viewer" && request.Action == "library" {
		return
	}
	switch request.Action {
	case "home":
		b.mainMenu(ctx, chatID)
	case "search":
		query := strings.TrimSpace(request.Query)
		if query == "" {
			b.mu.Lock()
			b.awaitingSearch[chatID] = true
			b.mu.Unlock()
			prompt := "🔍 Напишите название фильма для поиска в RuTracker."
			if role == telegramRoleOwner {
				prompt = "🔍 Напишите название аниме, фильма или сериала."
			}
			_ = b.api.sendMessage(ctx, chatID, prompt, cancelKeyboard())
			return
		}
		b.search(ctx, chatID, query)
	case "downloads":
		b.showDownloads(ctx, chatID)
	case "library":
		b.showLibrary(ctx, chatID)
	case "music":
		b.showMusic(ctx, chatID, 0)
	case "disk":
		b.showDiskUsage(ctx, chatID)
	}
}

func (b *Bot) handleMessage(ctx context.Context, message *Message) {
	if message.Chat.Type != "private" {
		return
	}
	text := strings.TrimSpace(message.Text)
	command, argument := splitCommand(text)
	if command == "/pair" {
		b.pair(ctx, message, argument)
		return
	}
	if command == "/join" {
		b.joinViewer(ctx, message, argument)
		return
	}
	if !b.authorized(ctx, message.From.ID, message.Chat.ID) {
		_ = b.api.sendMessage(ctx, message.Chat.ID,
			"🔒 <b>Home Node не привязан</b>\n\nОткройте локальный интерфейс Home Node → Telegram и получите одноразовый код.", InlineKeyboardMarkup{})
		return
	}
	if strings.HasPrefix(strings.ToLower(text), "magnet:?") {
		b.addManualMagnet(ctx, message.Chat.ID, text)
		return
	}
	if message.Document != nil && strings.EqualFold(filepath.Ext(message.Document.FileName), ".torrent") {
		if err := b.addManualTorrent(ctx, message); err != nil {
			b.sendError(ctx, message.Chat.ID, err)
		}
		return
	}
	if message.Audio != nil || message.Document != nil {
		if err := b.importMusic(ctx, message); err != nil {
			b.sendError(ctx, message.Chat.ID, err)
		}
		return
	}
	role := b.accessRole(ctx, message.From.ID, message.Chat.ID)
	switch command {
	case "/start", "/help", "":
		b.mu.RLock()
		awaiting := b.awaitingSearch[message.Chat.ID]
		b.mu.RUnlock()
		if command == "" && awaiting {
			b.mu.Lock()
			delete(b.awaitingSearch, message.Chat.ID)
			b.mu.Unlock()
			b.search(ctx, message.Chat.ID, text)
			return
		}
		b.mainMenu(ctx, message.Chat.ID)
	case "/search":
		if argument == "" {
			b.mu.Lock()
			b.awaitingSearch[message.Chat.ID] = true
			b.mu.Unlock()
			prompt := "🔍 Отправьте название фильма для поиска в RuTracker, magnet-ссылку или файл .torrent."
			if role == "owner" {
				prompt = "🔍 Отправьте название аниме, фильма или сериала; также можно прислать magnet-ссылку или файл .torrent."
			}
			_ = b.api.sendMessage(ctx, message.Chat.ID, prompt, cancelKeyboard())
			return
		}
		b.search(ctx, message.Chat.ID, argument)
	case "/downloads":
		b.showDownloads(ctx, message.Chat.ID)
	case "/library":
		b.showLibrary(ctx, message.Chat.ID)
	case "/music":
		b.showMusic(ctx, message.Chat.ID, 0)
	case "/disk", "/storage":
		b.showDiskUsage(ctx, message.Chat.ID)
	case "/app":
		b.openApp(ctx, message.Chat.ID)
	case "/invite":
		if role != "owner" {
			_ = b.api.sendMessage(ctx, message.Chat.ID, "⛔ Эта команда доступна только владельцу.", b.menuKeyboard(ctx, message.Chat.ID))
			return
		}
		b.inviteViewer(ctx, message.Chat.ID)
	case "/users":
		if role != "owner" {
			_ = b.api.sendMessage(ctx, message.Chat.ID, "⛔ Эта команда доступна только владельцу.", b.menuKeyboard(ctx, message.Chat.ID))
			return
		}
		b.listViewers(ctx, message.Chat.ID)
	case "/revoke":
		if role != "owner" {
			_ = b.api.sendMessage(ctx, message.Chat.ID, "⛔ Эта команда доступна только владельцу.", b.menuKeyboard(ctx, message.Chat.ID))
			return
		}
		b.revokeViewer(ctx, message.Chat.ID, argument)
	default:
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Не понял команду. Используйте меню ниже.", b.menuKeyboard(ctx, message.Chat.ID))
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
	if err := b.api.setCommandsForChat(ctx, message.Chat.ID, false); err != nil {
		b.logger.Warn("set owner Telegram commands", "error", err)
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
			b.awaitingSearch[chatID] = true
			b.mu.Unlock()
			prompt := "🔍 Напишите название фильма для поиска в RuTracker."
			if b.accessRole(ctx, callback.From.ID, chatID) == telegramRoleOwner {
				prompt = "🔍 Напишите название аниме, фильма или сериала."
			}
			_ = b.api.sendMessage(ctx, chatID, prompt, cancelKeyboard())
		case "downloads":
			b.showDownloads(ctx, chatID)
		case "library":
			if b.accessRole(ctx, callback.From.ID, chatID) == telegramRoleOwner {
				b.showLibrary(ctx, chatID)
			}
		case "music":
			b.showMusic(ctx, chatID, 0)
		case "disk":
			b.showDiskUsage(ctx, chatID)
		case "users":
			if b.accessRole(ctx, callback.From.ID, chatID) == telegramRoleOwner {
				b.listViewers(ctx, chatID)
			}
		case "home":
			b.mainMenu(ctx, chatID)
		}
	case "sp":
		if len(parts) != 3 {
			return
		}
		id, idErr := strconv.ParseUint(parts[1], 10, 32)
		page, pageOK := callbackIntAllowZero(parts, 2)
		if idErr != nil || id == 0 || !pageOK || page > int64(^uint32(0)) {
			return
		}
		snapshot, ok := b.searchSnapshot(uint32(id))
		if !ok {
			_ = b.api.sendMessage(ctx, chatID, "Результаты поиска устарели. Повторите поиск.", b.menuKeyboard(ctx, chatID))
			return
		}
		b.showSearchPage(ctx, chatID, uint32(id), snapshot, int(page))
	case "a":
		if b.accessRole(ctx, callback.From.ID, chatID) == telegramRoleOwner {
			if id, ok := callbackInt(parts, 1); ok {
				b.showAnimeTorrents(ctx, chatID, id)
			}
		}
	case "t":
		if b.accessRole(ctx, callback.From.ID, chatID) == telegramRoleOwner {
			if releaseID, ok := callbackInt(parts, 1); ok {
				if torrentID, ok := callbackInt(parts, 2); ok {
					b.downloadAnime(ctx, chatID, releaseID, torrentID)
				}
			}
		}
	case "ep":
		if b.accessRole(ctx, callback.From.ID, chatID) == telegramRoleOwner && len(parts) == 3 {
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
		if b.accessRole(ctx, callback.From.ID, chatID) == telegramRoleOwner {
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
	if b.accessRole(ctx, chatID, chatID) != telegramRoleOwner {
		return
	}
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
	if err := b.local.downloadAnime(ctx, offer.ReleaseID, choice.ID, offer.Title, choice.Hash, offer.Ordinal); err != nil {
		_ = b.store.SetTelegramAnimeOfferStatus(ctx, offer.ID, "offered")
		b.logger.Warn("queue anime episode from Telegram offer", "offer_id", offer.ID, "torrent_id", choice.ID, "error", err)
		_ = b.api.sendMessage(ctx, chatID, "Не удалось добавить выбранную раздачу: "+html.EscapeString(err.Error()), InlineKeyboardMarkup{})
		return
	}
	if err := b.store.SetTelegramAnimeOfferStatus(ctx, offer.ID, "queued"); err != nil {
		b.logger.Warn("mark anime episode offer queued", "offer_id", offer.ID, "error", err)
	}
	previous, known, err := b.store.TelegramAnimeEpisode(ctx, offer.ReleaseID)
	if err != nil {
		b.logger.Warn("load anime release cursor after queuing", "offer_id", offer.ID, "error", err)
	} else if !known || offer.Ordinal >= previous.Ordinal {
		if err := b.store.SetTelegramAnimeEpisode(ctx, store.TelegramAnimeEpisodeState{
			ReleaseID: offer.ReleaseID, EpisodeID: offer.EpisodeID, Ordinal: offer.Ordinal,
			Name: offer.Name, TorrentID: choice.ID, TorrentHash: choice.Hash,
		}); err != nil {
			b.logger.Warn("save selected anime torrent identity", "offer_id", offer.ID, "error", err)
		}
	}
	if messageID > 0 {
		_ = b.api.deleteMessage(ctx, chatID, messageID)
	}
	_ = b.api.sendMessage(ctx, chatID, fmt.Sprintf("⬇️ Выбранная раздача серии %s добавлена в загрузки.", html.EscapeString(strconv.FormatFloat(offer.Ordinal, 'f', -1, 64))), InlineKeyboardMarkup{})
}

func (b *Bot) mainMenu(ctx context.Context, chatID int64) {
	b.mu.Lock()
	delete(b.awaitingSearch, chatID)
	b.mu.Unlock()
	if b.accessRole(ctx, chatID, chatID) == telegramRoleViewer {
		legacy := "🏠 <b>Home Node · фильмы</b>\n\n🔍 Поиск фильмов только в RuTracker\n⬇️ Загрузки фильмов и музыки\n🎵 Музыка\n💾 Место на SSD"
		_ = b.api.sendRichMessage(ctx, chatID, "<h1>🏠 Home Node · фильмы</h1><p>🔍 Поиск только в RuTracker</p><p>⬇️ Загрузки фильмов и музыки</p><p>🎵 Музыка</p><p>💾 Место на SSD</p>", legacy, b.viewerKeyboard())
		return
	}
	rich := "<h1>🏠 Home Node</h1><p>Домашний медиацентр</p><hr/><h2>🔎 Найти</h2><p>Аниме · фильмы · RuTracker</p><h2>🎞 Смотреть</h2><p>Медиатека на домашнем SSD</p><h2>⬇️ Загрузки</h2><p>Очередь Transmission, пауза и удаление</p><h2>🎵 Музыка</h2><p>Локальная коллекция</p><h2>💾 Место на SSD</h2><p>Занято и свободно</p><blockquote>Выберите раздел кнопкой ниже.</blockquote>"
	legacy := "🏠 <b>Home Node</b> · домашний медиацентр\n\n🔎 Поиск: аниме, фильмы и RuTracker\n🎞 Медиатека на домашнем SSD\n⬇️ Очередь Transmission\n🎵 Локальная музыка\n💾 Занято и свободно на SSD\n\nВыберите раздел кнопкой ниже."
	usedWidget, err := b.api.sendWidgetWithRichFallback(ctx, Chat{ID: chatID, Type: "private"}, SendWidgetOptions{
		HTML: homeWidgetHTML, Caption: "🏠 Home Node · домашний медиацентр",
		AllowQueries: boolPointer(true), ReplyMarkup: pointerKeyboard(b.mainKeyboard()),
	}, rich, legacy, b.mainKeyboard())
	if err != nil {
		b.logger.Warn("send Telegram home widget", "error", err)
		if !usedWidget {
			_ = b.api.sendRichMessage(ctx, chatID, "<h1>🏠 Home Node</h1><p>Домашний медиацентр</p>", legacy, b.mainKeyboard())
		}
	}
}

func boolPointer(value bool) *bool { return &value }

func pointerKeyboard(value InlineKeyboardMarkup) *InlineKeyboardMarkup { return &value }

func (b *Bot) mainKeyboard() InlineKeyboardMarkup {
	return InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{
		{{Text: "🔍 Поиск", CallbackData: "menu:search"}, {Text: "🎞 Медиатека", CallbackData: "menu:library"}},
		{{Text: "⬇️ Загрузки", CallbackData: "menu:downloads"}, {Text: "🎵 Музыка", CallbackData: "menu:music"}},
		{{Text: "💾 Место на SSD", CallbackData: "menu:disk"}, {Text: "👥 Пользователи", CallbackData: "menu:users"}},
	}}
}

func (b *Bot) showDiskUsage(ctx context.Context, chatID int64) {
	status, err := b.local.diskStatus(ctx)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	if status.DiskTotal <= 0 || status.DiskFree < 0 {
		b.sendError(ctx, chatID, errors.New("не удалось получить размер SSD"))
		return
	}
	used := status.DiskTotal - status.DiskFree
	if used < 0 {
		used = 0
	}
	percent := int(float64(used) * 100 / float64(status.DiskTotal))
	if percent > 100 {
		percent = 100
	}

	rich := fmt.Sprintf("<h1>💾 Место на SSD</h1><p><b>Занято:</b> %s из %s (%d%%)</p><p><b>Свободно:</b> %s</p>",
		html.EscapeString(humanBytes(used)), html.EscapeString(humanBytes(status.DiskTotal)), percent,
		html.EscapeString(humanBytes(status.DiskFree)))
	legacy := fmt.Sprintf("💾 <b>Место на SSD</b>\n\nЗанято: <b>%s</b> из %s (%d%%)\nСвободно: <b>%s</b>",
		html.EscapeString(humanBytes(used)), html.EscapeString(humanBytes(status.DiskTotal)), percent,
		html.EscapeString(humanBytes(status.DiskFree)))
	_ = b.api.sendRichMessage(ctx, chatID, rich, legacy,
		InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{{{Text: "← Меню", CallbackData: "menu:home"}}}})
}

func (b *Bot) openApp(ctx context.Context, chatID int64) {
	if b.accessRole(ctx, chatID, chatID) != telegramRoleOwner {
		_ = b.api.sendMessage(ctx, chatID, "⛔ Сайт доступен только владельцу.", b.viewerKeyboard())
		return
	}
	_ = b.api.sendMessage(ctx, chatID,
		"📱 <b>Home Node</b>\n\nОткройте адрес внутри домашней сети:\n"+html.EscapeString(b.cfg.AppURL),
		InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{{{Text: "← Меню", CallbackData: "menu:home"}}}})
}

func (b *Bot) search(ctx context.Context, chatID int64, query string) {
	query = strings.TrimSpace(query)
	if utf8.RuneCountInString(query) < 2 || utf8.RuneCountInString(query) > 100 {
		_ = b.api.sendMessage(ctx, chatID, "Запрос должен содержать от 2 до 100 символов.", b.menuKeyboard(ctx, chatID))
		return
	}
	_ = b.api.sendMessage(ctx, chatID, "Ищу «"+html.EscapeString(query)+"»…", InlineKeyboardMarkup{})
	role := b.accessRole(ctx, chatID, chatID)
	type animeResult struct {
		items []animeSearchItem
		err   error
	}
	animeCh := make(chan animeResult, 1)
	type trackerResult struct {
		items []trackerSearchItem
		err   error
	}
	trackerCh := make(chan trackerResult, 1)
	if role == telegramRoleOwner {
		go func() {
			items, err := b.local.searchAnime(ctx, query)
			result := animeResult{err: err}
			for _, item := range items {
				result.items = append(result.items, animeSearchItem{
					id: item.ID, year: int64(item.Year), episodes: int64(item.EpisodesTotal),
					title: item.Name.Main, english: item.Name.English, alternative: derefString(item.Name.Alternative),
					kind: item.Type.Description, ongoing: item.IsOngoing,
				})
			}
			animeCh <- result
		}()
	} else {
		animeCh <- animeResult{}
	}
	go func() {
		items, err := b.local.searchTracker(ctx, query)
		result := trackerResult{err: err}
		for _, item := range items {
			result.items = append(result.items, trackerSearchItem{
				id: item.TopicID, seeds: item.Seeders, leechers: item.Leechers,
				title: item.Title, forum: item.Forum, size: item.Size,
			})
		}
		trackerCh <- result
	}()
	anime, tracker := <-animeCh, <-trackerCh
	snapshot := searchSnapshot{query: query, anime: anime.items, tracker: tracker.items}
	if anime.err != nil {
		snapshot.animeError = anime.err.Error()
	}
	if tracker.err != nil {
		snapshot.trackerError = tracker.err.Error()
	}
	id := b.cacheSearch(snapshot)
	b.showSearchPage(ctx, chatID, id, snapshot, 0)
}

const searchPageSize = 5

func (b *Bot) cacheSearch(snapshot searchSnapshot) uint32 {
	const maxCachedSearches = 8
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.searchCache == nil {
		b.searchCache = make(map[uint32]searchSnapshot)
	}
	for id, cached := range b.searchCache {
		if now.After(cached.expiresAt) {
			delete(b.searchCache, id)
		}
	}
	for len(b.searchCache) >= maxCachedSearches {
		var oldestID uint32
		var oldest time.Time
		for id, cached := range b.searchCache {
			if oldest.IsZero() || cached.expiresAt.Before(oldest) {
				oldestID, oldest = id, cached.expiresAt
			}
		}
		delete(b.searchCache, oldestID)
	}
	b.searchSequence++
	if b.searchSequence == 0 {
		b.searchSequence++
	}
	snapshot.expiresAt = now.Add(20 * time.Minute)
	b.searchCache[b.searchSequence] = snapshot
	return b.searchSequence
}

func (b *Bot) searchSnapshot(id uint32) (searchSnapshot, bool) {
	b.mu.RLock()
	snapshot, ok := b.searchCache[id]
	b.mu.RUnlock()
	if !ok || time.Now().After(snapshot.expiresAt) {
		return searchSnapshot{}, false
	}
	return snapshot, true
}

func (b *Bot) showSearchPage(ctx context.Context, chatID int64, searchID uint32, snapshot searchSnapshot, page int) {
	if b.accessRole(ctx, chatID, chatID) == telegramRoleViewer {
		snapshot.anime = nil
		snapshot.animeError = ""
	}
	total := max(len(snapshot.anime), len(snapshot.tracker))
	pageCount := max(1, (total+searchPageSize-1)/searchPageSize)
	if page < 0 || page >= pageCount {
		return
	}
	start := page * searchPageSize
	endAnime := min(start+searchPageSize, len(snapshot.anime))
	endTracker := min(start+searchPageSize, len(snapshot.tracker))
	richLines := []string{"<h1>🔍 Результаты поиска</h1><p>Запрос: <b>«" + html.EscapeString(snapshot.query) + "»</b></p>"}
	legacyLines := []string{"🔍 <b>Результаты поиска</b>", "Запрос: «" + html.EscapeString(snapshot.query) + "»"}
	if pageCount > 1 {
		pageLabel := fmt.Sprintf("Страница %d из %d · по %d результатов из каждого источника", page+1, pageCount, searchPageSize)
		richLines = append(richLines, "<p>"+pageLabel+"</p>")
		legacyLines = append(legacyLines, pageLabel)
	}
	rows := make([][]InlineKeyboardButton, 0, searchPageSize*2+2)
	resultCount := 0

	if start < len(snapshot.anime) {
		heading := fmt.Sprintf("🎌 AniLiberty · %d–%d из %d", start+1, endAnime, len(snapshot.anime))
		richLines = append(richLines, "<h2>"+heading+"</h2>")
		legacyLines = append(legacyLines, "\n<b>"+heading+"</b>")
		for i := start; i < endAnime; i++ {
			item := snapshot.anime[i]
			number := i + 1
			key := "a:" + strconv.FormatInt(item.id, 10)
			b.mu.Lock()
			if b.titleCache == nil {
				b.titleCache = make(map[string]string)
			}
			b.titleCache[key] = item.title
			b.mu.Unlock()
			rows = append(rows, []InlineKeyboardButton{{Text: fmt.Sprintf("🎌 Аниме №%d", number), CallbackData: key}})
			meta := make([]string, 0, 6)
			if item.english != "" && !strings.EqualFold(item.english, item.title) {
				meta = append(meta, item.english)
			}
			if item.alternative != "" && !strings.EqualFold(item.alternative, item.title) && !strings.EqualFold(item.alternative, item.english) {
				meta = append(meta, item.alternative)
			}
			if item.year > 0 {
				meta = append(meta, strconv.FormatInt(item.year, 10))
			}
			if item.kind != "" {
				meta = append(meta, item.kind)
			}
			if item.episodes > 0 {
				meta = append(meta, fmt.Sprintf("%d серий", item.episodes))
			}
			if item.ongoing {
				meta = append(meta, "выходит")
			}
			title := html.EscapeString(item.title)
			metaText := html.EscapeString(strings.Join(meta, " · "))
			richLines = append(richLines, fmt.Sprintf("<p><b>🎌 %d. %s</b>%s</p><hr/>", number, title, metadataSuffix(metaText)))
			legacyMeta := ""
			if metaText != "" {
				legacyMeta = "\n" + metaText
			}
			legacyLines = append(legacyLines, fmt.Sprintf("\n──────────\n<b>🎌 %d. %s</b>%s", number, title, legacyMeta))
			resultCount++
		}
	}

	if start < len(snapshot.tracker) {
		heading := fmt.Sprintf("📦 RuTracker · %d–%d из %d", start+1, endTracker, len(snapshot.tracker))
		richLines = append(richLines, "<h2>"+heading+"</h2>")
		legacyLines = append(legacyLines, "\n<b>"+heading+"</b>")
		for i := start; i < endTracker; i++ {
			item := snapshot.tracker[i]
			number := i + 1
			key := "r:" + strconv.FormatInt(item.id, 10)
			b.mu.Lock()
			if b.titleCache == nil {
				b.titleCache = make(map[string]string)
			}
			b.titleCache[key] = item.title
			b.mu.Unlock()
			size := strings.TrimSpace(item.size)
			if size == "" {
				size = "не указан"
			} else {
				size = formatTrackerSize(size)
			}
			forum := strings.TrimSpace(item.forum)
			if forum == "" {
				forum = "RuTracker"
			}
			rows = append(rows, []InlineKeyboardButton{{Text: fmt.Sprintf("⬇️ №%d · %s", number, short(size, 16)), CallbackData: key}})
			title := html.EscapeString(item.title)
			escapedSize := html.EscapeString(size)
			escapedForum := html.EscapeString(forum)
			richLines = append(richLines, fmt.Sprintf("<p><b>📦 %d. %s</b></p><p><b>Размер раздачи:</b> %s<br/><b>🌱 Сиды:</b> %d<br/><b>👥 Личи:</b> %d<br/><b>🗂 Раздел:</b> %s</p><hr/>", number, title, escapedSize, item.seeds, item.leechers, escapedForum))
			legacyLines = append(legacyLines, fmt.Sprintf("\n──────────\n<b>📦 %d. %s</b>\nРазмер раздачи: <b>%s</b>\n🌱 Сиды: <b>%d</b>\n👥 Личи: <b>%d</b>\n🗂 Раздел: %s", number, title, escapedSize, item.seeds, item.leechers, escapedForum))
			resultCount++
		}
	}

	if snapshot.animeError != "" {
		richLines = append(richLines, "<p><b>AniLiberty:</b> "+html.EscapeString(snapshot.animeError)+"</p>")
		legacyLines = append(legacyLines, "AniLiberty: "+html.EscapeString(snapshot.animeError))
	}
	if snapshot.trackerError != "" {
		richLines = append(richLines, "<p><b>RuTracker:</b> "+html.EscapeString(snapshot.trackerError)+"</p>")
		legacyLines = append(legacyLines, "RuTracker: "+html.EscapeString(snapshot.trackerError))
	}
	if resultCount == 0 && snapshot.animeError == "" && snapshot.trackerError == "" {
		richLines = append(richLines, "<blockquote>Ничего не найдено. Попробуйте изменить запрос.</blockquote>")
		legacyLines = append(legacyLines, "Ничего не найдено. Попробуйте изменить запрос.")
	} else if resultCount > 0 {
		hint := "Нажмите кнопку у результата. Для RuTracker кнопка добавит выбранную раздачу в очередь."
		richLines = append(richLines, "<p>"+hint+"</p>")
		legacyLines = append(legacyLines, "\n"+hint)
	}

	if pageCount > 1 {
		navigation := make([]InlineKeyboardButton, 0, 2)
		if page > 0 {
			navigation = append(navigation, InlineKeyboardButton{Text: "⬅️ Назад", CallbackData: fmt.Sprintf("sp:%d:%d", searchID, page-1)})
		}
		if page+1 < pageCount {
			navigation = append(navigation, InlineKeyboardButton{Text: fmt.Sprintf("Дальше ➡️ (%d/%d)", page+2, pageCount), CallbackData: fmt.Sprintf("sp:%d:%d", searchID, page+1)})
		}
		rows = append(rows, navigation)
	}
	rows = append(rows, []InlineKeyboardButton{{Text: "← Меню", CallbackData: "menu:home"}})
	_ = b.api.sendRichMessage(ctx, chatID, strings.Join(richLines, ""), strings.Join(legacyLines, "\n"), InlineKeyboardMarkup{Rows: rows})
}

func formatTrackerSize(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	value = strings.NewReplacer(" GB", " ГБ", " MB", " МБ", " KB", " КБ", " TB", " ТБ").Replace(value)
	return strings.ReplaceAll(value, ".", ",")
}

func (b *Bot) showAnimeTorrents(ctx context.Context, chatID, releaseID int64) {
	if b.accessRole(ctx, chatID, chatID) != telegramRoleOwner {
		return
	}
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
	if b.accessRole(ctx, chatID, chatID) != telegramRoleOwner {
		return
	}
	title := b.cachedTitle("a:" + strconv.FormatInt(releaseID, 10))
	if title == "" {
		title = "Аниме " + strconv.FormatInt(releaseID, 10)
	}
	if err := b.local.downloadAnime(ctx, releaseID, torrentID, title, "", 0); err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	_ = b.api.sendMessage(ctx, chatID, "✅ «"+html.EscapeString(title)+"» добавлено в загрузки.", downloadsKeyboard())
}

func (b *Bot) downloadTracker(ctx context.Context, chatID, topicID int64) {
	title := b.cachedTitle("r:" + strconv.FormatInt(topicID, 10))
	if title == "" {
		_ = b.api.sendMessage(ctx, chatID, "Результат поиска устарел. Повторите поиск.", b.menuKeyboard(ctx, chatID))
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
	case 1:
		return "проверка в очереди"
	case 2:
		return "проверка файлов"
	case 3:
		return "в очереди на скачивание"
	case 4:
		if item.IsStalled {
			return "ожидает источники"
		}
		return "скачивается"
	case 5:
		return "в очереди на раздачу"
	case 6:
		return "раздаётся"
	case 0:
		return "на паузе"
	default:
		return "неизвестное состояние"
	}
}

func downloadPercent(item transmission.Torrent) int {
	percent := int(item.PercentDone * 100)
	if percent < 0 {
		return 0
	}
	if percent > 100 {
		return 100
	}
	return percent
}

func downloadProgressBar(percent, width int) string {
	if width < 1 {
		width = 10
	}
	filled := (percent*width + 50) / 100
	if filled > width {
		filled = width
	}
	return strings.Repeat("🟪", filled) + strings.Repeat("⬜", width-filled)
}

func downloadedBytes(item transmission.Torrent) int64 {
	if item.TotalSize <= 0 {
		return 0
	}
	if item.PercentDone >= 1 {
		return item.TotalSize
	}
	value := item.TotalSize - item.LeftUntilDone
	if value < 0 {
		return 0
	}
	if value > item.TotalSize {
		return item.TotalSize
	}
	return value
}

func downloadETA(seconds int64) string {
	if seconds <= 0 {
		return "не рассчитано"
	}
	if seconds < 3600 {
		return fmt.Sprintf("около %d мин", (seconds+59)/60)
	}
	if seconds < 86400 {
		return fmt.Sprintf("около %d ч %d мин", seconds/3600, (seconds%3600+59)/60)
	}
	return fmt.Sprintf("около %d дн. %d ч", seconds/86400, seconds%86400/3600)
}

func (b *Bot) showDownloadsPage(ctx context.Context, chatID int64, offset int) {
	items, err := b.local.downloads(ctx)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	if b.accessRole(ctx, chatID, chatID) == telegramRoleViewer {
		items = filterViewerDownloads(items, b.viewerDownloadAllowed)
	}
	if len(items) == 0 {
		_ = b.api.sendMessage(ctx, chatID, "⬇️ Доступных загрузок пока нет.", b.menuKeyboard(ctx, chatID))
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
	richLines := []string{"<h1>⬇️ Загрузки</h1>"}
	legacyLines := []string{"⬇️ <b>Загрузки</b>"}
	active, complete := 0, 0
	for _, item := range items {
		if item.PercentDone >= 1 {
			complete++
		} else if item.Status == 4 {
			active++
		}
	}
	pageLabel := fmt.Sprintf("Задач: %d · скачиваются: %d · завершено: %d · страница %d из %d", len(items), active, complete, offset/downloadListPageSize+1, pageCount)
	richLines = append(richLines, "<p>"+pageLabel+"</p>")
	legacyLines = append(legacyLines, pageLabel)
	for index, item := range items[offset:end] {
		number := offset + index + 1
		percent := downloadPercent(item)
		title := html.EscapeString(item.Name)
		bar := downloadProgressBar(percent, 10)
		downloaded := humanBytes(downloadedBytes(item))
		total := humanBytes(item.TotalSize)
		remaining := humanBytes(item.LeftUntilDone)
		state := html.EscapeString(downloadStateLabel(item))
		richLines = append(richLines, fmt.Sprintf("<h2>%d. %s</h2><p><b>%s · %d%%</b><br/>%s</p><p><b>Скачано:</b> %s из %s<br/><b>Осталось:</b> %s</p>", number, title, state, percent, bar, html.EscapeString(downloaded), html.EscapeString(total), html.EscapeString(remaining)))
		if item.Status == 4 {
			richLines = append(richLines, fmt.Sprintf("<p><b>Скорость:</b> %s/с · <b>Осталось по времени:</b> %s<br/><b>Пиры:</b> %d · <b>ID:</b> #%d</p>", html.EscapeString(humanBytes(item.RateDownload)), html.EscapeString(downloadETA(item.ETA)), item.PeersConnected, item.ID))
		} else {
			richLines = append(richLines, fmt.Sprintf("<p><b>Скорость:</b> %s/с · <b>Пиры:</b> %d · <b>ID:</b> #%d</p>", html.EscapeString(humanBytes(item.RateDownload)), item.PeersConnected, item.ID))
		}
		if item.ErrorString != "" {
			richLines = append(richLines, "<p><b>Ошибка:</b> "+html.EscapeString(item.ErrorString)+"</p>")
		}
		richLines = append(richLines, "<hr/>")
		legacyLines = append(legacyLines, fmt.Sprintf("\n━━━━━━━━━━━━\n<b>%d. %s</b>\nСостояние: <b>%s</b> · %d%%\n%s\nСкачано: <b>%s</b> из %s\nОсталось: %s\nСкорость: %s/с · пиры: %d\nID задачи: #%d", number, title, state, percent, bar, html.EscapeString(downloaded), html.EscapeString(total), html.EscapeString(remaining), html.EscapeString(humanBytes(item.RateDownload)), item.PeersConnected, item.ID))
		if item.Status == 4 {
			legacyLines = append(legacyLines, "Осталось по времени: "+html.EscapeString(downloadETA(item.ETA)))
		}
		if item.ErrorString != "" {
			legacyLines = append(legacyLines, "Ошибка: "+html.EscapeString(item.ErrorString))
		}
		rows = append(rows, []InlineKeyboardButton{{Text: fmt.Sprintf("⚙️ Управлять №%d · #%d", number, item.ID), CallbackData: "d:" + strconv.FormatInt(item.ID, 10)}})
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
	rows = append(rows, []InlineKeyboardButton{{Text: "↻ Обновить список", CallbackData: fmt.Sprintf("dl:%d", offset)}, {Text: "💾 Место на SSD", CallbackData: "menu:disk"}})
	rows = append(rows, []InlineKeyboardButton{{Text: "← Меню", CallbackData: "menu:home"}})
	_ = b.api.sendRichMessage(ctx, chatID,
		strings.Join(richLines, ""), strings.Join(legacyLines, "\n"), InlineKeyboardMarkup{Rows: rows})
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
	if b.accessRole(ctx, chatID, chatID) == telegramRoleViewer && !b.viewerDownloadAllowed(*item) {
		_ = b.api.sendMessage(ctx, chatID, "⛔ Эта загрузка недоступна для вашего аккаунта.", b.viewerKeyboard())
		return
	}
	action, label := "p", "⏸ Пауза"
	if item.Status == 0 {
		action, label = "s", "▶️ Продолжить"
	}
	percent := downloadPercent(*item)
	text := fmt.Sprintf("⬇️ <b>%s</b>\n\nСостояние: <b>%s</b>\nПрогресс: <b>%d%%</b>\n%s\nСкачано: <b>%s</b> из %s\nОсталось: %s\nСкорость: %s/с\nПиры: %d\nID задачи: #%d",
		html.EscapeString(item.Name), html.EscapeString(downloadStateLabel(*item)), percent, downloadProgressBar(percent, 10),
		html.EscapeString(humanBytes(downloadedBytes(*item))), html.EscapeString(humanBytes(item.TotalSize)),
		html.EscapeString(humanBytes(item.LeftUntilDone)), html.EscapeString(humanBytes(item.RateDownload)), item.PeersConnected, item.ID)
	if item.Status == 4 {
		text += "\nОсталось по времени: " + html.EscapeString(downloadETA(item.ETA))
	}
	if item.RateUpload > 0 {
		text += "\nОтдача: " + html.EscapeString(humanBytes(item.RateUpload)) + "/с"
	}
	if item.ErrorString != "" {
		text += "\n\n⚠️ Ошибка: " + html.EscapeString(item.ErrorString)
	}
	keyboard := InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{
		{{Text: "↻ Обновить статус", CallbackData: fmt.Sprintf("d:%d", id)}},
		{{Text: label, CallbackData: fmt.Sprintf("c:%s:%d", action, id)}},
		{{Text: "🗑 Удалить из очереди, файлы оставить", CallbackData: fmt.Sprintf("c:r:%d", id)}},
		{{Text: "❌ Удалить вместе с файлами", CallbackData: fmt.Sprintf("c:x:%d", id)}},
		{{Text: "← Загрузки", CallbackData: "menu:downloads"}},
	}}
	_ = b.api.sendMessage(ctx, chatID, text, keyboard)
}

func (b *Bot) controlDownload(ctx context.Context, chatID int64, action string, id int64) {
	if b.accessRole(ctx, chatID, chatID) == telegramRoleViewer && !b.viewerCanControlDownload(ctx, id) {
		_ = b.api.sendMessage(ctx, chatID, "⛔ Эта загрузка недоступна для вашего аккаунта.", b.viewerKeyboard())
		return
	}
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
	if b.accessRole(ctx, chatID, chatID) != telegramRoleOwner {
		_ = b.api.sendMessage(ctx, chatID, "⛔ Медиатека доступна только владельцу.", b.viewerKeyboard())
		return
	}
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
		[]InlineKeyboardButton{{Text: "← Меню", CallbackData: "menu:home"}},
	)
	rich := "<h1>🎞 Медиатека</h1><p>Выберите раздел</p><ul>" + strings.Join(richRows, "") + "</ul>"
	legacy := "🎞 <b>Медиатека</b>\nВыберите раздел:\n" + strings.Join(legacyRows, "\n")
	b.sendLibraryMessage(ctx, chatID, rich, legacy, InlineKeyboardMarkup{Rows: rows})
}

const libraryPageSize = 8

func (b *Bot) showLibraryCategory(ctx context.Context, chatID int64, category string, offset int) {
	if b.accessRole(ctx, chatID, chatID) != telegramRoleOwner {
		_ = b.api.sendMessage(ctx, chatID, "⛔ Медиатека доступна только владельцу.", b.viewerKeyboard())
		return
	}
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
	return b.accessRole(ctx, userID, chatID) != ""
}

func (b *Bot) cachedTitle(key string) string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.titleCache[key]
}

func (b *Bot) sendError(ctx context.Context, chatID int64, err error) {
	b.logger.Warn("Telegram command failed", "error", err)
	_ = b.api.sendMessage(ctx, chatID, "Не удалось выполнить действие: "+html.EscapeString(err.Error()), b.menuKeyboard(ctx, chatID))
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

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func metadataSuffix(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return "<br>" + value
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
