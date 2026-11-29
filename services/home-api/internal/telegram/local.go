package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"homenode/services/home-api/internal/aniliberty"
	"homenode/services/home-api/internal/rutracker"
	"homenode/services/home-api/internal/transmission"
)

type localClient struct {
	baseURL string
	user    string
	pass    string
	http    *http.Client
}

type libraryFile struct {
	Name string `json:"name"`
}

type libraryTitle struct {
	Title     string        `json:"title"`
	Category  string        `json:"category"`
	FileCount int           `json:"file_count"`
	Size      int64         `json:"size"`
	ReleaseID int64         `json:"release_id"`
	Files     []libraryFile `json:"files"`
}

type mediaDiskStatus struct {
	DiskTotal int64 `json:"disk_total"`
	DiskFree  int64 `json:"disk_free"`
}

func newLocalClient(baseURL, user, pass string) *localClient {
	return &localClient{baseURL: baseURL, user: user, pass: pass, http: &http.Client{Timeout: 25 * time.Second}}
}

func (c *localClient) request(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.user, c.pass)
	req.Header.Set("X-HomeNode-Request", "1")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return errors.New("Home Node API недоступен")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiError struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&apiError)
		if apiError.Error == "" {
			apiError.Error = fmt.Sprintf("Home Node HTTP %d", resp.StatusCode)
		}
		return errors.New(apiError.Error)
	}
	if output != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(output)
	}
	return nil
}

func (c *localClient) searchAnime(ctx context.Context, query string) ([]aniliberty.Release, error) {
	var response aniliberty.CatalogResponse
	err := c.request(ctx, http.MethodGet, "/api/anime/catalog?q="+url.QueryEscape(query)+"&sorting=RATING_DESC", nil, &response)
	return response.Data, err
}

func (c *localClient) searchTracker(ctx context.Context, query string) ([]rutracker.Result, error) {
	var items []rutracker.Result
	err := c.request(ctx, http.MethodGet, "/api/tracker/search?q="+url.QueryEscape(query), nil, &items)
	return items, err
}

func (c *localClient) animeTorrents(ctx context.Context, releaseID int64) ([]aniliberty.Torrent, error) {
	var items []aniliberty.Torrent
	err := c.request(ctx, http.MethodGet, "/api/anime/"+strconv.FormatInt(releaseID, 10)+"/torrents", nil, &items)
	return items, err
}

func (c *localClient) animeRelease(ctx context.Context, releaseID int64) (aniliberty.ReleaseDetails, error) {
	var item aniliberty.ReleaseDetails
	err := c.request(ctx, http.MethodGet, "/api/anime/"+strconv.FormatInt(releaseID, 10), nil, &item)
	return item, err
}

func (c *localClient) downloadAnime(ctx context.Context, releaseID, torrentID int64, title, expectedHash string, episodeOrdinal float64) error {
	return c.request(ctx, http.MethodPost, "/api/anime/download", map[string]any{
		"release_id": releaseID, "torrent_id": torrentID, "title": title,
		"expected_hash": expectedHash, "episode_ordinal": episodeOrdinal,
	}, nil)
}

func (c *localClient) downloadTracker(ctx context.Context, topicID int64, title string) error {
	return c.request(ctx, http.MethodPost, "/api/tracker/download", map[string]any{
		"topic_id": topicID, "title": title,
	}, nil)
}

func (c *localClient) addMagnet(ctx context.Context, magnet string) error {
	return c.request(ctx, http.MethodPost, "/api/downloads/add", map[string]any{
		"magnet": magnet, "category": "movies",
	}, nil)
}

func (c *localClient) addTorrentFile(ctx context.Context, path, title string) error {
	file, err := os.Open(path)
	if err != nil {
		return errors.New("не удалось открыть файл торрента")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 8<<20 {
		return errors.New("файл торрента пуст или превышает лимит 8 МБ")
	}
	filename := filepath.Base(path)
	pipeReader, pipeWriter := io.Pipe()
	multipartWriter := multipart.NewWriter(pipeWriter)
	go func() {
		part, createErr := multipartWriter.CreateFormFile("torrent", filename)
		if createErr == nil {
			_, createErr = io.Copy(part, file)
		}
		if createErr == nil {
			createErr = multipartWriter.WriteField("category", "movies")
		}
		if createErr == nil && title != "" {
			createErr = multipartWriter.WriteField("title", title)
		}
		if createErr == nil {
			createErr = multipartWriter.Close()
		}
		_ = pipeWriter.CloseWithError(createErr)
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/downloads/add", pipeReader)
	if err != nil {
		_ = pipeReader.Close()
		return err
	}
	req.SetBasicAuth(c.user, c.pass)
	req.Header.Set("X-HomeNode-Request", "1")
	req.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		_ = pipeReader.CloseWithError(err)
		return errors.New("Home Node API недоступен")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiError struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&apiError)
		if apiError.Error == "" {
			apiError.Error = fmt.Sprintf("Home Node HTTP %d", resp.StatusCode)
		}
		return errors.New(apiError.Error)
	}
	return nil
}

func (c *localClient) downloads(ctx context.Context) ([]transmission.Torrent, error) {
	var items []transmission.Torrent
	err := c.request(ctx, http.MethodGet, "/api/downloads", nil, &items)
	return items, err
}

func (c *localClient) control(ctx context.Context, id int64, action string) error {
	method := http.MethodPost
	path := "/api/downloads/" + strconv.FormatInt(id, 10) + "/" + action
	if action == "remove" {
		method, path = http.MethodDelete, "/api/downloads/"+strconv.FormatInt(id, 10)
	}
	if action == "remove-data" {
		method, path = http.MethodDelete, "/api/downloads/"+strconv.FormatInt(id, 10)+"/data"
	}
	return c.request(ctx, method, path, nil, nil)
}

func (c *localClient) library(ctx context.Context) ([]libraryTitle, error) {
	var items []libraryTitle
	err := c.request(ctx, http.MethodGet, "/api/library", nil, &items)
	return items, err
}

func (c *localClient) diskStatus(ctx context.Context) (mediaDiskStatus, error) {
	var status mediaDiskStatus
	err := c.request(ctx, http.MethodGet, "/api/status", nil, &status)
	return status, err
}
