package main

import (
	"crypto/rsa"
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// Environment variables accepted by the example client.
const (
	envEndpoint       = "OPCUA_ENDPOINT"
	envSecurityMode   = "OPCUA_SECURITY_MODE"
	envSecurityPolicy = "OPCUA_SECURITY_POLICY"
	envCertFile       = "OPCUA_CERT_FILE"
	envKeyFile        = "OPCUA_KEY_FILE"
)

const (
	// defaultEndpoint targets the LGB server's default port on loopback. It is
	// only a convenient local target: the server itself binds 0.0.0.0:4840 when
	// opcua.host is unset, so this value says nothing about server exposure.
	defaultEndpoint = "opc.tcp://127.0.0.1:4840"
	// defaultSecurityMode keeps the isolated-development behaviour: it is
	// accepted only for a loopback endpoint.
	defaultSecurityMode = "None"
	// securePolicy is the policy the LGB server exposes for Sign and
	// SignAndEncrypt (see internal/opcua/server.go).
	securePolicy = "Basic256Sha256"
)

// clientConfig is the resolved client configuration. SecurityPolicy is always
// the canonical policy URI, so it can be passed to opcua.SecurityPolicy.
type clientConfig struct {
	Endpoint       string
	SecurityMode   ua.MessageSecurityMode
	SecurityPolicy string
	CertFile       string
	KeyFile        string
}

// options returns the gopcua client options for this configuration. It loads
// the certificate pair itself instead of using opcua.CertificateFile and
// opcua.PrivateKeyFile, which only PEM-decode file names ending in ".pem" and
// otherwise treat the contents as DER.
func (c clientConfig) options() ([]opcua.Option, error) {
	opts := []opcua.Option{
		opcua.SecurityMode(c.SecurityMode),
		opcua.SecurityPolicy(c.SecurityPolicy),
	}
	if c.CertFile == "" {
		return opts, nil
	}

	pair, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load %s=%q with %s=%q: %w", envCertFile, c.CertFile, envKeyFile, c.KeyFile, err)
	}
	if len(pair.Certificate) == 0 {
		return nil, fmt.Errorf("%s=%q contains no certificate", envCertFile, c.CertFile)
	}
	key, ok := pair.PrivateKey.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s=%q must be an RSA private key, got %T", envKeyFile, c.KeyFile, pair.PrivateKey)
	}
	opts = append(opts, opcua.Certificate(pair.Certificate[0]), opcua.PrivateKey(key))
	return opts, nil
}

