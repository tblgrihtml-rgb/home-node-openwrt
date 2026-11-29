package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

type Event struct {
	ID        int64  `json:"id"`
	Source    string `json:"source"`
	Action    string `json:"action"`
	ItemID    string `json:"item_id"`
	Title     string `json:"title"`
	CreatedAt string `json:"created_at"`
}

type MediaTitle struct {
	Folder    string `json:"folder"`
	Title     string `json:"title"`
	PosterURL string `json:"poster_url"`
	Source    string `json:"source"`
	ReleaseID int64  `json:"release_id"`
}

type TelegramOwner struct {
	UserID   int64  `json:"user_id"`
	ChatID   int64  `json:"chat_id"`
	Username string `json:"username"`
	PairedAt string `json:"paired_at"`
}

type TelegramDownloadState struct {
	PercentDone float64
	Error       int
	ErrorString string
}

type TelegramAnimeEpisodeState struct {
	ReleaseID   int64
	EpisodeID   string
	Ordinal     float64
	Name        string
	TorrentID   int64
	TorrentHash string
}

type TelegramAnimeOffer struct {
	ID        int64
	ReleaseID int64
	EpisodeID string
	Ordinal   float64
	Name      string
	Title     string
	Options   string
	Status    string
}

type TelegramMusicTrack struct {
	ID           int64
	FileUniqueID string
	FileID       string
	FileKind     string
	Path         string
	Title        string
	Artist       string
	Album        string
	Size         int64
	ImportedAt   string
}

type WatchProgress struct {
	Path            string  `json:"path"`
	Title           string  `json:"title"`
	Category        string  `json:"category"`
	PositionSeconds float64 `json:"position_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
	Completed       bool    `json:"completed"`
	UpdatedAt       string  `json:"updated_at"`
}

type MangaProgress struct {
	Path      string `json:"path"`
	Page      int    `json:"page"`
	PageCount int    `json:"page_count"`
	UpdatedAt string `json:"updated_at"`
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		PRAGMA journal_mode=WAL;
		PRAGMA busy_timeout=5000;
		CREATE TABLE IF NOT EXISTS events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			source TEXT NOT NULL,
			action TEXT NOT NULL,
			item_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_events_created_at ON events(created_at DESC);
		CREATE TABLE IF NOT EXISTS media_titles (
			folder TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			poster_url TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL DEFAULT '',
			release_id INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS telegram_owner (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			user_id INTEGER NOT NULL,
			chat_id INTEGER NOT NULL,
			username TEXT NOT NULL DEFAULT '',
			paired_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS telegram_viewers (
			user_id INTEGER PRIMARY KEY,
			chat_id INTEGER NOT NULL UNIQUE,
			username TEXT NOT NULL DEFAULT '',
			paired_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS telegram_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS telegram_download_state (
			torrent_id INTEGER PRIMARY KEY,
			percent_done REAL NOT NULL DEFAULT 0,
			error_string TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS telegram_anime_episode_state (
			release_id INTEGER PRIMARY KEY,
			episode_id TEXT NOT NULL DEFAULT '',
			ordinal REAL NOT NULL DEFAULT 0,
			name TEXT NOT NULL DEFAULT '',
			torrent_id INTEGER NOT NULL DEFAULT 0,
			torrent_hash TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS telegram_anime_offers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			release_id INTEGER NOT NULL,
			episode_id TEXT NOT NULL,
			ordinal REAL NOT NULL,
			name TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			options TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			updated_at TEXT NOT NULL,
			UNIQUE(release_id, episode_id)
		);
		CREATE TABLE IF NOT EXISTS telegram_music_tracks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			file_unique_id TEXT NOT NULL UNIQUE,
			file_id TEXT NOT NULL,
			file_kind TEXT NOT NULL,
			path TEXT NOT NULL,
			title TEXT NOT NULL,
			artist TEXT NOT NULL,
			album TEXT NOT NULL,
			size INTEGER NOT NULL,
			imported_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_telegram_music_imported_at ON telegram_music_tracks(imported_at DESC, id DESC);
		CREATE TABLE IF NOT EXISTS watch_progress (
			path TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			category TEXT NOT NULL DEFAULT '',
			position_seconds REAL NOT NULL DEFAULT 0,
			duration_seconds REAL NOT NULL DEFAULT 0,
			completed INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_watch_progress_updated_at ON watch_progress(updated_at DESC);
		CREATE TABLE IF NOT EXISTS manga_progress (
			path TEXT PRIMARY KEY,
			page INTEGER NOT NULL DEFAULT 0,
			page_count INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_manga_progress_updated_at ON manga_progress(updated_at DESC);
	`); err != nil {
		db.Close()
		return nil, err
	}
	// Additive migration for databases created before error types were stored.
	rows, err := db.Query(`PRAGMA table_info(telegram_download_state)`)
	if err != nil {
		db.Close()
		return nil, err
	}
	hasErrorCode := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notnull, &defaultValue, &pk); err != nil {
			rows.Close()
			db.Close()
			return nil, err
		}
		if name == "error_code" {
			hasErrorCode = true
		}
	}
	if err := rows.Close(); err != nil {
		db.Close()
		return nil, err
	}
	if !hasErrorCode {
		if _, err := db.Exec(`ALTER TABLE telegram_download_state ADD COLUMN error_code INTEGER NOT NULL DEFAULT 0`); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err := ensureColumn(db, "telegram_anime_episode_state", "torrent_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureColumn(db, "telegram_anime_episode_state", "torrent_hash", "TEXT NOT NULL DEFAULT ''"); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func ensureColumn(db *sql.DB, table, column, definition string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notnull, &defaultValue, &pk); err != nil {
			return err
		}
		if name == column {
			return rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + definition)
	return err
}

