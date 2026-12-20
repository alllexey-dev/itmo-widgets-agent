package delivery_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/backend"
	"github.com/alllexey-dev/itmo-widgets-agent/internal/delivery"
)

// Backend fixtures agentDelivery, RegisterDeliveryRequest and DeliveryDecisionRequest.
// The bytes are the synthetic opaque 0..47 fixture, not a credential.
const (
	pending    = `{"receipt":{"deliveryId":"00000000-0000-4000-8000-000000000790","version":1,"phase":"PENDING"},"offer":{"deliveryId":"00000000-0000-4000-8000-000000000790","pairingId":"00000000-0000-4000-8000-000000000789","expectedVersion":0,"expectedApprovedAt":"2026-10-12T09:00:00Z","itmo":{"sid":"synthetic-new","expiresAt":"2026-12-11T09:00:00Z"},"itmoGrants":["itmo:refresh:student-personal-cabinet"],"sealedBlob":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4v"}}`
	register   = `{"pairingId":"00000000-0000-4000-8000-000000000789"}`
	connection = "00000000-0000-4000-8000-000000000601"
	prefix     = "/api/client/itmo-delivery"
)

var approved = time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)

func now() time.Time { return approved.Add(time.Minute) }

type owner struct {
	pair                            delivery.Pair
	stage                           *delivery.Stage
	authenticated                   delivery.Stage
	fail                            error
	omit                            bool
	refreshes, activated, discarded int
}

func (o *owner) State(context.Context) (delivery.Pair, *delivery.Stage, error) {
	return o.pair, o.stage, nil
}

func (o *owner) VerifyAndStage(_ context.Context, _ delivery.Stage, blob string) error {
	if o.fail != nil {
		return o.fail
	}
	if blob != "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4v" {
		return delivery.ErrUnusable
	}
	if o.stage == nil && !o.omit {
		o.refreshes++
		proof := o.authenticated // simulated authenticated output, never copied from the server input
		o.stage = &proof
	}
	return nil
}

func (o *owner) Activate(_ context.Context, s delivery.Stage, at time.Time) error {
	if o.stage == nil || *o.stage != s || o.pair != s.Base {
		return delivery.ErrStale
	}
	o.pair.Active, o.pair.Version, o.pair.ApprovedAt = s.Session, s.Version, at
	o.stage = nil
	o.activated++
	return nil
}
func (o *owner) Discard(_ context.Context, s delivery.Stage) error {
	if o.stage == nil || *o.stage != s || o.pair != s.Base {
		return delivery.ErrStale
	}
	o.stage = nil
	o.discarded++
	return nil
}

type relay struct {
	t               *testing.T
	me              backend.ClientMe
	slot            backend.AgentDelivery
	decisions       []string
	register, reads int
	lose            string
	status          int
	afterPost       func()
}

func setup(t *testing.T) (*backend.Client, *relay, *owner) {
	t.Helper()
	r := &relay{t: t}
	if err := json.Unmarshal([]byte(pending), &r.slot); err != nil {
		t.Fatal(err)
	}
	old := backend.SessionRef{Sid: "synthetic-current", ExpiresAt: approved.Add(90 * 24 * time.Hour)}
	r.me = backend.ClientMe{Isu: 100001, Connection: backend.Connection{ID: connection, Client: "agent", ClientID: backend.AgentClientID, ApprovedAt: approved,
		Itmo: &old, ItmoStatus: "ok", ItmoGrants: []string{backend.RefreshGrantID}}}
	o := &owner{pair: delivery.Pair{RetainedV2: true, ISU: 100001, ConnectionID: connection,
		PairingID: "00000000-0000-4000-8000-000000000789", ApprovedAt: approved, Active: old}}
	o.authenticated = delivery.Stage{Base: o.pair, DeliveryID: "00000000-0000-4000-8000-000000000790", Version: 1,
		Session: backend.SessionRef{Sid: "synthetic-new", ExpiresAt: approved.Add(60 * 24 * time.Hour)}, Grant: backend.RefreshGrantID}
	return &backend.Client{Token: "iwc_synthetic", BaseURL: "https://backend.invalid", HTTP: &http.Client{Transport: r}}, r, o
}

