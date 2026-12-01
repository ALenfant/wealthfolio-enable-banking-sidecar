// Package wfcontract holds the scenarios that pin the Wealthfolio behaviour
// the sidecar relies on (DESIGN.md §17). They run against a real Wealthfolio
// in the contract tests and against the fake (wffake) in every test run, so
// the fake cannot drift from the real server.
package wfcontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// Client sends raw requests to a Wealthfolio server, as the scenarios need
// endpoints the sidecar's client does not expose.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// HTTPError is a non-2xx response.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body) }

// Dial logs in to the server at base (scheme://host:port).
func Dial(base, password string) (*Client, error) {
	c := &Client{base: base, http: &http.Client{}}
	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/auth/login", bytes.NewReader([]byte(fmt.Sprintf(`{"password":%q}`, password))))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(resp.Body)
		return nil, &HTTPError{Status: resp.StatusCode, Body: string(b)}
	}
	for _, ck := range resp.Cookies() {
		if ck.Name == "wf_session" {
			c.token = ck.Value
		}
	}
	return c, nil
}

// Do sends a request below /api/v1 with a JSON body, decoding the response
// into out when it is not nil.
func (c *Client) Do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+"/api/v1"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return &HTTPError{Status: resp.StatusCode, Body: string(b)}
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}
