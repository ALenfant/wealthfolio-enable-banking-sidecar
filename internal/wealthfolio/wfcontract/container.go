//go:build contract

package wfcontract

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"golang.org/x/crypto/argon2"
)

// Password is the password of the servers Start runs.
const Password = "contract-password"

// DefaultImage is the Wealthfolio image the contract tests run against unless
// WFEB_CONTRACT_WF_IMAGE names another.
const DefaultImage = "wealthfolio/wealthfolio:3.13.1"

// Start runs a Wealthfolio server container for the test and returns its
// base URL.
func Start(t *testing.T) string {
	t.Helper()
	url, logs, stop, err := Launch(context.Background())
	t.Cleanup(stop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("last Wealthfolio log lines:\n%s", logs())
		}
	})
	return url
}

// Launch runs a Wealthfolio server container and returns its base URL, a
// function returning its last log lines, and a function that stops it.
func Launch(ctx context.Context) (url string, logs func() string, stop func(), err error) {
	image := os.Getenv("WFEB_CONTRACT_WF_IMAGE")
	if image == "" {
		image = DefaultImage
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	const m, it, p = 19456, 2, 1
	hash := argon2.IDKey([]byte(Password), salt, it, m, p, 32)
	enc := base64.RawStdEncoding
	phc := fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", m, it, p, enc.EncodeToString(salt), enc.EncodeToString(hash))
	ctr, err := testcontainers.Run(ctx, image,
		testcontainers.WithExposedPorts("8088/tcp"),
		testcontainers.WithEnv(map[string]string{
			"WF_LISTEN_ADDR": "0.0.0.0:8088", "WF_DB_PATH": "/data/wealthfolio.db",
			"WF_SECRET_KEY": base64.StdEncoding.EncodeToString(secret), "WF_AUTH_PASSWORD_HASH": phc,
			"WF_COOKIE_SECURE": "true", "WF_CORS_ALLOW_ORIGINS": "http://localhost:8088",
		}),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/api/v1/healthz").WithPort("8088/tcp").WithStartupTimeout(2*time.Minute)),
	)
	stop = func() {
		if ctr != nil {
			_ = testcontainers.TerminateContainer(ctr)
		}
	}
	logs = func() string {
		if ctr == nil {
			return ""
		}
		r, err := ctr.Logs(ctx)
		if err != nil {
			return ""
		}
		defer r.Close()
		data, _ := io.ReadAll(r)
		lines := strings.Split(string(data), "\n")
		return strings.Join(lines[max(0, len(lines)-40):], "\n")
	}
	if err != nil {
		return "", logs, stop, fmt.Errorf("start %s: %w", image, err)
	}
	url, err = ctr.PortEndpoint(ctx, "8088/tcp", "http")
	return url, logs, stop, err
}