func (r *relay) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") != "Bearer iwc_synthetic" || req.Header.Get("Cookie") != "" || req.URL.RawQuery != "" {
		r.t.Fatal("unsafe request")
	}
	var body []byte
	if req.Body != nil {
		defer req.Body.Close()
		body, _ = io.ReadAll(req.Body)
		if req.Header.Get("Content-Type") != "application/json" || len(body) > 24<<10 {
			r.t.Fatal("bad request body")
		}
	}
	data := "{}"
	switch req.Method + " " + req.URL.Path {
	case "POST " + prefix + "/register":
		if string(body) != register {
			r.t.Fatal("wrong register request")
		}
		r.register++
	case "GET " + prefix:
		r.reads++
		b, _ := json.Marshal(r.slot)
		data = string(b)
	case "GET /api/client/me":
		b, _ := json.Marshal(r.me)
		data = string(b)
	case "POST " + prefix + "/decision":
		ack := fmt.Sprintf(`{"deliveryId":"%s","version":%d,"decision":"ACK"}`, r.slot.Receipt.DeliveryID, r.slot.Receipt.Version)
		decision := ""
		switch string(body) {
		case ack:
			decision = "ACK"
		case strings.Replace(ack, "ACK", "REJECT", 1):
			decision = "REJECT"
		default:
			r.t.Fatal("wrong decision request")
		}
		r.decisions = append(r.decisions, decision)
		if r.lose == "before" {
			return nil, errors.New("private-before")
		}
		if decision == "ACK" {
			r.accept()
		} else {
			r.slot.Receipt.Phase = "CANCELLED"
			r.slot.Offer = nil
		}
		if r.lose == "after" {
			return nil, errors.New("private-after")
		}
	default:
		r.t.Fatal("unexpected route")
	}
	if req.Method == http.MethodPost && r.afterPost != nil {
		r.afterPost()
	}
	status := r.status
	if status == 0 {
		status = 200
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Cache-Control": {"no-store"}, "Location": {"https://elsewhere.invalid"}},
		Body: io.NopCloser(strings.NewReader(`{"success":true,"data":` + data + `,"error":null}`))}, nil
}

func (r *relay) accept() {
	r.slot.Receipt.Phase = "ACKED"
	r.me.Connection.Itmo = &r.slot.Offer.Itmo
	r.me.Connection.ApprovedAt = now()
	r.slot.Offer = nil
}

func TestExplicitRegistrationRequiresRetainedCurrentV2Pair(t *testing.T) {
	c, r, o := setup(t)
	o.pair.RetainedV2 = false
	if delivery.Register(t.Context(), c, o, now) == nil || delivery.Step(t.Context(), c, o, now) == nil || r.reads != 0 {
		t.Fatal("legacy login enrolled")
	}
	o.pair.RetainedV2 = true
	r.me.Isu++
	if delivery.Register(t.Context(), c, o, now) == nil || r.register != 0 {
		t.Fatal("cross-account registration")
	}
	r.me.Isu--
	if err := delivery.Register(t.Context(), c, o, now); err != nil || r.register != 1 {
		t.Fatal("failed explicit registration")
	}
}

func TestDeliveryLostAckBeforeOrAfterCommit(t *testing.T) {
	for _, lose := range []string{"", "before", "after"} {
		t.Run("lost-"+lose, func(t *testing.T) {
			c, r, o := setup(t)
			r.lose = lose
			err := delivery.Step(t.Context(), c, o, now)
			if lose != "" {
				if err == nil || strings.Contains(err.Error(), "private") || o.activated != 0 || o.stage == nil || o.pair != o.authenticated.Base {
					t.Fatal("uncertain ACK activated, erased or disclosed local state")
				}
				// A restart: only the durable owner metadata survives.
				r.lose = ""
				err = delivery.Step(t.Context(), c, o, now)
			}
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"ACK"}
			if lose == "before" {
				want = append(want, "ACK")
			}
			if !slices.Equal(r.decisions, want) || o.refreshes != 1 || o.activated != 1 || o.stage != nil || o.pair.Active != o.authenticated.Session || o.pair.ApprovedAt != now() {
				t.Fatal("wrong login or repeated refresh/activation")
			}
			if delivery.Step(t.Context(), c, o, now) != nil || o.activated != 1 {
				t.Fatal("terminal receipt replayed")
			}
		})
	}
}

func (r *relay) replacePending() {
	const next = "00000000-0000-4000-8000-000000000791"
	r.slot.Receipt.Version, r.slot.Receipt.DeliveryID = 2, next
	*r.slot.Offer.ExpectedVersion, r.slot.Offer.DeliveryID = 1, next
	r.slot.Offer.Itmo.Sid = "synthetic-second"
}

