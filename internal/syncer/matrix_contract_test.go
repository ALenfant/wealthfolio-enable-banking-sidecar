//go:build contract

package syncer

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"

	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfcontract"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wffake"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfreal"
)

// The user-edit matrices run against a real Wealthfolio as well: one
// container and one login for the whole run, and fresh accounts for each
// test, so tests never see each other's activities. They run one after the
// other, since Spending's settings are global.

var (
	realURL    string
	realClient *wfcontract.Client
	realHTTP   *http.Client
)

func TestMain(m *testing.M) {
	url, logs, stop, err := wfcontract.Launch(context.Background())
	if err != nil {
		stop()
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	realURL, realHTTP = url, wfreal.SharedLogin()
	if realClient, err = wfcontract.Dial(url, wfcontract.Password); err != nil {
		stop()
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	if code != 0 {
		fmt.Fprintf(os.Stderr, "last Wealthfolio log lines:\n%s\n", logs())
	}
	stop()
	os.Exit(code)
}

var realWF = wfBackend{name: "real", real: true, open: func(t *testing.T) (wfServer, *wffake.Server, wf.Options, [2]string) {
	r := wfreal.NewReal(t, realClient)
	accounts := [2]string{r.Account("Matrix " + t.Name()), r.Account("Matrix 2 " + t.Name())}
	return r, nil, wf.Options{BaseURL: realURL, Password: wfcontract.Password, HTTPClient: realHTTP}, accounts
}}

func TestUserEditsMatrixReal(t *testing.T)               { userEditsMatrix(t, realWF) }
func TestTransferConversionMatrixReal(t *testing.T)      { transferConversionMatrix(t, realWF) }
func TestUndoKeepsWhatMayBeTheUsersReal(t *testing.T)    { undoKeepsWhatMayBeTheUsers(t, realWF) }
func TestIssuesVoidKeepsTheRowTheUsersReal(t *testing.T) { issuesVoidKeepsTheRowTheUsers(t, realWF) }
func TestLostHistoryKeepsEditsReal(t *testing.T)         { lostHistoryKeepsEdits(t, realWF) }
func TestAlreadyLinkedPairIsAdoptedReal(t *testing.T)    { alreadyLinkedPairIsAdopted(t, realWF) }
func TestAcceptOverSplitsNeedsConfirmationReal(t *testing.T) {
	acceptOverSplitsNeedsConfirmation(t, realWF)
}
func TestKeepThenBankMoveKeepsTheRowReal(t *testing.T) { keepThenBankMoveKeepsTheRow(t, realWF) }
func TestUndoKeepsLinkedRowsReal(t *testing.T)         { undoKeepsLinkedRows(t, realWF) }
func TestEditedOpeningSurvivesRepeatedUndoReal(t *testing.T) {
	editedOpeningSurvivesRepeatedUndo(t, realWF)
}
