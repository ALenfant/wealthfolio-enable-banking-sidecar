package web

import (
	"errors"
	"net/http"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/app"
)

// wizardForm is the "add an account holder" form as rendered. The key is
// never sent back.
type wizardForm struct {
	Owner, AppID string
	Errors       map[string]string // by field: owner, app_id, private_key, check
}

func (s *Server) wizardPage(w http.ResponseWriter, r *http.Request) {
	s.renderWizard(w, r, http.StatusOK, wizardForm{})
}

func (s *Server) renderWizard(w http.ResponseWriter, r *http.Request, status int, f wizardForm) {
	data := map[string]any{"Redirect": s.App.Connect.RedirectURL(), "Form": f, "First": s.App.EB.Len() == 0}
	s.render(w, r, "wizard", status, pageData{Title: "Add an account holder", Nav: "settings", Data: data})
}

// addAccountHolder stores an application, then asks Enable Banking about it.
// One that Enable Banking rejects is removed again.
func (s *Server) addAccountHolder(w http.ResponseWriter, r *http.Request) {
	key, err := postedKey(w, r)
	f := wizardForm{Owner: r.FormValue("owner"), AppID: r.FormValue("app_id"), Errors: map[string]string{}}
	if err == nil {
		err = s.App.AddApp(r.Context(), f.Owner, f.AppID, key)
	}
	var ie *app.InputError
	if errors.As(err, &ie) {
		f.Errors[ie.Field] = ie.Msg
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	id := app.NormalizeAppID(f.AppID)
	c := s.App.CheckApp(r.Context(), id)
	switch c.Result {
	case app.CheckRejected:
		if err := s.App.RemoveApp(r.Context(), id); err != nil {
			s.fail(w, r, err)
			return
		}
		f.Errors["check"] = "Enable Banking rejected this application ID and key. Check that the key file is the one created with this application."
		s.renderWizard(w, r, http.StatusUnprocessableEntity, f)
	case app.CheckOK:
		redirectMsg(w, r, "/connect", "msg", "Application added for "+f.Owner+". Next: connect a bank.")
	default:
		redirectMsg(w, r, "/settings#section-apps", "warn", "Application added for "+f.Owner+", but: "+c.Message+".")
	}
}