// loadConfig resolves the client configuration from getenv and rejects
// combinations that would silently weaken the connection. Every error names the
// environment variable to change, so a misconfiguration never panics.
func loadConfig(getenv func(string) string) (clientConfig, error) {
	endpoint := strings.TrimSpace(getenv(envEndpoint))
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	endpointURL, err := parseEndpoint(endpoint)
	if err != nil {
		return clientConfig{}, err
	}

	modeName := strings.TrimSpace(getenv(envSecurityMode))
	if modeName == "" {
		modeName = defaultSecurityMode
	}
	mode, err := parseSecurityMode(modeName)
	if err != nil {
		return clientConfig{}, err
	}

	policyName := strings.TrimSpace(getenv(envSecurityPolicy))
	if policyName == "" {
		if mode == ua.MessageSecurityModeNone {
			policyName = "None"
		} else {
			policyName = securePolicy
		}
	}
	policy, err := parseSecurityPolicy(policyName)
	if err != nil {
		return clientConfig{}, err
	}

	cfg := clientConfig{
		Endpoint:       endpoint,
		SecurityMode:   mode,
		SecurityPolicy: policy,
		CertFile:       strings.TrimSpace(getenv(envCertFile)),
		KeyFile:        strings.TrimSpace(getenv(envKeyFile)),
	}

	if mode == ua.MessageSecurityModeNone {
		if policy != ua.SecurityPolicyURINone {
			return clientConfig{}, fmt.Errorf("%s=None cannot be combined with %s=%s: set %s=None for an unprotected endpoint, or choose %s=Sign or %s=SignAndEncrypt",
				envSecurityMode, envSecurityPolicy, policyName, envSecurityPolicy, envSecurityMode, envSecurityMode)
		}
		if cfg.CertFile != "" || cfg.KeyFile != "" {
			return clientConfig{}, fmt.Errorf("%s=None does not use a client certificate: unset %s and %s, or set %s=Sign or %s=SignAndEncrypt for a certificate-protected connection",
				envSecurityMode, envCertFile, envKeyFile, envSecurityMode, envSecurityMode)
		}
		if !isLoopbackHost(endpointURL) {
			return clientConfig{}, fmt.Errorf("refusing %s=None for non-loopback endpoint %q: an unauthenticated, unencrypted OPC UA client is only acceptable for loopback development; set %s=SignAndEncrypt (or Sign) with %s=%s, %s and %s, or point %s at localhost",
				envSecurityMode, endpoint, envSecurityMode, envSecurityPolicy, securePolicy, envCertFile, envKeyFile, envEndpoint)
		}
		return cfg, nil
	}

	if policy == ua.SecurityPolicyURINone {
		return clientConfig{}, fmt.Errorf("%s=%s requires a signing policy: set %s=%s, or use %s=None for loopback development only",
			envSecurityMode, modeName, envSecurityPolicy, securePolicy, envSecurityMode)
	}
	if cfg.CertFile == "" {
		return clientConfig{}, fmt.Errorf("%s=%s requires %s: the client certificate presented to the server",
			envSecurityMode, modeName, envCertFile)
	}
	if cfg.KeyFile == "" {
		return clientConfig{}, fmt.Errorf("%s=%s requires %s: the private key matching %s",
			envSecurityMode, modeName, envKeyFile, envCertFile)
	}

	return cfg, nil
}

// parseEndpoint validates the endpoint URL and returns its parsed form.
func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s=%q is not a valid URL: %w (expected opc.tcp://host:port)", envEndpoint, raw, err)
	}
	if u.Scheme != "opc.tcp" {
		return nil, fmt.Errorf("%s=%q must use the opc.tcp scheme, got %q (expected opc.tcp://host:port)", envEndpoint, raw, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%s=%s must not contain user credentials: remove the user:password@ part; this example client sends no username or password", envEndpoint, u.Redacted())
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("%s=%q has no host (expected opc.tcp://host:port)", envEndpoint, raw)
	}
	return u, nil
}

// isLoopbackHost reports whether the endpoint host is a loopback address
// literal or "localhost". Host names that merely resolve to a loopback address
// are deliberately not accepted: resolving here would make the check depend on
// the machine's DNS configuration.
func isLoopbackHost(u *url.URL) bool {
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// parseSecurityMode maps the documented mode names to UA message security modes.
func parseSecurityMode(name string) (ua.MessageSecurityMode, error) {
	switch name {
	case "None":
		return ua.MessageSecurityModeNone, nil
	case "Sign":
		return ua.MessageSecurityModeSign, nil
	case "SignAndEncrypt":
		return ua.MessageSecurityModeSignAndEncrypt, nil
	default:
		return ua.MessageSecurityModeInvalid, fmt.Errorf("%s=%q is not a security mode: use None, Sign, or SignAndEncrypt", envSecurityMode, name)
	}
}

// parseSecurityPolicy maps a policy short name or canonical URI to the
// canonical policy URI, rejecting anything gopcua would not recognise.
func parseSecurityPolicy(name string) (string, error) {
	if uri, ok := ua.SecurityPolicyURIs[name]; ok {
		return uri, nil
	}
	for _, uri := range ua.SecurityPolicyURIs {
		if name == uri {
			return uri, nil
		}
	}
	return "", fmt.Errorf("%s=%q is not a security policy: use None, Basic128Rsa15, Basic256, Basic256Sha256, Aes128Sha256RsaOaep, or Aes256Sha256RsaPss", envSecurityPolicy, name)
}
