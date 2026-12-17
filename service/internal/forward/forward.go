// Package forward sends a bound Pixel's phone-app roll to the app it's bound
// to (only lets-roll so far). It's the dice service's only outbound call.
package forward

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Outcome says what became of a forward, which decides what the dice
// service records (521-architect #49).
type Outcome int

const (
	// Unknown: lets-roll may have rolled it (a timeout or a 5xx), so the dice
	// service records nothing rather than risk counting the face twice. The
	// zero value, so a forgotten outcome never double-counts.
	Unknown Outcome = iota
	// Delivered: lets-roll rolled it, and counted it through the dice service.
	Delivered
	// NotSent: lets-roll certainly didn't roll it (it was never sent, or was
	// refused before rolling), so the dice service keeps it itself.
	NotSent
)

// Roll is lets-roll's POST /api/v1/games/:game_id/pixel_rolls body.
type Roll struct {
	OnBehalfOf  string `json:"on_behalf_of"`
	CharacterID string `json:"character_id,omitempty"`
	Pixel       Pixel  `json:"pixel"`
}

// Pixel is the face, in the Pixels app's own field names.
type Pixel struct {
	DieType      string   `json:"dieType"`
	FaceValue    int      `json:"faceValue"`
	PixelName    string   `json:"pixelName,omitempty"`
	BatteryLevel *float64 `json:"batteryLevel,omitempty"`
	DeviceID     string   `json:"device_id"`
}

// LetsRoll forwards to one lets-roll host.
type LetsRoll struct {
	URL    string // e.g. https://staging.lets-roll.org
	Client *http.Client
	Token  func(context.Context) (string, error) // an lr:pixel-roll service token
}

// Forward posts r to the game. The error says why it wasn't Delivered.
func (l LetsRoll) Forward(ctx context.Context, gameID string, r Roll) (Outcome, error) {
	tok, err := l.Token(ctx)
	if err != nil {
		return NotSent, fmt.Errorf("forward: token: %w", err)
	}
	body, err := json.Marshal(r)
	if err != nil {
		return NotSent, fmt.Errorf("forward: %w", err)
	}
	u := strings.TrimSuffix(l.URL, "/") + "/api/v1/games/" + url.PathEscape(gameID) + "/pixel_rolls"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return NotSent, fmt.Errorf("forward: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Token", tok)
	res, err := l.Client.Do(req)
	if err != nil {
		// Only a failed connection is certain not to have reached lets-roll.
		var op *net.OpError
		var dns *net.DNSError
		if (errors.As(err, &op) && op.Op == "dial") || errors.As(err, &dns) {
			return NotSent, fmt.Errorf("forward: %w", err)
		}
		return Unknown, fmt.Errorf("forward: %w", err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		return Delivered, nil
	// 4xx is refused before rolling. Any 5xx may come after: lets-roll's
	// CloudFront turns an origin 502 (a worker dying mid-roll) into a 503.
	case res.StatusCode < 500:
		return NotSent, fmt.Errorf("forward: lets-roll said %d", res.StatusCode)
	default:
		return Unknown, fmt.Errorf("forward: lets-roll said %d", res.StatusCode)
	}
}

// ClientCredentials mints a service token from auth-service.
// ponytail: a token per forward (no cache); cache it for a few minutes if
// forwards get frequent.
type ClientCredentials struct {
	TokenURL, ClientID, ClientSecret, Scope string
	Client                                  *http.Client
}

// Token returns a fresh access token.
func (c ClientCredentials) Token(ctx context.Context) (string, error) {
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {c.Scope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(c.ClientSecret))
	res, err := c.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("auth-service said %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("auth-service token response: no access_token (%v)", err)
	}
	return out.AccessToken, nil
}
