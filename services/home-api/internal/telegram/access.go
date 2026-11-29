package telegram

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"homenode/services/home-api/internal/store"
	"homenode/services/home-api/internal/transmission"
)

const (
	telegramRoleOwner    = "owner"
	telegramRoleViewer   = "viewer"
	viewerInviteLifetime = 3 * time.Hour
)

func (b *Bot) accessRole(ctx context.Context, userID, chatID int64) string {
	owner, paired, err := b.store.TelegramOwner(ctx)
	if err != nil {
		return ""
	}
	if paired && owner.UserID == userID && owner.ChatID == chatID {
		return telegramRoleOwner
	}
	viewer, paired, err := b.store.TelegramViewer(ctx, userID, chatID)
	if err == nil && paired && viewer.UserID == userID && viewer.ChatID == chatID {
		return telegramRoleViewer
	}
	return ""
}

func (b *Bot) inviteViewer(ctx context.Context, chatID int64) {
	invite, err := b.NewViewerInvite(ctx)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	_ = b.api.sendMessage(ctx, chatID,
		"👤 <b>Приглашение с ограниченными правами</b>\n\nПередайте этот одноразовый код второму пользователю: <code>"+invite.Code+"</code>\nОн действует 3 часа. Пользователь должен написать боту:\n<code>/join "+invite.Code+"</code>\n\nДоступ: поиск только по RuTracker, загрузки фильмов/музыки и музыка бота. Аниме, медиатека и сайт закрыты.",
		b.mainKeyboard())
}

// NewViewerInvite creates a fresh one-time invitation shared by Telegram and the web settings page.
func (b *Bot) NewViewerInvite(ctx context.Context) (Pairing, error) {
	if b.cfg.Token == "" {
		return Pairing{}, errors.New("Telegram-бот не настроен")
	}
	_, paired, err := b.store.TelegramOwner(ctx)
	if err != nil {
		return Pairing{}, err
	}
	if !paired {
		return Pairing{}, errors.New("сначала подключите Telegram-владельца")
	}
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Pairing{}, err
	}
	code := fmt.Sprintf("%06d", binary.BigEndian.Uint32(raw[:])%1000000)
	expires := time.Now().Add(viewerInviteLifetime)
	b.mu.Lock()
	b.viewerInviteCode = code
	b.viewerInviteExpires = expires
	b.viewerInviteAttempts = 0
	b.mu.Unlock()
	return Pairing{Code: code, ExpiresAt: expires.UTC().Format(time.RFC3339)}, nil
}

