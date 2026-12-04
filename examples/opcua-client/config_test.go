package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// Certificate paths used where only their presence matters. loadConfig does not
// touch the file system; cfg.options() does, and its tests use real files.
const (
	certPath = "/run/secrets/lgb-opcua-client.pem"
	keyPath  = "/run/secrets/lgb-opcua-client.key"
)

// envMap turns a map into the getenv function loadConfig expects.
func envMap(env map[string]string) func(string) string {
	return func(key string) string { return env[key] }
}

// newKeyPair returns a self-signed certificate and its RSA private key in PEM
// form, the shape a client certificate file and key file have in practice.
func newKeyPair(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	appURI, err := url.Parse("urn:lgb:opcua-client:example")
	if err != nil {
		t.Fatalf("parse application URI: %v", err)
	}
	now := time.Now()
	template := x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano()),
		Subject:               pkix.Name{CommonName: "lgb-opcua-client-example"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		URIs:                  []*url.URL{appURI},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return certPEM, keyPEM
}

// writeFiles writes the given PEM material to t.TempDir() and returns the paths.
func writeFiles(t *testing.T, files map[string][]byte) map[string]string {
	t.Helper()

	dir := t.TempDir()
	paths := make(map[string]string, len(files))
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		paths[name] = path
	}
	return paths
}

func TestLoadConfigSelectsSecurityFromInput(t *testing.T) {
	tests := []struct {
		name         string
		env          map[string]string
		wantEndpoint string
		wantMode     ua.MessageSecurityMode
		wantPolicy   string
	}{
		{
			name:         "defaults to None on the loopback LGB endpoint",
			env:          nil,
			wantEndpoint: defaultEndpoint,
			wantMode:     ua.MessageSecurityModeNone,
			wantPolicy:   ua.SecurityPolicyURINone,
		},
		{
			name:         "SignAndEncrypt defaults the policy to Basic256Sha256",
			env:          map[string]string{envSecurityMode: "SignAndEncrypt", envCertFile: certPath, envKeyFile: keyPath},
			wantEndpoint: defaultEndpoint,
			wantMode:     ua.MessageSecurityModeSignAndEncrypt,
			wantPolicy:   ua.SecurityPolicyURIBasic256Sha256,
		},
		{
			name:         "Sign accepts an explicit Basic256 policy",
			env:          map[string]string{envSecurityMode: "Sign", envSecurityPolicy: "Basic256", envCertFile: certPath, envKeyFile: keyPath},
			wantEndpoint: defaultEndpoint,
			wantMode:     ua.MessageSecurityModeSign,
			wantPolicy:   ua.SecurityPolicyURIBasic256,
		},
		{
			name:         "an explicit canonical policy URI is accepted",
			env:          map[string]string{envSecurityMode: "SignAndEncrypt", envSecurityPolicy: ua.SecurityPolicyURIBasic256Sha256, envCertFile: certPath, envKeyFile: keyPath},
			wantEndpoint: defaultEndpoint,
			wantMode:     ua.MessageSecurityModeSignAndEncrypt,
			wantPolicy:   ua.SecurityPolicyURIBasic256Sha256,
		},
		{
			name:         "the endpoint comes from the environment",
			env:          map[string]string{envEndpoint: "opc.tcp://localhost:14840"},
			wantEndpoint: "opc.tcp://localhost:14840",
			wantMode:     ua.MessageSecurityModeNone,
			wantPolicy:   ua.SecurityPolicyURINone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfig(envMap(tc.env))
			if err != nil {
				t.Fatalf("loadConfig() error = %v, want nil", err)
			}
			if cfg.Endpoint != tc.wantEndpoint {
				t.Errorf("Endpoint = %q, want %q", cfg.Endpoint, tc.wantEndpoint)
			}
			if cfg.SecurityMode != tc.wantMode {
				t.Errorf("SecurityMode = %v, want %v", cfg.SecurityMode, tc.wantMode)
			}
			if cfg.SecurityPolicy != tc.wantPolicy {
				t.Errorf("SecurityPolicy = %q, want %q", cfg.SecurityPolicy, tc.wantPolicy)
			}
		})
	}
}

