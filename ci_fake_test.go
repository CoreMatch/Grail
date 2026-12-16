package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"Grail/internal/model"
	"Grail/internal/signing"
)

// fakeOrigin 是原站的内存替身：blob、发布、解析与交付版本都记录在内存里，
// 不触网、不落盘。所有测试都经由它驱动 grail ci。
type fakeOrigin struct {
	t *testing.T

	mu         sync.Mutex
	versions   map[string]model.ResolveResponse
	blobs      map[string][]byte
	uploads    []string
	publishes  []model.PublishRequest
	submits    []model.SubmitDeliveryRequest
	deliveries map[string]deliveryRecord
	calls      []string

	// resolveStatus 非 0 时，解析请求一律返回该状态（模拟远端故障）。
	resolveStatus int
	// readBackStatus 非 0 时，发布之后的解析请求返回该状态。
	readBackStatus int
	// submitStatus 非 0 时，提交交付版本返回该状态。
	submitStatus int

	// rootPub/rootPriv 是本原站的签名密钥；newFakeOrigin 把公钥钉成测试的信任锚。
	rootPub  ed25519.PublicKey
	rootPriv ed25519.PrivateKey
	// unsignedDeliveries 为真时，交付响应只是裸清单，没有签名信封。
	unsignedDeliveries bool
	// foreignDeliveries 为真时，交付信封由另一把密钥签发（锚点对不上）。
	foreignDeliveries bool
	// tamperedDeliveries 为真时，签名后的负载被改写（签名与内容不再匹配）。
	tamperedDeliveries bool
	foreignPriv        ed25519.PrivateKey
	// legacyStripping 为真时模拟旧原站：签收时丢弃未知字段（schema_version、
	// sites），签名依然有效但负载已被降级——用于意图校验测试。
	legacyStripping bool
}

// deliveryRecord 是原站签收的一次交付：请求内容、签发的清单与签名信封。
type deliveryRecord struct {
	request  model.SubmitDeliveryRequest
	manifest model.DeliveryManifest
	envelope *model.Envelope
}

func newFakeOrigin(t *testing.T) *fakeOrigin {
	pub, priv, err := signing.GenerateKey()
	if err != nil {
		t.Fatalf("generate origin root key: %v", err)
	}
	_, foreignPriv, err := signing.GenerateKey()
	if err != nil {
		t.Fatalf("generate foreign root key: %v", err)
	}
	f := &fakeOrigin{
		t:           t,
		versions:    map[string]model.ResolveResponse{},
		blobs:       map[string][]byte{},
		deliveries:  map[string]deliveryRecord{},
		rootPub:     pub,
		rootPriv:    priv,
		foreignPriv: foreignPriv,
	}
	// 消费交付记录需要信任锚：默认把本原站的公钥钉进环境变量。
	t.Setenv(rootPublicKeyEnv, signing.EncodeKey(pub))
	return f
}

// anchor 返回钉住用的锚点公钥（base64），测试据此写进 delivery.yaml。
func (f *fakeOrigin) anchor() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return signing.EncodeKey(f.rootPub)
}

func respond(req *http.Request, status int, payload string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(payload)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Request:    req,
	}
}

