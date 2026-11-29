package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"
)

const adblockSocketPath = "/var/run/homenode-adblock.sock"

type adblockState struct {
	Enabled bool `json:"enabled"`
}

func (s *Server) adblockSetting(w http.ResponseWriter, r *http.Request) {
	var body io.Reader
	if r.Method == http.MethodPut {
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if !decodeJSON(w, r, &input) || input.Enabled == nil {
			writeError(w, http.StatusBadRequest, "Укажите enabled: true или false")
			return
		}
		payload, err := json.Marshal(input)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Не удалось подготовить настройку")
			return
		}
		body = bytes.NewReader(payload)
	}

	method := http.MethodGet
	endpoint := "status"
	if r.Method == http.MethodPut {
		method = http.MethodPost
		endpoint = "set"
	}
	request, err := http.NewRequestWithContext(r.Context(), method, "http://homenode-adblock/"+endpoint, body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Не удалось обратиться к настройке Adblock")
		return
	}
	client := &http.Client{
		Timeout: 25 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", adblockSocketPath)
		}},
	}
	response, err := client.Do(request)
	if err != nil {
		s.logger.Warn("Adblock control unavailable", "error", err)
		writeError(w, http.StatusServiceUnavailable, "Управление Adblock недоступно на роутере")
		return
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, "Роутер не смог изменить состояние Adblock")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, response.Body)
}
