package web

import (
	"errors"
	"net/http"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/app"
)

// profilesView lists the profiles with a saved lock password (never the
// passwords) and the lock-enabled profiles to choose from.
type profilesView struct {
	Saved  []string
	Locked []string // lock-enabled profiles in Wealthfolio; empty when unknown
	Error  string
}

func (s *Server) profilesView(r *http.Request, form *settingsForm) profilesView {
	var v profilesView
	v.Saved, _ = s.App.Store.Q.ListProfilePasswordNames(r.Context())
	s.wfMu.Lock()
	st, err := s.App.WFUI.ProfileState(r.Context())
	s.wfMu.Unlock()
	if err == nil {
		for _, p := range st.Profiles {
			if p.LockEnabled {
				v.Locked = append(v.Locked, p.Name)
			}
		}
	}
	if form != nil && form.Section == "wealthfolio" {
		v.Error = form.Errors["profile"]
	}
	return v
}

func (s *Server) saveProfilePassword(w http.ResponseWriter, r *http.Request) {
	err := s.App.SetProfilePassword(r.Context(), r.FormValue("profile"), r.FormValue("password"))
	var ie *app.InputError
	switch {
	case errors.As(err, &ie):
		s.renderSettings(w, r, http.StatusUnprocessableEntity, &settingsForm{Section: "wealthfolio", Errors: map[string]string{"profile": ie.Msg}})
	case err != nil:
		s.fail(w, r, err)
	default:
		redirectMsg(w, r, "/settings#section-wealthfolio", "msg", "Password saved for "+r.FormValue("profile")+".")
	}
}

func (s *Server) deleteProfilePassword(w http.ResponseWriter, r *http.Request) {
	if err := s.App.DeleteProfilePassword(r.Context(), r.PathValue("name")); err != nil {
		s.fail(w, r, err)
		return
	}
	redirectMsg(w, r, "/settings#section-wealthfolio", "msg", "Password removed.")
}
