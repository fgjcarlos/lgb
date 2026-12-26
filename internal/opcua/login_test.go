// login_test.go — username logins, writes by role, revocation and the checks
// that run off the request goroutine.
package opcua

import (
	"context"
	crand "crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gopcua "github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uapolicy"

	"github.com/fgjcarlos/lgb/internal/auth"
)

// spyUsers wraps the real login to count, hold or fail it.
type spyUsers struct {
	Users
	logins      atomic.Int32
	entered     chan struct{} // one value per held login
	release     chan struct{} // nil holds nothing
	ignoreClose bool          // hold even after the server stops
	fault       atomic.Bool   // SessionUser fails like a broken store
}

func (s *spyUsers) LoginOPCUA(ctx context.Context, username, password, addr string) (*auth.User, error) {
	s.logins.Add(1)
	if s.release != nil {
		s.entered <- struct{}{}
		done := ctx.Done()
		if s.ignoreClose {
			done = nil
		}
		select {
		case <-s.release:
		case <-done:
			return nil, ctx.Err()
		}
		ctx = context.WithoutCancel(ctx)
	}
	return s.Users.LoginOPCUA(ctx, username, password, addr)
}

func (s *spyUsers) SessionUser(ctx context.Context, id int64, stamp string) (*auth.User, error) {
	if s.fault.Load() {
		return nil, errors.New("disk I/O error")
	}
	return s.Users.SessionUser(ctx, id, stamp)
}

func (s *spyUsers) wrap(real Users) Users { s.Users = real; return s }

func holdingUsers() *spyUsers {
	return &spyUsers{entered: make(chan struct{}, 10), release: make(chan struct{})}
}

// secret encrypts an arbitrary plaintext for the server.
func (s *rawSession) secret(plain []byte) []byte {
	s.t.Helper()
	cert, err := x509.ParseCertificate(s.serverCert)
	if err != nil {
		s.t.Fatal(err)
	}
	algorithm, err := uapolicy.Asymmetric(ua.SecurityPolicyURIBasic256Sha256, nil, cert.PublicKey.(*rsa.PublicKey))
	if err != nil {
		s.t.Fatal(err)
	}
	out, err := algorithm.Encrypt(plain)
	if err != nil {
		s.t.Fatal(err)
	}
	return out
}