func (f *fakeOrigin) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.Method+" "+req.URL.Path)
	if req.Body != nil {
		defer req.Body.Close()
	}
	switch {
	case req.Method == http.MethodPost && req.URL.Path == "/v1/blobs":
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		digest := req.Header.Get("X-Grail-Digest")
		f.blobs[digest] = data
		f.uploads = append(f.uploads, digest)
		return respond(req, http.StatusOK, `{}`), nil

	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/versions"):
		project, channel, ok := versionPath(req.URL.Path)
		if !ok {
			return respond(req, http.StatusNotFound, `{"error":"bad path"}`), nil
		}
		var body model.PublishRequest
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		f.publishes = append(f.publishes, body)
		f.storeVersion(project, channel, body)
		payload, _ := json.Marshal(map[string]any{
			"project": project, "channel": channel, "version": body.Version,
			"signature": model.Signature{KeyID: "k1", Alg: "ed25519", Value: "signature"},
		})
		return respond(req, http.StatusOK, string(payload)), nil

	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/resolve"):
		if status := f.resolveStatus; status != 0 {
			return respond(req, status, `{"error":"boom"}`), nil
		}
		if status := f.readBackStatus; status != 0 && len(f.publishes) > 0 {
			return respond(req, status, `{"error":"read back failed"}`), nil
		}
		project, channel, ok := versionPath(req.URL.Path)
		if !ok {
			return respond(req, http.StatusNotFound, `{"error":"bad path"}`), nil
		}
		version := req.URL.Query().Get("version")
		resolved, ok := f.lookupVersion(project, channel, version)
		if !ok {
			return respond(req, http.StatusNotFound, `{"error":"no such version"}`), nil
		}
		payload, _ := json.Marshal(resolved)
		return respond(req, http.StatusOK, string(payload)), nil

	case req.Method == http.MethodPost && req.URL.Path == "/v1/deliveries":
		var body model.SubmitDeliveryRequest
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		f.submits = append(f.submits, body)
		status := f.submitStatus
		record, seen := f.deliveries[body.DeliveryID]
		if status == 0 {
			// 与线上契约一致：同一 ID 的相同内容是幂等重试（200），
			// 同一 ID 的不同内容是冲突（409），否则新建（201）。
			switch {
			case seen && reflect.DeepEqual(record.request, body):
				status = http.StatusOK
			case seen:
				status = http.StatusConflict
			default:
				status = http.StatusCreated
			}
		}
		if status == http.StatusConflict {
			return respond(req, status, `{"error":"delivery_id already used with different content"}`), nil
		}
		if !seen {
			record = f.issueDelivery(body)
			f.deliveries[body.DeliveryID] = record
		}
		return respond(req, status, f.deliveryBody(record)), nil

	case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v1/deliveries/"):
		id := strings.TrimPrefix(req.URL.Path, "/v1/deliveries/")
		record, ok := f.deliveries[id]
		if !ok {
			return respond(req, http.StatusNotFound, `{"error":"unknown delivery"}`), nil
		}
		return respond(req, http.StatusOK, f.deliveryBody(record)), nil
	}
	f.t.Errorf("unexpected request: %s %s", req.Method, req.URL)
	return respond(req, http.StatusNotImplemented, `{}`), nil
}

// issueDelivery 按原站语义签收交付：分配 seq、issuer，再对清单签发签名信封。
func (f *fakeOrigin) issueDelivery(body model.SubmitDeliveryRequest) deliveryRecord {
	manifest := model.DeliveryManifest{
		DeliveryID:  body.DeliveryID,
		Seq:         int64(len(f.deliveries) + 1),
		Issuer:      "origin",
		IssuedAt:    body.IssuedAt,
		Environment: body.Environment,
		EnvManifest: body.EnvManifest,
		Services:    body.Services,
		Migrations:  body.Migrations,
		Constraints: body.Constraints,
	}
	if !f.legacyStripping {
		manifest.SchemaVersion = body.SchemaVersion
		manifest.Sites = body.Sites
	}
	key := f.rootPriv
	if f.foreignDeliveries {
		key = f.foreignPriv
	}
	envelope, err := signing.SignEnvelope(&manifest, "origin-root", key)
	if err != nil {
		f.t.Fatalf("sign delivery envelope: %v", err)
	}
	return deliveryRecord{request: body, manifest: manifest, envelope: envelope}
}

