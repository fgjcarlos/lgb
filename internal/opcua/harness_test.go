// harness_test.go — a gateway on a real TCP port, with real users behind the
// same login the HTTP API uses, and gopcua clients against it.
package opcua

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	gopcua "github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"

	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/server"
	"github.com/fgjcarlos/lgb/internal/writeguard"
)

const (
	fixtureAdmin    = "ada"
	fixtureOperator = "olga"
	fixtureViewer   = "vera"
	fixtureSecret   = "correct-horse-battery-staple"
)

// roleACL is a writeguard.ACLReader allowing the roles it holds.
type roleACL struct {
	mu    sync.Mutex
	roles map[string]bool
}

func (a *roleACL) CanWrite(_ context.Context, role, _, _ string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.roles[role], nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type clientIdentity struct {
	der []byte
	key *rsa.PrivateKey
}

func newClientIdentity(t *testing.T) clientIdentity {
	t.Helper()
	certFile, keyFile := writeOPCUACertFiles(t)
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatalf("load client certificate: %v", err)
	}
	return clientIdentity{der: pair.Certificate[0], key: pair.PrivateKey.(*rsa.PrivateKey)}
}

type harnessOptions struct {
	mode      string // None, Sign or SignAndEncrypt
	anonymous bool
	users     func(Users) Users // wraps the real login
}

type harness struct {
	t        *testing.T
	srv      *Server
	endpoint string
	store    *auth.UserStore
	ids      map[string]int64
	audit    *auth.AuditLogger
	writer   *recordingWriter
	acl      *roleACL
	log      *lockedBuffer
	ident    clientIdentity
	ep       *ua.EndpointDescription
}

func startHarness(t *testing.T, o harnessOptions) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store, err := auth.OpenUserStore(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open user store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ids := map[string]int64{}
	for name, role := range map[string]auth.Role{
		fixtureAdmin: auth.RoleAdmin, fixtureOperator: auth.RoleOperator, fixtureViewer: auth.RoleViewer,
	} {
		u, err := store.Create(ctx, name, fixtureSecret, role)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		ids[name] = u.ID
	}
	audit, err := auth.OpenAuditLogger(t.TempDir())
	if err != nil {
		t.Fatalf("open audit log: %v", err)
	}
	t.Cleanup(func() { _ = audit.Close() })

	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cfg := writeTestConfig()
	cfg.OPCUA = config.OPCUASection{
		Enabled: true, Host: "127.0.0.1", Port: freeTCPPort(t),
		SecurityMode: o.mode, AllowAnonymous: o.anonymous,
	}
	if o.mode != "None" {
		cfg.OPCUA.CertFile, cfg.OPCUA.KeyFile = writeOPCUACertFiles(t)
	}

	meta := &fakeTagMeta{tags: map[string]writeguard.TagMeta{
		"Silo-1/Feed.Rate": {Writable: true, OPCUAEnabled: true},
	}}
	acl := &roleACL{roles: map[string]bool{string(auth.RoleOperator): true}}
	writer := &recordingWriter{}

	srv := New(cfg, writeTestTagSource(), logger, Options{
		Guard: writeguard.NewGuard(meta, acl), Writer: writer, Audit: audit, Tags: meta,
	})
	var users Users = server.New(&config.Config{}, logger, nil, server.Opts{UserStore: store, AuditLog: audit})
	if o.users != nil {
		users = o.users(users)
	}
	srv.SetUsers(users)
	srv.sweepEvery = 50 * time.Millisecond
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop() })

	h := &harness{
		t: t, srv: srv, endpoint: fmt.Sprintf("opc.tcp://127.0.0.1:%d", cfg.OPCUA.Port),
		store: store, ids: ids, audit: audit, writer: writer, acl: acl, log: logs,
		ident: newClientIdentity(t),
	}
	h.ep = h.endpoints()[0]
	return h
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func (h *harness) endpoints() []*ua.EndpointDescription {
	h.t.Helper()
	eps, err := gopcua.GetEndpoints(testContext(h.t), h.endpoint)
	if err != nil || len(eps) == 0 {
		h.t.Fatalf("GetEndpoints: %v (%d endpoints)", err, len(eps))
	}
	return eps
}

var (
	modeNone = ua.MessageSecurityModeNone
	modeSign = ua.MessageSecurityModeSign
	modeSE   = ua.MessageSecurityModeSignAndEncrypt
)

// options builds client options for a channel with the given mode. An empty
// user means an anonymous identity.
func (h *harness) options(mode ua.MessageSecurityMode, user, password string) []gopcua.Option {
	ep := *h.ep
	ep.SecurityMode = mode
	ep.SecurityPolicyURI = ua.SecurityPolicyURIBasic256Sha256
	if mode == modeNone {
		ep.SecurityPolicyURI = ua.SecurityPolicyURINone
	}
	tokenType := ua.UserTokenTypeAnonymous
	var opts []gopcua.Option
	if user != "" {
		tokenType = ua.UserTokenTypeUserName
		opts = append(opts, gopcua.AuthUsername(user, password))
	}
	if mode != modeNone {
		opts = append(opts, gopcua.Certificate(h.ident.der), gopcua.PrivateKey(h.ident.key))
	}
	return append(opts, gopcua.SecurityFromEndpoint(&ep, tokenType), gopcua.AutoReconnect(false))
}

