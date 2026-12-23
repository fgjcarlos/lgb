//go:build integration

package mqtt_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/mqtt"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

// connectToBroker returns a client connected to the integration test broker.
func connectToBroker(t *testing.T, ctx context.Context, opts mqtt.Options) mqtt.Client {
	t.Helper()
	opts.BrokerURL = testutil.MQTTBroker()
	opts.CleanSession = true
	c := mqtt.NewClient(opts)
	if err := c.Connect(ctx); err != nil {
		testutil.ServiceUnavailable(t, "MQTT broker %s: %v", opts.BrokerURL, err)
	}
	t.Cleanup(func() { c.Disconnect(250) })
	return c
}

func TestIntegration_ConnectPublish(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sub := connectToBroker(t, ctx, mqtt.Options{ClientID: "test-sub"})
	pub := connectToBroker(t, ctx, mqtt.Options{
		ClientID:    "test-pub",
		WillTopic:   "spBv1.0/test/NDEATH/node",
		WillPayload: []byte{0x01},
		WillQoS:     1,
	})

	const topic = "spBv1.0/test/NBIRTH/node"
	payload := []byte("test-nbirth")
	got := make(chan []byte, 1)
	if err := sub.Subscribe(ctx, topic, 1, func(_ string, p []byte) { got <- p }); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := pub.Publish(ctx, topic, 1, false, payload); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case p := <-got:
		if !bytes.Equal(p, payload) {
			t.Errorf("received %q; want %q", p, payload)
		}
	case <-ctx.Done():
		t.Fatal("the published message was not delivered")
	}
}

func TestIntegration_SetOrderMatters_HighThroughput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := connectToBroker(t, ctx, mqtt.Options{ClientID: "test-throughput"})

	const messages = 100
	errs := make(chan error, messages)
	var wg sync.WaitGroup
	for range messages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- c.Publish(ctx, "spBv1.0/test/DDATA/node/plc", 1, false, []byte("data"))
		}()
	}
	wg.Wait() // bounded by ctx: a deadlock surfaces as a publish error
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("publish failed — SetOrderMatters may be true: %v", err)
		}
	}
}
