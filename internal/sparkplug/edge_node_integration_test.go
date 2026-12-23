//go:build integration

package sparkplug_test

import (
	"context"
	"testing"
	"time"

	"github.com/fgjcarlos/lgb/internal/mqtt"
	"github.com/fgjcarlos/lgb/internal/sparkplug"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

// TestIntegration_FullLifecycle checks, from a subscriber's side of a real
// broker, that an edge node announces itself, publishes data and says goodbye.
func TestIntegration_FullLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const group = "lgb-integration"

	observer := mqtt.NewClient(mqtt.Options{
		BrokerURL:    testutil.MQTTBroker(),
		ClientID:     "test-lifecycle-observer",
		CleanSession: true,
	})
	if err := observer.Connect(ctx); err != nil {
		testutil.ServiceUnavailable(t, "MQTT broker %s: %v", testutil.MQTTBroker(), err)
	}
	defer observer.Disconnect(250)
	topics := make(chan string, 100)
	if err := observer.Subscribe(ctx, "spBv1.0/"+group+"/#", 1, func(topic string, _ []byte) { topics <- topic }); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	// expect waits for all of the messages. The client delivers each one from its
	// own goroutine, so their relative order is not checked.
	expect := func(want ...string) {
		t.Helper()
		missing := map[string]bool{}
		for _, w := range want {
			missing["spBv1.0/"+group+"/"+w] = true
		}
		for len(missing) > 0 {
			select {
			case topic := <-topics:
				delete(missing, topic)
			case <-ctx.Done():
				t.Fatalf("messages never received: %v", missing)
			}
		}
	}

	en := sparkplug.NewEdgeNode(sparkplug.EdgeNodeConfig{
		GroupID: group,
		NodeID:  "lgb-test",
		Client: mqtt.NewClient(mqtt.Options{
			BrokerURL:    testutil.MQTTBroker(),
			ClientID:     "test-lifecycle",
			WillTopic:    "spBv1.0/" + group + "/NDEATH/lgb-test",
			WillPayload:  []byte{0x01},
			WillQoS:      1,
			CleanSession: true,
		}),
		Devices: []sparkplug.DeviceConfig{
			{DeviceID: "plc-a", Tags: []sparkplug.TagDef{
				{Name: "Motor.Speed", SparkplugType: "Float"},
			}},
		},
	})

	if err := en.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	expect("NBIRTH/lgb-test", "DBIRTH/lgb-test/plc-a")
	if en.State() != sparkplug.Online {
		t.Errorf("state after Start = %v; want Online", en.State())
	}

	en.HandleTagUpdate(sparkplug.TagUpdate{
		PLCName:   "plc-a",
		Tag:       "Motor.Speed",
		Value:     float32(1200.5),
		Timestamp: time.Now(),
	})
	expect("DDATA/lgb-test/plc-a")

	if err := en.Stop(); err != nil {
		t.Fatalf("Stop returned error: %v", err)
	}
	expect("DDEATH/lgb-test/plc-a", "NDEATH/lgb-test")
	if en.State() != sparkplug.Offline {
		t.Errorf("state after Stop = %v; want Offline", en.State())
	}
}
