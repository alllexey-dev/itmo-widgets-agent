package backend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const deliveryPath = "/api/client/itmo-delivery"

type DeliveryReceipt struct {
	DeliveryID string `json:"deliveryId"`
	Version    int64  `json:"version"`
	Phase      string `json:"phase"`
}

type DeliveryOffer struct {
	DeliveryID         string     `json:"deliveryId"`
	PairingID          string     `json:"pairingId"`
	ExpectedVersion    *int64     `json:"expectedVersion"`
	ExpectedApprovedAt time.Time  `json:"expectedApprovedAt"`
	Itmo               SessionRef `json:"itmo"`
	ItmoGrants         []string   `json:"itmoGrants"`
	SealedBlob         string     `json:"sealedBlob"`
}

func (DeliveryOffer) String() string   { return "DeliveryOffer[redacted]" }
func (DeliveryOffer) GoString() string { return "DeliveryOffer[redacted]" }

type AgentDelivery struct {
	Receipt DeliveryReceipt `json:"receipt"`
	Offer   *DeliveryOffer  `json:"offer"`
}

var (
	deliveryUUID = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)
	errDelivery  = errors.New("invalid or unavailable session delivery")
)

func ValidDeliveryID(id string) bool {
	return id != "00000000-0000-0000-0000-000000000000" && deliveryUUID.MatchString(id)
}

// Require HTTPS and exactly 200. In particular a redirect must not forward
// the agent credential or replay a decision at another location.
type deliveryTransport struct{ http.RoundTripper }

func (t deliveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.User != nil || req.URL.RawQuery != "" || req.URL.Fragment != "" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errDelivery
	}
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &APIError{Status: resp.StatusCode}
	}
	return resp, err
}

// Keep the existing Backend envelope and client identification. No cookie
// jar, upstream messages, error codes, transport details or decoder text.
func (c Client) delivery(ctx context.Context, method, path string, body, out any) error {
	if !strings.HasPrefix(c.Token, "iwc_") || len(c.Token) <= 4 || c.HTTP == nil {
		return errDelivery
	}
	base := c.HTTP.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c.HTTP = &http.Client{Transport: deliveryTransport{base}, Timeout: c.HTTP.Timeout}
	var unit map[string]json.RawMessage
	if out == nil {
		out = &unit
	}
	if err := c.do(ctx, method, path, 0, body, out); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if status := StatusOf(err); status != 0 {
			return &APIError{Status: status}
		}
		return errDelivery
	}
	if out == &unit && (unit == nil || len(unit) != 0) {
		return errDelivery
	}
	return nil
}

func (c *Client) RegisterDelivery(ctx context.Context, pairingID string) error {
	if !ValidDeliveryID(pairingID) {
		return errDelivery
	}
	return c.delivery(ctx, http.MethodPost, deliveryPath+"/register", map[string]string{"pairingId": pairingID}, nil)
}

func (c *Client) FetchDelivery(ctx context.Context) (AgentDelivery, error) {
	var d AgentDelivery
	if err := c.delivery(ctx, http.MethodGet, deliveryPath, nil, &d); err != nil {
		return AgentDelivery{}, err
	}
	r, o := d.Receipt, d.Offer
	switch r.Phase {
	case "EMPTY":
		if r.Version == 0 && r.DeliveryID == "" && o == nil {
			return d, nil
		}
	case "CANCELLED", "ACKED":
		if r.Version > 0 && ValidDeliveryID(r.DeliveryID) && o == nil {
			return d, nil
		}
	case "PENDING":
		if o == nil || r.Version <= 0 || !ValidDeliveryID(r.DeliveryID) || o.DeliveryID != r.DeliveryID ||
			!ValidDeliveryID(o.PairingID) || o.ExpectedVersion == nil || *o.ExpectedVersion != r.Version-1 ||
			len(o.SealedBlob) > base64.RawURLEncoding.EncodedLen(16384) {
			break
		}
		blob, err := base64.RawURLEncoding.Strict().DecodeString(o.SealedBlob)
		if err == nil && len(blob) >= 48 && base64.RawURLEncoding.EncodeToString(blob) == o.SealedBlob {
			return d, nil
		}
	}
	return AgentDelivery{}, errDelivery
}

func (c *Client) DecideDelivery(ctx context.Context, r DeliveryReceipt, decision string) error {
	if r.Phase != "PENDING" || r.Version <= 0 || !ValidDeliveryID(r.DeliveryID) || (decision != "ACK" && decision != "REJECT") {
		return errDelivery
	}
	return c.delivery(ctx, http.MethodPost, deliveryPath+"/decision", struct {
		DeliveryID string `json:"deliveryId"`
		Version    int64  `json:"version"`
		Decision   string `json:"decision"`
	}{r.DeliveryID, r.Version, decision}, nil)
}

// DeliveryMe is a fresh check of the actual login, not a cached pairing claim.
func (c *Client) DeliveryMe(ctx context.Context) (ClientMe, error) {
	var me ClientMe
	if err := c.delivery(ctx, http.MethodGet, "/api/client/me", nil, &me); err != nil {
		return ClientMe{}, err
	}
	return me, nil
}
