---
change: write-acl
phase: spec
domain: tag-write-acl
date: 2026-06-01
status: active
type: new
---

# Tag Write ACL Specification

## Purpose

Defines the `internal/aclstore` package (SQLite role×tag ACL store), the `internal/writeguard` package (enforcement core — `AuthorizeHTTP`, `AuthorizeDCMD`, `AuthorizeOPCUA` and `AuthorizeOPCUAUser`), the HTTP tag-write endpoint, the Sparkplug DCMD and OPC UA write surfaces, and the admin ACL management API. This capability is the first live write path for the LGB gateway. All write attempts — regardless of surface — go through surface-specific enforcement functions and are audited.

The design originally sketched a single `Authorize(ctx, WriteRequest)` function branching on a `Source` enum. As-built uses top-level functions per surface (`AuthorizeHTTP`, `AuthorizeDCMD`, and `AuthorizeOPCUA` / `AuthorizeOPCUAUser` for anonymous and signed-in OPC UA sessions) whose type signatures make it structurally impossible to call the wrong gate for a given surface. The behavioral requirements below fully reflect that model.

---

## Requirements

### [TWA-STORE-1.1] ACL store — schema and open

The `internal/aclstore` package MUST expose a `Store` type backed by `modernc.org/sqlite` (pure-Go). On `Open(ctx, path)` the store MUST:

1. Issue `PRAGMA foreign_keys = ON`.
2. Run migrate-on-open, creating the `tag_acl` table if it does not exist.
3. Call `SetMaxOpenConns(1)` to serialise writes and keep the PRAGMA stable.

| Table | Columns |
|-------|---------|
| `tag_acl` | `id INTEGER PK AUTOINCREMENT`, `role TEXT NOT NULL`, `plc TEXT NOT NULL`, `tag TEXT NOT NULL`, `allow_write INTEGER NOT NULL DEFAULT 0`, `UNIQUE(role, plc, tag)` |

`CGO_ENABLED=0` MUST remain valid. The surrogate `id` is internal; it is NOT exposed in any API response.

#### Scenario: Table created on first open

- GIVEN no `acl.db` file exists at `path`
- WHEN `Open(ctx, path)` is called
- THEN the file is created
- AND the `tag_acl` table exists in the schema

#### Scenario: Open is idempotent

- GIVEN `acl.db` already exists with the `tag_acl` table
- WHEN `Open(ctx, path)` is called again
- THEN it returns without error and existing rows are intact

#### Scenario: In-memory seam works for tests

- GIVEN `path` is `":memory:"`
- WHEN `Open(ctx, ":memory:")` is called
- THEN it returns a fully functional store with zero rows
- AND all CRUD operations work without filesystem access

---

### [TWA-STORE-1.2] IsEmpty and Seed

The store MUST expose `IsEmpty(ctx) (bool, error)` and `Seed(ctx, rules []ACLRule) error`. `Seed` MUST be a no-op when `rules` is empty OR when the store is already non-empty (idempotent).

#### Scenario: Empty store reports IsEmpty=true

- GIVEN the store has zero rows
- WHEN `IsEmpty(ctx)` is called
- THEN it returns `(true, nil)`

#### Scenario: Seed populates an empty store

- GIVEN the store has zero rows
- AND `rules` contains two ACL entries
- WHEN `Seed(ctx, rules)` is called
- THEN the store contains exactly two rows

#### Scenario: Seed is no-op on non-empty store

- GIVEN the store already contains one row
- WHEN `Seed(ctx, newRules)` is called with different rules
- THEN the existing row is unchanged and no new rows are added

---

### [TWA-STORE-1.3] CRUD — Create rule

The store MUST expose `CreateRule(ctx, r ACLRule) error`. Duplicate `(role, plc, tag)` MUST return `ErrRuleAlreadyExists`. Role MUST be one of `admin`, `operator`, `viewer`; an invalid role MUST return `ErrInvalidRole`. `CreateRule` returns only `error`; callers re-fetch via `GetRule`.

#### Scenario: Create a valid rule

- GIVEN the store is empty
- WHEN `CreateRule` is called with `(role="operator", plc="Silo-1", tag="Feed.Rate", allow_write=true)`
- THEN it returns nil
- AND `ListRules` includes the new entry

#### Scenario: Duplicate rule returns ErrRuleAlreadyExists

- GIVEN a rule for `(operator, Silo-1, Feed.Rate)` exists
- WHEN `CreateRule` is called with the same triple
- THEN it returns `ErrRuleAlreadyExists`

#### Scenario: Invalid role returns ErrInvalidRole

- GIVEN `role="superuser"` (not a valid role)
- WHEN `CreateRule` is called
- THEN it returns `ErrInvalidRole`

---

### [TWA-STORE-1.4] CRUD — Read rules

The store MUST expose:
- `ListRules(ctx) ([]ACLRule, error)` — all rows ordered by `(role, plc, tag)`
- `GetRule(ctx, id int64) (ACLRule, error)` — single row by surrogate id; missing returns `ErrRuleNotFound`
- `ListRulesByRole(ctx, role string) ([]ACLRule, error)` — filtered by role

#### Scenario: ListRules returns all rows

- GIVEN three rules in the store
- WHEN `ListRules(ctx)` is called
- THEN the returned slice has length 3

#### Scenario: GetRule unknown id returns ErrRuleNotFound

- GIVEN no rule with id 9999
- WHEN `GetRule(ctx, 9999)` is called
- THEN it returns `ErrRuleNotFound`

---

### [TWA-STORE-1.5] CRUD — Update and Delete rule

The store MUST expose:
- `UpdateRule(ctx, id int64, r ACLRule) error` — replaces role/plc/tag/allow_write; missing id returns `ErrRuleNotFound`; collision returns `ErrRuleAlreadyExists`; invalid role returns `ErrInvalidRole`
- `DeleteRule(ctx, id int64) error` — missing id returns `ErrRuleNotFound`

#### Scenario: Delete removes the rule

