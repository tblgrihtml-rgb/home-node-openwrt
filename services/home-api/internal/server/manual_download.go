package server

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
)

const maxManualTorrentSize = 8 << 20

// addManualDownload accepts a magnet link as JSON or a .torrent file as multipart.
// Requests are authenticated and pass through the standard mutation-header check.
func (s *Server) addManualDownload(w http.ResponseWriter, r *http.Request) {
	var category, title, magnet string
	var torrent []byte
	switch {
	case strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json"):
		var input struct {
			Magnet   string `json:"magnet"`
			Category string `json:"category"`
			Title    string `json:"title"`
		}
		if !decodeJSON(w, r, &input) {
			return
		}
		magnet, category, title = strings.TrimSpace(input.Magnet), input.Category, input.Title
		if magnet == "" {
			writeError(w, http.StatusBadRequest, "Укажите magnet-ссылку")
			return
		}
	case strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data"):
		r.Body = http.MaxBytesReader(w, r.Body, maxManualTorrentSize+(1<<20))
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			writeError(w, http.StatusBadRequest, "Не удалось прочитать файл торрента или он слишком большой")
			return
		}
		category, title = r.FormValue("category"), r.FormValue("title")
		file, header, err := r.FormFile("torrent")
		if err != nil {
			writeError(w, http.StatusBadRequest, "Прикрепите файл .torrent")
			return
		}
		defer file.Close()
		if !strings.EqualFold(filepath.Ext(header.Filename), ".torrent") {
			writeError(w, http.StatusBadRequest, "Поддерживаются только файлы .torrent")
			return
		}
		if header.Size > maxManualTorrentSize {
			writeError(w, http.StatusRequestEntityTooLarge, "Файл торрента больше 8 МБ")
			return
		}
		torrent, err = io.ReadAll(io.LimitReader(file, maxManualTorrentSize+1))
		if err != nil || len(torrent) > maxManualTorrentSize {
			writeError(w, http.StatusRequestEntityTooLarge, "Файл торрента больше 8 МБ или прочитан не полностью")
			return
		}
		if len(torrent) == 0 {
			writeError(w, http.StatusBadRequest, "Файл торрента пуст")
			return
		}
		if title == "" {
			title = strings.TrimSuffix(filepath.Base(header.Filename), filepath.Ext(header.Filename))
		}
	default:
		writeError(w, http.StatusUnsupportedMediaType, "Отправьте magnet-ссылку или файл .torrent")
		return
	}

	downloadDir, err := s.manualDownloadDir(category)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var result map[string]any
	if magnet != "" {
		result, err = s.transmission.AddMagnet(r.Context(), magnet, downloadDir)
	} else {
		result, err = s.transmission.AddTorrent(r.Context(), torrent, downloadDir)
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "Transmission не принял загрузку")
		return
	}
	s.trackNewDownload(r.Context(), result)
	s.organizeTorrent(result, title, downloadDir)
	_ = s.store.Log(r.Context(), "transmission", "manual-download", "", title)
	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) manualDownloadDir(category string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "", "movies", "movie":
		return s.cfg.MovieDownloadDir, nil
	case "anime":
		return s.cfg.AnimeDownloadDir, nil
	case "music":
		return s.cfg.MusicDownloadDir, nil
	default:
		return "", errors.New("выберите категорию: фильмы, аниме или музыка")
	}
}
