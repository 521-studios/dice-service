// Package auth verifies the RS256 access tokens minted by the 521 OIDC issuer
// (auth-service in every deployed env). It was copied from
// encounter-builder-api's verifier, which has been reviewed, and Identify adds
// the dice service's rules: any 521 SPA token, PATs and service tokens.
//
// The signing keys are fetched from the provider's JWKS (discovered from its
// issuer's /.well-known/openid-configuration) and cached with periodic refresh,
// so key rotation is picked up without a redeploy and verification is offline
// on the request path.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// Config configures a Verifier.
type Config struct {
	// Issuer is the OIDC issuer, e.g. https://auth.staging.521studios.com.
	// It is both the discovery base and the expected `iss` claim.
	Issuer string
	// JWKSURL overrides discovery (mainly for tests). Empty = discover from Issuer.
	JWKSURL string
	// HTTPClient is used for discovery + JWKS fetch. nil = one that times out after fetchTimeout.
	HTTPClient *http.Client
}

// Verifier validates bearer tokens against a cached JWKS. jwksURL is resolved
// via OIDC discovery and may be empty until the first authed request if the
// provider was unreachable at startup (see NewVerifier).
//
// sem is a 1-slot channel: holding the slot is what owns jwksURL and interim. A channel, not
// a Mutex, so a request queued behind a slow discovery gives up on its OWN ctx
// rather than waiting out the holder's fetch (and sync.Once can't retry).
type Verifier struct {
	issuer     string
	httpClient *http.Client
	cache      *jwk.Cache
	sem        chan struct{}
	jwksURL    string
	interim    jwk.Set // held by sem; used while cache is empty (fetchKeys)
}

// fetchTimeout bounds every fetch from the provider. The cache's background
// refresh has no other deadline, and while it hangs, cache.Get waits for it
// whatever the request's ctx says.
const fetchTimeout = 3 * time.Second

// NewVerifier returns a Verifier for the issuer. With Config.JWKSURL set it
// registers that URL directly (tests); otherwise it discovers the JWKS from the
// issuer.
//
// OIDC discovery is NOT a fatal startup dependency: a transient provider outage
// (e.g. lets-roll staging's nightly scale-to-zero) would otherwise crash every
// Lambda cold start into a 502 at the edge. A startup discovery failure is
// logged and deferred to the first authed request, which retries; the public
// /healthz and the SigV4 service-release path never touch the provider. JWKS
// warming is likewise best-effort.
func NewVerifier(ctx context.Context, cfg Config) (*Verifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("auth: Issuer is required")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: fetchTimeout}
	}
	// The JWKS cache's background refresh goroutine lives for the ctx passed to
	// NewCache. Callers hand us a short startup-timeout ctx, which would kill that
	// goroutine ~30s after boot and freeze key rotation — so detach it (keep
	// values, drop the deadline). The passed ctx still bounds the startup fetches.
	v := &Verifier{
		issuer:     cfg.Issuer,
		httpClient: httpClient,
		cache:      jwk.NewCache(context.WithoutCancel(ctx)),
		sem:        make(chan struct{}, 1),
	}

	var err error
	jwksURL := cfg.JWKSURL
	if jwksURL != "" {
		if err := v.register(jwksURL); err != nil {
			return nil, err
		}
	} else if jwksURL, err = v.resolve(ctx); err != nil {
		slog.Warn("auth: OIDC discovery failed at startup; will retry on first authed request",
			"issuer", cfg.Issuer, "err", err)
	}

	// Best-effort warm when the jwks url is known, so a healthy boot serves the
	// first authed request without a fetch stall. A blip is fine — the first
	// authed request triggers the fetch; a persistent failure is ErrUnavailable there.
	if jwksURL != "" {
		if _, err := v.cache.Refresh(ctx, jwksURL); err != nil {
			slog.Warn("auth: initial JWKS fetch failed; will retry on first request",
				"jwks", jwksURL, "err", err)
		}
	}

	return v, nil
}

// register adds jwksURL to the cache and records it. The caller holds v.sem
// (resolve) or runs at init before the Verifier is shared.
func (v *Verifier) register(jwksURL string) error {
	if err := v.cache.Register(jwksURL,
		jwk.WithHTTPClient(v.httpClient),
		jwk.WithMinRefreshInterval(15*time.Minute),
	); err != nil {
		return fmt.Errorf("auth: register jwks: %w", err)
	}
	v.jwksURL = jwksURL
	return nil
}

// resolve returns the jwks url, discovering and registering it on first need.
func (v *Verifier) resolve(ctx context.Context) (string, error) {
	select {
	case v.sem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-v.sem }()
	if v.jwksURL != "" {
		return v.jwksURL, nil
	}
	jwksURL, err := discoverJWKS(ctx, v.httpClient, v.issuer)
	if err != nil {
		return "", err
	}
	if err := v.register(jwksURL); err != nil {
		return "", err
	}
	return v.jwksURL, nil
}

