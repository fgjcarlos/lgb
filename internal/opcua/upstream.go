// upstream.go reaches the private state of gopcua v0.9.5 that the session gate
// needs and has no exported way to. Every access checks name and type, so an
// upgrade that moves them makes Start fail instead of running ungated.
package opcua

import (
	"fmt"
	"reflect"
	"sync"
	"unsafe"

	opcserver "github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uasc"
)

// structField returns the field of the struct behind ptr, exported or not.
func structField(ptr reflect.Value, name string) (reflect.Value, error) {
	if ptr.Kind() != reflect.Pointer || ptr.IsNil() || ptr.Elem().Kind() != reflect.Struct {
		return reflect.Value{}, fmt.Errorf("opcua: gopcua field %q: %s is not a struct pointer", name, ptr.Type())
	}
	f := ptr.Elem().FieldByName(name)
	if !f.IsValid() {
		return reflect.Value{}, fmt.Errorf("opcua: gopcua has no field %s.%s", ptr.Elem().Type(), name)
	}
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem(), nil
}

// field is structField for a field of a known type.
func field[T any](ptr reflect.Value, name string) (*T, error) {
	f, err := structField(ptr, name)
	if err != nil {
		return nil, err
	}
	p, ok := f.Addr().Interface().(*T)
	if !ok {
		return nil, fmt.Errorf("opcua: gopcua field %s.%s is a %s", ptr.Elem().Type(), name, f.Type())
	}
	return p, nil
}

// upstream holds gopcua's own services and the list of its secure channels.
type upstream struct {
	session   *opcserver.SessionService
	attribute *opcserver.AttributeService
	view      *opcserver.ViewService

	channelsMu *sync.RWMutex
	channels   *map[uint32]*uasc.SecureChannel
}

func openUpstream(srv *opcserver.Server) (*upstream, error) {
	u := &upstream{
		session:   &opcserver.SessionService{},
		attribute: &opcserver.AttributeService{},
		view:      &opcserver.ViewService{},
	}
	for _, service := range []any{u.session, u.attribute, u.view} {
		p, err := field[*opcserver.Server](reflect.ValueOf(service), "srv")
		if err != nil {
			return nil, err
		}
		*p = srv
	}

	broker, err := structField(reflect.ValueOf(srv), "cb")
	if err != nil {
		return nil, err
	}
	if u.channelsMu, err = field[sync.RWMutex](broker, "mu"); err != nil {
		return nil, err
	}
	if u.channels, err = field[map[uint32]*uasc.SecureChannel](broker, "s"); err != nil {
		return nil, err
	}

	// Read from live channels later on: fail now if it is not there.
	if _, err := field[*uacp.Conn](reflect.ValueOf(&uasc.SecureChannel{}), "c"); err != nil {
		return nil, err
	}
	return u, nil
}

// closeChannel drops the connection under sc: gopcua's Close only asks the
// client to hang up.
func closeChannel(sc *uasc.SecureChannel) {
	if p, err := field[*uacp.Conn](reflect.ValueOf(sc), "c"); err == nil && *p != nil {
		_ = (*p).Close()
	}
}

// alive reports whether sc still has its connection.
func (u *upstream) alive(sc *uasc.SecureChannel) bool {
	u.channelsMu.RLock()
	defer u.channelsMu.RUnlock()
	for _, c := range *u.channels {
		if c == sc {
			return true
		}
	}
	return false
}
