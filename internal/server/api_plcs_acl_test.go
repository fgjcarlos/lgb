package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/aclstore"
	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/plcstore"
)

type plcACLEnv struct {
	acl    *aclstore.Store
	dir    string
	create func(name string) int
	rename func(name, newName string) int
	del    func(name string) int
}

func newPLCACLEnv(t *testing.T) *plcACLEnv {
	t.Helper()
	ctx := context.Background()
	plcs, err := plcstore.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	acl, err := aclstore.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	audit, err := auth.OpenAuditLogger(dir)
	if err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewTokenService("test-secret-32bytes-long!!", time.Hour)
	_, url, stop := startAPITestServerWithPLCStore(t, &fakePLCManager{},
		Opts{AuthTokens: tokens, ACLStore: acl, AuditLog: audit}, plcs)
	t.Cleanup(func() {
		stop()
		_ = audit.Close()
		_ = acl.Close()
		_ = plcs.Close()
	})
	tok, _ := tokens.Issue(1, "admin", auth.RoleAdmin)
	e := &plcACLEnv{acl: acl, dir: dir}
	e.create = func(name string) int { return statusOf(t, http.MethodPost, url+"/api/plcs", plcBody(name), tok) }
	e.rename = func(name, newName string) int {
		return statusOf(t, http.MethodPut, url+"/api/plcs/"+name, plcBody(newName), tok)
	}
	e.del = func(name string) int { return statusOf(t, http.MethodDelete, url+"/api/plcs/"+name, "", tok) }
	return e
}

func plcBody(name string) string {
	return `{"name":"` + name + `","address":"10.0.0.1","scan_rate":"1s","socket_timeout":"2s","tags":[{"name":"Speed","type":"Int16","writable":true}]}`
}

func (e *plcACLEnv) allow(t *testing.T, plc string) {
	t.Helper()
	if err := e.acl.CreateRule(context.Background(), aclstore.ACLRule{Role: "operator", PLC: plc, Tag: "Speed", AllowWrite: true}); err != nil {
		t.Fatal(err)
	}
}

func (e *plcACLEnv) canWrite(t *testing.T, plc string) bool {
	t.Helper()
	ok, err := e.acl.CanWrite(context.Background(), "operator", plc, "Speed")
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func (e *plcACLEnv) audited(t *testing.T, action, detail string) bool {
	t.Helper()
	for _, ev := range readAuditEventsDCMD(t, e.dir) {
		if ev.Action == action && ev.Detail == detail && ev.Username == "admin" {
			return true
		}
	}
	return false
}

func TestDeletePLC_RemovesItsWriteRules(t *testing.T) {
	e := newPLCACLEnv(t)
	for _, name := range []string{"press", "oven"} {
		if got := e.create(name); got != http.StatusCreated {
			t.Fatalf("create %s: %d", name, got)
		}
		e.allow(t, name)
	}

	if got := e.del("press"); got != http.StatusNoContent {
		t.Fatalf("delete: %d", got)
	}
	if got := e.create("press"); got != http.StatusCreated {
		t.Fatalf("recreate: %d", got)
	}
	if e.canWrite(t, "press") {
		t.Error("a new PLC inherited the write rule of the deleted one")
	}
	if !e.canWrite(t, "oven") {
		t.Error("the rule of another PLC was removed")
	}
	if !e.audited(t, "acl.delete", "plc=press deleted rules=1") {
		t.Error("rule removal not audited")
	}
}

func TestDeletePLC_UnknownKeepsRules(t *testing.T) {
	e := newPLCACLEnv(t)
	e.allow(t, "planned") // rules may be written before the PLC exists
	if got := e.del("planned"); got != http.StatusNotFound {
		t.Fatalf("delete unknown: %d", got)
	}
	if !e.canWrite(t, "planned") {
		t.Error("a 404 removed rules")
	}
}

func TestRenamePLC_MovesItsWriteRules(t *testing.T) {
	e := newPLCACLEnv(t)
	if got := e.create("press"); got != http.StatusCreated {
		t.Fatalf("create: %d", got)
	}
	e.allow(t, "press")
	// A leftover rule under the new name must not leak into the renamed PLC.
	if err := e.acl.CreateRule(context.Background(), aclstore.ACLRule{Role: "viewer", PLC: "press-2", Tag: "Speed", AllowWrite: true}); err != nil {
		t.Fatal(err)
	}

	if got := e.rename("press", "press-2"); got != http.StatusOK {
		t.Fatalf("rename: %d", got)
	}
	if !e.canWrite(t, "press-2") || e.canWrite(t, "press") {
		t.Error("the write rule did not follow the rename")
	}
	if ok, _ := e.acl.CanWrite(context.Background(), "viewer", "press-2", "Speed"); ok {
		t.Error("the renamed PLC inherited a leftover rule")
	}
	if !e.audited(t, "acl.update", "plc=press renamed to press-2 rules=1") {
		t.Error("rule move not audited")
	}
}
