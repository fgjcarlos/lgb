# Generic read-only OPC UA client

`main.go` is a runnable Go client using the repository's existing `gopcua` dependency. It performs one Value read. Change the PLC name `Line1` and tag name `Temperature` in `main.go` to match your configuration: it discovers the namespace index from the live NamespaceArray and uses LGB's URI `urn:lgb:plc:<PLC name>`, so namespace indexes are never hard-coded.

## Configuration

Environment variables, in the order they are validated:

| Variable | Default | Meaning |
| --- | --- | --- |
| `OPCUA_ENDPOINT` | `opc.tcp://127.0.0.1:4840` | Server endpoint; must use the `opc.tcp` scheme, include a host, and carry no `user:password@` credentials. The default is a local target on the port the LGB server uses; the server itself binds `0.0.0.0:4840` unless `opcua.host` is set, so point this at the interface you actually mean to reach. |
| `OPCUA_SECURITY_MODE` | `None` | `None`, `Sign`, or `SignAndEncrypt`. Case-sensitive. |
| `OPCUA_SECURITY_POLICY` | `None` for mode `None`, `Basic256Sha256` for `Sign`/`SignAndEncrypt` | `None`, `Basic128Rsa15`, `Basic256`, `Basic256Sha256`, `Aes128Sha256RsaOaep`, or `Aes256Sha256RsaPss`; the canonical `http://opcfoundation.org/UA/SecurityPolicy#...` URI is accepted too. |
| `OPCUA_CERT_FILE` | none | PEM client certificate (a `CERTIFICATE` block); required for `Sign` and `SignAndEncrypt`. |
| `OPCUA_KEY_FILE` | none | PEM RSA private key matching `OPCUA_CERT_FILE` (`RSA PRIVATE KEY` PKCS#1 or `PRIVATE KEY` PKCS#8); required for `Sign` and `SignAndEncrypt`. |

Invalid mode or policy values, an unknown endpoint scheme, credentials embedded in the endpoint, `None` combined with a signing policy or with `OPCUA_CERT_FILE`/`OPCUA_KEY_FILE`, and a missing or unparsable certificate pair all exit non-zero with a message naming the variable to fix. The client never panics on configuration errors.

## Loopback development with `None`

```sh
OPCUA_ENDPOINT=opc.tcp://127.0.0.1:4840 go run ./examples/opcua-client
```

`None` provides no authentication, signing, or encryption. It is accepted **only** when the endpoint host is `localhost` or a loopback IP literal (`127.0.0.0/8`, `::1`); for any other host the client refuses to start. Host names that merely resolve to a loopback address are treated as non-loopback on purpose, so the decision does not depend on the local resolver.

## Signed and encrypted connection

```sh
export OPCUA_ENDPOINT=opc.tcp://plc-gateway.example.test:4840
export OPCUA_SECURITY_MODE=SignAndEncrypt
export OPCUA_CERT_FILE=/path/to/client.pem
export OPCUA_KEY_FILE=/path/to/client.key
go run ./examples/opcua-client
```

The LGB server exposes its certificate-backed endpoint as `Basic256Sha256` (see `internal/opcua/server.go`), which is why that policy is the default for `Sign` and `SignAndEncrypt`. For production:

- Configure the server for its certificate-backed mode (`opcua.securityMode`, `opcua.certFile`, `opcua.keyFile`). LGB keeps no trust list of client certificates.
- The client takes the server certificate from the unauthenticated endpoint discovery. **`gopcua` v0.9.5, the version pinned in `go.mod`, does not validate the server certificate chain or hostname**, so signing and encryption do not prove that the server is the intended one. Verify the server certificate, its application URI and hostname in your own tooling before relying on this sample, and treat the sample's configuration as a starting point rather than a complete production client.
- Keep the private key outside the repository, readable only by the account running the client.
- The sample connects anonymously: it cannot connect to a server with `opcua.allowAnonymous: false`. To sign in as a user (on `SignAndEncrypt` only), add `opcua.AuthUsername` and ask `SecurityFromEndpoint` for `ua.UserTokenTypeUserName`; use a `viewer` user for a read-only client.

## What this example was and was not exercised against

`live_test.go` reads a tag from an in-process LGB server in `None`, `Sign` and `SignAndEncrypt`. No third-party server or client was tried, and no certificate validation.

What the unit tests in `config_test.go` cover:

- selection of mode and policy from the environment, including the default policy per mode and the canonical policy URI form;
- acceptance of `None` for loopback endpoints (`127.0.0.1`, `127.0.0.2`, `localhost`, `::1`) and refusal for private, public, IPv6 and wildcard hosts;
- rejection with an actionable message of unknown modes, unknown policies, incompatible mode/policy pairs, `None` with leftover certificate variables, credentials embedded in the endpoint (which are never echoed back), and malformed endpoints;
- loading a generated certificate and RSA key and constructing a `Basic256Sha256` + `SignAndEncrypt` client with them, plus rejection of missing, mismatched, and unparsable material.

Run against a test gateway/simulator first. Inspect the configured OPC UA security mode and provision trust before using this sample in production.