func (s *Store) TelegramAnimeEpisode(ctx context.Context, releaseID int64) (TelegramAnimeEpisodeState, bool, error) {
	var state TelegramAnimeEpisodeState
	err := s.db.QueryRowContext(ctx, `SELECT release_id, episode_id, ordinal, name, torrent_id, torrent_hash FROM telegram_anime_episode_state WHERE release_id = ?`, releaseID).
		Scan(&state.ReleaseID, &state.EpisodeID, &state.Ordinal, &state.Name, &state.TorrentID, &state.TorrentHash)
	if err == sql.ErrNoRows {
		return TelegramAnimeEpisodeState{}, false, nil
	}
	return state, err == nil, err
}

func (s *Store) SetTelegramAnimeEpisode(ctx context.Context, state TelegramAnimeEpisodeState) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telegram_anime_episode_state(release_id, episode_id, ordinal, name, torrent_id, torrent_hash, updated_at)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(release_id) DO UPDATE SET
			episode_id=excluded.episode_id, ordinal=excluded.ordinal, name=excluded.name,
			torrent_id=excluded.torrent_id, torrent_hash=excluded.torrent_hash, updated_at=excluded.updated_at`,
		state.ReleaseID, state.EpisodeID, state.Ordinal, state.Name, state.TorrentID, state.TorrentHash, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) CreateTelegramAnimeOffer(ctx context.Context, offer TelegramAnimeOffer) (TelegramAnimeOffer, error) {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telegram_anime_offers(release_id, episode_id, ordinal, name, title, options, status, updated_at)
		VALUES(?,?,?,?,?,?,'pending',?) ON CONFLICT(release_id, episode_id) DO UPDATE SET
			ordinal=excluded.ordinal, name=excluded.name, title=excluded.title, options=excluded.options,
			status='pending', updated_at=excluded.updated_at
			WHERE telegram_anime_offers.status IN ('pending','waiting')`,
		offer.ReleaseID, offer.EpisodeID, offer.Ordinal, offer.Name, offer.Title, offer.Options, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return TelegramAnimeOffer{}, err
	}
	return s.TelegramAnimeOffer(ctx, offer.ReleaseID, offer.EpisodeID)
}

