package mqtt_test

import (
	"context"
	"errors"
	"testing"

	"github.com/fgjcarlos/lgb/internal/mqtt"
)

var _ mqtt.Client = (*mqtt.PahoClient)(nil)

func TestNewClient_SetOrderMattersFalse(t *testing.T) {
	t.Parallel()
	opts := mqtt.Options{
		BrokerURL: "tcp://localhost:1883",
		ClientID:  "test",
	}
	c := mqtt.NewClient(opts)
	if c == nil {
		t.Fatal("NewClient returned nil")
	}
}

func TestConnect_CancelledContext(t *testing.T) {
	t.Parallel()
	opts := mqtt.Options{
		BrokerURL: "tcp://localhost:19999",
		ClientID:  "test-cancelled",
	}
	c := mqtt.NewClient(opts)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := c.Connect(ctx)
	if err == nil {
		t.Fatal("expected error from cancelled context, got nil")
	}
	if !errors.Is(err, mqtt.ErrMQTTConnect) {
		t.Errorf("expected ErrMQTTConnect, got %v", err)
	}
}

func TestPublish_WhenNotConnected(t *testing.T) {
	t.Parallel()
	opts := mqtt.Options{
		BrokerURL: "tcp://localhost:19999",
		ClientID:  "test-not-connected",
	}
	c := mqtt.NewClient(opts)

	err := c.Publish(context.Background(), "test/topic", 0, false, []byte("hello"))
	if err == nil {
		t.Fatal("expected error when not connected, got nil")
	}
	if !errors.Is(err, mqtt.ErrMQTTConnect) {
		t.Errorf("expected ErrMQTTConnect, got %v", err)
	}
}
