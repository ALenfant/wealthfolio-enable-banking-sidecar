package web

import (
	"net/http"
	"strings"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
)

// deployRow is one deployment setting, read-only in the UI.
type deployRow struct {
	Label, Value, Source string
	Secret               bool // Value is only "a file is set"
}

func (s *Server) deployRows() []deployRow {
	c := s.App.Config
	row := func(label, path, value string) deployRow {
		return deployRow{Label: label, Value: value, Source: c.Locked[path]}
	}
	file := func(label, path, value string) deployRow {
		r := row(label, path, "not set")
		if value != "" {
			r.Value, r.Secret = "a file is set", true
		}
		return r
	}
	return []deployRow{
		row("Public URL", "public_base_url", c.PublicBaseURL),
		{Label: "Redirect URL to register with Enable Banking", Value: s.App.Connect.RedirectURL(), Source: c.Locked["public_base_url"]},
		row("Wealthfolio URL", "wealthfolio.base_url", c.Wealthfolio.BaseURL),
		file("Wealthfolio password", "wealthfolio.password_file", c.Wealthfolio.PasswordFile),
		row("Timezone", "timezone", c.Timezone),
		row("Data directory", "data_dir", c.DataDir),
		row("Listen address", "listen", c.Listen),
		row("Trusted proxies", "web.trusted_proxies", strings.Join(c.Web.TrustedProxies, ", ")),
		row("Session length", "web.session_ttl", c.Web.SessionTTL.String()),
		file("Status token", "web.status_token_file", c.Web.StatusTokenFile),
		row("Log format", "log.format", c.Log.Format),
	}
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	s.renderSettings(w, r, http.StatusOK, nil)
}

// settingsForm carries a refused form back to its section.
type settingsForm struct {
	Section string
	Values  map[string]string // posted text by key path
	Errors  map[string]string // by key path
}

// fieldView is one setting field as rendered.
type fieldView struct {
	fieldDef
	Value, Default, Lock, Error string
	Number                      bool
	Checkbox, Checked           bool
}

// sectionView is one card of editable settings.
type sectionView struct {
	ID, Title, Intro string
	Fields           []fieldView
}

var sectionTitles = []struct{ ID, Title, Intro string }{
	{"sync", "Sync", "When the sidecar reads your banks."},
	{"bank", "Bank connections", ""},
	{"pending", "Pending payments", "Card payments the bank has not booked yet are imported as pending and updated when they are."},
	{"balance", "Balance check", ""},
	{"transfers", "Transfers between your accounts", "Money moved between two of your synced accounts is imported as a withdrawal and a deposit. With this on, each such pair becomes one linked transfer in Wealthfolio. Needs Wealthfolio 3.13.1 or later."},
	{"notifications", "Notifications", ""},
	{"logging", "Logging", ""},
}

func (s *Server) sections(form *settingsForm) []sectionView {
	cur, def := s.App.Settings(), config.DefaultSettings()
	var out []sectionView
	for _, st := range sectionTitles {
		sec := sectionView{ID: st.ID, Title: st.Title, Intro: st.Intro}
		for _, f := range settingFields {
			if f.Section != st.ID {
				continue
			}
			v := fieldView{fieldDef: f, Default: display(def, f), Lock: s.App.Locks[f.Path], Number: f.Kind == kindInt}
			if v.Value = display(cur, f); v.Value == v.Default && v.Lock == "" && f.Kind != kindSelect {
				v.Value = ""
			}
			if form != nil && form.Section == st.ID {
				if text, ok := form.Values[f.Path]; ok {
					v.Value = text
				}
				v.Error = form.Errors[f.Path]
			}
			if f.Kind == kindBool {
				v.Checkbox = true
				v.Checked = display(cur, f) == "true"
				if form != nil && form.Section == st.ID {
					if text, ok := form.Values[f.Path]; ok {
						v.Checked = text == "on" || text == "true"
					}
				}
			}
			sec.Fields = append(sec.Fields, v)
		}
		out = append(out, sec)
	}
	return out
}

func (s *Server) renderSettings(w http.ResponseWriter, r *http.Request, status int, form *settingsForm) {
	data := map[string]any{"Deploy": s.deployRows(), "Sections": s.sections(form), "Schedule": s.scheduleView(form),
		"Notify": s.notifyView(form), "Apps": s.appRows(r, form),
		"Profiles": s.profilesView(r, form), "WealthfolioURL": s.App.Config.Wealthfolio.BaseURL, "Form": form}
	s.render(w, r, "settings", status, pageData{Title: "Settings", Nav: "settings", Data: data})
}

// saveSettings stores the fields of one section.
func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("section")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	next := s.App.Settings()
	form := &settingsForm{Section: id, Values: map[string]string{}, Errors: map[string]string{}}
	var fields []string
	found := false
	for _, f := range settingFields {
		if f.Section != id {
			continue
		}
		found = true
		text, posted := r.PostForm[f.Path]
		if !posted {
			continue // locked fields are disabled, so not posted
		}
		value := text[0]
		if f.Kind == kindBool { // a hidden empty value, then "on" when ticked
			value = text[len(text)-1]
		}
		form.Values[f.Path] = value
		fields = append(fields, f.Path)
		raw, err := parseField(f, value)
		if err == nil {
			err = next.Set(f.Path, raw)
		}
		if err != nil {
			form.Errors[f.Path] = sentence(err.Error())
		}
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if len(form.Errors) == 0 {
		errs, err := s.App.ApplySettingsFields(r.Context(), next, fields)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for path, msg := range errs {
			form.Errors[path] = sentence(msg)
		}
	}
	if len(form.Errors) > 0 {
		s.renderSettings(w, r, http.StatusUnprocessableEntity, form)
		return
	}
	redirectMsg(w, r, "/settings#section-"+id, "msg", "Saved.")
}

// sentence turns a field message ("must be …") into a sentence.
func sentence(msg string) string {
	if msg == "" {
		return ""
	}
	msg = strings.ToUpper(msg[:1]) + msg[1:]
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}
