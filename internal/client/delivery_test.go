package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"Grail/internal/model"
)

func submitRequest() model.SubmitDeliveryRequest {
	return model.SubmitDeliveryRequest{
		DeliveryID:  "ci-abc",
		IssuedAt:    "2026-12-14T00:00:00Z",
		Environment: "production",
		EnvManifest: model.EnvManifestRef{Path: "deploy/production.yaml", Revision: "deadbeef", Digest: "sha256:" + strings.Repeat("0", 64)},
		Services:    []model.DeliveryService{},
		Migrations:  []model.DeliveryMigration{},
		Constraints: model.DeliveryConstraints{ChangeScope: []string{"binary"}, RequiredCapabilities: []string{"read"}},
	}
}

// deliveryEnvelope 是原站提交交付后回给的签名信封（负载含服务端分配的 seq、issuer）。
const deliveryEnvelope = `{"payload":{"delivery_id":"ci-abc","seq":7,"issuer":"origin","issued_at":"2026-12-14T00:00:00Z",` +
	`"environment":"production","services":[],"migrations":[],"constraints":{}},` +
	`"signature":{"key_id":"origin-key","alg":"ed25519","value":"c3Jj"}}`

func TestSubmitDeliverySendsManifestWithoutServerFields(t *testing.T) {
	var body map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/deliveries" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer publish-token" {
			t.Errorf("unexpected credentials: %q", r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, deliveryEnvelope)
	}))
	defer server.Close()

	status, envelope, err := New(server.URL).WithBearer("publish-token").SubmitDelivery(t.Context(), submitRequest())
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if status != http.StatusCreated || envelope.Signature.KeyID != "origin-key" {
		t.Fatalf("unexpected receipt status/signature: %d %+v", status, envelope.Signature)
	}
	var manifest model.DeliveryManifest
	if err := json.Unmarshal(envelope.Payload, &manifest); err != nil {
		t.Fatalf("decode envelope payload: %v", err)
	}
	if manifest.DeliveryID != "ci-abc" || manifest.Seq != 7 || manifest.Issuer != "origin" {
		t.Fatalf("unexpected signed manifest: %+v", manifest)
	}
	if _, ok := body["seq"]; ok {
		t.Fatalf("request must not carry the server-assigned seq: %v", body)
	}
	if _, ok := body["issuer"]; ok {
		t.Fatalf("request must not carry the server-assigned issuer: %v", body)
	}
	if _, ok := body["delivery_id"]; !ok {
		t.Fatalf("request must carry delivery_id: %v", body)
	}
}

func TestSubmitDeliveryAcceptsIdenticalRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, deliveryEnvelope)
	}))
	defer server.Close()

	status, envelope, err := New(server.URL).WithBearer("publish-token").SubmitDelivery(t.Context(), submitRequest())
	if err != nil || status != http.StatusOK || envelope == nil {
		t.Fatalf("identical retry must succeed: %d %+v %v", status, envelope, err)
	}
}

func TestSubmitDeliveryRejectsConflictingContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"error":"delivery_id already used with different content"}`)
	}))
	defer server.Close()

	_, _, err := New(server.URL).WithBearer("publish-token").SubmitDelivery(t.Context(), submitRequest())
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("expected an explicit conflict error, got %v", err)
	}
}

func TestSubmitDeliveryRequiresSignedReceipt(t *testing.T) {
	for _, body := range []string{
		``,
		`{"delivery_id":"ci-abc","seq":7}`,
		`{"payload":{"delivery_id":"ci-abc"},"signature":{"key_id":"","alg":"","value":""}}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, body)
		}))
		_, _, err := New(server.URL).WithBearer("publish-token").SubmitDelivery(t.Context(), submitRequest())
		server.Close()
		if err == nil || !strings.Contains(err.Error(), "unsigned") {
			t.Fatalf("an unsigned delivery receipt %q must fail explicitly, got %v", body, err)
		}
	}
}

func TestGetDeliveryRequiresSignedEnvelope(t *testing.T) {
	signed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/deliveries/ci-abc" {
			t.Errorf("unexpected path: %s", r.URL)
		}
		io.WriteString(w, `{"payload":{"delivery_id":"ci-abc","seq":7},"signature":{"key_id":"k1","alg":"ed25519","value":"sig"}}`)
	}))
	defer signed.Close()
	env, err := New(signed.URL).WithBearer("read-token").GetDelivery(t.Context(), "ci-abc")
	if err != nil || string(env.Payload) != `{"delivery_id":"ci-abc","seq":7}` || env.Signature.KeyID != "k1" {
		t.Fatalf("unexpected envelope: %+v %v", env, err)
	}

	unsigned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"payload":{"delivery_id":"ci-abc"},"signature":{"key_id":"","alg":"","value":""}}`)
	}))
	defer unsigned.Close()
	if _, err := New(unsigned.URL).GetDelivery(t.Context(), "ci-abc"); err == nil {
		t.Fatal("an unsigned delivery envelope must fail explicitly")
	}
}

func TestListDeliveriesPassesCursorAndLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("since") != "12" || r.URL.Query().Get("limit") != "50" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		io.WriteString(w, `{"deliveries":[{"delivery_id":"ci-abc","seq":7}],"cursor":"13"}`)
	}))
	defer server.Close()

	list, err := New(server.URL).WithBearer("read-token").ListDeliveries(t.Context(), "12", 50)
	if err != nil || list.Cursor != "13" || len(list.Deliveries) != 1 || list.Deliveries[0].DeliveryID != "ci-abc" {
		t.Fatalf("unexpected list: %+v %v", list, err)
	}
}

func TestLookupVersionSeparatesMissingFromFailure(t *testing.T) {
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("version") != "ci-1" {
			t.Errorf("expected a pinned lookup, got %s", r.URL)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer missing.Close()
	resolved, err := New(missing.URL).LookupVersion(t.Context(), "demo", "ci", "ci-1")
	if err != nil || resolved != nil {
		t.Fatalf("an unpublished version must be nil without error: %+v %v", resolved, err)
	}

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":"boom"}`)
	}))
	defer broken.Close()
	if _, err := New(broken.URL).LookupVersion(t.Context(), "demo", "ci", "ci-1"); err == nil {
		t.Fatal("a remote failure must not look like 'no change'")
	}
}
