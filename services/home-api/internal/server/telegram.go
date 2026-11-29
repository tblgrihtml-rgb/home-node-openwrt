package server

import (
	"net/http"
	"strconv"

	"homenode/services/home-api/internal/store"
)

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

type telegramAccessUser struct {
	TelegramID int64  `json:"telegram_id"`
	Username   string `json:"username"`
	Role       string `json:"role"`
	PairedAt   string `json:"paired_at"`
}

func telegramAccessUserFromRecord(record store.TelegramOwner, role string) telegramAccessUser {
	return telegramAccessUser{TelegramID: record.UserID, Username: record.Username, Role: role, PairedAt: record.PairedAt}
}

func (s *Server) telegramUsers(w http.ResponseWriter, r *http.Request) {
	owner, paired, err := s.store.TelegramOwner(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Не удалось прочитать владельца Telegram")
		return
	}
	viewers, err := s.store.TelegramViewers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Не удалось прочитать пользователей Telegram")
		return
	}
	var ownerResult *telegramAccessUser
	if paired {
		value := telegramAccessUserFromRecord(owner, "owner")
		ownerResult = &value
	}
	viewerResults := make([]telegramAccessUser, 0, len(viewers))
	for _, viewer := range viewers {
		viewerResults = append(viewerResults, telegramAccessUserFromRecord(viewer, "viewer"))
	}
	writeJSON(w, http.StatusOK, map[string]any{"owner": ownerResult, "viewers": viewerResults})
}

func (s *Server) telegramInvite(w http.ResponseWriter, r *http.Request) {
	if s.telegram == nil {
		writeError(w, http.StatusServiceUnavailable, "Telegram-бот недоступен")
		return
	}
	invite, err := s.telegram.NewViewerInvite(r.Context())
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, invite)
}

func (s *Server) telegramRevokeUser(w http.ResponseWriter, r *http.Request) {
	userID, err := strconv.ParseInt(r.PathValue("telegramID"), 10, 64)
	if err != nil || userID <= 0 {
		writeError(w, http.StatusBadRequest, "Некорректный Telegram ID")
		return
	}
	if s.telegram == nil {
		writeError(w, http.StatusServiceUnavailable, "Telegram-бот недоступен")
		return
	}
	revoked, err := s.telegram.RevokeViewer(r.Context(), userID)
	if err != nil {
		s.logger.Error("revoke Telegram viewer from web UI", "error", err)
		writeError(w, http.StatusInternalServerError, "Не удалось отозвать доступ")
		return
	}
	if !revoked {
		writeError(w, http.StatusNotFound, "Ограниченный пользователь не найден")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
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
