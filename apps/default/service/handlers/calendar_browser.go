package handlers

import (
	"bytes"
	"errors"
	"html/template"
	"net/http"
	"net/url"

	"github.com/pitabwire/util"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"stawi.org/overdo/apps/default/service/business"
	"stawi.org/overdo/apps/default/service/conversation"
)

const (
	calendarCookie       = "overdo_cal"
	calendarStartPath    = "/calendar/start"
	calendarCallbackPath = "/calendar/callback"

	// calendarPagePolicy lets the pages do nothing but send their form. Some browsers
	// apply form-action to the redirects that follow too, and a person's own sign-in
	// may be anywhere.
	calendarPagePolicy = "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https:; " +
		"base-uri 'none'; frame-ancestors 'none'"
)

// BrowserPaths are the paths that a browser opens without a user's token: what
// allows them is a link from the conversation.
func BrowserPaths() []string { return []string{calendarStartPath, calendarCallbackPath} }

// CalendarBrowserHandler has people connect a calendar in their browser.
type CalendarBrowserHandler struct {
	connector  *conversation.CalendarConnector
	cookiePath string
	crossSite  *http.CrossOriginProtection
}

// NewCalendarBrowserHandler creates the handler of the pages below publicURL.
func NewCalendarBrowserHandler(connector *conversation.CalendarConnector, publicURL string) (
	*CalendarBrowserHandler, error) {
	public, err := url.Parse(publicURL)
	if err != nil {
		return nil, err
	}
	return &CalendarBrowserHandler{
		connector: connector, cookiePath: public.Path, crossSite: http.NewCrossOriginProtection(),
	}, nil
}

// RegisterRoutes registers the pages on mux.
func (h *CalendarBrowserHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+calendarStartPath, page(h.show))
	mux.HandleFunc("POST "+calendarStartPath, page(h.start))
	mux.HandleFunc("GET "+calendarCallbackPath, page(h.finish))
}

// page keeps secrets in the address out of traces, caches and other sites.
func page(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("url.query", "REDACTED"))
		for name, value := range map[string]string{
			"Cache-Control": "no-store", "Referrer-Policy": "no-referrer",
			"Content-Security-Policy": calendarPagePolicy, "X-Content-Type-Options": "nosniff",
			"X-Frame-Options": "DENY", "X-Robots-Tag": "noindex",
		} {
			w.Header().Set(name, value)
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next(w, r)
	}
}

// show asks for a click. Chat apps and scanners open links by themselves, so this
// changes nothing.
func (h *CalendarBrowserHandler) show(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("t")
	link, err := h.connector.StartLink(r.Context(), token)
	if err != nil {
		fail(w, r, err)
		return
	}
	render(w, r, http.StatusOK, &pageData{
		Title: "Connect your " + conversation.ProviderName(link.Provider), Token: token,
	})
}

// start sends the person to the provider, with a cookie that ties the rest to this
// browser.
func (h *CalendarBrowserHandler) start(w http.ResponseWriter, r *http.Request) {
	// Another site must not skip the page with the warning.
	if err := h.crossSite.Check(r); err != nil {
		fail(w, r, business.ErrLinkUnusable)
		return
	}
	authURL, secret, err := h.connector.BeginLink(r.Context(), r.PostFormValue("t"))
	if err != nil {
		fail(w, r, err)
		return
	}
	h.setCookie(w, secret, int(business.StartLinkTTL.Seconds()))
	http.Redirect(w, r, authURL, http.StatusSeeOther)
}

func (h *CalendarBrowserHandler) setCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: calendarCookie, Value: value, Path: h.cookiePath, MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

// finish is where the provider sends the person back to.
func (h *CalendarBrowserHandler) finish(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("code") == "" {
		render(w, r, http.StatusOK, &pageData{
			Title: "No calendar was connected",
			Text:  "You can close this page. To try again, say “connect my calendar” in the chat.",
		})
		return
	}
	cookie, err := r.Cookie(calendarCookie)
	if err != nil {
		fail(w, r, business.ErrLinkUnusable)
		return
	}
	account, err := h.connector.Finish(r.Context(), query.Get("state"), cookie.Value, query.Get("code"))
	if err != nil {
		fail(w, r, err)
		return
	}
	h.setCookie(w, "", -1)
	if account == "" {
		account = "Your calendar"
	}
	render(w, r, http.StatusOK, &pageData{
		Title: "Connected",
		Text: account + " is now connected to the Overdo chat where the link was created. " +
			"To undo this, say “disconnect” in that chat. If that chat isn't yours, remove Overdo's access " +
			"in the settings of your Google or Microsoft account.",
	})
}

func fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, business.ErrLinkUnusable) {
		render(w, r, http.StatusBadRequest, &pageData{
			Title: "This link doesn't work any more",
			Text: "It works once, for ten minutes, in the browser where you opened it. If your calendar isn't " +
				"connected yet, say “connect my calendar” in the chat for a new one.",
		})
		return
	}
	util.Log(r.Context()).WithError(err).Error("connecting a calendar failed")
	render(w, r, http.StatusServiceUnavailable, &pageData{
		Title: "That didn't work",
		Text:  "Your calendar couldn't be connected just now. Please ask for a new link in the chat and try again.",
	})
}

// pageData fills calendarPage. With a Token it asks to go on, and else shows Text.
type pageData struct{ Title, Text, Token string }

var calendarPage = template.Must(template.New("calendar").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} – Overdo</title>
<style>
body { font: 1.1rem/1.5 system-ui, sans-serif; max-width: 32rem; margin: 10vh auto; padding: 0 1.25rem; }
button { font: inherit; padding: .7rem 1.4rem; }
</style>
</head>
<body>
<h1>{{.Title}}</h1>
{{if .Token}}<p>This connects your calendar to the Overdo chat where the link was created. Overdo can then see when
you are busy and add the work blocks that are agreed in that chat.</p>
<p><strong>If you didn't ask Overdo for this link yourself, close this page.</strong></p>
<form method="post" action="start">
<input type="hidden" name="t" value="{{.Token}}">
<button type="submit">Continue</button>
</form>{{else}}<p>{{.Text}}</p>{{end}}
</body>
</html>
`))

func render(w http.ResponseWriter, r *http.Request, status int, data *pageData) {
	var body bytes.Buffer
	if err := calendarPage.Execute(&body, data); err != nil {
		util.Log(r.Context()).WithError(err).Error("could not write a page")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}
