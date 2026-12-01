package web

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
)

// fieldKind says how a setting is typed in a form.
type fieldKind int

const (
	kindInt     fieldKind = iota // whole number
	kindText                     // free text, stored as a JSON string
	kindList                     // comma-separated text, stored as a JSON list of strings
	kindIntList                  // comma-separated whole numbers
	kindSelect                   // one of Options
	kindBool                     // a checkbox
)

// fieldDef is one setting on the settings page.
type fieldDef struct {
	Section, Path, Label, Help string
	Kind                       fieldKind
	Options                    []string
}

var settingFields = []fieldDef{
	{"sync", "sync.overscan_days", "Days re-read before the last sync", "Each sync also re-reads this many days before the last one it finished, to catch transactions the bank adds late.", kindInt, nil},
	{"bank", "enable_banking.consent_max_days", "Consent length (days)", "How long the sidecar may read a newly connected account before you re-authorise it. The bank's own maximum applies if it is shorter.", kindInt, nil},
	{"bank", "enable_banking.psu_header_excluded_aspsps", "Banks that reject browser details", "Names of banks, separated by commas, whose syncs fail when the sidecar forwards your browser's details. Leave empty unless a bank asks for it.", kindList, nil},
	{"pending", "sync.pending.match_window_days", "Days to match a pending payment", "A pending payment is replaced by the booked transaction with the same amount within this many days.", kindInt, nil},
	{"pending", "sync.pending.vanish_after_days", "Days before a vanished pending payment is removed", "A pending payment the bank stops listing is removed from Wealthfolio after this many days.", kindInt, nil},
	{"balance", "reconciliation.tolerance", "Allowed gap", "The bank balance and Wealthfolio's are compared after each sync; a gap larger than this amount is reported.", kindText, nil},
	{"notifications", "notifications.consent_warning_days", "Warn before consent expires (days)", "Send a reminder this many days before a bank consent expires, e.g. 14, 3.", kindIntList, nil},
	{"transfers", "transfers.link", "Turn transfers between my synced accounts into Wealthfolio transfers", "Only for transactions imported after you turn this on. Two transactions are paired when they have the same amount on two of your synced accounts, at most the number of days below apart, a transfer word in both descriptions, and no other possible match. Undo a wrong pair in Wealthfolio with Unlink.", kindBool, nil},
	{"transfers", "transfers.keywords", "Transfer words", "Whole words, separated by commas, that your banks put in the description of a transfer, such as VIR at French banks. Case does not matter.", kindList, nil},
	{"transfers", "transfers.window_days", "Most days between the two sides", "The two sides of a transfer are paired when the banks book them at most this many days apart.", kindInt, nil},
	{"logging", "log.level", "Log level", "How much the sidecar writes to its log; debug is the most detailed.", kindSelect, []string{"debug", "info", "warn", "error"}},
}

// display returns a setting's value as typed in its form field.
func display(s config.Settings, f fieldDef) string {
	raw, err := s.Encode(f.Path)
	if err != nil {
		return ""
	}
	switch f.Kind {
	case kindText, kindSelect:
		var v string
		_ = json.Unmarshal(raw, &v)
		return v
	case kindList:
		var v []string
		_ = json.Unmarshal(raw, &v)
		return strings.Join(v, ", ")
	case kindBool:
		var v bool
		_ = json.Unmarshal(raw, &v)
		return strconv.FormatBool(v)
	case kindIntList:
		var v []int
		_ = json.Unmarshal(raw, &v)
		parts := make([]string, len(v))
		for i, n := range v {
			parts[i] = strconv.Itoa(n)
		}
		return strings.Join(parts, ", ")
	}
	return string(raw)
}

var errNotWhole = errors.New("must be a whole number")

// parseField turns a form value into the setting's JSON; an empty value
// means the default.
func parseField(f fieldDef, text string) (json.RawMessage, error) {
	text = strings.TrimSpace(text)
	if f.Kind == kindBool {
		return json.Marshal(text == "on" || text == "true")
	}
	if text == "" {
		return config.DefaultSettings().Encode(f.Path)
	}
	switch f.Kind {
	case kindInt:
		n, err := strconv.Atoi(text)
		if err != nil {
			return nil, errNotWhole
		}
		return json.Marshal(n)
	case kindList:
		var out []string
		for p := range strings.SplitSeq(text, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return json.Marshal(out)
	case kindIntList:
		var out []int
		for p := range strings.SplitSeq(text, ",") {
			if p = strings.TrimSpace(p); p == "" {
				continue
			}
			n, err := strconv.Atoi(p)
			if err != nil {
				return nil, errors.New("must be whole numbers separated by commas")
			}
			out = append(out, n)
		}
		return json.Marshal(out)
	}
	return json.Marshal(text)
}