- GIVEN a rule with id 1
- WHEN `DeleteRule(ctx, 1)` is called
- THEN `GetRule(ctx, 1)` returns `ErrRuleNotFound`

#### Scenario: Update unknown id returns ErrRuleNotFound

- GIVEN no rule with id 9999
- WHEN `UpdateRule(ctx, 9999, r)` is called
- THEN it returns `ErrRuleNotFound`

---

### [TWA-STORE-1.6] CanWrite lookup

The store MUST expose `CanWrite(ctx, role, plc, tag string) (bool, error)`. It returns `(true, nil)` only when an exact-match row with `allow_write=1` exists for `(role, plc, tag)`. Any other case — no row, `allow_write=0` — returns `(false, nil)`. An error only on store failure.

#### Scenario: Exact match with allow_write=true

- GIVEN a rule `(operator, Silo-1, Feed.Rate, allow_write=1)` exists
- WHEN `CanWrite(ctx, "operator", "Silo-1", "Feed.Rate")` is called
- THEN it returns `(true, nil)`

#### Scenario: No matching row returns false

- GIVEN no rule for `(viewer, Silo-1, Feed.Rate)`
- WHEN `CanWrite(ctx, "viewer", "Silo-1", "Feed.Rate")` is called
- THEN it returns `(false, nil)`

#### Scenario: Row with allow_write=false returns false

- GIVEN a rule `(operator, Silo-1, Feed.Rate, allow_write=0)` exists
- WHEN `CanWrite(ctx, "operator", "Silo-1", "Feed.Rate")` is called
- THEN it returns `(false, nil)`

---

### [TWA-ENFORCE-2.1] Enforce — source-dispatched enforcement core

The enforcement core (`internal/writeguard`) exposes three top-level functions that apply the correct gate for each
write surface.

**HTTP path**: `AuthorizeHTTP(ctx, actor Actor, plcName, tagName string, val any) Decision`. `Actor` carries username
and role. Enforcement:

1. **Layer 1 — master switch**: if `tag.Writable == false`, return `Decision{Allowed: false, Reason: "tag not writable"}`. Applies to every role including admin. No ACL lookup is performed.
2. **Layer 2 — ACL**: call `aclStore.CanWrite(ctx, actor.Role, plcName, tagName)`. If false, return `Decision{Allowed: false, Reason: "acl deny"}`.
3. If both layers pass, return `Decision{Allowed: true}`.

**DCMD path**: `AuthorizeDCMD(ctx, plcName, tagName string) Decision`. There is NO actor, NO role, and NO ACL lookup. Enforcement:

1. **Layer 1 — master switch**: if `tag.Writable == false`, return `Decision{Allowed: false, Reason: "tag not writable"}`.
2. **Layer 2 — DCMD flag**: if `tag.DCMDEnabled == false`, return `Decision{Allowed: false, Reason: "dcmd not enabled"}`.
3. If both layers pass, return `Decision{Allowed: true}`.

**OPC UA path, anonymous session**: `AuthorizeOPCUA(ctx, plcName, tagName string) Decision`. There is NO actor, NO role, and NO ACL lookup. Enforcement:

1. **Layer 1 — master switch**: if `tag.Writable == false`, return `Decision{Allowed: false, Reason: "tag not writable"}`.
2. **Layer 2 — OPC UA flag**: if `tag.OPCUAEnabled == false`, return `Decision{Allowed: false, Reason: "opcua not enabled"}`.
3. If both layers pass, return `Decision{Allowed: true}`.

**OPC UA path, signed-in session**: `AuthorizeOPCUAUser(ctx, actor, plcName, tagName) Decision`. The two layers of
`AuthorizeOPCUA` and then **Layer 3 — ACL**: if `aclStore.CanWrite(ctx, actor.Role, plcName, tagName)` is false or
fails, return `Decision{Allowed: false, Reason: "acl deny"}`.

No function performs the actual write or audit — callers do that after receiving the decision. An ACL rule allowing
an operator to write a tag does NOT affect `AuthorizeDCMD` or `AuthorizeOPCUA` in any way.

#### Scenario: A signed-in OPC UA session needs the ACL rule of its role

- GIVEN tag `Feed.Rate` has `Writable=true` and `OPCUAEnabled=true`
- AND an ACL rule grants `operator`, and no other role, write on `Feed.Rate`
- WHEN `AuthorizeOPCUAUser` is called
- THEN it allows the `operator` role and denies `viewer` and `admin` with reason `"acl deny"`

#### Scenario: Writable=false denies every role including admin (HTTP)

- GIVEN tag `Feed.Rate` has `Writable=false`
- AND an ACL rule granting `admin` write on `Feed.Rate` exists
- WHEN `AuthorizeHTTP` is called with `actor.Role="admin"`
- THEN `Decision.Allowed` is `false`
- AND `Decision.Reason` is `"tag not writable"`

#### Scenario: Writable=true + ACL deny returns deny (HTTP)

- GIVEN tag `Feed.Rate` has `Writable=true`
- AND no ACL rule exists for `(operator, Silo-1, Feed.Rate)`
- WHEN `AuthorizeHTTP` is called with `actor.Role="operator"`
- THEN `Decision.Allowed` is `false`
- AND `Decision.Reason` is `"acl deny"`

#### Scenario: Both layers pass returns allow (HTTP)

- GIVEN tag `Feed.Rate` has `Writable=true`
- AND an ACL rule `(operator, Silo-1, Feed.Rate, allow_write=1)` exists
- WHEN `AuthorizeHTTP` is called with `actor.Role="operator"`
- THEN `Decision.Allowed` is `true`

#### Scenario: Writable=false denies DCMD regardless of DCMDEnabled

- GIVEN tag `Emergency.Stop` has `Writable=false` and `DCMDEnabled=true`
- WHEN `AuthorizeDCMD` is called
- THEN `Decision.Allowed` is `false`
- AND `Decision.Reason` is `"tag not writable"`