func (b *Bot) joinViewer(ctx context.Context, message *Message, code string) {
	owner, paired, err := b.store.TelegramOwner(ctx)
	if err != nil || !paired {
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Сначала владелец должен подключить бота.", InlineKeyboardMarkup{})
		return
	}
	if owner.UserID == message.From.ID && owner.ChatID == message.Chat.ID {
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Вы уже владелец бота.", b.mainKeyboard())
		return
	}
	if _, exists, err := b.store.TelegramViewer(ctx, message.From.ID, message.Chat.ID); err == nil && exists {
		_ = b.api.sendMessage(ctx, message.Chat.ID, "У вас уже есть ограниченный доступ.", b.viewerKeyboard())
		return
	}
	b.mu.Lock()
	valid := len(code) == len(b.viewerInviteCode) && len(code) == 6 && b.viewerInviteCode != "" &&
		time.Now().Before(b.viewerInviteExpires) && b.viewerInviteAttempts < 5 &&
		subtle.ConstantTimeCompare([]byte(code), []byte(b.viewerInviteCode)) == 1
	b.viewerInviteAttempts++
	if valid || b.viewerInviteAttempts >= 5 || !time.Now().Before(b.viewerInviteExpires) {
		b.viewerInviteCode = ""
	}
	b.mu.Unlock()
	if !valid {
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Код неверный или истёк. Попросите владельца создать новый командой /invite.", InlineKeyboardMarkup{})
		return
	}
	username := message.From.Username
	if username == "" {
		username = message.From.FirstName
	}
	if err := b.store.SetTelegramViewer(ctx, store.TelegramOwner{
		UserID: message.From.ID, ChatID: message.Chat.ID, Username: username,
		PairedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		b.logger.Error("save Telegram restricted user", "error", err)
		_ = b.api.sendMessage(ctx, message.Chat.ID, "Не удалось сохранить ограниченный доступ.", InlineKeyboardMarkup{})
		return
	}
	if err := b.api.setCommandsForChat(ctx, message.Chat.ID, true); err != nil {
		b.logger.Warn("set restricted Telegram commands", "error", err)
	}
	_ = b.api.sendMessage(ctx, message.Chat.ID,
		fmt.Sprintf("✅ Ограниченный доступ включён.\n\nМожно искать фильмы только на RuTracker, управлять своими загрузками фильмов и пользоваться разделом музыки. Аниме, медиатека и сайт недоступны.\n\nВаш ID для отзыва доступа владельцем: <code>%d</code>.", message.From.ID),
		b.viewerKeyboard())
}

func (b *Bot) listViewers(ctx context.Context, chatID int64) {
	owner, ownerPaired, ownerErr := b.store.TelegramOwner(ctx)
	if ownerErr != nil {
		b.sendError(ctx, chatID, ownerErr)
		return
	}
	viewers, err := b.store.TelegramViewers(ctx)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	lines := []string{"👥 <b>Пользователи бота</b>"}
	if ownerPaired {
		lines = append(lines, formatTelegramUserLine("👑 Владелец", owner.Username, owner.UserID))
	}
	if len(viewers) == 0 {
		lines = append(lines, "Приглашённых пользователей пока нет.")
	}
	for _, viewer := range viewers {
		lines = append(lines, formatTelegramUserLine("👤 Ограниченный доступ", viewer.Username, viewer.UserID))
	}
	if len(viewers) > 0 {
		lines = append(lines, "\nОтозвать доступ: <code>/revoke ID</code>")
	}
	_ = b.api.sendMessage(ctx, chatID, strings.Join(lines, "\n"), b.mainKeyboard())
}

func formatTelegramUserLine(role, storedName string, userID int64) string {
	name := strings.TrimSpace(storedName)
	if name == "" {
		name = "имя не сохранено"
	} else if isTelegramUsername(name) {
		name = "@" + name
	} else {
		name = "имя: " + name
	}
	return fmt.Sprintf("• %s: %s · ID <code>%d</code>", role, html.EscapeString(name), userID)
}

func isTelegramUsername(value string) bool {
	if len(value) < 5 || len(value) > 32 || value[0] == '_' {
		return false
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func (b *Bot) revokeViewer(ctx context.Context, chatID int64, rawID string) {
	userID, err := strconv.ParseInt(strings.TrimSpace(rawID), 10, 64)
	if err != nil || userID <= 0 {
		_ = b.api.sendMessage(ctx, chatID, "Использование: <code>/revoke TELEGRAM_ID</code>. Список доступов: /users", b.mainKeyboard())
		return
	}
	revoked, err := b.RevokeViewer(ctx, userID)
	if err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	if !revoked {
		_ = b.api.sendMessage(ctx, chatID, "Ограниченный пользователь с таким ID не найден.", b.mainKeyboard())
		return
	}
	_ = b.api.sendMessage(ctx, chatID, fmt.Sprintf("✅ Ограниченный доступ отозван у пользователя %d.", userID), b.mainKeyboard())
}

// RevokeViewer removes an invited user without affecting the owner or other viewers.
func (b *Bot) RevokeViewer(ctx context.Context, userID int64) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	owner, paired, err := b.store.TelegramOwner(ctx)
	if err != nil {
		return false, err
	}
	if paired && owner.UserID == userID {
		return false, nil
	}
	viewers, err := b.store.TelegramViewers(ctx)
	if err != nil {
		return false, err
	}
	var target *store.TelegramOwner
	for i := range viewers {
		if viewers[i].UserID == userID {
			target = &viewers[i]
			break
		}
	}
	if target == nil {
		return false, nil
	}
	if err := b.store.DeleteTelegramViewer(ctx, userID); err != nil {
		return false, err
	}
	if err := b.api.setCommandsForChat(ctx, target.ChatID, true); err != nil {
		b.logger.Warn("reset revoked Telegram commands", "error", err)
	}
	return true, nil
}

func (b *Bot) viewerKeyboard() InlineKeyboardMarkup {
	return InlineKeyboardMarkup{Rows: [][]InlineKeyboardButton{
		{{Text: "🔍 Поиск фильмов · RuTracker", CallbackData: "menu:search"}, {Text: "⬇️ Загрузки", CallbackData: "menu:downloads"}},
		{{Text: "🎵 Музыка", CallbackData: "menu:music"}, {Text: "💾 Место на SSD", CallbackData: "menu:disk"}},
	}}
}

func (b *Bot) menuKeyboard(ctx context.Context, chatID int64) InlineKeyboardMarkup {
	if b.accessRole(ctx, chatID, chatID) == telegramRoleViewer {
		return b.viewerKeyboard()
	}
	return b.mainKeyboard()
}

func (b *Bot) viewerDownloadAllowed(item transmission.Torrent) bool {
	return pathWithin(item.DownloadDir, b.cfg.MovieDir) || pathWithin(item.DownloadDir, b.cfg.MusicDir)
}

func (b *Bot) viewerCanControlDownload(ctx context.Context, id int64) bool {
	items, err := b.local.downloads(ctx)
	if err != nil {
		return false
	}
	for _, item := range items {
		if item.ID == id {
			return b.viewerDownloadAllowed(item)
		}
	}
	return false
}

func pathWithin(candidate, root string) bool {
	if strings.TrimSpace(candidate) == "" || strings.TrimSpace(root) == "" {
		return false
	}
	candidateAbs, err := filepath.Abs(filepath.Clean(candidate))
	if err != nil {
		return false
	}
	rootAbs, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(rootAbs, candidateAbs)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func filterViewerDownloads(items []transmission.Torrent, allowed func(transmission.Torrent) bool) []transmission.Torrent {
	filtered := make([]transmission.Torrent, 0, len(items))
	for _, item := range items {
		if allowed(item) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}
