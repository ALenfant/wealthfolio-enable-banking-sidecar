package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// InputError is a problem with one input of a form.
type InputError struct {
	Field, Msg string
}

func (e *InputError) Error() string { return e.Msg }

// ErrAppInUse is returned when removing an application that bank
// connections still use.
var ErrAppInUse = errors.New("bank connections still use this application: disconnect them first")

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// NormalizeKey trims a pasted or uploaded PEM key and uses \n line endings.
func NormalizeKey(pemText string) string {
	return strings.TrimSpace(strings.ReplaceAll(pemText, "\r\n", "\n")) + "\n"
}

// NormalizeAppID trims an application ID and writes it in lower case.
func NormalizeAppID(id string) string { return strings.ToLower(strings.TrimSpace(id)) }

// AddApp stores an Enable Banking application and starts using it.
func (a *App) AddApp(ctx context.Context, owner, appID, pemText string) error {
	owner, appID = strings.TrimSpace(owner), NormalizeAppID(appID)
	if owner == "" {
		return &InputError{"owner", "Enter whose bank login this is, e.g. Me."}
	}
	if !uuidRE.MatchString(appID) {
		return &InputError{"app_id", "The application ID is a UUID like 6f1c2d3e-0000-4000-8000-000000000001."}
	}
	apps, err := a.Store.Q.ListEBApps(ctx)
	if err != nil {
		return err
	}
	for _, row := range apps {
		if strings.EqualFold(row.Owner, owner) {
			return &InputError{"owner", fmt.Sprintf("%s already has an application.", row.Owner)}
		}
		if strings.EqualFold(row.AppID, appID) {
			return &InputError{"app_id", "This application is already added."}
		}
	}
	pemText = NormalizeKey(pemText)
	c, err := a.newClient(appID, pemText)
	if err != nil {
		return &InputError{"private_key", "This is not a private key in PEM format."}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := a.Store.Q.InsertEBApp(ctx, db.InsertEBAppParams{AppID: appID, Owner: owner, PrivateKeyPem: &pemText, CreatedAt: &now}); err != nil {
		return ownerTaken(err)
	}
	a.EB.Set(appID, c, owner)
	return nil
}

// ReplaceKey stores a new private key for an application.
func (a *App) ReplaceKey(ctx context.Context, appID, pemText string) error {
	owner, err := a.appOwner(ctx, appID)
	if err != nil {
		return err
	}
	pemText = NormalizeKey(pemText)
	c, err := a.newClient(appID, pemText)
	if err != nil {
		return &InputError{"private_key", "This is not a private key in PEM format."}
	}
	if err := a.Store.Q.SetEBAppKey(ctx, db.SetEBAppKeyParams{PrivateKeyPem: &pemText, AppID: appID}); err != nil {
		return err
	}
	a.EB.Set(appID, c, owner)
	return nil
}

// RemoveApp deletes an application that no bank connection uses.
func (a *App) RemoveApp(ctx context.Context, appID string) error {
	if _, err := a.appOwner(ctx, appID); err != nil {
		return err
	}
	n, err := a.Store.Q.CountActiveSessionsForApp(ctx, appID)
	if err != nil {
		return err
	}
	if n > 0 {
		return ErrAppInUse
	}
	if err := a.Store.Q.DeleteEBApp(ctx, appID); err != nil {
		return err
	}
	a.EB.Delete(appID)
	return nil
}

// ownerTaken turns the database's refusal of a second application for an
// owner (two saves at once) into the form error the check above gives.
func ownerTaken(err error) error {
	if err != nil && strings.Contains(err.Error(), "eb_apps.owner") {
		return &InputError{"owner", "This account holder already has an application."}
	}
	return err
}

func (a *App) appOwner(ctx context.Context, appID string) (string, error) {
	apps, err := a.Store.Q.ListEBApps(ctx)
	if err != nil {
		return "", err
	}
	for _, row := range apps {
		if row.AppID == appID {
			return row.Owner, nil
		}
	}
	return "", fmt.Errorf("unknown application %s", appID)
}

// SetProfilePassword stores the lock password of a Wealthfolio profile and
// starts using it.
func (a *App) SetProfilePassword(ctx context.Context, name, password string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return &InputError{"profile", "Choose a profile."}
	}
	if password == "" {
		return &InputError{"password", "Enter the profile's password."}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := a.Store.Q.SetProfilePassword(ctx, db.SetProfilePasswordParams{ProfileName: name, Password: password, UpdatedAt: now}); err != nil {
		return err
	}
	return a.reloadProfilePasswords(ctx)
}

// DeleteProfilePassword forgets a profile's lock password.
func (a *App) DeleteProfilePassword(ctx context.Context, name string) error {
	if err := a.Store.Q.DeleteProfilePassword(ctx, name); err != nil {
		return err
	}
	return a.reloadProfilePasswords(ctx)
}

func (a *App) reloadProfilePasswords(ctx context.Context) error {
	rows, err := a.Store.Q.ListProfilePasswords(ctx)
	if err != nil {
		return err
	}
	proofs := map[string]string{}
	for _, r := range rows {
		proofs[r.ProfileName] = r.Password
	}
	a.WF.SetProfileProofs(proofs)
	a.WFUI.SetProfileProofs(proofs)
	return nil
}