// discoverJWKS reads jwks_uri from the issuer's OIDC discovery document.
func discoverJWKS(ctx context.Context, client *http.Client, issuer string) (string, error) {
	url := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("auth: discovery %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("auth: discovery %s: status %d", url, resp.StatusCode)
	}
	var doc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", fmt.Errorf("auth: decode discovery: %w", err)
	}
	if doc.JWKSURI == "" {
		return "", fmt.Errorf("auth: discovery %s has no jwks_uri", url)
	}
	return doc.JWKSURI, nil
}

// ErrUnavailable means the issuer's keys couldn't be fetched: the credential
// wasn't judged, so it's a 500 to retry, not a 401.
var ErrUnavailable = errors.New("sign-in is unavailable")

// keys returns the provider's keys. It retries for about a second, because the
// auth service answers a burst with 429 (jwje). A provider that hangs gets 5 s in
// all, so the caller still has time to answer before the Lambda's timeout.
func (v *Verifier) keys(ctx context.Context) (jwk.Set, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for wait := 100 * time.Millisecond; ; wait *= 3 {
		set, err := v.fetchKeys(ctx)
		if err == nil || wait > time.Second {
			return set, err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, err
		}
	}
}

func (v *Verifier) fetchKeys(ctx context.Context) (jwk.Set, error) {
	jwksURL, err := v.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if set, err := v.cache.Get(ctx, jwksURL); err == nil {
		return set, nil
	}
	// Get never fetches again after a failed first fetch; it stays empty until the
	// background refresh, at least 15 minutes later. Fetch our own set to use until
	// then. Not cache.Refresh: each failed one adds another background refresh for good.
	select {
	case v.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-v.sem }()
	if v.interim == nil {
		set, err := fetchJWKS(ctx, v.httpClient, jwksURL)
		if err != nil {
			return nil, err
		}
		v.interim = set
	}
	return v.interim, nil
}

func fetchJWKS(ctx context.Context, client *http.Client, url string) (jwk.Set, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth: jwks %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auth: jwks %s: status %d", url, resp.StatusCode)
	}
	return jwk.ParseReader(resp.Body)
}

// verify parses and validates a raw token: signature (against the current
// JWKS), issuer, expiry and, when audience is set, aud. It refuses ID tokens.
func (v *Verifier) verify(ctx context.Context, raw, audience string) (jwt.Token, error) {
	set, err := v.keys(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: jwks: %w", ErrUnavailable, err)
	}
	opts := []jwt.ParseOption{
		jwt.WithKeySet(set),
		jwt.WithValidate(true),
		jwt.WithIssuer(v.issuer),
		jwt.WithAcceptableSkew(30 * time.Second),
	}
	if audience != "" {
		opts = append(opts, jwt.WithAudience(audience))
	}
	tok, err := jwt.ParseString(raw, opts...)
	if err != nil {
		return nil, err
	}
	// An ID token has the same iss, aud and key as an access token; only it has azp.
	// It travels in the sign-out URL (id_token_hint), so it must not work here (bdbgo).
	if _, ok := tok.Get("azp"); ok {
		return nil, errors.New("an ID token is not a bearer token")
	}
	if _, _, ok := actor(tok); !ok {
		return nil, errors.New("token has an act without who is acting, or in which session")
	}
	return tok, nil
}

// actor reads the act claim (RFC 8693): the sub of whoever is acting as the
// token's subject and the session's id (sid), both "" when nobody is. An act
// that names nobody, or comes without a sid, is not ok: passing it would hide
// that someone is acting, or leave nothing to find its record by.
func actor(tok jwt.Token) (sub, sid string, ok bool) {
	act, present := tok.Get("act")
	if !present {
		return "", "", true
	}
	m, _ := act.(map[string]any)
	sub, _ = m["sub"].(string)
	sid, _ = tok.PrivateClaims()["sid"].(string)
	return sub, sid, sub != "" && sid != ""
}

// ServiceTokenHeader carries a service (client-credentials) token. User tokens
// never ride here, and service tokens never ride in X-Access-Token or
// Authorization (auth-service.md, "Service tokens").
const ServiceTokenHeader = "X-Service-Token"

// maxServiceTTL caps a service token's remaining lifetime: issuers mint them
// with exp <= 5 min, and EB allows the same 30 s skew it allows on exp.
const maxServiceTTL = 5*time.Minute + 30*time.Second

func hasScope(tok jwt.Token, want string) bool {
	s, _ := tok.PrivateClaims()["scope"].(string)
	return slices.Contains(strings.Fields(s), want)
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	// The 521 SPAs send X-Access-Token (behind OAC elsewhere, Authorization is
	// taken); accepting it here lets the same client code call the dice service.
	if t := strings.TrimSpace(r.Header.Get("X-Access-Token")); t != "" {
		return t
	}
	return ""
}