#### Scenario: DCMDEnabled=false denies DCMD regardless of ACL

- GIVEN tag `Feed.Rate` has `Writable=true` and `DCMDEnabled=false`
- AND an ACL rule grants `operator` write on `Feed.Rate` (HTTP would be allowed)
- WHEN `AuthorizeDCMD` is called
- THEN `Decision.Allowed` is `false`
- AND `Decision.Reason` is `"dcmd not enabled"`
- AND `aclStore.CanWrite` is NOT called

#### Scenario: Writable=true + DCMDEnabled=true allows DCMD

- GIVEN tag `Feed.Rate` has `Writable=true` and `DCMDEnabled=true`
- WHEN `AuthorizeDCMD` is called
- THEN `Decision.Allowed` is `true`

#### Scenario: Writable=false denies OPC UA regardless of OPCUAEnabled

- GIVEN tag `Emergency.Stop` has `Writable=false` and `OPCUAEnabled=true`
- WHEN `AuthorizeOPCUA` is called
- THEN `Decision.Allowed` is `false`
- AND `Decision.Reason` is `"tag not writable"`

#### Scenario: OPCUAEnabled=false denies OPC UA regardless of ACL

- GIVEN tag `Feed.Rate` has `Writable=true` and `OPCUAEnabled=false`
- AND an ACL rule grants `operator` write on `Feed.Rate` (HTTP would be allowed)
- WHEN `AuthorizeOPCUA` is called
- THEN `Decision.Allowed` is `false`
- AND `Decision.Reason` is `"opcua not enabled"`
- AND `aclStore.CanWrite` is NOT called

#### Scenario: Writable=true + OPCUAEnabled=true allows OPC UA

- GIVEN tag `Feed.Rate` has `Writable=true` and `OPCUAEnabled=true`
- WHEN `AuthorizeOPCUA` is called
- THEN `Decision.Allowed` is `true`

---

### [TWA-ENFORCE-2.2] Deny-by-default (empty ACL — HTTP path)

With no ACL rules configured, every HTTP write MUST be denied. `AuthorizeHTTP` MUST NOT allow writes when `aclStore` is empty, regardless of `tag.Writable` status. (DCMD deny-by-default is enforced by `DCMDEnabled` defaulting to `false` — see PCS-CFG-5.2.)

#### Scenario: Empty ACL denies all HTTP writes

- GIVEN the ACL store has zero rows
- AND tag `Feed.Rate` has `Writable=true`
- WHEN `AuthorizeHTTP` is called with any actor and any tag
- THEN `Decision.Allowed` is `false`
- AND `Decision.Reason` is `"acl deny"`

---

### [TWA-ENFORCE-2.3] Tag existence validation

Before calling `Authorize`, the write handler MUST verify that the requested tag exists in the PLC configuration. An unknown tag MUST be rejected with an error distinct from an ACL denial.

#### Scenario: Write to unknown tag returns 404

- GIVEN no tag named `"Ghost.Tag"` exists on PLC `"Silo-1"`
- WHEN `POST /api/plcs/Silo-1/tags/Ghost.Tag/write` is called with a valid token
- THEN the response is `404 Not Found` with code `tag_not_found`
- AND no ACL lookup is performed
- AND no audit event is emitted

---

### [TWA-HTTP-3.1] HTTP write endpoint

The system MUST expose `POST /api/plcs/{plc}/tags/{tag}/write`, gated by `auth.RequireRole(RoleAdmin, RoleOperator, RoleViewer)` (any authenticated role may attempt; ACL decides the outcome).

Request body: `{"value": <JSON scalar>}`. Response codes:

| Condition | Status | Code |
|-----------|--------|------|
| Write succeeded | `200 OK` | — |
| Tag not found | `404 Not Found` | `tag_not_found` |
| ACL deny (either layer) | `403 Forbidden` | `write_denied` |
| Malformed body | `400 Bad Request` | `bad_request` |
| Value cannot represent the tag's declared type | `400 Bad Request` | `invalid_value` |
| Unauthenticated | `401 Unauthorized` | — |

The handler MUST: (1) validate the tag exists, (1b) coerce `value` to the tag's declared type, (2) call `AuthorizeHTTP`, (3) on allow: call `Driver.WriteTag`, (4) emit audit event with `source="http"`, (5) return response. On deny: emit audit event with `source="http"`, return `403`. The audit event MUST be written before the handler returns in both allow and deny paths.