// mode is the server's security mode.
func (h *harness) mode() ua.MessageSecurityMode { return h.ep.SecurityMode }

func (h *harness) newClient(opts ...gopcua.Option) *gopcua.Client {
	h.t.Helper()
	cl, err := gopcua.NewClient(h.endpoint, opts...)
	if err != nil {
		h.t.Fatalf("NewClient: %v", err)
	}
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = cl.Close(ctx)
	})
	return cl
}

// connect opens a session with the server's own mode.
func (h *harness) connect(user, password string) (*gopcua.Client, error) {
	h.t.Helper()
	cl := h.newClient(h.options(h.mode(), user, password)...)
	return cl, cl.Connect(testContext(h.t))
}

func (h *harness) mustConnect(user string) *gopcua.Client {
	h.t.Helper()
	password := ""
	if user != "" {
		password = fixtureSecret
	}
	cl, err := h.connect(user, password)
	if err != nil {
		h.t.Fatalf("connect as %q: %v", user, err)
	}
	return cl
}

// dial opens a secure channel without any session.
func (h *harness) dial(opts ...gopcua.Option) *gopcua.Client {
	h.t.Helper()
	if len(opts) == 0 {
		opts = h.options(h.mode(), "", "")
	}
	cl := h.newClient(opts...)
	if err := cl.Dial(testContext(h.t)); err != nil {
		h.t.Fatalf("Dial: %v", err)
	}
	return cl
}

func (h *harness) node(tag string) *ua.NodeID {
	h.srv.reloadMu.Lock()
	defer h.srv.reloadMu.Unlock()
	return ua.NewStringNodeID(h.srv.namespaces["Silo-1"].ID(), tag)
}

func (h *harness) sessions() int {
	h.srv.gate.mu.Lock()
	defer h.srv.gate.mu.Unlock()
	return len(h.srv.gate.sessions)
}

func (h *harness) subscriptions() int {
	service := h.srv.gate.srv.SubscriptionService
	service.Mu.Lock()
	defer service.Mu.Unlock()
	return len(service.Subs)
}

// events returns the audit events of one action, oldest first.
func (h *harness) events(action string) []auth.AuditEvent {
	h.t.Helper()
	events, _, err := h.audit.Query(context.Background(), auth.AuditQuery{Action: action, Limit: 10000})
	if err != nil {
		h.t.Fatalf("audit query: %v", err)
	}
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// send sends one request on the client's channel with the given token and
// returns the response, or the status of a ServiceFault.
func send(t *testing.T, cl *gopcua.Client, token *ua.NodeID, req ua.Request) (ua.Response, error) {
	t.Helper()
	sc := cl.SecureChannel()
	if sc == nil {
		t.Fatal("client has no secure channel")
	}
	var resp ua.Response
	err := sc.SendRequest(testContext(t), req, token, func(r ua.Response) error {
		resp = r
		return nil
	})
	return resp, err
}

func wantStatus(t *testing.T, what string, err error, want ua.StatusCode) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("0x%08X", uint32(want))) {
		t.Errorf("%s: error = %v, want %v", what, err, want)
	}
}

func readRequest(node *ua.NodeID) *ua.ReadRequest {
	return &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{
		NodeID: node, AttributeID: ua.AttributeIDValue, DataEncoding: &ua.QualifiedName{},
	}}}
}

func writeRequest(node *ua.NodeID, value float64) *ua.WriteRequest {
	return &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{{
		NodeID: node, AttributeID: ua.AttributeIDValue,
		Value: &ua.DataValue{EncodingMask: ua.DataValueValue, Value: ua.MustVariant(value)},
	}}}
}

func browseRequest() *ua.BrowseRequest {
	return &ua.BrowseRequest{
		View: &ua.ViewDescription{ViewID: ua.NewTwoByteNodeID(0)},
		NodesToBrowse: []*ua.BrowseDescription{{
			NodeID: ua.NewNumericNodeID(0, 85), ReferenceTypeID: ua.NewTwoByteNodeID(0),
			BrowseDirection: ua.BrowseDirectionForward, ResultMask: 63,
		}},
	}
}

// canRead proves the session of cl reads the live value.
func (h *harness) canRead(cl *gopcua.Client) {
	h.t.Helper()
	resp, err := cl.Read(testContext(h.t), readRequest(h.node("Feed.Rate")))
	if err != nil {
		h.t.Fatalf("read: %v", err)
	}
	if len(resp.Results) != 1 || resp.Results[0].Value == nil || resp.Results[0].Value.Value() != float32(11.5) {
		h.t.Fatalf("read = %+v, want 11.5", resp.Results)
	}
}

func (h *harness) write(cl *gopcua.Client) ua.StatusCode {
	h.t.Helper()
	resp, err := cl.Write(testContext(h.t), writeRequest(h.node("Feed.Rate"), 3.5))
	if err != nil {
		h.t.Fatalf("write: %v", err)
	}
	return resp.Results[0]
}

