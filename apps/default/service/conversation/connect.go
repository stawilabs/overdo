package conversation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/pitabwire/util"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/models"
	"stawi.org/overdo/apps/default/service/repository"
)

// CalendarConnector connects a calendar in the browser, with a link from the
// conversation. The worker on the calendar queue says so in the conversation.
type CalendarConnector struct{ *business.CalendarService }

// Finish connects the calendar that code is for, if state and secret belong to a
// link that was not used yet. It returns what the provider calls the calendar.
func (c *CalendarConnector) Finish(ctx context.Context, state, secret, code string) (string, error) {
	link, err := c.ClaimLink(ctx, state, secret)
	if err != nil {
		return "", err
	}
	return c.ConnectLink(actAs(ctx, link.UserID, link.TenantID, link.PartitionID), link, code)
}

// tellConnected tells a person that a calendar was connected with a link of theirs,
// once it was. Someone else may have done it, so this also goes to those who do not
// want to be written to first.
func (w *bookingWorker) tellConnected(ctx context.Context, linkID string) error {
	link, err := w.Calendar.Link(ctx, linkID)
	if repository.IsNotFound(err) || w.Conversations == nil {
		return nil
	}
	if err != nil {
		return err
	}
	ctx = actAs(ctx, link.UserID, link.TenantID, link.PartitionID)
	connection, err := w.Calendar.LinkOutcome(ctx, link)
	if err != nil || connection == nil {
		return err
	}
	conv, err := w.Conversations.Get(ctx, link.UserID)
	if repository.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// The link's id is a message id that belongs to this message only.
	err = w.Messenger.Send(ctx, link.UserID, conv.Channel, link.GetID(), "",
		"Connected "+cmp.Or(connection.Account, "your "+ProviderName(link.Provider))+
			" — reply 'disconnect' if that wasn't you.")
	if errors.Is(err, ErrRefused) {
		util.Log(ctx).WithError(err).Error("the message about a connected calendar was refused")
		return nil
	}
	return err
}

// ProviderName is what people call the calendar of a provider.
func ProviderName(provider models.CalendarProvider) string {
	if provider == models.CalendarProviderMicrosoft {
		return "Outlook calendar"
	}
	return "Google calendar"
}

// linkPlaceholder stands for a link wherever the reply is stored or shown to the
// model: whoever has the link can connect a calendar to this person.
func linkPlaceholder(provider models.CalendarProvider) string {
	return "[link for " + string(provider) + "]"
}

// connectCalendar offers links, which are made when the reply is sent.
func (h *inboundHandler) connectCalendar() *outcome {
	var providers []models.CalendarProvider
	if h.Calendar != nil {
		providers = h.Calendar.LinkProviders()
	}
	if len(providers) == 0 {
		return say(noCalendarText)
	}
	lines := []string{connectCalendarText}
	for _, p := range providers {
		lines = append(lines, ProviderName(p)+": "+linkPlaceholder(p))
	}
	return say(strings.Join(lines, "\n"))
}

// withLinks returns the reply of turn as it is sent.
func (h *inboundHandler) withLinks(ctx context.Context, turn *models.Turn) (string, error) {
	text := turn.ReplyText
	if turn.Intent != business.IntentConnectCalendar || h.Calendar == nil {
		return text, nil
	}
	for _, p := range h.Calendar.LinkProviders() {
		if !strings.Contains(text, linkPlaceholder(p)) {
			continue
		}
		link, err := h.Calendar.CreateStartLink(ctx, turn.UserID, p)
		if err != nil {
			return "", fmt.Errorf("make a calendar link: %w", err)
		}
		text = strings.Replace(text, linkPlaceholder(p), link, 1)
	}
	return text, nil
}

func (h *inboundHandler) disconnectCalendar(ctx context.Context, r *request) (*outcome, error) {
	if h.Calendar == nil {
		return say(noCalendarText), nil
	}
	return say(disconnectedText), h.Calendar.DisconnectAll(ctx, r.userID)
}
