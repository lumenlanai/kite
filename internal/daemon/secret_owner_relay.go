package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// relayIdentityHTTPError carries the status so callers can tell an explicit
// rejection from a relay that simply could not answer.
type relayIdentityHTTPError struct{ Status int }

func (e *relayIdentityHTTPError) Error() string {
	return fmt.Sprintf("relay identity: HTTP %d", e.Status)
}

func fetchRelayOwner(ctx context.Context, cfg *Config) (string, error) {
	endpoint := relayHTTPURL(cfg.RelayURL, "/v1/daemon/identity")
	if endpoint == "" || cfg.Token == "" {
		return "", errors.New("relay identity: missing relay URL or machine token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", errors.New("relay identity: invalid request")
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:       15 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("relay identity: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", &relayIdentityHTTPError{Status: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024))
	if err != nil {
		return "", errors.New("relay identity: read failed")
	}
	var identity struct {
		MachineID string `json:"machineId"`
		Owner     string `json:"owner"`
	}
	if err := json.Unmarshal(body, &identity); err != nil {
		return "", errors.New("relay identity: invalid response")
	}
	owner := strings.TrimSpace(identity.Owner)
	if identity.MachineID != cfg.MachineID || owner == "" {
		return "", errors.New("relay identity: missing owner or mismatched machine ID")
	}
	return owner, nil
}