// subscribe monitors Feed.Rate, items times, and waits for the first data.
func (h *harness) subscribe(cl *gopcua.Client, items int) <-chan *gopcua.PublishNotificationData {
	h.t.Helper()
	notifications := make(chan *gopcua.PublishNotificationData, 1000)
	ctx := testContext(h.t)
	sub, err := cl.Subscribe(ctx, &gopcua.SubscriptionParameters{Interval: 100 * time.Millisecond}, notifications)
	if err != nil {
		h.t.Fatalf("Subscribe: %v", err)
	}
	node := h.node("Feed.Rate")
	var requests []*ua.MonitoredItemCreateRequest
	for i := range items {
		requests = append(requests, gopcua.NewMonitoredItemCreateRequestWithDefaults(node, ua.AttributeIDValue, uint32(i+1)))
	}
	if _, err := sub.Monitor(ctx, ua.TimestampsToReturnBoth, requests...); err != nil {
		h.t.Fatalf("Monitor: %v", err)
	}
	timeout := time.After(10 * time.Second)
	for {
		select {
		case n := <-notifications:
			if _, ok := n.Value.(*ua.DataChangeNotification); ok {
				return notifications
			}
		case <-timeout:
			h.t.Fatal("no data change notification")
		}
	}
}

// rawSession is a session driven request by request, for what the normal
// client does not do.
type rawSession struct {
	t          *testing.T
	cl         *gopcua.Client
	token      *ua.NodeID
	nonce      []byte
	serverCert []byte
}

func createSessionRequest(endpoint string, cert []byte, timeout time.Duration) *ua.CreateSessionRequest {
	nonce := make([]byte, 32)
	_, _ = crand.Read(nonce)
	return &ua.CreateSessionRequest{
		ClientDescription: &ua.ApplicationDescription{
			ApplicationURI: "urn:lgb:test", ApplicationName: ua.NewLocalizedText("test"),
			ApplicationType: ua.ApplicationTypeClient,
		},
		EndpointURL: endpoint, SessionName: "raw", ClientNonce: nonce, ClientCertificate: cert,
		RequestedSessionTimeout: float64(timeout / time.Millisecond),
	}
}

func (h *harness) createSession(cl *gopcua.Client, timeout time.Duration) *rawSession {
	h.t.Helper()
	cert := h.ident.der
	if h.mode() == modeNone {
		cert = nil
	}
	resp, err := send(h.t, cl, nil, createSessionRequest(h.endpoint, cert, timeout))
	if err != nil {
		h.t.Fatalf("CreateSession: %v", err)
	}
	created := resp.(*ua.CreateSessionResponse)
	return &rawSession{t: h.t, cl: cl, token: created.AuthenticationToken, nonce: created.ServerNonce, serverCert: created.ServerCertificate}
}

func (s *rawSession) sc() *uasc.SecureChannel { return s.cl.SecureChannel() }

func (s *rawSession) activateRequest(identity any) *ua.ActivateSessionRequest {
	s.t.Helper()
	signature, algorithm, err := s.sc().NewSessionSignature(s.serverCert, s.nonce)
	if err != nil {
		s.t.Fatalf("session signature: %v", err)
	}
	req := &ua.ActivateSessionRequest{
		ClientSignature:    &ua.SignatureData{Algorithm: algorithm, Signature: signature},
		UserTokenSignature: &ua.SignatureData{},
	}
	if identity != nil {
		req.UserIdentityToken = ua.NewExtensionObject(identity)
	}
	return req
}

func (s *rawSession) activate(identity any) error {
	s.t.Helper()
	resp, err := send(s.t, s.cl, s.token, s.activateRequest(identity))
	if err == nil {
		s.nonce = resp.(*ua.ActivateSessionResponse).ServerNonce
	}
	return err
}

func anonymousToken() *ua.AnonymousIdentityToken {
	return &ua.AnonymousIdentityToken{PolicyID: "anonymous"}
}

// userToken encrypts password and nonce as a client does.
func (s *rawSession) userToken(user, password string, nonce []byte) *ua.UserNameIdentityToken {
	s.t.Helper()
	secret, algorithm, err := s.sc().EncryptUserPassword(ua.SecurityPolicyURIBasic256Sha256, password, s.serverCert, nonce)
	if err != nil {
		s.t.Fatalf("encrypt password: %v", err)
	}
	return &ua.UserNameIdentityToken{
		PolicyID: "username_basic256sha256", UserName: user,
		Password: secret, EncryptionAlgorithm: algorithm,
	}
}

func (s *rawSession) send(req ua.Request) (ua.Response, error) {
	s.t.Helper()
	return send(s.t, s.cl, s.token, req)
}

func (h *harness) activeSession(cl *gopcua.Client) *rawSession {
	h.t.Helper()
	s := h.createSession(cl, time.Minute)
	if err := s.activate(anonymousToken()); err != nil {
		h.t.Fatalf("activate: %v", err)
	}
	return s
}
