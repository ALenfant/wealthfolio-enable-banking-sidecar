//go:build sandbox

// Probes of undocumented Enable Banking behaviour against a sandbox
// application. They log observations instead of asserting: sandbox results
// are evidence, not guarantees for real banks.
//
//	WFEB_EB_SANDBOX_APP_ID=… WFEB_EB_SANDBOX_KEY=secrets/….pem \
//	WFEB_EB_SANDBOX_REDIRECT=https://localhost:8181/enablebanking/auth_callback \
//	WFEB_EB_SANDBOX_SESSION=… WFEB_EB_SANDBOX_UID=… \
//	  go test -tags sandbox -run TestProbe -v ./internal/enablebanking/
package enablebanking

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// raw performs a request with an explicit bearer token and returns status,
// EB error code, headers and body.
func raw(t *testing.T, method, path, token string, body any) (int, string, http.Header, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(context.Background(), method, DefaultBaseURL+path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &e)
	return resp.StatusCode, e.Error, resp.Header, data
}

func probeToken(t *testing.T, c *Client, iat, exp time.Time, aud any) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": jwtIssuer, "aud": aud, "iat": iat.Unix(), "exp": exp.Unix(),
	})
	tok.Header["kid"] = c.appID
	s, err := tok.SignedString(c.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestProbeJWT(t *testing.T) {
	c := sandboxClient(t)
	now := time.Now()
	cases := []struct {
		name     string
		iat, exp time.Time
		aud      any
	}{
		{"baseline (iat −30 s, ttl 1 h)", now.Add(-30 * time.Second), now.Add(time.Hour), jwtAudience},
		{"aud as array", now, now.Add(time.Hour), []string{jwtAudience}},
		{"iat +60 s (clock ahead)", now.Add(60 * time.Second), now.Add(time.Hour), jwtAudience},
		{"iat +5 min", now.Add(5 * time.Minute), now.Add(time.Hour), jwtAudience},
		{"iat +1 h", now.Add(time.Hour), now.Add(2 * time.Hour), jwtAudience},
		{"ttl exactly 86400 s", now, now.Add(86400 * time.Second), jwtAudience},
		{"ttl 86401 s", now, now.Add(86401 * time.Second), jwtAudience},
		{"ttl 2 days", now, now.Add(48 * time.Hour), jwtAudience},
		{"expired 10 s ago", now.Add(-time.Hour), now.Add(-10 * time.Second), jwtAudience},
		{"expired 5 min ago", now.Add(-time.Hour), now.Add(-5 * time.Minute), jwtAudience},
	}
	for _, tc := range cases {
		status, code, _, body := raw(t, http.MethodGet, "/application", probeToken(t, c, tc.iat, tc.exp, tc.aud), nil)
		msg := ""
		if status != 200 {
			msg = strings.TrimSpace(string(body))
			if len(msg) > 160 {
				msg = msg[:160]
			}
		}
		t.Logf("JWT %-30s → HTTP %d %s %s", tc.name, status, code, msg)
	}
}

func TestProbeRedirectMatching(t *testing.T) {
	c := sandboxClient(t)
	registered := os.Getenv("WFEB_EB_SANDBOX_REDIRECT")
	if registered == "" {
		t.Skip("WFEB_EB_SANDBOX_REDIRECT not set")
	}
	u, _ := url.Parse(registered)
	variants := map[string]string{
		"exact":           registered,
		"trailing slash":  registered + "/",
		"extra query":     registered + "?from=probe",
		"uppercase host":  strings.Replace(registered, u.Host, strings.ToUpper(u.Host), 1),
		"other port":      strings.Replace(registered, u.Host, u.Hostname()+":9999", 1),
		"no port":         strings.Replace(registered, u.Host, u.Hostname(), 1),
		"http scheme":     strings.Replace(registered, "https://", "http://", 1),
		"other path":      strings.Replace(registered, u.Path, "/other", 1),
		"path prefix":     strings.TrimSuffix(registered, u.Path) + "/enablebanking",
		"127.0.0.1 alias": strings.Replace(registered, u.Hostname(), "127.0.0.1", 1),
	}
	names := make([]string, 0, len(variants))
	for k := range variants {
		names = append(names, k)
	}
	sort.Strings(names)
	tok, _, _ := signToken(c.appID, c.key, time.Now())
	for _, name := range names {
		body := AuthRequest{
			Access:      Access{ValidUntil: time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339), Balances: true, Transactions: true},
			ASPSP:       ASPSPRef{Name: "Mock ASPSP", Country: "FI"},
			State:       "probe-" + strings.ReplaceAll(name, " ", "-"),
			RedirectURL: variants[name],
			PSUType:     "personal",
		}
		status, code, _, _ := raw(t, http.MethodPost, "/auth", tok, body)
		t.Logf("redirect %-16s %-60s → HTTP %d %s", name, variants[name], status, code)
	}
}

