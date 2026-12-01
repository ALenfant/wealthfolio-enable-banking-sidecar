package enablebanking

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

var (
	testKeyOnce sync.Once
	testKey     *rsa.PrivateKey
)

func key(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	testKeyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		testKey = k
	})
	return testKey
}

const appID = "6f1c2d3e-0000-4000-8000-000000000001"

func newTestClient(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(Options{AppID: appID, PrivateKey: key(t), BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c, srv
}

func TestParsePrivateKey(t *testing.T) {
	k := key(t)
	pkcs1 := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	pkcs8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	for name, b := range map[string][]byte{"pkcs1": pkcs1, "pkcs8": pkcs8} {
		if _, err := ParsePrivateKey(b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	weak := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(small)})
	if _, err := ParsePrivateKey(weak); err == nil {
		t.Error("expected rejection of a 1024-bit key")
	}
	if _, err := ParsePrivateKey([]byte("not pem")); err == nil {
		t.Error("expected error for non-PEM input")
	}
}

func TestJWTClaimsAndCaching(t *testing.T) {
	var tokens []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		fmt.Fprint(w, `{"name":"app","environment":"SANDBOX","active":true}`)
	})
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	ctx := context.Background()
	for range 2 {
		if _, err := c.Application(ctx); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(6 * time.Minute) // past the reuse window → new token
	if _, err := c.Application(ctx); err != nil {
		t.Fatal(err)
	}
	if tokens[0] != tokens[1] || tokens[1] == tokens[2] {
		t.Fatalf("token reuse wrong: %v", tokens)
	}

	parsed, err := jwt.Parse(tokens[0], func(tok *jwt.Token) (any, error) { return &key(t).PublicKey, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithTimeFunc(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if parsed.Header["kid"] != appID {
		t.Errorf("kid = %v", parsed.Header["kid"])
	}
	claims := parsed.Claims.(jwt.MapClaims)
	if claims["iss"] != "enablebanking.com" || claims["aud"] != "api.enablebanking.com" {
		t.Errorf("claims = %v (aud must be a plain string)", claims)
	}
	iat, exp := int64(claims["iat"].(float64)), int64(claims["exp"].(float64))
	if exp-iat > 86400 || exp-iat < 3600 {
		t.Errorf("ttl = %ds", exp-iat)
	}
}

func TestErrorMapping(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   error
	}{
		{401, `{"message":"Session expired","code":401,"error":"EXPIRED_SESSION"}`, ErrSessionInvalid},
		{401, `{"message":"bad jwt","code":401}`, ErrUnauthorized},
		{429, `{"message":"limit","code":429,"error":"ASPSP_RATE_LIMIT_EXCEEDED"}`, ErrRateLimited},
		{422, `{"message":"x","code":422,"error":"PSU_HEADER_NOT_PROVIDED"}`, ErrPSUHeaders},
		{422, `{"message":"x","code":422,"error":"WRONG_TRANSACTIONS_PERIOD"}`, ErrWrongPeriod},
		{502, `{"message":"x","code":502,"error":"ASPSP_ERROR"}`, ErrASPSP},
	}
	for _, tc := range cases {
		e := parseAPIError("GET", "/x", tc.status, []byte(tc.body))
		if !errors.Is(e, tc.want) {
			t.Errorf("%s: not %v", tc.body, tc.want)
		}
	}
	if errors.Is(parseAPIError("GET", "/x", 401, []byte(`{"error":"EXPIRED_SESSION"}`)), ErrUnauthorized) {
		t.Error("expired session must not look like a JWT problem")
	}
}

// pagedServer serves the given pages in order, keyed by continuation key.
func pagedServer(t *testing.T, pages []transactionsPage, seenQueries *[]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		*seenQueries = append(*seenQueries, q.Encode())
		idx := 0
		if k := q.Get("continuation_key"); k != "" {
			fmt.Sscanf(k, "k%d", &idx)
		}
		if idx >= len(pages) {
			http.Error(w, `{"error":"WRONG_CONTINUATION_KEY"}`, 400)
			return
		}
		_ = json.NewEncoder(w).Encode(pages[idx])
	}
}

func tx(ref string) Transaction {
	return Transaction{EntryReference: ref, TransactionAmount: Amount{"EUR", "1.00"}, CreditDebitIndicator: "DBIT", Status: "BOOK"}
}

func TestTransactionsPagination(t *testing.T) {
	var queries []string
	pages := []transactionsPage{
		{Transactions: []Transaction{tx("a"), tx("b")}, ContinuationKey: "k1"},
		{Transactions: nil, ContinuationKey: "k2"}, // empty page with a key: keep going
		{Transactions: []Transaction{tx("c")}},
	}
	c, _ := newTestClient(t, pagedServer(t, pages, &queries))
	var budget []int
	got, n, err := c.Transactions(context.Background(), "uid-1",
		TransactionsQuery{DateFrom: "2026-10-01", DateTo: "2026-11-17", Strategy: "default"},
		nil, func(page int) error { budget = append(budget, page); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || n != 3 || len(budget) != 3 {
		t.Fatalf("got %d tx, %d pages, budget calls %v", len(got), n, budget)
	}
	// Parameters identical across pages, only continuation_key added.
	for i, q := range queries {
		if !strings.Contains(q, "date_from=2026-10-01") || !strings.Contains(q, "date_to=2026-11-17") || !strings.Contains(q, "strategy=default") {
			t.Errorf("page %d query %q", i, q)
		}
	}
}

func TestTransactionsRepeatedKeyFails(t *testing.T) {
	var queries []string
	pages := []transactionsPage{
		{Transactions: []Transaction{tx("a")}, ContinuationKey: "k1"},
		{Transactions: []Transaction{tx("b")}, ContinuationKey: "k1"}, // repeated
	}
	c, _ := newTestClient(t, pagedServer(t, pages, &queries))
	got, _, err := c.Transactions(context.Background(), "uid", TransactionsQuery{}, nil, nil)
	var pe *PaginationError
	if !errors.As(err, &pe) || got != nil {
		t.Fatalf("expected PaginationError and no rows, got %v rows=%d", err, len(got))
	}
}

func TestTransactionsCyclicKeysFail(t *testing.T) {
	var queries []string
	pages := []transactionsPage{
		{ContinuationKey: "k1"}, {ContinuationKey: "k2"}, {ContinuationKey: "k1"}, // A→B→A
	}
	c, _ := newTestClient(t, pagedServer(t, pages, &queries))
	if _, _, err := c.Transactions(context.Background(), "uid", TransactionsQuery{}, nil, nil); err == nil {
		t.Fatal("expected cycle to fail")
	}
}

func TestTransactionsBudgetAbort(t *testing.T) {
	var queries []string
	pages := []transactionsPage{{ContinuationKey: "k1"}, {ContinuationKey: "k2"}, {}}
	c, _ := newTestClient(t, pagedServer(t, pages, &queries))
	errBudget := errors.New("budget exhausted")
	got, n, err := c.Transactions(context.Background(), "uid", TransactionsQuery{}, nil, func(page int) error {
		if page > 2 {
			return errBudget
		}
		return nil
	})
	if !errors.Is(err, errBudget) || got != nil || n != 2 || len(queries) != 2 {
		t.Fatalf("err=%v rows=%d pages=%d requests=%d", err, len(got), n, len(queries))
	}
}

func TestPSUHeadersForwarded(t *testing.T) {
	var got http.Header
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		fmt.Fprint(w, `{"balances":[{"balance_amount":{"currency":"EUR","amount":"12.30"},"balance_type":"CLBD"}]}`)
	})
	b, err := c.Balances(context.Background(), "uid", PSUHeaders{"Psu-Ip-Address": "203.0.113.7", "Psu-User-Agent": "Firefox"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Get("Psu-Ip-Address") != "203.0.113.7" || got.Get("Psu-User-Agent") != "Firefox" {
		t.Errorf("headers = %v", got)
	}
	if len(b) != 1 || b[0].BalanceAmount.Amount != "12.30" {
		t.Errorf("balances = %+v", b)
	}
	// Unattended: no PSU header at all.
	if _, err := c.Balances(context.Background(), "uid", nil); err != nil {
		t.Fatal(err)
	}
	for k := range got {
		if strings.HasPrefix(strings.ToLower(k), "psu-") {
			t.Errorf("unattended request carried %s", k)
		}
	}
}