func TestNewOfferAfterMissingACancellation(t *testing.T) {
	c, r, o := setup(t)
	r.lose = "before"
	if delivery.Step(t.Context(), c, o, now) == nil || o.stage == nil {
		t.Fatal("expected a staged login and a lost ACK")
	}
	old := o.pair
	// Offline while the phone cancels, cleans up and submits a different offer.
	r.replacePending()
	o.authenticated.Version, o.authenticated.DeliveryID = 2, "00000000-0000-4000-8000-000000000791"
	o.authenticated.Session.Sid = "synthetic-second"
	r.lose = "after"
	if delivery.Step(t.Context(), c, o, now) == nil || o.pair != old || o.activated != 0 ||
		o.discarded != 1 || o.stage == nil || *o.stage != o.authenticated {
		t.Fatal("the first stage should be replaced, not the current login")
	}
	r.lose = ""
	if err := delivery.Step(t.Context(), c, o, now); err != nil {
		t.Fatal(err)
	}
	if o.refreshes != 2 || o.activated != 1 || o.pair.Version != 2 || o.pair.Active != o.authenticated.Session ||
		o.stage != nil || !slices.Equal(r.decisions, []string{"ACK", "ACK"}) {
		t.Fatal("missed cancellation blocked a later delivery or replayed a login")
	}
}

func TestConflictingOfferDoesNotDiscardAStage(t *testing.T) {
	for name, change := range map[string]func(*relay){
		"same version": func(r *relay) { r.slot.Offer.Itmo.Sid = "changed" },
		"newer on another pairing": func(r *relay) {
			r.replacePending()
			r.slot.Offer.PairingID = connection
		},
		"newer with a different login": func(r *relay) {
			r.replacePending()
			r.me.Connection.Itmo.Sid = "other"
		},
		"same delivery id": func(r *relay) {
			r.slot.Receipt.Version, *r.slot.Offer.ExpectedVersion = 2, 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, r, o := setup(t)
			r.lose = "before"
			if delivery.Step(t.Context(), c, o, now) == nil || o.stage == nil {
				t.Fatal("expected a staged login")
			}
			stage := *o.stage
			r.lose = ""
			change(r)
			if !errors.Is(delivery.Step(t.Context(), c, o, now), delivery.ErrStale) ||
				o.stage == nil || *o.stage != stage || o.discarded != 0 || o.activated != 0 || len(r.decisions) != 1 {
				t.Fatal("conflict overwrote a staged login")
			}
		})
	}
}

func TestPendingNeedsIndependentDurableProofOfExactBindings(t *testing.T) {
	for name, change := range map[string]func(*relay, *owner){
		"wrong caller":               func(r *relay, o *owner) { r.me.Isu++ },
		"other client":               func(r *relay, o *owner) { r.me.Connection.ClientID = "other-agent" },
		"stale login":                func(r *relay, o *owner) { r.me.Connection.Itmo.Sid = "different" },
		"different pairing":          func(r *relay, o *owner) { r.slot.Offer.PairingID = connection },
		"old approval":               func(r *relay, o *owner) { r.slot.Offer.ExpectedApprovedAt = now() },
		"non-successor":              func(r *relay, o *owner) { r.slot.Receipt.Version++ },
		"missing version":            func(r *relay, o *owner) { r.slot.Offer.ExpectedVersion = nil },
		"corrupt packet":             func(r *relay, o *owner) { r.slot.Offer.SealedBlob = "private!" },
		"refresh user":               func(r *relay, o *owner) { o.authenticated.Base.ISU++ },
		"decrypted pairing":          func(r *relay, o *owner) { o.authenticated.Base.PairingID = connection },
		"decrypted connection":       func(r *relay, o *owner) { o.authenticated.Base.ConnectionID = o.pair.PairingID },
		"decrypted version":          func(r *relay, o *owner) { o.authenticated.Version++ },
		"decrypted sid":              func(r *relay, o *owner) { o.authenticated.Session.Sid = "other" },
		"decrypted expiry":           func(r *relay, o *owner) { o.authenticated.Session.ExpiresAt = now() },
		"decrypted grant":            func(r *relay, o *owner) { o.authenticated.Grant = "itmo:sso" },
		"not durable":                func(r *relay, o *owner) { o.omit = true },
		"temporary verifier failure": func(r *relay, o *owner) { o.fail = errors.New("private reason") },
	} {
		t.Run(name, func(t *testing.T) {
			c, r, o := setup(t)
			change(r, o)
			err := delivery.Step(t.Context(), c, o, now)
			if err == nil || strings.Contains(err.Error(), "private") || len(r.decisions) != 0 || o.activated != 0 {
				t.Fatal("unverified delivery decided or disclosed")
			}
		})
	}
}

