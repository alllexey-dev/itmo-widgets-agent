package itmo

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/state"
)

var (
	ErrDeliveryIdentity = errors.New("unverified ITMO.ID login")
	errDeliveryKeys     = errors.New("ITMO.ID verification keys unavailable")
	errDeliveryRefresh  = errors.New("ITMO.ID login check incomplete")
)

// DeliveryRefresh verifies the isolated successor in the disabled delivery
// pilot. It holds no active login, cookie jar, credential writer or offer.
type DeliveryRefresh struct {
	client Client
	keys   map[string]*rsa.PublicKey
}

// PrepareDeliveryRefresh reads only ITMO.ID's fixed public key set, before
// reserving a refresh attempt. Neither the offer nor a token chooses an endpoint.
func (c *Client) PrepareDeliveryRefresh(ctx context.Context) (*DeliveryRefresh, error) {
	if c == nil || c.HTTP == nil || c.Now == nil || c.TokenURL != DefaultTokenURL {
		return nil, errDeliveryKeys
	}
	r := &DeliveryRefresh{
		client: Client{
			HTTP:     &http.Client{Transport: c.HTTP.Transport, CheckRedirect: NoRedirects, Timeout: 30 * time.Second},
			TokenURL: DefaultTokenURL, Now: c.Now, UserAgent: c.UserAgent,
		},
		keys: make(map[string]*rsa.PublicKey),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer+"/protocol/openid-connect/certs", nil)
	if err != nil {
		return nil, errDeliveryKeys
	}
	req.Header.Set("User-Agent", c.UserAgent)
	status, body, err := r.client.send(req)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || status != http.StatusOK || len(body) >= maxBody {
		return nil, errDeliveryKeys
	}
	var set jose.JSONWebKeySet
	if json.Unmarshal(body, &set) != nil {
		return nil, errDeliveryKeys
	}
	for _, k := range set.Keys {
		pub, ok := k.Key.(*rsa.PublicKey)
		if !ok || k.KeyID == "" || (k.Use != "" && k.Use != "sig") || (k.Algorithm != "" && k.Algorithm != string(jose.RS256)) {
			continue
		}
		if r.keys[k.KeyID] != nil || !k.Valid() {
			return nil, errDeliveryKeys
		}
		r.keys[k.KeyID] = pub
	}
	if len(r.keys) == 0 {
		return nil, errDeliveryKeys
	}
	return r, nil
}

// Refresh never saves, logs out or replaces the running session. Check both
// tokens returned by the issuer, not the identity copied from the candidate.
func (r *DeliveryRefresh) Refresh(ctx context.Context, offered state.Session) (state.Session, error) {
	if err := ctx.Err(); err != nil {
		return state.Session{}, err
	}
	if r == nil || r.client.Now == nil || len(r.keys) == 0 {
		return state.Session{}, errDeliveryKeys
	}
	now := r.client.Now()
	if offered.Isu <= 0 || strings.TrimSpace(offered.Sid) == "" || strings.TrimSpace(offered.RefreshToken) == "" ||
		!offered.ExpiresAt.After(now) || !offered.RefreshExpiresAt.After(now) {
		return state.Session{}, ErrDeliveryIdentity
	}
	isolated := r.client
	isolated.SetSession(&offered)
	id, err := isolated.refresh(ctx)
	if ctx.Err() != nil {
		return state.Session{}, ctx.Err()
	}
	if errors.Is(err, ErrSessionClosed) {
		return state.Session{}, ErrSessionClosed
	}
	if err != nil {
		return state.Session{}, errDeliveryRefresh
	}
	next := isolated.Session()
	if !next.ExpiresAt.After(next.RefreshedAt) || !next.RefreshExpiresAt.After(next.RefreshedAt) ||
		!next.AccessExpiresAt.After(next.RefreshedAt) {
		return state.Session{}, ErrDeliveryIdentity
	}
	if id == next.AccessToken {
		return state.Session{}, ErrDeliveryIdentity
	}
	identity, err := r.verify(id, *next)
	if err != nil || identity.isBearer() || !identity.Audience.Contains(clientID) || len(identity.Audience) != 1 {
		return state.Session{}, ErrDeliveryIdentity
	}
	access, err := r.verify(next.AccessToken, *next)
	if err != nil || !access.isBearer() || access.Subject != identity.Subject {
		return state.Session{}, ErrDeliveryIdentity
	}
	if end := access.Expiry.Time(); end.Before(next.AccessExpiresAt) {
		next.AccessExpiresAt = end
	}
	return *next, nil
}

type deliveryClaims struct {
	jwt.Claims
	Client string `json:"azp"`
	ISU    int64  `json:"isu"`
	SID    string `json:"sid"`
	Type   string `json:"typ"`
}

// Match Backend's access rule on the signed payload, not the JOSE header.
func (c deliveryClaims) isBearer() bool { return strings.EqualFold(c.Type, "Bearer") }

func (r *DeliveryRefresh) verify(raw string, expected state.Session) (deliveryClaims, error) {
	token, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil || len(token.Headers) != 1 {
		return deliveryClaims{}, ErrDeliveryIdentity
	}
	key := r.keys[token.Headers[0].KeyID]
	var claims deliveryClaims
	now := expected.RefreshedAt
	if key == nil || token.Claims(key, &claims) != nil || claims.Subject == "" || claims.Expiry == nil ||
		claims.IssuedAt == nil || !claims.Expiry.Time().After(now) || claims.Client != clientID ||
		claims.ISU != expected.Isu || claims.SID != expected.Sid ||
		claims.ValidateWithLeeway(jwt.Expected{Issuer: issuer, Time: now}, time.Minute) != nil {
		return deliveryClaims{}, ErrDeliveryIdentity
	}
	return claims, nil
}
