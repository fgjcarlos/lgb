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
		ClientID: "test-pub",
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

// TestIntegration_WillPerConnection: the broker delivers the will set before the
// latest Connect when that connection dies without a DISCONNECT.
func TestIntegration_WillPerConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const topic = "lgb-test/will"

	sub := connectToBroker(t, ctx, mqtt.Options{ClientID: "test-will-sub"})
	got := make(chan string, 10)
	if err := sub.Subscribe(ctx, topic, 1, func(_ string, p []byte) { got <- string(p) }); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	c := mqtt.NewClient(mqtt.Options{BrokerURL: testutil.MQTTBroker(), ClientID: "test-will", CleanSession: true})
	t.Cleanup(func() { c.Disconnect(250) })
	lost := make(chan error, 10)
	c.SetConnectionLost(func(err error) { lost <- err })

	for _, will := range []string{"first", "second"} {
		c.SetWill(topic, []byte(will), 1, false)
		if err := c.Connect(ctx); err != nil {
			t.Fatalf("connect %s: %v", will, err)
		}
		// Another client with the same ID makes the broker drop this one.
		connectToBroker(t, ctx, mqtt.Options{ClientID: "test-will"}).Disconnect(100)
		select {
		case p := <-got:
			if p != will {
				t.Fatalf("will = %q; want %q", p, will)
			}
		case <-ctx.Done():
			t.Fatalf("will %q was not delivered", will)
		}
		select {
		case <-lost:
		case <-ctx.Done():
			t.Fatal("the connection loss was not reported")
		}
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