// Finding (b): ActivateSession ignored the identity token.
func TestLogin_AnonymousOffRefusesEveryBadCredential(t *testing.T) {
	t.Parallel()
	spy := &spyUsers{}
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", users: spy.wrap})

	_, err := h.connect("", "")
	wantStatus(t, "anonymous client", err, ua.StatusBadIdentityTokenRejected)

	const wrong = "not-the-secret-1234"
	random := make([]byte, 256)
	_, _ = crand.Read(random)
	cases := []struct {
		name    string
		token   func(s *rawSession) any
		want    ua.StatusCode
		checked bool // reaches the password check
	}{
		{"wrong password", func(s *rawSession) any { return s.userToken(fixtureOperator, wrong, s.nonce) }, ua.StatusBadUserAccessDenied, true},
		{"unknown user", func(s *rawSession) any { return s.userToken("nobody", fixtureSecret, s.nonce) }, ua.StatusBadUserAccessDenied, true},
		{"empty password", func(s *rawSession) any { return s.userToken(fixtureOperator, "", s.nonce) }, ua.StatusBadUserAccessDenied, true},
		{"plaintext password", func(*rawSession) any {
			return &ua.UserNameIdentityToken{UserName: fixtureOperator, Password: []byte(fixtureSecret)}
		}, ua.StatusBadIdentityTokenInvalid, false},
		{"plaintext claiming RSA-OAEP", func(*rawSession) any {
			return &ua.UserNameIdentityToken{UserName: fixtureOperator, Password: []byte(fixtureSecret), EncryptionAlgorithm: rsaOAEP}
		}, ua.StatusBadIdentityTokenInvalid, false},
		{"other algorithm", func(s *rawSession) any {
			tok := s.userToken(fixtureOperator, fixtureSecret, s.nonce)
			tok.EncryptionAlgorithm = "http://www.w3.org/2001/04/xmlenc#rsa-1_5"
			return tok
		}, ua.StatusBadIdentityTokenInvalid, false},
		{"wrong nonce", func(s *rawSession) any { return s.userToken(fixtureOperator, fixtureSecret, make([]byte, 32)) }, ua.StatusBadUserAccessDenied, false},
		{"no nonce", func(s *rawSession) any { return s.userToken(fixtureOperator, fixtureSecret, nil) }, ua.StatusBadUserAccessDenied, false},
		{"truncated ciphertext", func(s *rawSession) any {
			tok := s.userToken(fixtureOperator, fixtureSecret, s.nonce)
			tok.Password = tok.Password[:len(tok.Password)-1]
			return tok
		}, ua.StatusBadIdentityTokenInvalid, false},
		{"garbage ciphertext", func(*rawSession) any {
			return &ua.UserNameIdentityToken{UserName: fixtureOperator, Password: random, EncryptionAlgorithm: rsaOAEP}
		}, ua.StatusBadUserAccessDenied, false},
		{"oversized ciphertext", func(*rawSession) any {
			return &ua.UserNameIdentityToken{UserName: fixtureOperator, Password: make([]byte, 64*256), EncryptionAlgorithm: rsaOAEP}
		}, ua.StatusBadIdentityTokenInvalid, false},
		{"short plaintext", func(s *rawSession) any {
			return &ua.UserNameIdentityToken{UserName: fixtureOperator, Password: s.secret([]byte{1, 0, 0}), EncryptionAlgorithm: rsaOAEP}
		}, ua.StatusBadUserAccessDenied, false},
		{"wrong length prefix", func(s *rawSession) any {
			plain := binary.LittleEndian.AppendUint32(nil, 0xffffffff)
			plain = append(append(plain, fixtureSecret...), s.nonce...)
			return &ua.UserNameIdentityToken{UserName: fixtureOperator, Password: s.secret(plain), EncryptionAlgorithm: rsaOAEP}
		}, ua.StatusBadUserAccessDenied, false},
		{"certificate identity", func(*rawSession) any { return &ua.X509IdentityToken{CertificateData: h.ident.der} }, ua.StatusBadIdentityTokenInvalid, false},
		{"anonymous", func(*rawSession) any { return anonymousToken() }, ua.StatusBadIdentityTokenRejected, false},
		{"no identity", func(*rawSession) any { return nil }, ua.StatusBadIdentityTokenRejected, false},
	}

	cl := h.dial()
	for _, tc := range cases {
		s := h.createSession(cl, time.Minute)
		before := spy.logins.Load()
		wantStatus(t, tc.name, s.activate(tc.token(s)), tc.want)
		if checked := spy.logins.Load() != before; checked != tc.checked {
			t.Errorf("%s: password checked = %v, want %v", tc.name, checked, tc.checked)
		}
		if _, err := s.send(readRequest(h.node("Feed.Rate"))); err == nil {
			t.Errorf("%s: the session can read", tc.name)
		}
	}

	good := h.mustConnect(fixtureViewer)
	h.canRead(good)
	resp, err := good.Browse(testContext(t), browseRequest())
	if err != nil || len(resp.Results) != 1 || len(resp.Results[0].References) == 0 {
		t.Errorf("browse: %v %+v", err, resp)
	}
	h.subscribe(good, 1)

	logins := h.events("login")
	if len(logins) != 1 || logins[0].Username != fixtureViewer || logins[0].Detail != "source=opcua" ||
		!strings.HasPrefix(logins[0].IP, "127.0.0.1:") {
		t.Errorf("login events = %+v", logins)
	}
	failed := h.events("login_failed")
	if len(failed) != 2 || failed[0].Detail != "invalid credentials source=opcua" || failed[0].Username != fixtureOperator {
		t.Errorf("login_failed events = %+v", failed)
	}
	all := h.log.String()
	for _, e := range append(logins, failed...) {
		all += e.Username + e.Detail
	}
	for _, secret := range []string{fixtureSecret, wrong} {
		if strings.Contains(all, secret) {
			t.Errorf("%q appears in the log or the audit trail", secret)
		}
	}
}

