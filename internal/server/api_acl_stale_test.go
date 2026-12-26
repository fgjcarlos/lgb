package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/aclstore"
	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/plcstore"
)

type staleFixture struct {
	rules    *aclstore.Store
	plcs     *plcstore.Store
	url      string
	auditDir string
	admin    string
	operator string
}

// newStaleFixture serves PLC p1 with tag t1, one rule for it and two stale ones.
func newStaleFixture(t *testing.T, withPLCStore bool) staleFixture {
	t.Helper()
	ctx := context.Background()
	f := staleFixture{auditDir: t.TempDir()}

	var err error
	if f.rules, err = aclstore.Open(ctx, ":memory:"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.rules.Close() })
	for _, r := range []aclstore.ACLRule{
		{Role: "operator", PLC: "p1", Tag: "t1", AllowWrite: true},
		{Role: "operator", PLC: "p1", Tag: "removed", AllowWrite: true},
		{Role: "viewer", PLC: "gone", Tag: "t1"},
	} {
		if err := f.rules.CreateRule(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	audit, err := auth.OpenAuditLogger(f.auditDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audit.Close() })

	tokens := auth.NewTokenService("test-secret-32bytes-long!!", time.Hour)
	f.admin, _ = tokens.Issue(1, "root", auth.RoleAdmin)
	f.operator, _ = tokens.Issue(2, "op", auth.RoleOperator)

	opts := Opts{AuthTokens: tokens, ACLStore: f.rules, AuditLog: audit}
	if withPLCStore {
		if f.plcs, err = plcstore.Open(ctx, ":memory:"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.plcs.Close() })
		if err := f.plcs.Create(ctx, config.PLC{Name: "p1", Address: "127.0.0.1", Tags: []config.TagDef{{Name: "t1", Type: "Float"}}}); err != nil {
			t.Fatal(err)
		}
		opts.PLCStore = f.plcs
	}
	_, url, stop := startAPITestServerWithOpts(t, &fakePLCManager{}, opts)
	t.Cleanup(stop)
	f.url = url
	return f
}

func (f staleFixture) call(t *testing.T, method, path, body, token string, wantStatus int, out any) {
	t.Helper()
	resp := doRequest(t, method, f.url+path, body, token)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s = %d, want %d", method, path, resp.StatusCode, wantStatus)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}

func (f staleFixture) staleByTag(t *testing.T) map[string]bool {
	t.Helper()
	var body struct {
		Data []struct {
			PLC   string `json:"plc"`
			Tag   string `json:"tag"`
			Stale *bool  `json:"stale"`
		} `json:"data"`
	}
	f.call(t, http.MethodGet, "/api/acl/rules", "", f.admin, http.StatusOK, &body)
	got := map[string]bool{}
	for _, r := range body.Data {
		if r.Stale == nil {
			t.Fatalf("rule %s/%s has no stale field", r.PLC, r.Tag)
		}
		got[r.PLC+"/"+r.Tag] = *r.Stale
	}
	return got
}

func (f staleFixture) ruleCount(t *testing.T) int {
	t.Helper()
	rules, err := f.rules.ListRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(rules)
}

func TestACLRulesReportStale(t *testing.T) {
	f := newStaleFixture(t, true)

	got := f.staleByTag(t)
	if len(got) != 3 || got["p1/t1"] || !got["p1/removed"] || !got["gone/t1"] {
		t.Fatalf("stale flags = %v", got)
	}

	type one struct {
		Data struct {
			ID    int64 `json:"id"`
			Stale bool  `json:"stale"`
		} `json:"data"`
	}
	var created, read, updated one
	f.call(t, http.MethodPost, "/api/acl/rules", `{"role":"admin","plc":"p1","tag":"later"}`, f.admin, http.StatusCreated, &created)
	path := "/api/acl/rules/" + strconv.FormatInt(created.Data.ID, 10)
	f.call(t, http.MethodGet, path, "", f.admin, http.StatusOK, &read)
	f.call(t, http.MethodPut, path, `{"role":"admin","plc":"p1","tag":"t1"}`, f.admin, http.StatusOK, &updated)
	if !created.Data.Stale || !read.Data.Stale || updated.Data.Stale {
		t.Fatalf("stale: created=%v read=%v updated=%v, want true true false", created.Data.Stale, read.Data.Stale, updated.Data.Stale)
	}
}

func TestDeleteStaleACLRules(t *testing.T) {
	f := newStaleFixture(t, true)

	f.call(t, http.MethodDelete, "/api/acl/rules/stale", "", f.operator, http.StatusForbidden, nil)
	if n := f.ruleCount(t); n != 3 {
		t.Fatalf("rules after a refused delete = %d, want 3", n)
	}

	var body struct {
		Data struct {
			Deleted int `json:"deleted"`
		} `json:"data"`
	}
	f.call(t, http.MethodDelete, "/api/acl/rules/stale", "", f.admin, http.StatusOK, &body)
	if body.Data.Deleted != 2 {
		t.Fatalf("deleted = %d, want 2", body.Data.Deleted)
	}
	if got := f.staleByTag(t); len(got) != 1 || got["p1/t1"] {
		t.Fatalf("rules left = %v, want only p1/t1", got)
	}

	var details []string
	for _, ev := range readACLAuditActions(t, f.auditDir) {
		if ev.Action != "acl.delete" {
			continue
		}
		if ev.Username != "root" || ev.IP == "" || !strings.Contains(ev.Detail, "stale=true") {
			t.Errorf("audit event = %+v", ev)
		}
		details = append(details, ev.Detail)
	}
	all := strings.Join(details, "\n")
	if len(details) != 2 || !strings.Contains(all, "plc=p1 tag=removed") || !strings.Contains(all, "plc=gone tag=t1") {
		t.Fatalf("acl.delete details = %q", details)
	}

	f.call(t, http.MethodDelete, "/api/acl/rules/stale", "", f.admin, http.StatusOK, &body)
	if body.Data.Deleted != 0 {
		t.Fatalf("second delete = %d, want 0", body.Data.Deleted)
	}
}

func TestDeleteStaleACLRulesWithoutPLCList(t *testing.T) {
	t.Run("listing fails", func(t *testing.T) {
		f := newStaleFixture(t, true)
		_ = f.plcs.Close()
		f.call(t, http.MethodDelete, "/api/acl/rules/stale", "", f.admin, http.StatusInternalServerError, nil)
		f.call(t, http.MethodGet, "/api/acl/rules", "", f.admin, http.StatusInternalServerError, nil)
		if n := f.ruleCount(t); n != 3 {
			t.Fatalf("rules = %d, want 3", n)
		}
		assertNoACLDelete(t, f.auditDir)
	})
	t.Run("no PLC store", func(t *testing.T) {
		f := newStaleFixture(t, false)
		f.call(t, http.MethodDelete, "/api/acl/rules/stale", "", f.admin, http.StatusServiceUnavailable, nil)
		for tag, stale := range f.staleByTag(t) {
			if stale {
				t.Errorf("%s marked stale without a PLC store", tag)
			}
		}
		if n := f.ruleCount(t); n != 3 {
			t.Fatalf("rules = %d, want 3", n)
		}
		assertNoACLDelete(t, f.auditDir)
	})
}

func assertNoACLDelete(t *testing.T, dir string) {
	t.Helper()
	for _, ev := range readACLAuditActions(t, dir) {
		if ev.Action == "acl.delete" {
			t.Errorf("unexpected audit event %+v", ev)
		}
	}
}