func TestProbeSessionAndAccounts(t *testing.T) {
	c := sandboxClient(t)
	sid := os.Getenv("WFEB_EB_SANDBOX_SESSION")
	if sid == "" {
		t.Skip("WFEB_EB_SANDBOX_SESSION not set")
	}
	tok, _, _ := signToken(c.appID, c.key, time.Now())
	status, _, hdr, body := raw(t, http.MethodGet, "/sessions/"+sid, tok, nil)
	var sess map[string]any
	_ = json.Unmarshal(body, &sess)
	keys := make([]string, 0, len(sess))
	for k := range sess {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("GET /sessions → HTTP %d, fields %v, status=%v, access=%v", status, keys, sess["status"], sess["access"])
	logHeaders(t, "sessions", hdr)
	if ad, ok := sess["accounts_data"].([]any); ok {
		for _, a := range ad {
			m, _ := a.(map[string]any)
			hs, _ := m["identification_hashes"].([]any)
			t.Logf("accounts_data uid=%v (%d alternative hashes); primary:", m["uid"], len(hs))
			describeHash(t, fmt.Sprint(m["identification_hash"]))
			for _, alt := range hs {
				describeHash(t, fmt.Sprint(alt))
			}
		}
	}
	accounts, _ := sess["accounts"].([]any)
	for _, a := range accounts {
		uid := fmt.Sprint(a)
		st, code, h, b := raw(t, http.MethodGet, "/accounts/"+uid+"/details", tok, nil)
		var d map[string]any
		_ = json.Unmarshal(b, &d)
		t.Logf("details %s → HTTP %d %s currency=%v cash_account_type=%v hash=%v product=%v", uid, st, code,
			d["currency"], d["cash_account_type"], d["identification_hash"], d["product"])
		logHeaders(t, "details", h)
	}
}

// describeHash reports whether a hash looks like base64-encoded structure.
// Identification hashes are "<base64 JSON field list>.<base64 digest>".
func describeHash(t *testing.T, h string) {
	if spec, digest, ok := strings.Cut(h, "."); ok {
		if b, err := base64.StdEncoding.DecodeString(spec); err == nil {
			t.Logf("  hash fields %s, digest %d chars", strings.Join(strings.Fields(string(b)), ""), len(digest))
			return
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(h); err == nil {
			printable := 0
			for _, c := range b {
				if c >= 32 && c < 127 {
					printable++
				}
			}
			if len(b) > 0 && printable*100/len(b) > 90 {
				s := string(b)
				if len(s) > 200 {
					s = s[:200]
				}
				t.Logf("  hash decodes to text: %s", s)
			} else {
				t.Logf("  hash decodes to %d opaque bytes (looks like a digest)", len(b))
			}
			return
		}
	}
	t.Logf("  hash is not base64 (len %d)", len(h))
}

func logHeaders(t *testing.T, what string, h http.Header) {
	var names []string
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	t.Logf("  %s response headers: %s", what, strings.Join(names, ", "))
	for _, k := range names {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "rate") || strings.Contains(lk, "limit") || strings.Contains(lk, "retry") || strings.Contains(lk, "quota") {
			t.Logf("  %s: %s", k, h.Get(k))
		}
	}
}

func TestProbeContinuationKeys(t *testing.T) {
	c := sandboxClient(t)
	uid := os.Getenv("WFEB_EB_SANDBOX_UID")
	if uid == "" {
		t.Skip("WFEB_EB_SANDBOX_UID not set")
	}
	tok, _, _ := signToken(c.appID, c.key, time.Now())
	base := "/accounts/" + uid + "/transactions?date_from=2000-01-01&strategy=longest"
	status, _, hdr, body := raw(t, http.MethodGet, base, tok, nil)
	var p1 struct {
		Transactions    []json.RawMessage `json:"transactions"`
		ContinuationKey string            `json:"continuation_key"`
	}
	_ = json.Unmarshal(body, &p1)
	t.Logf("page 1 → HTTP %d, %d transactions, key length %d", status, len(p1.Transactions), len(p1.ContinuationKey))
	parts := strings.Split(p1.ContinuationKey, ".")
	t.Logf("  key has %d dot-separated part(s); charset sample %q…", len(parts), p1.ContinuationKey[:min(12, len(p1.ContinuationKey))])
	for i, part := range parts {
		if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(part, "=")); err == nil {
			s := string(b)
			if len(s) > 80 {
				s = s[:80]
			}
			if i == 0 {
				var payload map[string]any
				if json.Unmarshal(b, &payload) == nil {
					keys := make([]string, 0, len(payload))
					for k := range payload {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					if inner, ok := payload["continuation_key"].(string); ok {
						if ib, err := base64.StdEncoding.DecodeString(inner); err == nil {
							var ip map[string]any
							if json.Unmarshal(ib, &ip) == nil {
								for k, v := range ip {
									t.Logf("  inner (bank connector) cursor %s: %T %s", k, v, strings.Join(strings.Fields(fmt.Sprintf("%.120v", v)), " "))
								}
							}
						}
					}
					for _, k := range keys {
						v := fmt.Sprint(payload[k])
						if len(v) > 60 {
							v = v[:60] + "…"
						}
						t.Logf("  key payload %-16s = %s", k, v)
					}
				}
			}
			printable := strings.IndexFunc(s, func(r rune) bool { return r < 32 && r != 10 }) < 0
			t.Logf("  part %d: %d bytes, printable=%v %q", i, len(b), printable, map[bool]string{true: s, false: ""}[printable])
		}
	}
	logHeaders(t, "transactions", hdr)
	describeHash(t, p1.ContinuationKey)
	if p1.ContinuationKey == "" {
		return
	}
	k := url.QueryEscape(p1.ContinuationKey)
	fetch := func(label, path string) string {
		st, code, _, b := raw(t, http.MethodGet, path, tok, nil)
		var p struct {
			Transactions    []map[string]any `json:"transactions"`
			ContinuationKey string           `json:"continuation_key"`
		}
		_ = json.Unmarshal(b, &p)
		first := ""
		if len(p.Transactions) > 0 {
			first = fmt.Sprint(p.Transactions[0]["entry_reference"])
		}
		t.Logf("%-38s → HTTP %d %s, %d transactions, first ref %s, next key same as page-1 key: %v",
			label, st, code, len(p.Transactions), first, p.ContinuationKey == p1.ContinuationKey)
		return first
	}
	a := fetch("page 2", base+"&continuation_key="+k)
	b := fetch("page 2 again (same key reused)", base+"&continuation_key="+k)
	t.Logf("same key twice returns the same page: %v", a == b && a != "")
	fetch("page 2 with different date_from", "/accounts/"+uid+"/transactions?date_from=2021-01-01&strategy=longest&continuation_key="+k)
	fetch("page 2 without strategy", "/accounts/"+uid+"/transactions?date_from=2000-01-01&continuation_key="+k)
	if wait := os.Getenv("WFEB_EB_SANDBOX_KEY_WAIT"); wait != "" {
		d, _ := time.ParseDuration(wait)
		t.Logf("waiting %s before reusing the key…", d)
		time.Sleep(d)
		tok2, _, _ := signToken(c.appID, c.key, time.Now())
		tok = tok2
		fetch("page 2 after "+wait, base+"&continuation_key="+k)
	}
}
