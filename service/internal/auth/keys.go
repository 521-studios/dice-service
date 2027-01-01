package auth

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// ErrUnavailable means the issuer's keys couldn't be fetched: the token
// wasn't judged, so it's a 500 to retry, not a 401.
var ErrUnavailable = errors.New("sign-in is unavailable")

const (
	keysTTL    = 15 * time.Minute // a known key is used this long before the set is fetched again
	retryAfter = time.Minute      // the soonest a set we have is fetched again: for an unknown key, or after a failure
	fetchLimit = 5 * time.Second  // all the tries of one fetch together
)

// Keys are the issuer's signing keys, fetched when a request needs them. A
// Lambda is frozen between requests, so nothing refreshes them behind it.
type Keys struct {
	issuer string
	client *http.Client
	now    func() time.Time
	slot   chan keySet // holds the one set; whoever took it owns it, and waiters give up on their own ctx
}

// wallClock leaves out Go's monotonic clock, which can stand still while a
// Lambda is frozen and would make old keys look fresh.
func wallClock() time.Time { return time.Now().Round(0) }

type keySet struct {
	keys    map[string]*rsa.PublicKey // by kid; nil until the first fetch succeeds
	fetched time.Time
	tried   time.Time // the last attempt, failed ones included
}

func NewKeys(issuer string) *Keys {
	k := &Keys{issuer: issuer, client: &http.Client{Timeout: 3 * time.Second}, now: wallClock, slot: make(chan keySet, 1)}
	k.slot <- keySet{}
	return k
}

// Key returns the key named kid. While the issuer is down it keeps using the
// keys it has; ErrUnavailable means it can't say.
func (k *Keys) Key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	var set keySet
	select {
	case set = <-k.slot:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
	defer func() { k.slot <- set }()

	key, known := set.keys[kid]
	now := k.now()
	due := set.keys == nil || !known || now.Sub(set.fetched) >= keysTTL
	if due && (set.keys == nil || now.Sub(set.tried) >= retryAfter) {
		// Not cut short by this caller leaving: a failure counts for everyone.
		keys, err := k.fetch(context.WithoutCancel(ctx))
		set.tried = now
		if err != nil {
			slog.Warn("auth: fetching the issuer's keys failed", "have", len(set.keys), "err", err)
		} else {
			set.keys, set.fetched = keys, now
			key, known = keys[kid]
		}
	}
	switch {
	case known:
		return key, nil
	case set.tried.After(set.fetched): // the last fetch failed, so the key may be a new one
		return nil, fmt.Errorf("%w: no keys from %s", ErrUnavailable, k.issuer)
	}
	return nil, fmt.Errorf("unknown signing key %q", kid)
}

// fetch tries three times, because auth-service answers a burst with 429.
func (k *Keys) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchLimit)
	defer cancel()
	for wait := 200 * time.Millisecond; ; wait *= 3 {
		keys, err := k.fetchOnce(ctx)
		if err == nil || wait > time.Second {
			return keys, err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, err
		}
	}
}

func (k *Keys) fetchOnce(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	var doc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := k.get(ctx, strings.TrimRight(k.issuer, "/")+"/.well-known/openid-configuration", &doc); err != nil {
		return nil, err
	}
	if doc.Issuer != k.issuer || doc.JWKSURI == "" {
		return nil, fmt.Errorf("discovery names issuer %q and keys at %q", doc.Issuer, doc.JWKSURI)
	}
	var jwks struct {
		Keys []struct {
			Kty, Use, Kid, N, E string
		} `json:"keys"`
	}
	if err := k.get(ctx, doc.JWKSURI, &jwks); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, j := range jwks.Keys {
		if j.Kty != "RSA" || (j.Use != "" && j.Use != "sig") {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(j.N)
		e, errE := base64.RawURLEncoding.DecodeString(j.E)
		if errN != nil || errE != nil || j.Kid == "" || len(n) < 256 || len(e) == 0 || len(e) > 4 {
			slog.Warn("auth: skipped an unusable key", "kid", j.Kid)
			continue
		}
		keys[j.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(keys) == 0 {
		return nil, errors.New("the issuer has no RSA signing keys")
	}
	return keys, nil
}

func (k *Keys) get(ctx context.Context, url string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into); err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	return nil
}
