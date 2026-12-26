// Command opcua-read performs one read from an LGB OPC UA server.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "opcua-client:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	opts, err := cfg.options()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if cfg.SecurityMode != ua.MessageSecurityModeNone {
		server, err := serverSecurity(ctx, cfg)
		if err != nil {
			return err
		}
		opts = append(opts, server)
	}

	client, err := opcua.NewClient(cfg.Endpoint, opts...)
	if err != nil {
		return fmt.Errorf("create client for %q: %w", cfg.Endpoint, err)
	}
	if err := client.Connect(ctx); err != nil {
		return fmt.Errorf("connect to %s with security mode %s and policy %s: %w", cfg.Endpoint, cfg.SecurityMode, cfg.SecurityPolicy, err)
	}
	defer func() {
		_ = client.Close(ctx)
	}()

	ns, err := client.NamespaceArray(ctx)
	if err != nil {
		return fmt.Errorf("read namespace array: %w", err)
	}
	index := -1
	for i, uri := range ns {
		if uri == "urn:lgb:plc:Line1" {
			index = i
			break
		}
	}
	if index < 0 {
		return errors.New("PLC namespace urn:lgb:plc:Line1 not found; set this URI to the configured PLC name")
	}

	request := &ua.ReadRequest{MaxAge: 0, TimestampsToReturn: ua.TimestampsToReturnBoth, NodesToRead: []*ua.ReadValueID{{NodeID: ua.NewStringNodeID(uint16(index), "Temperature"), AttributeID: ua.AttributeIDValue}}}
	response, err := client.Read(ctx, request)
	if err != nil {
		return fmt.Errorf("read tag: %w", err)
	}
	if len(response.Results) == 0 || response.Results[0].Status != ua.StatusOK {
		return errors.New("tag read failed; check the configured tag name")
	}
	fmt.Println(response.Results[0].Value.Value())
	return nil
}

// serverSecurity takes the server certificate, which a secured channel is
// encrypted to, from the endpoint offering the configured mode and policy.
// Discovery is not authenticated: see the README.
func serverSecurity(ctx context.Context, cfg clientConfig) (opcua.Option, error) {
	endpoints, err := opcua.GetEndpoints(ctx, cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("get endpoints of %s: %w", cfg.Endpoint, err)
	}
	for _, ep := range endpoints {
		if ep.SecurityMode == cfg.SecurityMode && ep.SecurityPolicyURI == cfg.SecurityPolicy {
			return opcua.SecurityFromEndpoint(ep, ua.UserTokenTypeAnonymous), nil
		}
	}
	return nil, fmt.Errorf("%s offers no %s endpoint with %s",
		cfg.Endpoint, cfg.SecurityMode, cfg.SecurityPolicy)
}