// deliveryBody 序列化交付响应。unsignedDeliveries 模拟只回裸清单的原站，
// tamperedDeliveries 在签发后改写负载（签名与内容不再匹配）。
func (f *fakeOrigin) deliveryBody(record deliveryRecord) string {
	envelope := record.envelope
	if f.tamperedDeliveries {
		tampered := *envelope
		tampered.Payload = bytes.Replace(envelope.Payload, []byte(`"digest":"sha256:`), []byte(`"digest":"sha000:`), 1)
		envelope = &tampered
	}
	if f.unsignedDeliveries {
		return string(envelope.Payload)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		f.t.Fatalf("encode delivery envelope: %v", err)
	}
	return string(raw)
}

// manifest 返回原站签收的交付清单（含分配的 seq、issuer）。
func (f *fakeOrigin) manifest(deliveryID string) (model.DeliveryManifest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	record, ok := f.deliveries[deliveryID]
	return record.manifest, ok
}

// lastManifest 返回原站签收的最后一个交付清单。
func (f *fakeOrigin) lastManifest() (model.DeliveryManifest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.submits) == 0 {
		return model.DeliveryManifest{}, false
	}
	record, ok := f.deliveries[f.submits[len(f.submits)-1].DeliveryID]
	return record.manifest, ok
}

func versionPath(path string) (string, string, bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 6 || parts[0] != "v1" || parts[1] != "projects" || parts[3] != "channels" {
		return "", "", false
	}
	return parts[2], parts[4], true
}

func (f *fakeOrigin) storeVersion(project, channel string, req model.PublishRequest) {
	resources := make([]model.Resource, 0, len(req.Resources))
	platforms := map[string]bool{}
	for _, resource := range req.Resources {
		resources = append(resources, model.Resource{
			Name: resource.Name, Platform: resource.Platform, Digest: resource.Digest, Size: resource.Size,
		})
		platforms[resource.Platform] = true
	}
	f.versions[project+"/"+channel+"/"+req.Version] = model.ResolveResponse{
		Project: project, Channel: channel, Version: req.Version, Seq: int64(len(f.versions) + 1),
		ResolvedFrom: "pinned", Platforms: sortedKeys(platforms), Resources: resources,
		Provenance: req.Provenance,
		Signature:  model.Signature{KeyID: "k1", Alg: "ed25519", Value: "signature"},
	}
}

func (f *fakeOrigin) lookupVersion(project, channel, version string) (model.ResolveResponse, bool) {
	if version != "latest" {
		resolved, ok := f.versions[project+"/"+channel+"/"+version]
		return resolved, ok
	}
	var best model.ResolveResponse
	found := false
	for key, resolved := range f.versions {
		if !strings.HasPrefix(key, project+"/"+channel+"/") {
			continue
		}
		if !found || resolved.Seq > best.Seq {
			best, found = resolved, true
		}
	}
	return best, found
}

// seed 预先登记一个已发布版本（用于"同一构建身份已发布"的场景）。
func (f *fakeOrigin) seed(project, channel, version, commit string, resources []model.PublishResource) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.storeVersion(project, channel, model.PublishRequest{
		Version: version, Resources: resources,
		Provenance: model.Provenance{Builder: ciBuilder, Commit: commit, BuiltAt: "2026-12-13T00:00:00Z"},
	})
}

// seedState 预先登记一个带选择状态的版本。
func (f *fakeOrigin) seedState(project, channel, version string, resources []model.PublishResource, yanked bool, grace bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.storeVersion(project, channel, model.PublishRequest{Version: version, Resources: resources})
	key := project + "/" + channel + "/" + version
	resolved := f.versions[key]
	resolved.Yanked = yanked
	if grace {
		resolved.Grace = &model.GraceInfo{RemoveAt: "2026-12-20T00:00:00Z"}
	}
	f.versions[key] = resolved
}

func (f *fakeOrigin) snapshot() ([]string, []string, []model.PublishRequest, []model.SubmitDeliveryRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.calls...), append([]string{}, f.uploads...),
		append([]model.PublishRequest{}, f.publishes...), append([]model.SubmitDeliveryRequest{}, f.submits...)
}