Write-value typing (issue #61): the driver derives the on-wire CIP type from the Go type of the value, so the handler MUST coerce `value` to the tag's declared Sparkplug type before the guard and the driver (shared `internal/tagvalue.Coerce`, also used by OPC UA). The body is decoded with `UseNumber` so Int64/UInt64 keep full precision. Coercion is strict JSON:

| Declared type | Accepted JSON | Driver receives |
|---------------|---------------|-----------------|
| `Boolean` | `true` / `false` | `bool` |
| `Int8`..`Int64`, `UInt8`..`UInt64` | integral number within the type range | `int8`..`int64`, `uint8`..`uint64` |
| `Float` | number within ±MaxFloat32 | `float32` |
| `Double` | number | `float64` |
| `String` | string | `string` |

Strings are never parsed as numbers or booleans; `null` or a missing `value` is rejected. A rejected value MUST NOT reach the driver: the handler emits an audit deny event with reason `"invalid value"` and returns `400` with code `invalid_value` and a message naming the expected type (e.g. `value is not a valid Int16: expected an integer between -32768 and 32767`).

#### Scenario: Authorized write succeeds — HTTP

- GIVEN tag `Feed.Rate` has `Writable=true`
- AND an ACL rule allows `operator` to write `Feed.Rate` on `Silo-1`
- AND a valid operator JWT is provided
- WHEN `POST /api/plcs/Silo-1/tags/Feed.Rate/write` with body `{"value": 2.5}`
- THEN response is `200 OK`
- AND an audit event with `action="tag.write"`, `outcome="allow"`, actor, plc, tag, value is recorded

#### Scenario: Value is coerced to the declared type — HTTP

- GIVEN tag `Feed.Rate` is declared `Float`, writable, and allowed for `operator`
- WHEN `POST /api/plcs/Silo-1/tags/Feed.Rate/write` with body `{"value": 2.5}`
- THEN response is `200 OK`
- AND `Driver.WriteTag` receives `float32(2.5)`

#### Scenario: Value that cannot represent the type returns 400 — HTTP

- GIVEN tag `Feed.Rate` is declared `Float`, writable, and allowed for `operator`
- WHEN `POST /api/plcs/Silo-1/tags/Feed.Rate/write` with body `{"value": "2.5"}`
- THEN response is `400 Bad Request` with code `invalid_value` and message `value is not a valid Float: expected a number`
- AND `Driver.WriteTag` is not called
- AND an audit event with `action="tag.write"`, `outcome="deny"`, reason `"invalid value"` is recorded

#### Scenario: ACL denied write returns 403 — HTTP

- GIVEN tag `Feed.Rate` has `Writable=true`
- AND no ACL rule grants `viewer` write on `Feed.Rate`
- AND a valid viewer JWT is provided
- WHEN `POST /api/plcs/Silo-1/tags/Feed.Rate/write` with body `{"value": 1.0}`
- THEN response is `403 Forbidden` with code `write_denied`
- AND an audit event with `action="tag.write"`, `outcome="deny"`, reason `"acl deny"` is recorded

#### Scenario: Master-switch denied write returns 403 — HTTP

- GIVEN tag `Emergency.Stop` has `Writable=false`
- AND a valid admin JWT is provided
- WHEN `POST /api/plcs/Silo-1/tags/Emergency.Stop/write` with body `{"value": true}`
- THEN response is `403 Forbidden` with code `write_denied`
- AND an audit event with `outcome="deny"`, reason `"tag not writable"` is recorded

#### Scenario: Unauthenticated write returns 401

- GIVEN no Authorization header
- WHEN `POST /api/plcs/Silo-1/tags/Feed.Rate/write`
- THEN response is `401 Unauthorized`
- AND no audit event is emitted

---

### [TWA-DCMD-3.2] Sparkplug DCMD write surface

The gateway MUST set `OnCommand` in the Sparkplug Node config to a handler that processes inbound DCMD metric writes. DCMD input is UNTRUSTED (arrives over MQTT). **DCMD is OFF by default.** A tag is DCMD-writable only when BOTH `tag.Writable == true` AND `tag.DCMDEnabled == true`. There is NO role lookup, NO actor resolution, and NO ACL consultation for DCMD writes. The per-tag `dcmd_enabled` flag IS the entire DCMD authorization decision.

Implementation note: the handler is wired via `SetCommandHandler` on the `EdgeNode` AFTER `server.New` returns but BEFORE `srv.Run` (which calls `spNode.Start` and subscribes to DCMD topics). This ordering is load-bearing — `SetCommandHandler` docstring states "MUST be called before Start". The ordering has no compile-time guard; `TestDCMDHandler_AllowWhenBothFlagsTrue` serves as the regression safety net.

`deviceID` in the DCMD callback IS the PLC name (set in `defaultSparkplugNodeFactory` as `DeviceID: p.Name`).

The DCMD handler MUST:

1. Parse the DCMD payload to extract `(plc, tag, value)`.
2. Call `AuthorizeDCMD(ctx, plcName, tagName)` — no actor, no role, no credential lookup.
3. On allow: coerce the decoded value to the tag's declared Sparkplug type with `tagvalue.Coerce` (the same rules as the HTTP and OPC UA surfaces). The decoded value carries the **sender's** metric datatype, while the driver picks the on-wire CIP type from the Go type, so the value MUST NOT reach the driver uncoerced. A value that cannot represent the declared type (out of range, non-integral for an integer type, bool for a numeric type, string for a non-String type, unsupported declared type) is NOT written: drop it and emit an audit event with `outcome="deny"`, `source="dcmd"`, `reason="invalid value"`. If the declared type cannot be looked up (no PLC store, store error, tag not declared), the command is NOT written and is audited with `reason="tag lookup failed"`, so a store failure is never reported as a bad sender value.
4. On a coerced value: call `Driver.WriteTag` with the coerced value, emit audit event with `source="dcmd"`.
5. On deny: drop the command silently (no MQTT error response), emit audit event with `outcome="deny"`, `source="dcmd"`.

The DCMD handler MUST NOT call `aclStore.CanWrite` or `AuthorizeHTTP`. No MQTT credential is resolved. An operator-level HTTP ACL rule granting write on a tag does NOT enable DCMD writes to that tag.

#### Scenario: (a) DCMD write proceeds when both flags are true

- GIVEN tag `Feed.Rate` has `Writable=true` AND `DCMDEnabled=true`
- WHEN a DCMD metric for `Feed.Rate` with value `3.0` is received
- THEN `Driver.WriteTag("Feed.Rate", 3.0)` is called
- AND an audit event with `action="tag.write"`, `outcome="allow"`, `source="dcmd"` is recorded
- AND no ACL lookup is performed

#### Scenario: (b) DCMD dropped when DCMDEnabled=false — ACL rule does NOT help

- GIVEN tag `Feed.Rate` has `Writable=true` AND `DCMDEnabled=false`
- AND an ACL rule `(operator, Silo-1, Feed.Rate, allow_write=1)` exists (HTTP operators can write)
- WHEN a DCMD metric for `Feed.Rate` is received
- THEN `Driver.WriteTag` is NOT called
- AND the command is dropped (no MQTT response published)
- AND an audit event with `action="tag.write"`, `outcome="deny"`, `source="dcmd"`, `reason="dcmd not enabled"` is recorded
- AND `aclStore.CanWrite` is NOT called

#### Scenario: (c) DCMD dropped when Writable=false — regardless of DCMDEnabled

- GIVEN tag `Emergency.Stop` has `Writable=false` AND `DCMDEnabled=true`
- WHEN a DCMD metric for `Emergency.Stop` is received
- THEN `Driver.WriteTag` is NOT called
- AND an audit event with `action="tag.write"`, `outcome="deny"`, `source="dcmd"`, `reason="tag not writable"` is recorded

#### Scenario: (d) DCMD deny audit records source=dcmd with no role

- GIVEN any tag with `DCMDEnabled=false`
- WHEN a DCMD metric is received and denied
- THEN the audit event contains `source="dcmd"`
- AND the audit event does NOT contain an actor username or role field (or records them as empty/absent)

#### Scenario: (e) DCMD value coerced to the declared type

- GIVEN tag `Feed.Rate` is declared `Float` with `Writable=true` AND `DCMDEnabled=true`
- WHEN a DCMD `Double` metric for `Feed.Rate` with value `2.5` is received
- THEN `Driver.WriteTag("Feed.Rate", float32(2.5))` is called
- AND an audit event with `outcome="allow"`, `source="dcmd"` is recorded

#### Scenario: (f) DCMD value that cannot represent the type is denied

- GIVEN tag `Feed.Rate` is declared `Float` with `Writable=true` AND `DCMDEnabled=true`
- WHEN a DCMD metric for `Feed.Rate` carries a value outside the float32 range, a `Boolean`, or a `String`
- THEN `Driver.WriteTag` is NOT called
- AND an audit event with `action="tag.write"`, `outcome="deny"`, `source="dcmd"`, `reason="invalid value"` is recorded
- AND likewise a non-integral or out-of-range value for an `Int16` tag, and a number for a `String` tag, are denied with `reason="invalid value"`

#### Scenario: (g) DCMD denied when the declared type cannot be looked up

- GIVEN the DCMD gate allows tag `Feed.Rate`
- AND the declared type of `Feed.Rate` cannot be read (no PLC store, store error, or tag not declared)
- WHEN a DCMD metric for `Feed.Rate` is received
- THEN `Driver.WriteTag` is NOT called
- AND an audit event with `outcome="deny"`, `source="dcmd"`, `reason="tag lookup failed"` is recorded

---

### [TWA-OPCUA-3.3] OPC UA write surface

The gateway's OPC UA server MUST accept inbound OPC UA `Write` requests on tag nodes and route them through the
shared write guard. **OPC UA writes are OFF by default.** A tag is OPC UA-writable only when BOTH
`tag.Writable == true` AND `tag.OPCUAEnabled == true`. For an anonymous session there is NO role lookup and NO ACL
consultation: the per-tag `opcua_write_enabled` flag, with `Writable`, IS the authorization decision. A session
signed in as a user ALSO needs the ACL rule of the user's role, read from the user database at every write
(TWA-OPCUA-3.4). A write whose user cannot be verified MUST be denied.

The gateway MUST install its own OPC UA `Write` handler on the gopcua server **before** the server starts serving.
The handler MUST NOT mutate the address space: a write either reaches the PLC through the guard or is rejected with
a UA status code. (gopcua's default Write service replaces the node's value callback, which silently breaks the read
path of that tag without ever writing the PLC.)

The handler MUST:

1. Resolve the written node to its `(plc, tag)` pair. An unknown node id MUST be rejected with
   `ua.StatusBadNodeIDUnknown`; a write to an attribute other than `Value` MUST be rejected with
   `ua.StatusBadAttributeIDInvalid`.
2. Convert the written value to the tag's declared type. A value that cannot be converted MUST be rejected with
   `ua.StatusBadTypeMismatch`, audited as a deny, and MUST NOT reach the PLC.
3. Call `AuthorizeOPCUA(ctx, plcName, tagName)` for an anonymous session, or `AuthorizeOPCUAUser` with the user's
   current role for a signed-in one.
4. On allow: emit the audit event with `source="opcua"` **before** the write, then call `Driver.WriteTag` and answer `ua.StatusOK`. An audit event that cannot be persisted MUST stop the write: the setpoint MUST NOT change and the answer MUST be `ua.StatusBadInternalError`. A physical write therefore always carries its audit trail.
5. On deny: emit an audit event with `outcome="deny"`, `source="opcua"`, and answer `ua.StatusBadUserAccessDenied`.
6. On PLC write error: answer `ua.StatusBadInternalError` and emit a second audit event with `outcome="failed"` and
   the reason.

The handler MUST NOT call `AuthorizeHTTP`, and MUST NOT consult the ACL for an anonymous session. An ACL rule does
NOT enable OPC UA writes to a tag that is not opted in, and `dcmd_enabled` does NOT enable OPC UA writes.

When the OPC UA server is constructed without a write guard, without a PLC writer or without an audit sink, every
write attempt MUST be denied with `ua.StatusBadUserAccessDenied` (and audited as a deny whenever a sink is
configured). A write that cannot be audited MUST NOT reach the PLC. The read-only server MUST keep working.

Each tag node MUST expose an `AccessLevel` attribute: `CurrentRead` when the tag is not OPC UA-writable,
`CurrentRead | CurrentWrite` when it is. The level is derived from the same metadata the guard reads.

#### Scenario: (a) OPC UA write proceeds when both flags are true

- GIVEN tag `Feed.Rate` has `Writable=true` AND `OPCUAEnabled=true`
- WHEN an anonymous OPC UA client writes `3.0` to the `Feed.Rate` node
- THEN `Driver.WriteTag("Feed.Rate", 3.0)` is called
- AND the write is answered with `ua.StatusOK`
- AND an audit event with `action="tag.write"`, `outcome="allow"`, `source="opcua"` is recorded
- AND no ACL lookup is performed

#### Scenario: (b) OPC UA write dropped when the opt-in is false — ACL rule does NOT help

- GIVEN tag `Feed.Rate` has `Writable=true` AND `OPCUAEnabled=false`
- AND an ACL rule `(operator, Silo-1, Feed.Rate, allow_write=1)` exists (HTTP operators can write)
- WHEN an OPC UA client writes to the `Feed.Rate` node
- THEN `Driver.WriteTag` is NOT called
- AND the write is answered with `ua.StatusBadUserAccessDenied`
- AND an audit event with `action="tag.write"`, `outcome="deny"`, `source="opcua"`, `reason="opcua not enabled"` is recorded
- AND `aclStore.CanWrite` is NOT called

#### Scenario: (c) OPC UA write dropped when Writable=false — regardless of the opt-in

- GIVEN tag `Emergency.Stop` has `Writable=false` AND `OPCUAEnabled=true`
- WHEN an OPC UA client writes to the `Emergency.Stop` node
- THEN `Driver.WriteTag` is NOT called
- AND the write is answered with `ua.StatusBadUserAccessDenied`
- AND an audit event with `action="tag.write"`, `outcome="deny"`, `source="opcua"`, `reason="tag not writable"` is recorded

#### Scenario: (d) OPC UA deny audit records source=opcua with no actor

- GIVEN any tag with `OPCUAEnabled=false`
- WHEN a write of an anonymous session is denied
- THEN the audit event contains `source="opcua"`
- AND the audit event does NOT contain an actor username or role field (or records them as empty/absent)

#### Scenario: (e) Unknown node id is rejected

- GIVEN an OPC UA client writes to a node id that is not a tag node
- WHEN the write is processed
- THEN the write is answered with `ua.StatusBadNodeIDUnknown`
- AND `Driver.WriteTag` is NOT called

#### Scenario: (f) A value that does not match the tag type is denied

- GIVEN tag `Feed.Rate` has `Writable=true`, `OPCUAEnabled=true` and type `Float`
- WHEN an OPC UA client writes a non-numeric value to the `Feed.Rate` node
- THEN the write is answered with `ua.StatusBadTypeMismatch`
- AND `Driver.WriteTag` is NOT called
- AND an audit event with `outcome="deny"`, `source="opcua"` is recorded

#### Scenario: (h) A write whose audit event cannot be persisted never reaches the PLC

- GIVEN tag `Feed.Rate` has `Writable=true` and `OPCUAEnabled=true`
- AND the audit sink cannot persist its event
- WHEN an OPC UA client writes to the `Feed.Rate` node
- THEN `Driver.WriteTag` is NOT called
- AND the write is answered with `ua.StatusBadInternalError`

#### Scenario: (i) A write without an audit sink is denied

- GIVEN the OPC UA server is built without an audit sink
- WHEN an OPC UA client writes to an OPC UA-writable tag
- THEN `Driver.WriteTag` is NOT called
- AND the write is answered with `ua.StatusBadUserAccessDenied`

#### Scenario: (g) A denied write never mutates the read path

- GIVEN tag `Feed.Rate` is OPC UA-writable
- WHEN an OPC UA client writes to the `Feed.Rate` node
- THEN the node keeps serving the live tag value to subsequent reads
- AND the write is applied through the PLC driver, not by replacing the node's value

---

### [TWA-OPCUA-3.4] OPC UA sessions and authentication

- Every request except discovery (FindServers, FindServersOnNetwork, GetEndpoints, RegisterServer) MUST have an
  activated session on the secure channel it belongs to. Moving a session to another channel needs its token and, on
  a secured server, the signature of the client that created it.
- A secured server MUST accept sessions only on a channel with the configured mode and the Basic256Sha256 policy.
- Anonymous sessions MUST be refused when `opcua.allowAnonymous` is false.
- A username MUST be accepted only on `SignAndEncrypt`, with an RSA-OAEP encrypted password bound to the server
  nonce; elsewhere it is refused without looking at the password. The credential check, its limiter and its
  `login` / `login_failed` events (`source=opcua`) are those of the HTTP login.
- A refused re-login MUST leave the session as it was.
- A session MUST end, with its subscriptions, within the sweep period (2 s) when its user is deleted, changes
  password or has their sessions ended, when it is idle beyond its timeout, or when its channel is gone.
- At most 500 sessions are active (`BadTooManySessions`) and 100 await activation.

#### Scenario: A request without a session is refused

- GIVEN a client that has opened a secure channel and no session
- WHEN it sends a Read, Browse, Write or CreateSubscription
- THEN it is answered `Bad_SessionIdInvalid` and nothing is read or written

#### Scenario: A deleted user loses the open session

- GIVEN a signed-in session with a running subscription
- WHEN the user is deleted
- THEN within the sweep period the session and the subscription end and the connection is closed

---

### [TWA-AUDIT-4.1] Audit every write attempt

Every write attempt — whether allowed or denied, whether via HTTP, DCMD or OPC UA — MUST emit one
`AuditEvent`. An OPC UA write is audited before it reaches the PLC (and refused if that event cannot be stored);
when the PLC write then fails it MUST emit a second event with `outcome=failed` and the reason. Each event has:

| Field | Value |
|-------|-------|
| `Action` | `"tag.write"` |
| `ActorUsername` | username from JWT claims (HTTP path) or of the OPC UA session; empty string `""` for DCMD and anonymous OPC UA writes |
| `IP` | the client's address (HTTP and OPC UA paths) |
| `TargetID` | unused; zero value (`int64(0)`). With `omitempty`, the field is absent from the JSON output. PLC identity is carried by name in `Detail`, not as an id. |
| `Detail` | flat `key=value` string: `"plc=<plc> tag=<tag> value=<value> outcome=<allow\|deny\|failed> source=<http\|dcmd\|opcua>"`, with ` reason=<reason>` appended when a reason is present. NOT JSON — the whole `AuditEvent` is already JSON-encoded to `events.jsonl`, so JSON inside `Detail` would be double-encoded. |

The `plc` and `source` fields MUST always be present in `Detail`; `source` MUST be one of `"http"`, `"dcmd"` or
`"opcua"`. DCMD and anonymous OPC UA audit events include no role or actor username — they have no actor. A denied write MUST still produce an audit event. Audit MUST fire before the handler returns.
`auditLog` calls MUST be nil-safe.

#### Scenario: Denied HTTP write still produces an audit event with source=http

- GIVEN tag `Feed.Rate` has `Writable=true`
- AND no ACL rule grants the actor write access
- WHEN `AuthorizeHTTP` returns `Allowed=false`
- THEN an audit event with `action="tag.write"`, `outcome="deny"`, `source="http"` is recorded
- AND the audit event is recorded before the HTTP handler returns

#### Scenario: Allowed HTTP write produces an audit event with source=http

- GIVEN `AuthorizeHTTP` returns `Allowed=true`
- WHEN `Driver.WriteTag` succeeds
- THEN an audit event with `action="tag.write"`, `outcome="allow"`, `source="http"` is recorded

#### Scenario: Denied DCMD write produces an audit event with source=dcmd and no role

- GIVEN tag `Feed.Rate` has `DCMDEnabled=false`
- WHEN a DCMD metric is received and `AuthorizeDCMD` returns `Allowed=false`
- THEN an audit event with `action="tag.write"`, `outcome="deny"`, `source="dcmd"` is recorded
- AND `ActorUsername` is `""` (empty — DCMD has no actor)
- AND the audit event is recorded before the DCMD callback returns

#### Scenario: Failed OPC UA write records the failure

- GIVEN an OPC UA write that the guard allows
- WHEN the PLC driver returns an error
- THEN the client receives `Bad_InternalError`
- AND the event with `outcome="allow"` stored before the write is followed by one with `outcome="failed"` and the reason

#### Scenario: Denied OPC UA write produces an audit event with source=opcua and no role

- GIVEN tag `Feed.Rate` has `OPCUAEnabled=false`
- WHEN an OPC UA write is denied
- THEN an audit event with `action="tag.write"`, `outcome="deny"`, `source="opcua"` is recorded
- AND `ActorUsername` is the session's username, empty for an anonymous session
- AND the audit event is recorded before the write response is returned

---

### [TWA-API-5.1] Admin ACL CRUD API

The system MUST expose ACL management endpoints under `/api/acl/rules`. All endpoints MUST be gated by `auth.RequireRole(RoleAdmin)`.

| Method | Path | Success | Error cases |
|--------|------|---------|-------------|
| `GET` | `/api/acl/rules` | `200 {"data":[...]}` | `401`, `403` |
| `GET` | `/api/acl/rules/{id}` | `200 {"data":<rule>}` | `404 rule_not_found` |
| `POST` | `/api/acl/rules` | `201 {"data":<rule>}` | `400 invalid_rule`, `409 duplicate_rule` |
| `PUT` | `/api/acl/rules/{id}` | `200 {"data":<rule>}` | `400`, `404`, `409` |
| `DELETE` | `/api/acl/rules/{id}` | `204 No Content` | `404 rule_not_found` |
| `DELETE` | `/api/acl/rules/stale` | `200 {"data":{"deleted":N}}` | `500`, `503` (no PLC store) |

Rules returned by the API carry `stale` (bool): the rule's PLC, or its tag in that PLC, is not in the PLC store. `GET` answers `500` when the PLCs cannot be listed.

Each mutation MUST emit an audit event (action: `acl.create` | `acl.update` | `acl.delete`). Audit fires only after a successful store write.

Note on plc/tag existence validation: the ACL store accepts free-form `plc`/`tag` values. No existence check against the plcstore is performed at the API layer (no FK between the two SQLite files). This is intentional — operators may pre-create ACL rules before provisioning the PLC.

#### Scenario: Admin lists ACL rules

- GIVEN two ACL rules in the store and a valid admin token
- WHEN `GET /api/acl/rules`
- THEN response is `200 OK` and `data` has length 2

#### Scenario: Non-admin is rejected with 403

- GIVEN a valid operator token
- WHEN `GET /api/acl/rules`
- THEN response is `403 Forbidden`

#### Scenario: Admin creates a rule

- GIVEN admin token and body `{"role":"operator","plc":"Silo-1","tag":"Feed.Rate","allow_write":true}`
- WHEN `POST /api/acl/rules`
- THEN response is `201 Created`
- AND an audit event with `action="acl.create"` is recorded

#### Scenario: Duplicate rule returns 409

- GIVEN a rule for `(operator, Silo-1, Feed.Rate)` already exists
- WHEN `POST /api/acl/rules` with the same triple
- THEN response is `409 Conflict` with code `duplicate_rule`

#### Scenario: Invalid role returns 400

- GIVEN admin token and body `{"role":"superuser","plc":"Silo-1","tag":"Feed.Rate"}`
- WHEN `POST /api/acl/rules`
- THEN response is `400 Bad Request` with code `invalid_rule`

#### Scenario: Admin deletes a rule

- GIVEN rule id 1 exists and admin token
- WHEN `DELETE /api/acl/rules/1`
- THEN response is `204 No Content`
- AND `GET /api/acl/rules/1` subsequently returns `404`
- AND an audit event with `action="acl.delete"` is recorded

#### Scenario: Admin deletes the stale rules

- GIVEN rules for an existing tag, for a removed tag and for a PLC that does not exist
- WHEN `DELETE /api/acl/rules/stale`
- THEN the server recomputes the stale rules and deletes the last two in one transaction
- AND answers `{"data":{"deleted":2}}`
- AND records one `acl.delete` audit event per deleted rule, marked `stale=true`

#### Scenario: PLCs cannot be listed

- GIVEN the PLC store fails to list
- WHEN `DELETE /api/acl/rules/stale`
- THEN response is `500` and no rule is deleted

---

## Acceptance Test Matrix

| Req ID | Scenario | Test Type |
|--------|----------|-----------|
| TWA-STORE-1.1 | Table created on first open | Unit (tmp file) |
| TWA-STORE-1.1 | Open is idempotent | Unit (tmp file) |
| TWA-STORE-1.1 | In-memory seam works | Unit |
| TWA-STORE-1.2 | IsEmpty on empty store | Unit |
| TWA-STORE-1.2 | Seed populates empty store | Unit |
| TWA-STORE-1.2 | Seed no-op on non-empty store | Unit |
| TWA-STORE-1.3 | Create valid rule | Unit |
| TWA-STORE-1.3 | Duplicate rule returns ErrRuleAlreadyExists | Unit |
| TWA-STORE-1.3 | Invalid role returns ErrInvalidRole | Unit |
| TWA-STORE-1.4 | ListRules returns all rows | Unit |
| TWA-STORE-1.4 | GetRule unknown id returns ErrRuleNotFound | Unit |
| TWA-STORE-1.5 | Delete removes the rule | Unit |
| TWA-STORE-1.5 | Update unknown id returns ErrRuleNotFound | Unit |
| TWA-STORE-1.6 | CanWrite — exact match allow | Unit |
| TWA-STORE-1.6 | CanWrite — no row returns false | Unit |
| TWA-STORE-1.6 | CanWrite — allow_write=0 returns false | Unit |
| TWA-ENFORCE-2.1 | Writable=false denies admin (HTTP) | Unit |
| TWA-ENFORCE-2.1 | Writable=true + ACL deny (HTTP) | Unit |
| TWA-ENFORCE-2.1 | Both layers pass (HTTP) | Unit |
| TWA-ENFORCE-2.1 | Writable=false denies DCMD regardless of DCMDEnabled | Unit |
| TWA-ENFORCE-2.1 | DCMDEnabled=false denies DCMD regardless of ACL | Unit |
| TWA-ENFORCE-2.1 | Writable=true + DCMDEnabled=true allows DCMD | Unit |
| TWA-ENFORCE-2.1 | Writable=false denies OPC UA regardless of OPCUAEnabled | Unit |
| TWA-ENFORCE-2.1 | OPCUAEnabled=false denies OPC UA regardless of ACL | Unit |
| TWA-ENFORCE-2.1 | Writable=true + OPCUAEnabled=true allows OPC UA | Unit |
| TWA-ENFORCE-2.2 | Empty ACL denies all HTTP writes | Unit |
| TWA-ENFORCE-2.3 | Unknown tag returns 404 | Unit (httptest) |
| TWA-HTTP-3.1 | Authorized write succeeds | Unit (httptest) |
| TWA-HTTP-3.1 | ACL denied write returns 403 | Unit (httptest) |
| TWA-HTTP-3.1 | Master-switch denied returns 403 | Unit (httptest) |
| TWA-HTTP-3.1 | Unauthenticated returns 401 | Unit (httptest) |
| TWA-HTTP-3.1 | Each scalar type coerced to its driver Go type | Unit (httptest) |
| TWA-HTTP-3.1 | Value that cannot represent the type returns 400 invalid_value, audited, no write | Unit (httptest) |
| TWA-DCMD-3.2 | (a) DCMD proceeds when Writable+DCMDEnabled=true | Unit |
| TWA-DCMD-3.2 | (b) DCMD dropped when DCMDEnabled=false; ACL rule irrelevant | Unit |
| TWA-DCMD-3.2 | (c) DCMD dropped when Writable=false; DCMDEnabled irrelevant | Unit |
| TWA-DCMD-3.2 | (d) DCMD deny audit has source=dcmd and no role | Unit |
| TWA-DCMD-3.2 | (e) DCMD value coerced to the declared type (Double 2.5 → float32 for Float) | Unit |
| TWA-DCMD-3.2 | (e) Int32 → int16 for an Int16 tag; string written unchanged to a String tag | Unit |
| TWA-DCMD-3.2 | (f) Out-of-range / bool / string value for a numeric tag denied with reason=invalid value, no write | Unit |
| TWA-DCMD-3.2 | (f) Non-integral / out-of-range Int16 value and number for a String tag denied, no write | Unit |
| TWA-DCMD-3.2 | (g) Declared type lookup failure denied with reason=tag lookup failed, no write | Unit |
| TWA-OPCUA-3.3 | (a) OPC UA write proceeds when both flags are true | Unit |
| TWA-OPCUA-3.3 | (b) OPC UA write dropped when the opt-in is false — ACL rule does NOT help | Unit |
| TWA-OPCUA-3.3 | (c) OPC UA write dropped when Writable=false — regardless of the opt-in | Unit |
| TWA-OPCUA-3.3 | (d) OPC UA deny audit records source=opcua with no actor | Unit |
| TWA-OPCUA-3.3 | (e) Unknown node id is rejected | Unit |
| TWA-OPCUA-3.3 | (f) A value that does not match the tag type is denied | Unit |
| TWA-OPCUA-3.3 | (h) A write whose audit event cannot be persisted never reaches the PLC | Unit |
| TWA-OPCUA-3.3 | (i) A write without an audit sink is denied | Unit |
| TWA-OPCUA-3.3 | (g) A denied write never mutates the read path | Unit |
| TWA-OPCUA-3.4 | A request without a session is refused | Integration |
| TWA-OPCUA-3.4 | A deleted user loses the open session | Integration |
| TWA-AUDIT-4.1 | Denied HTTP write produces audit event with source=http | Unit |
| TWA-AUDIT-4.1 | Allowed HTTP write produces audit event with source=http | Unit |
| TWA-AUDIT-4.1 | Denied DCMD write produces audit event with source=dcmd and no role | Unit |
| TWA-AUDIT-4.1 | Denied OPC UA write produces audit event with source=opcua and no role | Unit |
| TWA-API-5.1 | Admin lists ACL rules | Unit (httptest) |
| TWA-API-5.1 | Non-admin returns 403 | Unit (httptest) |
| TWA-API-5.1 | Admin creates rule | Unit (httptest) |
| TWA-API-5.1 | Duplicate returns 409 | Unit (httptest) |
| TWA-API-5.1 | Invalid role returns 400 | Unit (httptest) |
| TWA-API-5.1 | Admin deletes rule | Unit (httptest) |
