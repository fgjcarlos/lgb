// identity.go — user identities: the users behind the sessions and the
// password of a UserNameIdentityToken.
package opcua

import (
	"context"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/binary"
	"errors"

	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/gopcua/opcua/uasc"

	"github.com/fgjcarlos/lgb/internal/auth"
)

// Users is the user database as the OPC UA server sees it.
type Users interface {
	// LoginOPCUA checks the password a client at addr sent, with the rate
	// limit, lockout and audit events of every login.
	LoginOPCUA(ctx context.Context, username, password, addr string) (*auth.User, error)
	// SessionUser returns the user, as they are now, behind a session opened
	// with stamp, or auth.ErrSessionEnded.
	SessionUser(ctx context.Context, id int64, stamp string) (*auth.User, error)
}

// Caller is who sent a request. An anonymous caller has no Username.
type Caller struct {
	UserID   int64
	Username string
	Stamp    string // of the user when the session was activated
	IP       string
}

const (
	rsaOAEP = "http://www.w3.org/2001/04/xmlenc#rsa-oaep"
	// A password and nonce fit in a few RSA blocks.
	maxSecretBytes = 8 << 10
)

var errBadSecret = errors.New("malformed password secret")

// identity returns the username token to check, or nil for an accepted
// anonymous one. Whatever is refused here is refused without looking at any
// password.
func (g *gate) identity(obj *ua.ExtensionObject) (*ua.UserNameIdentityToken, error) {
	var token any
	if obj != nil {
		token = obj.Value
		// An empty identity token means anonymous.
		if token == nil && obj.EncodingMask == ua.ExtensionObjectEmpty {
			token = &ua.AnonymousIdentityToken{}
		}
	} else {
		token = &ua.AnonymousIdentityToken{}
	}

	switch t := token.(type) {
	case *ua.AnonymousIdentityToken:
		if !g.allowAnonymous {
			return nil, ua.StatusBadIdentityTokenRejected
		}
		return nil, nil
	case *ua.UserNameIdentityToken:
		// gopcua lets no request through on a weaker channel than configured.
		if g.mode != ua.MessageSecurityModeSignAndEncrypt || g.key == nil || g.users == nil {
			return nil, ua.StatusBadIdentityTokenRejected
		}
		n := len(t.Password)
		if t.EncryptionAlgorithm != rsaOAEP || n == 0 || n > maxSecretBytes || n%g.key.Size() != 0 {
			return nil, ua.StatusBadIdentityTokenInvalid
		}
		return t, nil
	default:
		return nil, ua.StatusBadIdentityTokenInvalid
	}
}

func (g *gate) login(token *ua.UserNameIdentityToken, nonce []byte, sc *uasc.SecureChannel) (Caller, error) {
	password, err := decryptPassword(g.key, token.Password, nonce)
	if err != nil {
		return Caller{}, err
	}
	user, err := g.users.LoginOPCUA(g.ctx, token.UserName, password, sc.RemoteAddr().String())
	if err != nil {
		return Caller{}, err
	}
	if user.Username == "" { // would pass for anonymous, with fewer write gates
		return Caller{}, errors.New("user without a name")
	}
	return Caller{UserID: user.ID, Username: user.Username, Stamp: user.SessionStamp()}, nil
}

// decryptPassword opens the secret of a UserNameIdentityToken: the little
// endian length of what follows, the password and the server nonce.
func decryptPassword(key *rsa.PrivateKey, secret, nonce []byte) (string, error) {
	algorithm, err := uapolicy.Asymmetric(ua.SecurityPolicyURIBasic256Sha256, key, nil)
	if err != nil {
		return "", err
	}
	plain, err := algorithm.Decrypt(secret)
	if err != nil {
		return "", errBadSecret
	}
	if len(nonce) == 0 || len(plain) < 4+len(nonce) || binary.LittleEndian.Uint32(plain) != uint32(len(plain)-4) {
		return "", errBadSecret
	}
	body := plain[4:]
	split := len(body) - len(nonce)
	if subtle.ConstantTimeCompare(body[split:], nonce) != 1 {
		return "", errBadSecret
	}
	return string(body[:split]), nil
}
