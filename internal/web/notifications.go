package web

import (
	"net/http"
	"slices"
	"strings"
)

// notifyView is the destinations part of the notifications section. URLs
// hold tokens, so only their number and services are shown.
type notifyView struct {
	Count    int
	Services []string
	Lock     string
	Error    string
}

func (s *Server) notifyView(form *settingsForm) notifyView {
	v := notifyView{Lock: s.App.Locks["notifications.urls"]}
	for _, u := range s.App.Settings().NotifyURLs {
		v.Count++
		if svc, _, ok := strings.Cut(u, "://"); ok && !slices.Contains(v.Services, svc) {
			v.Services = append(v.Services, svc)
		}
	}
	if form != nil && form.Section == "destinations" {
		v.Error = form.Errors["notifications.urls"]
	}
	return v
}

// saveDestinations replaces or clears the notification URLs.
func (s *Server) saveDestinations(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var urls []string
	if r.PostForm.Get("clear") == "" {
		for line := range strings.Lines(r.PostForm.Get("notifications.urls")) {
			if line = strings.TrimSpace(line); line != "" {
				urls = append(urls, line)
			}
		}
	}
	next := s.App.Settings()
	next.NotifyURLs = urls
	errs, err := s.App.ApplySettingsFields(r.Context(), next, []string{"notifications.urls"})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if msg := errs["notifications.urls"]; msg != "" {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, &settingsForm{Section: "destinations",
			Errors: map[string]string{"notifications.urls": sentence(msg)}})
		return
	}
	msg := "Destinations saved."
	if len(urls) == 0 {
		msg = "Destinations removed: no notifications are sent."
	}
	redirectMsg(w, r, "/settings#section-notifications", "msg", msg)
}