// A refused re-login changes nothing: the session keeps its identity, channel
// and nonce, so the client can try again.
func TestLogin_RefusedReloginChangesNothing(t *testing.T) {
	t.Parallel()
	spy := &spyUsers{}
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", users: spy.wrap})
	s := h.createSession(h.dial(), time.Minute)
	if err := s.activate(s.userToken(fixtureOperator, fixtureSecret, s.nonce)); err != nil {
		t.Fatalf("activate: %v", err)
	}
	writeAs := func(who *rawSession) ua.StatusCode {
		t.Helper()
		resp, err := who.send(writeRequest(h.node("Feed.Rate"), 3.5))
		if err != nil {
			t.Fatalf("write: %v", err)
		}
		return resp.(*ua.WriteResponse).Results[0]
	}

	wantStatus(t, "wrong password", s.activate(s.userToken(fixtureViewer, "wrong", s.nonce)), ua.StatusBadUserAccessDenied)
	wantStatus(t, "anonymous", s.activate(anonymousToken()), ua.StatusBadIdentityTokenRejected)

	// A bad signature is refused before the password is looked at.
	before := spy.logins.Load()
	req := s.activateRequest(s.userToken(fixtureViewer, fixtureSecret, s.nonce))
	req.ClientSignature.Signature[0] ^= 1
	_, err := s.send(req)
	wantStatus(t, "bad signature", err, ua.StatusBadSecurityChecksFailed)
	if spy.logins.Load() != before {
		t.Error("the password was checked for a bad signature")
	}

	moved := *s
	moved.cl = h.dial()
	wantStatus(t, "wrong password on another channel",
		moved.activate(moved.userToken(fixtureViewer, "wrong", moved.nonce)), ua.StatusBadUserAccessDenied)

	if got := writeAs(s); got != ua.StatusOK {
		t.Errorf("write after the refusals = %v, want still the operator", got)
	}
	// The same nonce still serves.
	if err := moved.activate(moved.userToken(fixtureViewer, fixtureSecret, moved.nonce)); err != nil {
		t.Fatalf("re-login after the refusals: %v", err)
	}
	if got := writeAs(&moved); got != ua.StatusBadUserAccessDenied {
		t.Errorf("write as the viewer = %v", got)
	}
}

// With anonymous access on, it works as before in every mode.
func TestLogin_AnonymousOnWorksInEveryMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"None", "Sign", "SignAndEncrypt"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			h := startHarness(t, harnessOptions{mode: mode, anonymous: true})
			cl := h.mustConnect("")
			h.canRead(cl)
			// The two tag gates, no ACL.
			if got := h.write(cl); got != ua.StatusOK {
				t.Errorf("anonymous write = %v", got)
			}
			h.subscribe(cl, 1)
		})
	}
}

// Passwords are not accepted without encryption, and not even looked at.
func TestLogin_UsernameOnlyOnSignAndEncrypt(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"None", "Sign"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			spy := &spyUsers{}
			h := startHarness(t, harnessOptions{mode: mode, anonymous: true, users: spy.wrap})
			s := h.createSession(h.dial(), time.Minute)
			err := s.activate(&ua.UserNameIdentityToken{
				UserName: fixtureOperator, Password: make([]byte, 256), EncryptionAlgorithm: rsaOAEP,
			})
			wantStatus(t, "username", err, ua.StatusBadIdentityTokenRejected)
			if spy.logins.Load() != 0 || len(h.events("login_failed"))+len(h.events("login")) != 0 {
				t.Error("the password was looked at")
			}
		})
	}
}

// Writing as a user needs the ACL rule of their current role.
func TestLogin_WritesFollowTheRole(t *testing.T) {
	t.Parallel()
	spy := &spyUsers{}
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true, users: spy.wrap})
	operator, viewer, admin := h.mustConnect(fixtureOperator), h.mustConnect(fixtureViewer), h.mustConnect(fixtureAdmin)

	expect := func(who string, cl *gopcua.Client, want ua.StatusCode) {
		t.Helper()
		if got := h.write(cl); got != want {
			t.Errorf("%s write = %v, want %v", who, got, want)
		}
	}
	expect("operator", operator, ua.StatusOK)
	expect("viewer", viewer, ua.StatusBadUserAccessDenied)
	expect("admin without a rule", admin, ua.StatusBadUserAccessDenied)
	if h.writer.count() != 1 {
		t.Errorf("PLC writes = %d, want 1", h.writer.count())
	}
	events := h.events("tag.write")
	var users []string
	for _, e := range events {
		users = append(users, e.Username)
		if !strings.HasPrefix(e.IP, "127.0.0.1:") || !strings.Contains(e.Detail, "source=opcua") {
			t.Errorf("event = %+v", e)
		}
	}
	if !slices.Equal(users, []string{fixtureOperator, fixtureViewer, fixtureAdmin}) {
		t.Errorf("audit users = %v", users)
	}

	ctx := testContext(t)
	if err := h.store.UpdateRole(ctx, h.ids[fixtureOperator], auth.RoleViewer); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpdateRole(ctx, h.ids[fixtureViewer], auth.RoleOperator); err != nil {
		t.Fatal(err)
	}
	expect("demoted operator", operator, ua.StatusBadUserAccessDenied)
	expect("promoted viewer", viewer, ua.StatusOK)

	// A broken store denies the write and keeps the session.
	spy.fault.Store(true)
	expect("unverifiable user", viewer, ua.StatusBadUserAccessDenied)
	time.Sleep(200 * time.Millisecond) // several sweeps
	h.canRead(viewer)
	spy.fault.Store(false)
	expect("verified again", viewer, ua.StatusOK)
}