func (s *Store) TelegramAnimeOfferByID(ctx context.Context, id int64) (TelegramAnimeOffer, error) {
	var offer TelegramAnimeOffer
	err := s.db.QueryRowContext(ctx, `SELECT id, release_id, episode_id, ordinal, name, title, options, status FROM telegram_anime_offers WHERE id=?`, id).
		Scan(&offer.ID, &offer.ReleaseID, &offer.EpisodeID, &offer.Ordinal, &offer.Name, &offer.Title, &offer.Options, &offer.Status)
	return offer, err
}

func (s *Store) TelegramAnimeOffer(ctx context.Context, releaseID int64, episodeID string) (TelegramAnimeOffer, error) {
	var offer TelegramAnimeOffer
	err := s.db.QueryRowContext(ctx, `SELECT id, release_id, episode_id, ordinal, name, title, options, status FROM telegram_anime_offers WHERE release_id=? AND episode_id=?`, releaseID, episodeID).
		Scan(&offer.ID, &offer.ReleaseID, &offer.EpisodeID, &offer.Ordinal, &offer.Name, &offer.Title, &offer.Options, &offer.Status)
	return offer, err
}

func (s *Store) SetTelegramAnimeOfferStatus(ctx context.Context, id int64, status string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE telegram_anime_offers SET status=?, updated_at=? WHERE id=?`, status, time.Now().UTC().Format(time.RFC3339), id)
	return err
}

func (s *Store) TelegramAnimeWatcherEnabled(ctx context.Context) (bool, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM telegram_state WHERE key = 'anime_episode_watcher_enabled'`).Scan(&value)
	if err == sql.ErrNoRows {
		return true, nil // Preserve the existing default until the owner changes it.
	}
	if err != nil {
		return false, err
	}
	return value == "true", nil
}

