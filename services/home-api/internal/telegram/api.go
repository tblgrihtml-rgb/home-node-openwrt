package telegram

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type apiClient struct {
	baseURL           string
	token             string
	http              *http.Client
	macFilesPrefix    string
	routerFilesPrefix string
	richMessageMode   atomic.Int32
	widgetMode        atomic.Int32
	sentMessagesMu    sync.Mutex
	sentMessages      map[int64][]trackedMessage
}

type trackedMessage struct {
	id     int64
	sentAt time.Time
}

var errRichMessagesUnsupported = errors.New("Telegram Bot API does not support Rich Messages")
var errWidgetsUnsupported = errors.New("Telegram Bot API does not support HTML widgets")

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
}

type Update struct {
	ID          int64          `json:"update_id"`
	Message     *Message       `json:"message"`
	Callback    *CallbackQuery `json:"callback_query"`
	WidgetQuery *WidgetQuery   `json:"widget_query"`
}

type Message struct {
	ID       int64         `json:"message_id"`
	From     *User         `json:"from"`
	Chat     Chat          `json:"chat"`
	Text     string        `json:"text"`
	Audio    *AudioFile    `json:"audio"`
	Document *DocumentFile `json:"document"`
	Widget   *Widget       `json:"widget"`
}

// Widget is the HTML widget attached to a Telegram message.
type Widget struct {
	ID         string `json:"id,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	HTML       string `json:"html"`
	PublicData string `json:"public_data,omitempty"`
	ChatData   string `json:"chat_data,omitempty"`
}

// WidgetQuery carries the sender and source message metadata for a widget
// interaction. Inline-related fields are represented because Bot API updates
// may contain them, although production widget sends are private-chat only.
type WidgetQuery struct {
	ID              string          `json:"id"`
	From            User            `json:"from"`
	Chat            *Chat           `json:"chat,omitempty"`
	MessageID       int64           `json:"message_id,omitempty"`
	InlineMessageID string          `json:"inline_message_id,omitempty"`
	ChatInstance    string          `json:"chat_instance"`
	ChatType        string          `json:"chat_type,omitempty"`
	Type            WidgetQueryType `json:"type"`
	Data            string          `json:"data"`
	WidgetID        string          `json:"widget_id,omitempty"`
}

// WidgetQueryType describes the optional payload attached to a widget query.
// Fields are a union: only the fields appropriate to Type are populated.
type WidgetQueryType struct {
	Type       string             `json:"type"`
	WalletCard json.RawMessage    `json:"wallet_card,omitempty"`
	Wallet     *WidgetQueryWallet `json:"wallet,omitempty"`
	SignData   string             `json:"sign_data,omitempty"`
	MsgHash    string             `json:"msg_hash,omitempty"`
}

type WidgetQueryWallet struct {
	Address   string `json:"address"`
	Amount    string `json:"amount"`
	PublicKey string `json:"public_key,omitempty"`
	StateInit string `json:"state_init,omitempty"`
}

// SendWidgetOptions contains the fields accepted by sendWidget other than
// chat_id. Keep this transport primitive intentionally small and typed.
type SendWidgetOptions struct {
	HTML                string                `json:"html"`
	Width               *int                  `json:"width,omitempty"`
	Height              *int                  `json:"height,omitempty"`
	PublicData          string                `json:"public_data,omitempty"`
	ChatData            string                `json:"chat_data,omitempty"`
	Caption             string                `json:"caption,omitempty"`
	AllowQueries        *bool                 `json:"allow_queries,omitempty"`
	IsShared            *bool                 `json:"is_shared,omitempty"`
	DisableNotification bool                  `json:"disable_notification,omitempty"`
	ProtectContent      bool                  `json:"protect_content,omitempty"`
	ReplyMarkup         *InlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

type WidgetDataEdit struct {
	ChatID          *int64  `json:"chat_id,omitempty"`
	MessageID       *int64  `json:"message_id,omitempty"`
	InlineMessageID string  `json:"inline_message_id,omitempty"`
	PublicData      *string `json:"public_data,omitempty"`
	ChatData        *string `json:"chat_data,omitempty"`
}

type AudioFile struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileName     string `json:"file_name"`
	FileSize     int64  `json:"file_size"`
	Performer    string `json:"performer"`
	Title        string `json:"title"`
}

type DocumentFile struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileName     string `json:"file_name"`
	FileSize     int64  `json:"file_size"`
	MimeType     string `json:"mime_type"`
}

type TelegramFile struct {
	FilePath string `json:"file_path"`
	FileSize int64  `json:"file_size"`
}

type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

type InlineKeyboardMarkup struct {
	Rows [][]InlineKeyboardButton `json:"inline_keyboard"`
}

type InlineKeyboardButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

func newAPIClient(baseURL, token, bindAddress, macFilesPrefix, routerFilesPrefix string) *apiClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	parsed, _ := url.Parse(baseURL)
	host := parsed.Hostname()
	loopback := host == "localhost" || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback())
	if ip := net.ParseIP(bindAddress); ip != nil && !loopback {
		transport.DialContext = (&net.Dialer{LocalAddr: &net.TCPAddr{IP: ip}}).DialContext
	}
	return &apiClient{
		baseURL:           baseURL,
		token:             token,
		http:              &http.Client{Timeout: 40 * time.Second, Transport: transport},
		macFilesPrefix:    macFilesPrefix,
		routerFilesPrefix: routerFilesPrefix,
		sentMessages:      make(map[int64][]trackedMessage),
	}
}

func (c *apiClient) call(ctx context.Context, method string, payload any, target any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	// The token is part of the Bot API path. Network errors are deliberately
	// returned without wrapping net/http errors so the secret cannot reach logs.
	endpoint := fmt.Sprintf("%s/bot%s/%s", c.baseURL, c.token, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("не удалось подготовить запрос к Telegram")
	}
	req.Header.Set("Content-Type", "application/json")
	client := c.http
	if method == "getFile" && c.macFilesPrefix != "" {
		client = &http.Client{Timeout: 30 * time.Minute, Transport: c.http.Transport}
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("Telegram API недоступен")
	}
	defer resp.Body.Close()
	if method == "sendRichMessage" && resp.StatusCode == http.StatusNotFound {
		return errRichMessagesUnsupported
	}
	if method == "sendWidget" && resp.StatusCode == http.StatusNotFound {
		return errWidgetsUnsupported
	}
	var result apiResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&result); err != nil {
		return errors.New("Telegram вернул некорректный ответ")
	}
	if resp.StatusCode != http.StatusOK || !result.OK {
		if method == "sendRichMessage" && resp.StatusCode == http.StatusBadRequest {
			description := strings.ToLower(result.Description)
			if strings.Contains(description, "method") && (strings.Contains(description, "not found") || strings.Contains(description, "unsupported") || strings.Contains(description, "unknown")) {
				return errRichMessagesUnsupported
			}
		}
		if method == "sendWidget" && resp.StatusCode == http.StatusBadRequest {
			description := strings.ToLower(result.Description)
			if strings.Contains(description, "input_media_widget_not_allowed") {
				return errWidgetsUnsupported
			}
			if strings.Contains(description, "method") && (strings.Contains(description, "not found") || strings.Contains(description, "unsupported") || strings.Contains(description, "unknown")) {
				return errWidgetsUnsupported
			}
		}
		if result.Description == "" {
			result.Description = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return fmt.Errorf("Telegram API: %s", result.Description)
	}
	if target != nil && len(result.Result) > 0 {
		if err := json.Unmarshal(result.Result, target); err != nil {
			return errors.New("не удалось прочитать ответ Telegram")
		}
	}
	return nil
}

func (c *apiClient) sendMessage(ctx context.Context, chatID int64, text string, keyboard InlineKeyboardMarkup) error {
	return c.sendMessageWithRichFallback(ctx, chatID, text, text, keyboard)
}

// sendPersistentMessage deliberately opts out of the chat's replace-old-message
// behavior so actionable notifications remain available until the owner acts.
func (c *apiClient) sendPersistentMessage(ctx context.Context, chatID int64, text string, keyboard InlineKeyboardMarkup) (int64, error) {
	payload := map[string]any{
		"chat_id": chatID, "text": text, "parse_mode": "HTML", "disable_web_page_preview": true,
	}
	if len(keyboard.Rows) > 0 {
		payload["reply_markup"] = keyboard
	}
	var message Message
	if err := c.call(ctx, "sendMessage", payload, &message); err != nil {
		return 0, err
	}
	return message.ID, nil
}

// sendWidget sends an HTML widget in a private chat. Telegram currently limits
// production widget sends to private chats; enforce that boundary locally so
// callers cannot accidentally publish the widget into a group.
func (c *apiClient) sendWidget(ctx context.Context, chat Chat, options SendWidgetOptions) (Message, error) {
	if chat.Type != "private" || chat.ID == 0 {
		return Message{}, errors.New("Telegram widgets can only be sent to a private chat")
	}
	if err := validateWidgetHTML(options.HTML); err != nil {
		return Message{}, err
	}
	if err := validateWidgetStateData(options.PublicData); err != nil {
		return Message{}, fmt.Errorf("public_data: %w", err)
	}
	if err := validateWidgetStateData(options.ChatData); err != nil {
		return Message{}, fmt.Errorf("chat_data: %w", err)
	}
	allowQueries := true
	if options.AllowQueries != nil {
		allowQueries = *options.AllowQueries
	}
	payload := map[string]any{
		"chat_id": chat.ID, "html": options.HTML, "allow_queries": allowQueries,
	}
	if options.Width != nil {
		payload["width"] = *options.Width
	}
	if options.Height != nil {
		payload["height"] = *options.Height
	}
	if options.PublicData != "" {
		payload["public_data"] = options.PublicData
	}
	if options.ChatData != "" {
		payload["chat_data"] = options.ChatData
	}
	if options.Caption != "" {
		payload["caption"] = options.Caption
	}
	if options.IsShared != nil {
		payload["is_shared"] = *options.IsShared
	}
	if options.DisableNotification {
		payload["disable_notification"] = true
	}
	if options.ProtectContent {
		payload["protect_content"] = true
	}
	if options.ReplyMarkup != nil && len(options.ReplyMarkup.Rows) > 0 {
		payload["reply_markup"] = options.ReplyMarkup
	}
	var message Message
	if err := c.sendAndReplace(ctx, "sendWidget", payload, &message); err != nil {
		return Message{}, err
	}
	return message, nil
}

// sendWidgetWithRichFallback preserves the existing menu when the Bot API
// endpoint or Telegram account cannot send widgets. Cache that capability so
// each /start does not repeat a request Telegram has already rejected.
func (c *apiClient) sendWidgetWithRichFallback(ctx context.Context, chat Chat, options SendWidgetOptions, richHTML, legacyHTML string, keyboard InlineKeyboardMarkup) (bool, error) {
	if c.widgetMode.Load() >= 0 {
		_, err := c.sendWidget(ctx, chat, options)
		if err == nil {
			c.widgetMode.Store(1)
			return true, nil
		}
		if !errors.Is(err, errWidgetsUnsupported) {
			return false, err
		}
		c.widgetMode.Store(-1)
	}
	if err := c.sendRichMessage(ctx, chat.ID, richHTML, legacyHTML, keyboard); err != nil {
		return false, err
	}
	return false, nil
}

func validateWidgetHTML(html string) error {
	if len(html) == 0 || len(html) > 32<<10 {
		return errors.New("widget HTML must be between 1 and 32768 bytes")
	}
	var compressed bytes.Buffer
	writer, err := zlib.NewWriterLevel(&compressed, zlib.BestCompression)
	if err != nil {
		return errors.New("cannot validate compressed widget HTML")
	}
	if _, err := writer.Write([]byte(html)); err != nil {
		return errors.New("cannot validate compressed widget HTML")
	}
	if err := writer.Close(); err != nil {
		return errors.New("cannot validate compressed widget HTML")
	}
	if compressed.Len() > 4096 {
		return errors.New("widget HTML exceeds Telegram's 4096-byte compressed limit")
	}
	return nil
}

func validateWidgetStateData(data string) error {
	if len(data) > 1024 {
		return errors.New("widget data must not exceed 1024 bytes")
	}
	return nil
}

func (c *apiClient) answerWidgetQuery(ctx context.Context, queryID, data string) error {
	if queryID == "" {
		return errors.New("widget query ID is required")
	}
	if len(data) > 1024 {
		return errors.New("widget query response must not exceed 1024 bytes")
	}
	payload := map[string]any{"widget_query_id": queryID}
	if data != "" {
		payload["data"] = data
	}
	return c.call(ctx, "answerWidgetQuery", payload, nil)
}

func (c *apiClient) editMessageWidgetData(ctx context.Context, edit WidgetDataEdit) error {
	inlineTarget := edit.InlineMessageID != ""
	chatTarget := edit.ChatID != nil && *edit.ChatID != 0 && edit.MessageID != nil && *edit.MessageID != 0
	if inlineTarget == chatTarget {
		return errors.New("widget edit requires either inline_message_id or chat_id and message_id")
	}
	if edit.PublicData == nil && edit.ChatData == nil {
		return errors.New("widget edit must include public_data or chat_data")
	}
	if edit.PublicData != nil {
		if err := validateWidgetStateData(*edit.PublicData); err != nil {
			return fmt.Errorf("public_data: %w", err)
		}
	}
	if edit.ChatData != nil {
		if err := validateWidgetStateData(*edit.ChatData); err != nil {
			return fmt.Errorf("chat_data: %w", err)
		}
	}
	return c.call(ctx, "editMessageWidgetData", edit, nil)
}

// sendRichMessage sends native Rich Messages where available and keeps a
// separate legacy-HTML rendering for Bot API servers that do not support it.
func (c *apiClient) sendRichMessage(ctx context.Context, chatID int64, richHTML, legacyHTML string, keyboard InlineKeyboardMarkup) error {
	return c.sendMessageWithRichFallback(ctx, chatID, richHTML, legacyHTML, keyboard)
}

func (c *apiClient) sendRichMessageTracked(ctx context.Context, chatID int64, richHTML, legacyHTML string, keyboard InlineKeyboardMarkup) (int64, error) {
	return c.sendMessageWithRichFallbackTracked(ctx, chatID, richHTML, legacyHTML, keyboard)
}

func (c *apiClient) sendMessageWithRichFallback(ctx context.Context, chatID int64, richHTML, legacyHTML string, keyboard InlineKeyboardMarkup) error {
	_, err := c.sendMessageWithRichFallbackTracked(ctx, chatID, richHTML, legacyHTML, keyboard)
	return err
}

func (c *apiClient) sendMessageWithRichFallbackTracked(ctx context.Context, chatID int64, richHTML, legacyHTML string, keyboard InlineKeyboardMarkup) (int64, error) {
	if c.richMessageMode.Load() >= 0 {
		payload := map[string]any{
			"chat_id":      chatID,
			"rich_message": map[string]string{"html": richHTML},
		}
		if len(keyboard.Rows) > 0 {
			payload["reply_markup"] = keyboard
		}
		var message Message
		if err := c.sendAndReplace(ctx, "sendRichMessage", payload, &message); err == nil {
			c.richMessageMode.Store(1)
			return message.ID, nil
		} else if !errors.Is(err, errRichMessagesUnsupported) {
			return 0, err
		}
		c.richMessageMode.Store(-1)
	}
	payload := map[string]any{
		"chat_id":                  chatID,
		"text":                     legacyHTML,
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	if len(keyboard.Rows) > 0 {
		payload["reply_markup"] = keyboard
	}
	var message Message
	if err := c.sendAndReplace(ctx, "sendMessage", payload, &message); err != nil {
		return 0, err
	}
	return message.ID, nil
}

func (c *apiClient) deleteMessage(ctx context.Context, chatID, messageID int64) error {
	return c.call(ctx, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": messageID}, nil)
}

func (c *apiClient) sendAndReplace(ctx context.Context, method string, payload map[string]any, message *Message) error {
	chatID, ok := chatIDFromPayload(payload["chat_id"])
	if !ok {
		return errors.New("не удалось определить чат для отправки Telegram-сообщения")
	}
	c.sentMessagesMu.Lock()
	defer c.sentMessagesMu.Unlock()
	if err := c.call(ctx, method, payload, message); err != nil {
		return err
	}
	c.replaceSentMessagesLocked(ctx, chatID, message.ID)
	return nil
}

func chatIDFromPayload(value any) (int64, bool) {
	switch value := value.(type) {
	case int64:
		return value, value != 0
	case int:
		return int64(value), value != 0
	case json.Number:
		id, err := value.Int64()
		return id, err == nil && id != 0
	default:
		return 0, false
	}
}

func (c *apiClient) replaceSentMessagesLocked(ctx context.Context, chatID, newMessageID int64) {
	now := time.Now()
	remaining := make([]trackedMessage, 0, 1)
	for _, old := range c.sentMessages[chatID] {
		if old.id == newMessageID || now.Sub(old.sentAt) >= 48*time.Hour {
			continue
		}
		if err := c.deleteMessage(ctx, chatID, old.id); err != nil {
			remaining = append(remaining, old)
		}
	}
	if newMessageID > 0 {
		remaining = append(remaining, trackedMessage{id: newMessageID, sentAt: now})
	}
	c.sentMessages[chatID] = remaining
}

func (c *apiClient) answerCallback(ctx context.Context, id, text string) {
	payload := map[string]any{"callback_query_id": id}
	if text != "" {
		payload["text"] = text
	}
	_ = c.call(ctx, "answerCallbackQuery", payload, nil)
}

func (c *apiClient) setCommandsForChat(ctx context.Context, chatID int64, restricted bool) error {
	commands := []map[string]string{
		{"command": "start", "description": "Главное меню"},
		{"command": "search", "description": "Найти фильм в RuTracker"},
		{"command": "downloads", "description": "Управление загрузками"},
		{"command": "music", "description": "Музыка"},
		{"command": "disk", "description": "Место на SSD"},
		{"command": "join", "description": "Ввести код приглашения"},
		{"command": "help", "description": "Справка"},
	}
	if !restricted {
		commands = []map[string]string{
			{"command": "start", "description": "Главное меню"},
			{"command": "search", "description": "Найти аниме или фильм"},
			{"command": "downloads", "description": "Управление загрузками"},
			{"command": "library", "description": "Медиатека"},
			{"command": "music", "description": "Музыка"},
			{"command": "disk", "description": "Место на SSD"},
			{"command": "invite", "description": "Пригласить пользователя с ограниченным доступом"},
			{"command": "users", "description": "Список приглашённых пользователей"},
			{"command": "revoke", "description": "Отозвать ограниченный доступ"},
			{"command": "help", "description": "Справка"},
		}
	}
	return c.call(ctx, "setMyCommands", map[string]any{
		"commands": commands,
		"scope":    map[string]any{"type": "chat", "chat_id": chatID},
	}, nil)
}

const maxMusicDownload = 20 << 20
const maxLocalMusicDownload = 4 << 30

func (c *apiClient) downloadFile(ctx context.Context, fileID, targetPath string) (int64, error) {
	var file TelegramFile
	if err := c.call(ctx, "getFile", map[string]any{"file_id": fileID}, &file); err != nil {
		return 0, err
	}
	if filepath.IsAbs(file.FilePath) {
		return c.linkLocalFile(file, targetPath)
	}
	if file.FileSize > maxMusicDownload {
		return 0, errors.New("Telegram Bot API не позволяет скачать файл больше 20 МБ")
	}
	target, err := os.OpenFile(targetPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	defer target.Close()
	parts := strings.Split(file.FilePath, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." || strings.Contains(part, "\\") {
			return 0, errors.New("Telegram вернул некорректный путь к файлу")
		}
		parts[i] = url.PathEscape(part)
	}
	requestURL := fmt.Sprintf("%s/file/bot%s/%s", c.baseURL, c.token, strings.Join(parts, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return 0, errors.New("не удалось подготовить загрузку файла")
	}
	client := &http.Client{Timeout: 5 * time.Minute, Transport: c.http.Transport}
	resp, err := client.Do(req)
	if err != nil {
		return 0, errors.New("не удалось скачать файл из Telegram")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("Telegram не отдал файл: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxMusicDownload {
		return 0, errors.New("файл превышает 20 МБ")
	}
	n, err := io.Copy(target, io.LimitReader(resp.Body, maxMusicDownload+1))
	if err != nil {
		return 0, errors.New("загрузка файла прервалась")
	}
	if n > maxMusicDownload || (file.FileSize > 0 && n != file.FileSize) || (resp.ContentLength >= 0 && n != resp.ContentLength) {
		return 0, errors.New("файл слишком большой или получен не полностью")
	}
	return n, nil
}

func (c *apiClient) linkLocalFile(file TelegramFile, targetPath string) (int64, error) {
	if c.macFilesPrefix == "" || c.routerFilesPrefix == "" {
		return 0, errors.New("локальный Telegram API требует настроенного пути к файлам на роутере")
	}
	relative, err := filepath.Rel(c.macFilesPrefix, file.FilePath)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return 0, errors.New("файл Telegram находится вне разрешённого каталога")
	}
	root, err := filepath.EvalSymlinks(c.routerFilesPrefix)
	if err != nil {
		return 0, errors.New("каталог файлов Telegram на роутере недоступен")
	}
	source, err := filepath.EvalSymlinks(filepath.Join(root, relative))
	if err != nil {
		return 0, errors.New("загруженный файл Telegram не виден на роутере")
	}
	verified, err := filepath.Rel(root, source)
	if err != nil || verified == ".." || strings.HasPrefix(verified, ".."+string(os.PathSeparator)) {
		return 0, errors.New("файл Telegram выходит за пределы разрешённого каталога")
	}
	info, err := os.Stat(source)
	if err != nil || !info.Mode().IsRegular() {
		return 0, errors.New("файл Telegram не найден на SSD")
	}
	if info.Size() > maxLocalMusicDownload || (file.FileSize > 0 && info.Size() != file.FileSize) {
		return 0, errors.New("файл Telegram слишком большой или ещё не полностью загружен")
	}
	if err := os.Link(source, targetPath); err == nil {
		return info.Size(), nil
	}
	input, err := os.Open(source)
	if err != nil {
		return 0, err
	}
	defer input.Close()
	output, err := os.OpenFile(targetPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	defer output.Close()
	n, err := io.Copy(output, io.LimitReader(input, maxLocalMusicDownload+1))
	if err != nil || n != info.Size() {
		return 0, errors.New("не удалось скопировать файл Telegram на SSD")
	}
	return n, nil
}

func (c *apiClient) sendStoredFile(ctx context.Context, chatID int64, method, field, path, caption string) error {
	file, err := os.Open(path)
	if err != nil {
		return errors.New("музыкальный файл больше не найден")
	}
	defer file.Close()
	reader, writer := io.Pipe()
	multipartWriter := multipart.NewWriter(writer)
	go func() {
		defer writer.Close()
		if err := multipartWriter.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
			_ = writer.CloseWithError(err)
			return
		}
		if err := multipartWriter.WriteField("caption", caption); err != nil {
			_ = writer.CloseWithError(err)
			return
		}
		part, err := multipartWriter.CreateFormFile(field, filepath.Base(path))
		if err != nil {
			_ = writer.CloseWithError(err)
			return
		}
		if _, err = io.Copy(part, file); err != nil {
			_ = writer.CloseWithError(err)
			return
		}
		if err = multipartWriter.Close(); err != nil {
			_ = writer.CloseWithError(err)
		}
	}()
	endpoint := fmt.Sprintf("%s/bot%s/%s", c.baseURL, c.token, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, reader)
	if err != nil {
		_ = reader.Close()
		return errors.New("не удалось подготовить отправку файла")
	}
	req.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	timeout := 5 * time.Minute
	if c.macFilesPrefix != "" {
		timeout = 30 * time.Minute
	}
	client := &http.Client{Timeout: timeout, Transport: c.http.Transport}
	c.sentMessagesMu.Lock()
	defer c.sentMessagesMu.Unlock()
	resp, err := client.Do(req)
	if err != nil {
		_ = reader.Close()
		return errors.New("не удалось отправить файл в Telegram")
	}
	defer resp.Body.Close()
	var result apiResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return errors.New("Telegram вернул некорректный ответ")
	}
	if resp.StatusCode != http.StatusOK || !result.OK {
		return fmt.Errorf("Telegram отклонил файл: %s", result.Description)
	}
	var message Message
	if len(result.Result) > 0 {
		if err := json.Unmarshal(result.Result, &message); err != nil {
			return errors.New("не удалось прочитать ответ Telegram после отправки файла")
		}
	}
	c.replaceSentMessagesLocked(ctx, chatID, message.ID)
	return nil
}
