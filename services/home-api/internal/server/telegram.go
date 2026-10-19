package server

import "net/http"

func (s *Server) animeWatcherSetting(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut {
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if !decodeJSON(w, r, &input) || input.Enabled == nil {
			writeError(w, http.StatusBadRequest, "Укажите enabled: true или false")
			return
		}
		if err := s.store.SetTelegramAnimeWatcherEnabled(r.Context(), *input.Enabled); err != nil {
			writeError(w, http.StatusInternalServerError, "Не удалось сохранить настройку")
			return
		}
	}
	enabled, err := s.store.TelegramAnimeWatcherEnabled(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Не удалось прочитать настройку")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"enabled": enabled})
}

func (s *Server) telegramStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.telegram.Status(r.Context()))
}

func (s *Server) telegramPairing(w http.ResponseWriter, r *http.Request) {
	pairing, err := s.telegram.CreatePairingCode(r.Context())
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, pairing)
}

func (s *Server) telegramUnpair(w http.ResponseWriter, r *http.Request) {
	if err := s.telegram.Unpair(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "Не удалось отключить Telegram")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) telegramTest(w http.ResponseWriter, r *http.Request) {
	if err := s.telegram.SendTestMessage(r.Context()); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})
}

func (s *Server) telegramReport(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Message string `json:"message"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	if err := s.telegram.SendReport(r.Context(), input.Message); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})
}