func (s *Store) SetTelegramAnimeWatcherEnabled(ctx context.Context, enabled bool) error {
	value := "false"
	if enabled {
		value = "true"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telegram_state(key, value) VALUES('anime_episode_watcher_enabled', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, value)
	return err
}

func (s *Store) TelegramOwner(ctx context.Context) (TelegramOwner, bool, error) {
	var owner TelegramOwner
	err := s.db.QueryRowContext(ctx, `SELECT user_id, chat_id, username, paired_at FROM telegram_owner WHERE id = 1`).
		Scan(&owner.UserID, &owner.ChatID, &owner.Username, &owner.PairedAt)
	if err == sql.ErrNoRows {
		return TelegramOwner{}, false, nil
	}
	return owner, err == nil, err
}

func (s *Store) SetTelegramOwner(ctx context.Context, owner TelegramOwner) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO telegram_owner(id, user_id, chat_id, username, paired_at)
		VALUES(1, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			user_id=excluded.user_id,
			chat_id=excluded.chat_id,
			username=excluded.username,
			paired_at=excluded.paired_at`,
		owner.UserID, owner.ChatID, owner.Username, owner.PairedAt)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_viewers WHERE user_id = ?`, owner.UserID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ClearTelegramOwner(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_owner WHERE id = 1`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_viewers`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) TelegramViewer(ctx context.Context, userID, chatID int64) (TelegramOwner, bool, error) {
	var viewer TelegramOwner
	err := s.db.QueryRowContext(ctx, `SELECT user_id, chat_id, username, paired_at FROM telegram_viewers WHERE user_id = ? AND chat_id = ?`, userID, chatID).
		Scan(&viewer.UserID, &viewer.ChatID, &viewer.Username, &viewer.PairedAt)
	if err == sql.ErrNoRows {
		return TelegramOwner{}, false, nil
	}
	return viewer, err == nil, err
}

func (s *Store) SetTelegramViewer(ctx context.Context, viewer TelegramOwner) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telegram_viewers(user_id, chat_id, username, paired_at) VALUES(?,?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET chat_id=excluded.chat_id, username=excluded.username, paired_at=excluded.paired_at`,
		viewer.UserID, viewer.ChatID, viewer.Username, viewer.PairedAt)
	return err
}

func (s *Store) TelegramViewers(ctx context.Context) ([]TelegramOwner, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id, chat_id, username, paired_at FROM telegram_viewers ORDER BY paired_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	viewers := make([]TelegramOwner, 0)
	for rows.Next() {
		var viewer TelegramOwner
		if err := rows.Scan(&viewer.UserID, &viewer.ChatID, &viewer.Username, &viewer.PairedAt); err != nil {
			return nil, err
		}
		viewers = append(viewers, viewer)
	}
	return viewers, rows.Err()
}

func (s *Store) DeleteTelegramViewer(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM telegram_viewers WHERE user_id = ?`, userID)
	return err
}

func (s *Store) TelegramOffset(ctx context.Context) (int64, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM telegram_state WHERE key = 'update_offset'`).Scan(&value)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(value, 10, 64)
}

func (s *Store) SetTelegramOffset(ctx context.Context, offset int64) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telegram_state(key, value) VALUES('update_offset', ?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, strconv.FormatInt(offset, 10))
	return err
}

func (s *Store) TelegramDownloadStates(ctx context.Context) (map[int64]TelegramDownloadState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT torrent_id, percent_done, error_code, error_string FROM telegram_download_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[int64]TelegramDownloadState)
	for rows.Next() {
		var id int64
		var state TelegramDownloadState
		if err := rows.Scan(&id, &state.PercentDone, &state.Error, &state.ErrorString); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}

func (s *Store) SetTelegramDownloadState(ctx context.Context, torrentID int64, state TelegramDownloadState) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO telegram_download_state(torrent_id, percent_done, error_code, error_string, updated_at)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(torrent_id) DO UPDATE SET
			percent_done=excluded.percent_done,
			error_code=excluded.error_code,
			error_string=excluded.error_string,
			updated_at=excluded.updated_at`,
		torrentID, state.PercentDone, state.Error, state.ErrorString, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) TelegramMusicByUniqueID(ctx context.Context, uniqueID string) (TelegramMusicTrack, bool, error) {
	var item TelegramMusicTrack
	err := s.db.QueryRowContext(ctx, `SELECT id, file_unique_id, file_id, file_kind, path, title, artist, album, size, imported_at FROM telegram_music_tracks WHERE file_unique_id = ?`, uniqueID).
		Scan(&item.ID, &item.FileUniqueID, &item.FileID, &item.FileKind, &item.Path, &item.Title, &item.Artist, &item.Album, &item.Size, &item.ImportedAt)
	if err == sql.ErrNoRows {
		return TelegramMusicTrack{}, false, nil
	}
	return item, err == nil, err
}

func (s *Store) TelegramMusicByID(ctx context.Context, id int64) (TelegramMusicTrack, bool, error) {
	var item TelegramMusicTrack
	err := s.db.QueryRowContext(ctx, `SELECT id, file_unique_id, file_id, file_kind, path, title, artist, album, size, imported_at FROM telegram_music_tracks WHERE id = ?`, id).
		Scan(&item.ID, &item.FileUniqueID, &item.FileID, &item.FileKind, &item.Path, &item.Title, &item.Artist, &item.Album, &item.Size, &item.ImportedAt)
	if err == sql.ErrNoRows {
		return TelegramMusicTrack{}, false, nil
	}
	return item, err == nil, err
}

func (s *Store) TelegramMusicTracks(ctx context.Context, limit, offset int) ([]TelegramMusicTrack, error) {
	if limit < 1 || limit > 50 || offset < 0 {
		return nil, fmt.Errorf("invalid music page")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, file_unique_id, file_id, file_kind, path, title, artist, album, size, imported_at FROM telegram_music_tracks ORDER BY imported_at DESC, id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]TelegramMusicTrack, 0, limit)
	for rows.Next() {
		var item TelegramMusicTrack
		if err := rows.Scan(&item.ID, &item.FileUniqueID, &item.FileID, &item.FileKind, &item.Path, &item.Title, &item.Artist, &item.Album, &item.Size, &item.ImportedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) UpsertTelegramMusicTrack(ctx context.Context, item TelegramMusicTrack) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO telegram_music_tracks(file_unique_id, file_id, file_kind, path, title, artist, album, size, imported_at)
		VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(file_unique_id) DO UPDATE SET file_id=excluded.file_id, file_kind=excluded.file_kind`,
		item.FileUniqueID, item.FileID, item.FileKind, item.Path, item.Title, item.Artist, item.Album, item.Size, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) MediaTitle(ctx context.Context, folder string) (MediaTitle, bool, error) {
	var item MediaTitle
	err := s.db.QueryRowContext(ctx, `SELECT folder, title, poster_url, source, release_id FROM media_titles WHERE folder = ?`, folder).
		Scan(&item.Folder, &item.Title, &item.PosterURL, &item.Source, &item.ReleaseID)
	if err == sql.ErrNoRows {
		return MediaTitle{}, false, nil
	}
	return item, err == nil, err
}

func (s *Store) UpsertMediaTitle(ctx context.Context, item MediaTitle) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO media_titles(folder, title, poster_url, source, release_id, updated_at)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(folder) DO UPDATE SET
			title=excluded.title,
			poster_url=excluded.poster_url,
			source=excluded.source,
			release_id=excluded.release_id,
			updated_at=excluded.updated_at`,
		item.Folder, item.Title, item.PosterURL, item.Source, item.ReleaseID, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) SetWatchProgress(ctx context.Context, progress WatchProgress) error {
	updatedAt := progress.UpdatedAt
	if updatedAt == "" {
		updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO watch_progress(path, title, category, position_seconds, duration_seconds, completed, updated_at)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET
			title=excluded.title,
			category=excluded.category,
			position_seconds=excluded.position_seconds,
			duration_seconds=excluded.duration_seconds,
			completed=excluded.completed,
			updated_at=excluded.updated_at`,
		progress.Path, progress.Title, progress.Category, progress.PositionSeconds, progress.DurationSeconds, progress.Completed, updatedAt)
	return err
}

func (s *Store) RecentWatchProgress(ctx context.Context, limit int) ([]WatchProgress, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT path, title, category, position_seconds, duration_seconds, completed, updated_at
		FROM watch_progress
		ORDER BY updated_at DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]WatchProgress, 0, limit)
	for rows.Next() {
		var item WatchProgress
		if err := rows.Scan(&item.Path, &item.Title, &item.Category, &item.PositionSeconds, &item.DurationSeconds, &item.Completed, &item.UpdatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) SetMangaProgress(ctx context.Context, progress MangaProgress) error {
	updatedAt := progress.UpdatedAt
	if updatedAt == "" {
		updatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO manga_progress(path, page, page_count, updated_at) VALUES(?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET page=excluded.page, page_count=excluded.page_count, updated_at=excluded.updated_at`,
		progress.Path, progress.Page, progress.PageCount, updatedAt)
	return err
}

func (s *Store) MangaProgresses(ctx context.Context) (map[string]MangaProgress, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, page, page_count, updated_at FROM manga_progress`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make(map[string]MangaProgress)
	for rows.Next() {
		var item MangaProgress
		if err := rows.Scan(&item.Path, &item.Page, &item.PageCount, &item.UpdatedAt); err != nil {
			return nil, err
		}
		items[item.Path] = item
	}
	return items, rows.Err()
}

func (s *Store) Close() error { return s.db.Close() }

// Backup creates a consistent SQLite copy while the application remains online.
func (s *Store) Backup(ctx context.Context, destination string) error {
	quoted := strings.ReplaceAll(destination, "'", "''")
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", quoted))
	return err
}

func (s *Store) QuickCheck(ctx context.Context) (string, error) {
	var result string
	err := s.db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result)
	return result, err
}

func (s *Store) Log(ctx context.Context, source, action, itemID, title string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO events(source, action, item_id, title, created_at) VALUES(?,?,?,?,?)`,
		source, action, itemID, title, time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) Recent(ctx context.Context, limit int) ([]Event, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, source, action, item_id, title, created_at FROM events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]Event, 0, limit)
	for rows.Next() {
		var event Event
		if err := rows.Scan(&event.ID, &event.Source, &event.Action, &event.ItemID, &event.Title, &event.CreatedAt); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}
