package web

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/app"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// appRow is one account holder (Enable Banking application) on the settings
// page. It never carries the private key.
type appRow struct {
	db.ListEBAppsRow
	Badge, BadgeClass string
	Problem           string
	Error             string // a refused action on this row
}

func (s *Server) appRows(r *http.Request, form *settingsForm) []appRow {
	rows, _ := s.App.Store.Q.ListEBApps(r.Context())
	var out []appRow
	for _, row := range rows {
		a := appRow{ListEBAppsRow: row}
		switch {
		case !row.HasKey:
			a.Badge, a.BadgeClass, a.Problem = "key missing", "err", "Add the private key of this application to use it."
		case row.LastError != nil && strings.HasPrefix(*row.LastError, "not checked"):
			a.Badge, a.BadgeClass, a.Problem = "not checked", "warn", *row.LastError
		case row.LastError != nil:
			a.Badge, a.BadgeClass, a.Problem = "problem", "err", *row.LastError
		case row.ValidatedAt != nil:
			a.Badge, a.BadgeClass = "OK", "ok"
		default:
			a.Badge, a.BadgeClass = "not checked", "warn"
		}
		if form != nil && form.Section == "apps" && form.Values["app"] == row.AppID {
			a.Error = form.Errors["app"]
		}
		out = append(out, a)
	}
	return out
}

// checkAppNow asks Enable Banking about an application again.
func (s *Server) checkAppNow(w http.ResponseWriter, r *http.Request) {
	c := s.App.CheckApp(r.Context(), r.PathValue("id"))
	if c.Result == app.CheckOK {
		redirectMsg(w, r, "/settings#section-apps", "msg", "Enable Banking accepts this application.")
		return
	}
	redirectMsg(w, r, "/settings#section-apps", "err", sentence(c.Message))
}

const maxKeyUpload = 64 << 10

// postedKey returns the private key from an uploaded file or the pasted text.
func postedKey(w http.ResponseWriter, r *http.Request) (string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxKeyUpload)
	if err := r.ParseMultipartForm(maxKeyUpload); err != nil {
		return "", &app.InputError{Field: "private_key", Msg: "The upload could not be read: send the key file (at most 64 KB) or paste it."}
	}
	if f, _, err := r.FormFile("private_key_file"); err == nil {
		defer f.Close()
		b, err := io.ReadAll(f)
		if err == nil && strings.TrimSpace(string(b)) != "" {
			return string(b), nil
		}
	}
	if k := r.FormValue("private_key"); strings.TrimSpace(k) != "" {
		return k, nil
	}
	return "", &app.InputError{Field: "private_key", Msg: "Choose the key file, or paste the key."}
}

// replaceAppKey stores a new private key for an application.
func (s *Server) replaceAppKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	key, err := postedKey(w, r)
	if err == nil {
		err = s.App.ReplaceKey(r.Context(), id, key)
	}
	var ie *app.InputError
	switch {
	case errors.As(err, &ie):
		s.renderSettings(w, r, http.StatusUnprocessableEntity, &settingsForm{Section: "apps",
			Values: map[string]string{"app": id}, Errors: map[string]string{"app": ie.Msg}})
	case err != nil:
		s.fail(w, r, err)
	default:
		redirectMsg(w, r, "/settings#section-apps", "msg", "Key replaced.")
	}
}

// removeApp deletes an application no connection uses.
func (s *Server) removeApp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.App.RemoveApp(r.Context(), id)
	switch {
	case errors.Is(err, app.ErrAppInUse):
		var banks []string
		sessions, _ := s.App.Store.Q.ListSessions(r.Context())
		for _, sess := range sessions {
			if sess.AppID == id && sess.Status == "AUTHORIZED" && !slices.Contains(banks, sess.AspspName) {
				banks = append(banks, sess.AspspName)
			}
		}
		s.renderSettings(w, r, http.StatusUnprocessableEntity, &settingsForm{Section: "apps", Values: map[string]string{"app": id},
			Errors: map[string]string{"app": "Disconnect its bank connections first, on the dashboard: " + strings.Join(banks, ", ") + "."}})
	case err != nil:
		s.fail(w, r, err)
	default:
		redirectMsg(w, r, "/settings#section-apps", "msg", "Account holder removed.")
	}
}