func TestRejectOnlyDefinitiveFailures(t *testing.T) {
	for _, change := range []func(*relay, *owner){
		func(r *relay, o *owner) { o.fail = delivery.ErrUnusable },
		func(r *relay, o *owner) { r.slot.Offer.ItmoGrants = append(r.slot.Offer.ItmoGrants, "itmo:sso") },
		func(r *relay, o *owner) { r.slot.Offer.ItmoGrants = nil },
		func(r *relay, o *owner) { r.slot.Offer.Itmo.ExpiresAt = now() },
		func(r *relay, o *owner) { r.slot.Offer.Itmo.ExpiresAt = now().Add(92 * 24 * time.Hour) },
		func(r *relay, o *owner) { r.slot.Offer.Itmo.Sid = o.pair.Active.Sid },
	} {
		c, r, o := setup(t)
		change(r, o)
		if delivery.Step(t.Context(), c, o, now) != nil || !slices.Equal(r.decisions, []string{"REJECT"}) || o.activated != 0 || o.refreshes != 0 {
			t.Fatal("unusable delivery not rejected safely")
		}
	}
}

func TestAckReceiptIsNotCurrentSessionAuthority(t *testing.T) {
	for name, change := range map[string]func(*relay, *owner){
		"other owner":         func(r *relay, o *owner) { r.me.Isu++ },
		"other connection":    func(r *relay, o *owner) { r.me.Connection.ID = o.pair.PairingID },
		"new pairing locally": func(r *relay, o *owner) { o.pair.PairingID = connection },
		"unknown approval":    func(r *relay, o *owner) { r.me.Connection.ApprovedAt = approved },
		"revocation":          func(r *relay, o *owner) { r.me.Connection.RevokedAt = &approved },
		"closed":              func(r *relay, o *owner) { r.me.Connection.ItmoStatus = "closed" },
		"logged out":          func(r *relay, o *owner) { r.me.Connection.Itmo = nil },
		"replaced sid":        func(r *relay, o *owner) { r.me.Connection.Itmo.Sid = "newer" },
		"mismatching expiry":  func(r *relay, o *owner) { r.me.Connection.Itmo.ExpiresAt = now() },
		"wider grants":        func(r *relay, o *owner) { r.me.Connection.ItmoGrants = append(r.me.Connection.ItmoGrants, "itmo:sso") },
		"stale id":            func(r *relay, o *owner) { r.slot.Receipt.DeliveryID = connection },
		"stale version":       func(r *relay, o *owner) { r.slot.Receipt.Version++ },
		"disabled":            func(r *relay, o *owner) { r.status = 403 },
		"conflict":            func(r *relay, o *owner) { r.status = 409 },
		"redirect":            func(r *relay, o *owner) { r.status = 307 },
	} {
		t.Run(name, func(t *testing.T) {
			c, r, o := setup(t)
			r.lose = "after"
			if delivery.Step(t.Context(), c, o, now) == nil {
				t.Fatal("missing uncertain ACK")
			}
			r.lose = ""
			change(r, o)
			if delivery.Step(t.Context(), c, o, now) == nil || o.activated != 0 || o.discarded != 0 || len(r.decisions) != 1 {
				t.Fatal("stale receipt changed local state")
			}
		})
	}
}

func TestCancelledOrExpiredStagingDoesNotActivate(t *testing.T) {
	c, r, o := setup(t)
	r.lose = "before"
	if delivery.Step(t.Context(), c, o, now) == nil {
		t.Fatal("missing lost response")
	}
	r.slot.Receipt.Phase, r.slot.Offer = "CANCELLED", nil
	if delivery.Step(t.Context(), c, o, now) != nil || o.activated != 0 || o.discarded != 1 || o.pair != o.authenticated.Base {
		t.Fatal("cancel must discard only this stage")
	}
	c, r, o = setup(t)
	r.lose = "after"
	if delivery.Step(t.Context(), c, o, now) == nil {
		t.Fatal("missing lost response")
	}
	if delivery.Step(t.Context(), c, o, func() time.Time { return o.authenticated.Session.ExpiresAt }) == nil || o.activated != 0 {
		t.Fatal("recovered an expired login")
	}
}