// A user write at the seam, without a user database behind it, is denied.
func TestHandleWriteRequest_UnverifiableUser_Denied(t *testing.T) {
	t.Parallel()
	audit, writer := &recordingAudit{}, &recordingWriter{}
	meta := &fakeTagMeta{}
	srv := newWriteTestServer(t, writeTestConfig(), guardedOptions(meta, &countingACL{allow: true}, writer, audit))
	resp := srv.HandleWriteRequest(writeRequestFor(srv, "Silo-1", "Feed.Rate", 3.5),
		Caller{UserID: 1, Username: "ghost", IP: "192.0.2.1:5"})
	if resp.Results[0] != ua.StatusBadUserAccessDenied || writer.count() != 0 {
		t.Fatalf("status = %v, writes = %d", resp.Results[0], writer.count())
	}
	if e := audit.all(); len(e) != 1 || e[0].Username != "ghost" || e[0].IP != "192.0.2.1:5" {
		t.Errorf("events = %+v", e)
	}
}

// Finding (e): a session outlived its user.
func TestSession_EndsWithItsUser(t *testing.T) {
	t.Parallel()
	revocations := map[string]func(h *harness, id int64) error{
		"delete": func(h *harness, id int64) error { return h.store.Delete(context.Background(), id) },
		"password": func(h *harness, id int64) error {
			return h.store.UpdatePassword(context.Background(), id, "a-brand-new-password")
		},
		"end sessions": func(h *harness, id int64) error { return h.store.EndSessions(context.Background(), id) },
	}
	for name, revoke := range revocations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := startHarness(t, harnessOptions{mode: "SignAndEncrypt"})
			bystander := h.mustConnect(fixtureViewer)
			cl := h.mustConnect(fixtureOperator)
			// More items than the notification buffer: deleting such a
			// subscription deadlocks unless it is drained.
			notifications := h.subscribe(cl, 250)

			if err := revoke(h, h.ids[fixtureOperator]); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the session and its subscription to end", func() bool {
				return h.sessions() == 1 && h.subscriptions() == 0
			})
			drain := time.After(300 * time.Millisecond)
		draining:
			for {
				select {
				case <-notifications:
				case <-drain:
					break draining
				}
			}
			quiet := time.After(1200 * time.Millisecond) // two refreshes
		waiting:
			for {
				select {
				case n := <-notifications:
					if _, ok := n.Value.(*ua.DataChangeNotification); ok {
						t.Fatal("data after the revocation")
					}
				case <-quiet:
					break waiting
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := cl.Read(ctx, readRequest(h.node("Feed.Rate"))); err == nil {
				t.Error("the revoked session can still read")
			}
			h.canRead(bystander)
			h.subscribe(bystander, 1)
		})
	}
}

func TestSession_IdleOnesExpire(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	shared := h.dial()
	idle := h.createSession(shared, 300*time.Millisecond)
	busy := h.createSession(shared, 2*time.Second)
	own := h.createSession(h.dial(), 300*time.Millisecond)
	for _, s := range []*rawSession{idle, busy, own} {
		if err := s.activate(anonymousToken()); err != nil {
			t.Fatal(err)
		}
	}
	for range 30 { // 1.5 s
		time.Sleep(50 * time.Millisecond)
		if _, err := busy.send(readRequest(h.node("Feed.Rate"))); err != nil {
			t.Fatalf("busy session: %v", err)
		}
	}
	if n := h.sessions(); n != 1 {
		t.Fatalf("sessions = %d, want only the busy one", n)
	}
	_, err := idle.send(readRequest(h.node("Feed.Rate")))
	wantStatus(t, "expired session", err, ua.StatusBadSessionIDInvalid)
	// Its own channel went with it; the shared one did not.
	eventually(t, "the channel to close", func() bool {
		h.srv.gate.up.channelsMu.RLock()
		defer h.srv.gate.up.channelsMu.RUnlock()
		return len(*h.srv.gate.up.channels) == 1
	})
}

