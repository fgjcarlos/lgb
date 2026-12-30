//go:build integration

package sparkplug_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/fgjcarlos/lgb/internal/mqtt"
	"github.com/fgjcarlos/lgb/internal/retry"
	"github.com/fgjcarlos/lgb/internal/sparkplug"
	"github.com/fgjcarlos/lgb/internal/testutil"
)

// broker is a Mosquitto container owned by the test, so that it can be stopped.
type broker struct {
	id, url string
}

func startBroker(t *testing.T) *broker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String() // fixed, so that it survives a restart
	_ = ln.Close()
	out, err := exec.Command("docker", "run", "-d", "-p", addr+":1883", "eclipse-mosquitto:2.0",
		"mosquitto", "-c", "/mosquitto-no-auth.conf").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			err = fmt.Errorf("%w: %s", err, exit.Stderr)
		}
		testutil.ServiceUnavailable(t, "docker run: %v", err)
	}
	b := &broker{id: strings.TrimSpace(string(out)), url: "tcp://" + addr}
	t.Cleanup(func() { b.docker(t, "rm", "-f", "-v") })
	return b
}

func (b *broker) docker(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("docker", append(args, b.id)...).CombinedOutput(); err != nil {
		t.Errorf("docker %v: %v: %s", args, err, out)
	}
}

type message struct {
	topic   string
	payload []byte
}

// observe subscribes to a group, waiting for the broker to accept. Messages
// arrive in the order the broker sends them.
func observe(t *testing.T, url, group string) <-chan message {
	t.Helper()
	got := make(chan message, 100)
	opts := paho.NewClientOptions().AddBroker(url).SetClientID("observer").SetAutoReconnect(false)
	deadline := time.Now().Add(20 * time.Second)
	for {
		c := paho.NewClient(opts)
		token := c.Connect()
		if token.WaitTimeout(time.Second) && token.Error() == nil {
			t.Cleanup(func() { c.Disconnect(100) })
			sub := c.Subscribe("spBv1.0/"+group+"/#", 1, func(_ paho.Client, m paho.Message) {
				got <- message{m.Topic(), m.Payload()}
			})
			if !sub.WaitTimeout(5*time.Second) || sub.Error() != nil {
				t.Fatalf("subscribe: %v", sub.Error())
			}
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("broker %s not up: %v", url, token.Error())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// gatedClient does not connect while held, so that the observer is back first.
type gatedClient struct {
	mqtt.Client
	held atomic.Bool
}

func (c *gatedClient) Connect(ctx context.Context) error {
	if c.held.Load() {
		return errors.New("held by the test")
	}
	return c.Client.Connect(ctx)
}

// receive reads messages until the data metrics are as wanted, and returns the
// topics seen and the timestamps of the metrics.
func receive(t *testing.T, ch <-chan message, want ...string) (topics []string, stamps []uint64) {
	t.Helper()
	var data []string
	timeout := time.After(20 * time.Second)
	for len(data) < len(want) {
		select {
		case m := <-ch:
			parts := strings.Split(m.topic, "/")
			topics = append(topics, parts[2])
			if parts[2] != "DDATA" {
				continue
			}
			for _, metric := range decode(t, m.payload).Metrics {
				s := fmt.Sprint(metric.GetFloatValue())
				if metric.GetIsHistorical() {
					s += "*"
				}
				data = append(data, s)
				stamps = append(stamps, metric.GetTimestamp())
			}
		case <-timeout:
			t.Fatalf("data = %v; want %v (topics %v)", data, want, topics)
		}
	}
	if !slices.Equal(data, want) {
		t.Fatalf("data = %v; want %v", data, want)
	}
	return topics, stamps
}

func TestIntegration_StoreAndForward(t *testing.T) {
	const group = "lgb-outage"
	for name, outage := range map[string]func(t *testing.T, b *broker, en *sparkplug.EdgeNode, send func()){
		"broker stopped": func(t *testing.T, b *broker, en *sparkplug.EdgeNode, send func()) {
			b.docker(t, "stop")
			eventually(t, "offline", func() bool { return en.State() != sparkplug.Online })
			send()
			eventually(t, "3 queued changes", func() bool { return queued(en) == 3 })
		},
		// The publishes succeed into a frozen broker and are lost with it.
		"dead connection": func(t *testing.T, b *broker, en *sparkplug.EdgeNode, send func()) {
			b.docker(t, "pause")
			send()
			time.Sleep(1500 * time.Millisecond) // a confirmation is attempted
			if en.State() != sparkplug.Online || queued(en) != 0 {
				t.Fatalf("state %v, queued %d; want the changes published, not queued", en.State(), queued(en))
			}
			b.docker(t, "kill")
			eventually(t, "offline", func() bool { return en.State() != sparkplug.Online })
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := startBroker(t)
			before := observe(t, b.url, group)
			client := &gatedClient{Client: mqtt.NewClient(mqtt.Options{BrokerURL: b.url, ClientID: "lgb", CleanSession: true})}
			en := sparkplug.NewEdgeNode(sparkplug.EdgeNodeConfig{
				GroupID: group, NodeID: "lgb-test", Client: client,
				Devices:      []sparkplug.DeviceConfig{{DeviceID: "plc-a", Tags: floatTags("A")}},
				Queue:        openQueue(t, filepath.Join(t.TempDir(), "outbox.db"), 1000, nil),
				RetryOptions: &retry.Options{Initial: 100 * time.Millisecond, Max: 500 * time.Millisecond},
			})
			en.HandlePLCConnection("plc-a", true)
			startNode(t, en)
			waitOnline(t, en)
			change(en, "plc-a", "A", 1, 1)
			receive(t, before, "1")
			time.Sleep(1500 * time.Millisecond) // confirmed: not sent again

			client.held.Store(true)
			outage(t, b, en, func() {
				for i := 2; i <= 4; i++ {
					change(en, "plc-a", "A", float32(i), i)
				}
			})
			b.docker(t, "start")
			after := observe(t, b.url, group)
			client.held.Store(false)

			topics, stamps := receive(t, after, "2*", "3*", "4*")
			if got, want := topics[:2], []string{"NBIRTH", "DBIRTH"}; !slices.Equal(got, want) {
				t.Errorf("first messages = %v; want %v", got, want)
			}
			want := []uint64{uint64(stamp(2).UnixMilli()), uint64(stamp(3).UnixMilli()), uint64(stamp(4).UnixMilli())}
			if !slices.Equal(stamps, want) {
				t.Errorf("timestamps = %v; want %v", stamps, want)
			}
			eventually(t, "the queue to be empty", func() bool { return queued(en) == 0 })
		})
	}
}
