package handlers

import (
	"context"
	"net/http"
)

// ConversationStarter opens a person's conversation.
type ConversationStarter interface {
	Start(ctx context.Context, userID, timezone, channel string) error
}

// ConversationHandler handles starting a conversation. It is registered only
// when conversations are enabled, so a disabled deployment answers 404.
type ConversationHandler struct {
	starter ConversationStarter
}

// NewConversationHandler creates a conversation handler.
func NewConversationHandler(starter ConversationStarter) *ConversationHandler {
	return &ConversationHandler{starter: starter}
}

// RegisterRoutes registers conversation routes on mux.
func (h *ConversationHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/conversations/start", h.Start)
}

type startConversationRequest struct {
	Timezone string `json:"timezone"`
	Channel  string `json:"channel"`
}

// Start opens the caller's conversation and sends the welcome once.
func (h *ConversationHandler) Start(w http.ResponseWriter, r *http.Request) {
	uid, ok := requireUser(w, r)
	if !ok {
		return
	}
	var req startConversationRequest
	if !decodeBody(w, r, &req, true) {
		return
	}
	if err := h.starter.Start(r.Context(), uid, req.Timezone, req.Channel); err != nil {
		writeServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "started"})
}
