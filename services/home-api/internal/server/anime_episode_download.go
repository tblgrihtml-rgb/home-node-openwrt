package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"homenode/services/home-api/internal/aniliberty"
	"homenode/services/home-api/internal/transmission"
)

var episodeNumberInName = regexp.MustCompile(`\[(\d+(?:\.\d+)?)\]`)

// selectEpisodeFile requires one unambiguous video file before any payload is started.
func selectEpisodeFile(files []transmission.TorrentFile, ordinal float64) ([]int, []int, error) {
	if len(files) == 0 {
		return nil, nil, errors.New("В торренте нет списка файлов")
	}
	wanted := make([]int, 0, 1)
	unwanted := make([]int, 0, len(files)-1)
	for index, file := range files {
		name := path.Base(strings.ReplaceAll(file.Name, "\\", "/"))
		ext := strings.ToLower(path.Ext(name))
		video := ext == ".mkv" || ext == ".mp4" || ext == ".avi" || ext == ".webm" || ext == ".m4v"
		if !video {
			unwanted = append(unwanted, index)
			continue
		}
		numbers := episodeNumberInName.FindAllStringSubmatch(name, -1)
		if len(numbers) != 1 {
			unwanted = append(unwanted, index)
			continue
		}
		number, err := strconv.ParseFloat(numbers[0][1], 64)
		if err == nil && number == ordinal {
			wanted = append(wanted, index)
		} else {
			unwanted = append(unwanted, index)
		}
	}
	if len(wanted) != 1 {
		return nil, nil, fmt.Errorf("Не удалось однозначно выбрать серию %s: найдено видеофайлов %d", strconv.FormatFloat(ordinal, 'f', -1, 64), len(wanted))
	}
	return wanted, unwanted, nil
}

func (s *Server) addSelectedAnimeEpisode(ctx context.Context, torrent aniliberty.Torrent, expectedHash string, ordinal float64) (result map[string]any, status int, err error) {
	data, err := s.anime.TorrentFile(ctx, torrent.ID)
	if err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("Не удалось получить .torrent AniLiberty: %w", err)
	}
	result, err = s.transmission.AddTorrentPaused(ctx, data, s.cfg.AnimeDownloadDir)
	if err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("Не удалось добавить торрент в паузе: %w", err)
	}
	if _, duplicate := result["torrent-duplicate"]; duplicate {
		return nil, http.StatusConflict, errors.New("Эта раздача уже есть в загрузках. Настройки существующего торрента не изменены")
	}
	id, ok := addedTorrentID(result)
	if !ok {
		return nil, http.StatusBadGateway, errors.New("Transmission не вернул ID нового торрента")
	}
	started := false
	defer func() {
		if started {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if cleanupErr := s.transmission.Remove(cleanupCtx, id, false); cleanupErr != nil {
			s.logger.Warn("remove rejected paused anime torrent", "torrent_id", id, "error", cleanupErr)
		}
	}()
	if !s.transmissionResultMatchesHash(ctx, result, expectedHash) {
		return nil, http.StatusConflict, errors.New("Хеш .torrent не совпадает с выбранной раздачей; загрузка отменена")
	}
	layout, err := s.transmission.Layout(ctx, id)
	if err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("Не удалось получить список файлов торрента: %w", err)
	}
	if layout.MetadataPercentComplete < 1 {
		return nil, http.StatusBadGateway, errors.New("Transmission не получил содержимое .torrent до запуска")
	}
	wanted, unwanted, err := selectEpisodeFile(layout.Files, ordinal)
	if err != nil {
		return nil, http.StatusConflict, err
	}
	if err := s.transmission.SelectFiles(ctx, id, wanted, unwanted); err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("Не удалось выбрать файлы торрента: %w", err)
	}
	if err := s.transmission.Start(ctx, id); err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("Не удалось запустить выбранную серию: %w", err)
	}
	started = true
	return result, http.StatusAccepted, nil
}