func TestSession_EndsWithItsChannel(t *testing.T) {
	t.Parallel()
	h := startHarness(t, harnessOptions{mode: "None", anonymous: true})
	cl := h.dial()
	h.activeSession(cl)
	_ = cl.Close(testContext(t))
	eventually(t, "the session to end", func() bool { return h.sessions() == 0 })
}

// activateAsync sends an ActivateSession and reports its outcome.
func (s *rawSession) activateAsync(identity any) <-chan error {
	s.t.Helper()
	req, sc := s.activateRequest(identity), s.sc()
	result := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		result <- sc.SendRequest(ctx, req, s.token, func(ua.Response) error { return nil })
	}()
	return result
}

// Finding (d): every request runs on one goroutine.
func TestLogin_SlowCheckBlocksNobodyElse(t *testing.T) {
	t.Parallel()
	spy := holdingUsers()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true, users: spy.wrap})
	s := h.createSession(h.dial(), time.Minute)
	result := s.activateAsync(s.userToken(fixtureOperator, fixtureSecret, s.nonce))
	<-spy.entered

	h.canRead(h.mustConnect("")) // while the check is held
	_, err := s.send(readRequest(h.node("Feed.Rate")))
	wantStatus(t, "read before the check ends", err, ua.StatusBadSessionNotActivated)
	wantStatus(t, "second login of the session",
		s.activate(s.userToken(fixtureOperator, fixtureSecret, s.nonce)), ua.StatusBadTooManyOperations)
	wantStatus(t, "anonymous activation during the check", s.activate(anonymousToken()), ua.StatusBadTooManyOperations)

	close(spy.release)
	if err := <-result; err != nil {
		t.Fatalf("held activation: %v", err)
	}
	if _, err := s.send(readRequest(h.node("Feed.Rate"))); err != nil {
		t.Errorf("read after the check: %v", err)
	}
	if n := spy.logins.Load(); n != 1 {
		t.Errorf("password checks = %d, want 1", n)
	}
}

func TestLogin_SessionClosedDuringTheCheckStaysClosed(t *testing.T) {
	t.Parallel()
	spy := holdingUsers()
	h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true, users: spy.wrap})
	s := h.activeSession(h.dial())
	result := s.activateAsync(s.userToken(fixtureOperator, fixtureSecret, s.nonce))
	<-spy.entered
	if _, err := s.send(&ua.CloseSessionRequest{}); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	close(spy.release)
	wantStatus(t, "activation of a closed session", <-result, ua.StatusBadSessionIDInvalid)
	if h.sessions() != 0 {
		t.Error("the session came back")
	}
}

// gateGoroutines counts the goroutines a running server owns.
func gateGoroutines() int {
	buf := make([]byte, 1<<22)
	stacks := string(buf[:runtime.Stack(buf, true)])
	n := 0
	for g := range strings.SplitSeq(stacks, "\n\n") {
		if strings.Contains(g, "opcua.(*gate).") || strings.Contains(g, "opcua.(*Server).refreshLoop") {
			n++
		}
	}
	return n
}

// Not parallel: it counts goroutines.
func TestLogin_StopWaitsForTheChecks(t *testing.T) {
	for name, ignoreClose := range map[string]bool{"cancelled check": false, "check that cannot be cancelled": true} {
		t.Run(name, func(t *testing.T) {
			spy := holdingUsers()
			spy.ignoreClose = ignoreClose
			h := startHarness(t, harnessOptions{mode: "SignAndEncrypt", anonymous: true, users: spy.wrap})
			s := h.createSession(h.dial(), time.Minute)
			result := s.activateAsync(s.userToken(fixtureOperator, fixtureSecret, s.nonce))
			<-spy.entered

			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				_ = h.srv.Stop()
			}()
			if ignoreClose {
				select {
				case <-stopped:
					t.Fatal("Stop returned with a check running")
				case <-time.After(300 * time.Millisecond):
				}
				close(spy.release)
			}
			select {
			case <-stopped:
			case <-time.After(15 * time.Second):
				t.Fatal("Stop did not return")
			}
			eventually(t, "the goroutines to end", func() bool { return gateGoroutines() == 0 })
			if err := <-result; err == nil {
				t.Error("the activation succeeded on a stopped server")
			}
		})
	}
}
