package main

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/config"
	gateway "github.com/fgjcarlos/lgb/internal/opcua"
	"github.com/fgjcarlos/lgb/internal/plc"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

type oneTag struct{}

func (oneTag) CurrentTag(string, string) (plc.TagValue, bool) {
	return plc.TagValue{Value: float32(21.5), Quality: "good", Timestamp: time.Now()}, true
}

func (oneTag) CurrentSnapshot() map[string]map[string]plc.TagValue { return nil }

// The example reads from a real gateway in every security mode.
func TestRun_ReadsFromAGateway(t *testing.T) {
	for _, mode := range []string{"None", "Sign", "SignAndEncrypt"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := ln.Addr().(*net.TCPAddr).Port
			_ = ln.Close()

			cfg := &config.Config{
				OPCUA: config.OPCUASection{Enabled: true, Host: "127.0.0.1", Port: port, SecurityMode: mode, AllowAnonymous: true},
				PLCs:  []config.PLC{{Name: "Line1", Tags: []config.TagDef{{Name: "Temperature", Type: "Float"}}}},
			}
			t.Setenv(envEndpoint, fmt.Sprintf("opc.tcp://127.0.0.1:%d", port))
			t.Setenv(envSecurityMode, mode)
			certFile, keyFile := "", ""
			if mode != "None" {
				cfg.OPCUA.CertFile, cfg.OPCUA.KeyFile = testutil.RSAIdentityFiles(t)
				certFile, keyFile = testutil.RSAIdentityFiles(t)
			}
			t.Setenv(envCertFile, certFile)
			t.Setenv(envKeyFile, keyFile)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv := gateway.New(cfg, oneTag{}, nil)
			if err := srv.Start(ctx); err != nil {
				t.Fatalf("start: %v", err)
			}
			defer func() { _ = srv.Stop() }()

			if err := run(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