func TestLoadConfigRefusesNoneForNonLoopback(t *testing.T) {
	tests := []string{
		"opc.tcp://10.20.30.40:4840",
		"opc.tcp://plc.example.test:4840",
		"opc.tcp://[2001:db8::1]:4840",
		"opc.tcp://0.0.0.0:4840",
	}

	for _, endpoint := range tests {
		t.Run(endpoint, func(t *testing.T) {
			_, err := loadConfig(envMap(map[string]string{envEndpoint: endpoint}))
			if err == nil {
				t.Fatalf("loadConfig() with security mode None and endpoint %q returned no error, want a refusal", endpoint)
			}
			for _, want := range []string{"None", endpoint, "loopback", envSecurityMode} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

func TestLoadConfigAcceptsNoneForLoopback(t *testing.T) {
	tests := []string{
		"opc.tcp://127.0.0.1:4840",
		"opc.tcp://localhost:4840",
		"opc.tcp://[::1]:4840",
		"opc.tcp://127.0.0.2:4840",
	}

	for _, endpoint := range tests {
		t.Run(endpoint, func(t *testing.T) {
			cfg, err := loadConfig(envMap(map[string]string{envEndpoint: endpoint, envSecurityMode: "None"}))
			if err != nil {
				t.Fatalf("loadConfig() error = %v, want None accepted for loopback endpoint %q", err, endpoint)
			}
			if cfg.SecurityMode != ua.MessageSecurityModeNone {
				t.Errorf("SecurityMode = %v, want %v", cfg.SecurityMode, ua.MessageSecurityModeNone)
			}
			if cfg.SecurityPolicy != ua.SecurityPolicyURINone {
				t.Errorf("SecurityPolicy = %q, want %q", cfg.SecurityPolicy, ua.SecurityPolicyURINone)
			}
		})
	}
}

func TestLoadConfigAcceptsSecureModeForRemoteEndpoint(t *testing.T) {
	cfg, err := loadConfig(envMap(map[string]string{
		envEndpoint:     "opc.tcp://plc.example.test:4840",
		envSecurityMode: "SignAndEncrypt",
		envCertFile:     certPath,
		envKeyFile:      keyPath,
	}))
	if err != nil {
		t.Fatalf("loadConfig() error = %v, want SignAndEncrypt accepted for a remote endpoint", err)
	}
	if cfg.SecurityPolicy != ua.SecurityPolicyURIBasic256Sha256 {
		t.Errorf("SecurityPolicy = %q, want %q", cfg.SecurityPolicy, ua.SecurityPolicyURIBasic256Sha256)
	}
}

func TestLoadConfigRejectsInvalidInput(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantMsg []string
		notMsg  []string
	}{
		{
			name:    "mode None cannot carry a leftover certificate",
			env:     map[string]string{envCertFile: certPath},
			wantMsg: []string{envSecurityMode, envCertFile, envKeyFile},
		},
		{
			name:    "mode None cannot carry a leftover certificate pair",
			env:     map[string]string{envCertFile: certPath, envKeyFile: keyPath},
			wantMsg: []string{envSecurityMode, envCertFile, envKeyFile},
		},
		{
			name:    "endpoint with user credentials",
			env:     map[string]string{envEndpoint: "opc.tcp://operator:secret@127.0.0.1:4840"},
			wantMsg: []string{envEndpoint, "must not contain user credentials"},
			notMsg:  []string{"secret"},
		},
		{
			name:    "unknown security mode",
			env:     map[string]string{envSecurityMode: "Encrypt"},
			wantMsg: []string{envSecurityMode, `"Encrypt"`, "SignAndEncrypt"},
		},
		{
			name:    "security mode is case-sensitive",
			env:     map[string]string{envSecurityMode: "none"},
			wantMsg: []string{envSecurityMode, `"none"`, "None"},
		},
		{
			name:    "unknown security policy",
			env:     map[string]string{envSecurityPolicy: "Basic999"},
			wantMsg: []string{envSecurityPolicy, `"Basic999"`, "Basic256Sha256"},
		},
		{
			name:    "a signing mode cannot use policy None",
			env:     map[string]string{envSecurityMode: "Sign", envSecurityPolicy: "None", envCertFile: certPath, envKeyFile: keyPath},
			wantMsg: []string{envSecurityPolicy, "None", envSecurityMode},
		},
		{
			name:    "mode None cannot use a signing policy",
			env:     map[string]string{envSecurityMode: "None", envSecurityPolicy: "Basic256Sha256"},
			wantMsg: []string{envSecurityMode, "Basic256Sha256", envSecurityPolicy},
		},
		{
			name:    "signing mode needs a certificate",
			env:     map[string]string{envSecurityMode: "SignAndEncrypt"},
			wantMsg: []string{envCertFile},
		},
		{
			name:    "signing mode needs a private key",
			env:     map[string]string{envSecurityMode: "SignAndEncrypt", envCertFile: certPath},
			wantMsg: []string{envKeyFile},
		},
		{
			name:    "endpoint without a host",
			env:     map[string]string{envEndpoint: "opc.tcp://"},
			wantMsg: []string{envEndpoint, "no host"},
		},
		{
			name:    "endpoint with the wrong scheme",
			env:     map[string]string{envEndpoint: "https://localhost:4840"},
			wantMsg: []string{envEndpoint, "opc.tcp"},
		},
		{
			name:    "endpoint without a scheme",
			env:     map[string]string{envEndpoint: "localhost:4840"},
			wantMsg: []string{envEndpoint, "opc.tcp"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(envMap(tc.env))
			if err == nil {
				t.Fatalf("loadConfig() returned no error, want a rejection")
			}
			for _, want := range tc.wantMsg {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
			for _, unwanted := range tc.notMsg {
				if strings.Contains(err.Error(), unwanted) {
					t.Errorf("error %q leaks %q", err, unwanted)
				}
			}
		})
	}
}

// appliedSecureChannel applies opts to a gopcua client configuration and
// returns the secure channel settings the client would use. gopcua keeps those
// fields unexported, so they are read with reflection: the alternative would be
// a live OPC UA server, and this repository has none.
func appliedSecureChannel(t *testing.T, opts []opcua.Option) reflect.Value {
	t.Helper()

	cfg, err := opcua.ApplyConfig(opts...)
	if err != nil {
		t.Fatalf("opcua.ApplyConfig() error = %v, want nil", err)
	}
	sechan := reflect.ValueOf(cfg).Elem().FieldByName("sechan")
	if !sechan.IsValid() || sechan.IsNil() {
		t.Fatal("gopcua opcua.Config has no secure channel configuration; update this test for the gopcua version in go.mod")
	}
	return sechan.Elem()
}

// TestClientOptionsWireCertificateForSignAndEncrypt proves what gopcua actually
// receives for Basic256Sha256 with SignAndEncrypt: the selected mode and policy
// URI, the client certificate's DER bytes, and a non-nil RSA private key. No
// OPC UA server is involved, so this covers option wiring, not a live session.
func TestClientOptionsWireCertificateForSignAndEncrypt(t *testing.T) {
	certPEM, keyPEM := newKeyPair(t)
	paths := writeFiles(t, map[string][]byte{"client.pem": certPEM, "client.key": keyPEM})

	cfg, err := loadConfig(envMap(map[string]string{
		envEndpoint:     "opc.tcp://plc.example.test:4840",
		envSecurityMode: "SignAndEncrypt",
		envCertFile:     paths["client.pem"],
		envKeyFile:      paths["client.key"],
	}))
	if err != nil {
		t.Fatalf("loadConfig() error = %v, want nil", err)
	}
	opts, err := cfg.options()
	if err != nil {
		t.Fatalf("options() error = %v, want the certificate pair loaded", err)
	}
	if _, err := opcua.NewClient(cfg.Endpoint, opts...); err != nil {
		t.Fatalf("opcua.NewClient() with Basic256Sha256 and SignAndEncrypt rejected the configured certificate and key: %v", err)
	}

	sechan := appliedSecureChannel(t, opts)
	if got, want := ua.MessageSecurityMode(sechan.FieldByName("SecurityMode").Uint()), ua.MessageSecurityModeSignAndEncrypt; got != want {
		t.Errorf("client security mode = %v, want %v", got, want)
	}
	if got, want := sechan.FieldByName("SecurityPolicyURI").String(), ua.SecurityPolicyURIBasic256Sha256; got != want {
		t.Errorf("client security policy = %q, want %q", got, want)
	}

	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("test certificate is not valid PEM")
	}
	if got := sechan.FieldByName("Certificate").Bytes(); !bytes.Equal(got, block.Bytes) {
		t.Errorf("client certificate has %d bytes, want the %d bytes of %q", len(got), len(block.Bytes), paths["client.pem"])
	}
	if sechan.FieldByName("LocalKey").IsNil() {
		t.Error("client private key is nil, want the key from " + paths["client.key"])
	}
}

// TestClientOptionsUseNoCertificateForNone proves None mode builds a client
// without certificate material and keeps the unsecured mode and policy.
func TestClientOptionsUseNoCertificateForNone(t *testing.T) {
	cfg, err := loadConfig(envMap(nil))
	if err != nil {
		t.Fatalf("loadConfig() error = %v, want nil", err)
	}
	opts, err := cfg.options()
	if err != nil {
		t.Fatalf("options() error = %v, want nil without certificate files", err)
	}
	if _, err := opcua.NewClient(cfg.Endpoint, opts...); err != nil {
		t.Fatalf("opcua.NewClient() with security mode None failed: %v", err)
	}

	sechan := appliedSecureChannel(t, opts)
	if got := ua.MessageSecurityMode(sechan.FieldByName("SecurityMode").Uint()); got != ua.MessageSecurityModeNone {
		t.Errorf("client security mode = %v, want %v", got, ua.MessageSecurityModeNone)
	}
	if got := sechan.FieldByName("SecurityPolicyURI").String(); got != ua.SecurityPolicyURINone {
		t.Errorf("client security policy = %q, want %q", got, ua.SecurityPolicyURINone)
	}
	if got := sechan.FieldByName("Certificate").Len(); got != 0 {
		t.Errorf("client certificate has %d bytes, want none for security mode None", got)
	}
	if !sechan.FieldByName("LocalKey").IsNil() {
		t.Error("client private key is set, want none for security mode None")
	}
}

// TestClientOptionsRejectUnusableCertificateMaterial proves the configured
// paths are really read and parsed, with an error naming the variable instead of
// a silent fallback.
func TestClientOptionsRejectUnusableCertificateMaterial(t *testing.T) {
	certPEM, keyPEM := newKeyPair(t)
	otherCert, otherKey := newKeyPair(t)
	paths := writeFiles(t, map[string][]byte{
		"client.pem": certPEM,
		"client.key": keyPEM,
		"other.pem":  otherCert,
		"other.key":  otherKey,
		"broken.key": []byte("not a private key"),
	})

	tests := []struct {
		name     string
		certFile string
		keyFile  string
		wantMsg  []string
	}{
		{
			name:     "missing certificate file",
			certFile: filepath.Join(t.TempDir(), "absent.pem"),
			keyFile:  paths["client.key"],
			wantMsg:  []string{envCertFile},
		},
		{
			name:     "a directory is not a certificate file",
			certFile: t.TempDir(),
			keyFile:  paths["client.key"],
			wantMsg:  []string{envCertFile},
		},
		{
			name:     "a private key that is not a key",
			certFile: paths["client.pem"],
			keyFile:  paths["broken.key"],
			wantMsg:  []string{envKeyFile},
		},
		{
			name:     "a key that does not match the certificate",
			certFile: paths["client.pem"],
			keyFile:  paths["other.key"],
			wantMsg:  []string{envCertFile, envKeyFile},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConfig(envMap(map[string]string{
				envSecurityMode: "Sign",
				envCertFile:     tc.certFile,
				envKeyFile:      tc.keyFile,
			}))
			if err != nil {
				t.Fatalf("loadConfig() error = %v, want the paths accepted before they are loaded", err)
			}
			if _, err := cfg.options(); err == nil {
				t.Fatalf("options() accepted cert %q with key %q, want an error", tc.certFile, tc.keyFile)
			} else {
				for _, want := range tc.wantMsg {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not mention %q", err, want)
					}
				}
			}
		})
	}
}
