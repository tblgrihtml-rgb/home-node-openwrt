package telegram

import (
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
)

const maxTorrentUpload = 8 << 20

func (b *Bot) addManualMagnet(ctx context.Context, chatID int64, magnet string) {
	if err := b.local.addMagnet(ctx, strings.TrimSpace(magnet)); err != nil {
		b.sendError(ctx, chatID, err)
		return
	}
	_ = b.api.sendMessage(ctx, chatID, "✅ Magnet-ссылка добавлена в загрузки → <b>Фильмы</b>.", downloadsKeyboard())
}

func (b *Bot) addManualTorrent(ctx context.Context, message *Message) error {
	document := message.Document
	if document == nil || document.FileID == "" {
		return errors.New("Telegram не передал файл торрента")
	}
	if !strings.EqualFold(filepath.Ext(document.FileName), ".torrent") {
		return errors.New("пришлите файл с расширением .torrent")
	}
	if document.FileSize > maxTorrentUpload {
		return errors.New("файл .torrent больше 8 МБ")
	}
	temp, err := os.CreateTemp("", "homenode-torrent-*.torrent")
	if err != nil {
		return errors.New("не удалось подготовить временный файл")
	}
	path := temp.Name()
	if err := temp.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	defer os.Remove(path)
	written, err := b.api.downloadFile(ctx, document.FileID, path)
	if err != nil {
		return err
	}
	if written < 10 || written > maxTorrentUpload || (document.FileSize > 0 && written != document.FileSize) {
		return errors.New("файл торрента пуст, слишком большой или загружен не полностью")
	}
	title := strings.TrimSuffix(filepath.Base(document.FileName), filepath.Ext(document.FileName))
	if err := b.local.addTorrentFile(ctx, path, title); err != nil {
		return err
	}
	_ = b.api.sendMessage(ctx, message.Chat.ID,
		fmt.Sprintf("✅ <b>%s</b> добавлен в загрузки → <b>Фильмы</b>.", html.EscapeString(title)), downloadsKeyboard())
	return nil
}
