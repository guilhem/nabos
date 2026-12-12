package ha

import (
	"encoding/json"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/guilhem/nabos/services/internal/config"
)

func TestDiscoveryWaitsForCommandSubscriptions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason byte
	}{
		{"immediate non-retained command", 0},
		{"partially rejected subscriptions", 0x87},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands := make(chan Command, 1)
			b := &Bridge{Node: "nabos_test", OnCommand: func(c Command) { commands <- c }}
			advertised, subscribed, _ := discoveryBroker(t, b, tc.reason, "Nabaztag")
			if tc.reason == 0 {
				select {
				case <-advertised:
				case <-time.After(time.Second):
					t.Fatal("discovery was not advertised")
				}
				select {
				case c := <-commands:
					if c != (Command{Name: "sleep", Value: "ON"}) {
						t.Fatalf("unexpected command: %+v", c)
					}
				case <-time.After(time.Second):
					t.Fatal("non-retained sleep command sent at first discovery did not reach OnCommand")
				}
				return
			}
			select {
			case <-subscribed:
			case <-time.After(time.Second):
				t.Fatal("subscription was not attempted")
			}
			select {
			case pub := <-advertised:
				t.Fatalf("advertised %s despite failed command subscriptions", pub.Topic)
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

// Model a consumer acting at the first discovery: a non-retained command is
// forwarded only if its subscription already exists, and is otherwise lost.
func discoveryBroker(t *testing.T, b *Bridge, reason byte, name string, ack ...func(*packets.Publish) bool) (<-chan *packets.Publish, <-chan struct{}, config.HomeAssistant) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	advertised := make(chan *packets.Publish, 64)
	subscribed, done := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var subscribedOnce sync.Once
	var client net.Conn
	serve := func(c net.Conn) {
		mu.Lock()
		client = c
		mu.Unlock()
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		ready, firstDiscovery := false, true
		for {
			p, err := packets.ReadPacket(c)
			if err != nil {
				return
			}
			var reply *packets.ControlPacket
			switch p.Type {
			case packets.CONNECT:
				if id := p.Content.(*packets.Connect).ClientID; id != b.Node {
					t.Errorf("MQTT client ID = %q, want %q", id, b.Node)
				}
				reply = packets.NewControlPacket(packets.CONNACK)
			case packets.SUBSCRIBE:
				sub := p.Content.(*packets.Subscribe)
				subscribedOnce.Do(func() { close(subscribed) })
				reply = packets.NewControlPacket(packets.SUBACK)
				ack := reply.Content.(*packets.Suback)
				ack.PacketID = sub.PacketID
				ack.Reasons = make([]byte, len(sub.Subscriptions))
				var sets, presses bool
				for _, s := range sub.Subscriptions {
					sets = sets || s.Topic == b.topic("+/set")
					presses = presses || s.Topic == b.topic("+/press")
				}
				ack.Reasons[len(ack.Reasons)-1] = reason
				ready = reason == 0 && sets && presses
			case packets.PUBLISH:
				pub := p.Content.(*packets.Publish)
				if strings.HasPrefix(pub.Topic, "homeassistant/") {
					advertised <- pub
					if firstDiscovery {
						firstDiscovery = false
						if ready {
							command := packets.NewControlPacket(packets.PUBLISH)
							command.Content = &packets.Publish{Topic: b.topic("sleep/set"), Payload: []byte("ON")}
							if _, err := command.WriteTo(c); err != nil {
								return
							}
						}
					}
				}
				if pub.Topic == b.topic("availability") && string(pub.Payload) == "online" {
					advertised <- pub
				}
				if len(ack) > 0 && !ack[0](pub) {
					continue
				}
				if pub.QoS == 1 {
					reply = packets.NewControlPacket(packets.PUBACK)
					reply.Content.(*packets.Puback).PacketID = pub.PacketID
				}
			case packets.PINGREQ:
				reply = packets.NewControlPacket(packets.PINGRESP)
			case packets.DISCONNECT:
				return
			}
			if reply != nil {
				if _, err := reply.WriteTo(c); err != nil {
					return
				}
			}
		}
	}
	go func() {
		defer close(done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			serve(c)
		}
	}()
	t.Cleanup(func() {
		b.Stop()
		listener.Close()
		mu.Lock()
		if client != nil {
			client.Close()
		}
		mu.Unlock()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("MQTT fixture did not stop")
		}
	})
	cfg := config.HomeAssistant{Enabled: true, Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Prefix: "homeassistant"}
	if err := b.Start(cfg, name); err != nil {
		t.Fatal(err)
	}
	return advertised, subscribed, cfg
}

func TestRenameUpdatesRetainedDiscovery(t *testing.T) {
	b := &Bridge{Node: "nabos_test", Model: "TagTagTag", Version: "test"}
	const originalName, renamed = "Émile 🐇", "Lapin \"bleu\""
	advertised, _, cfg := discoveryBroker(t, b, 0, originalName)
	readDiscovery := func(name string) map[string]any {
		t.Helper()
		entities := make(map[string]any)
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for len(entities) < 17 {
			select {
			case pub := <-advertised:
				if !strings.HasPrefix(pub.Topic, cfg.Prefix+"/") {
					continue
				}
				if !pub.Retain {
					t.Fatalf("discovery %s is not retained", pub.Topic)
				}
				var entity map[string]any
				if err := json.Unmarshal(pub.Payload, &entity); err != nil {
					t.Fatal(err)
				}
				device, ok := entity["device"].(map[string]any)
				if !ok || device["name"] != name {
					t.Fatalf("device metadata for %s = %#v, want name %q", pub.Topic, entity["device"], name)
				}
				if !reflect.DeepEqual(device["identifiers"], []any{b.Node}) {
					t.Fatalf("device identifiers = %#v, want %q", device["identifiers"], b.Node)
				}
				delete(device, "name")
				if _, exists := entities[pub.Topic]; exists {
					t.Fatalf("duplicate discovery topic %s", pub.Topic)
				}
				entities[pub.Topic] = entity
			case <-timer.C:
				t.Fatalf("received %d of 17 discovery entities for %q", len(entities), name)
			}
		}
		return entities
	}
	before := readDiscovery(originalName)
	if err := b.Start(cfg, renamed); err != nil {
		t.Fatal(err)
	}
	if after := readDiscovery(renamed); !reflect.DeepEqual(before, after) {
		t.Fatalf("rename changed discovery beyond device name:\nbefore: %#v\nafter: %#v", before, after)
	}
}

func TestCommandsAreValidated(t *testing.T) {
	b := &Bridge{Node: "nabos_test"}
	for topic, payload := range map[string]string{
		"nabos/nabos_test/sleep/set":     "ON",
		"nabos/nabos_test/volume/set":    "55",
		"nabos/nabos_test/left_ear/set":  "16",
		"nabos/nabos_test/weather/press": "PRESS",
	} {
		if _, ok := b.ParseCommand(topic, []byte(payload)); !ok {
			t.Fatalf("%s %s refused", topic, payload)
		}
	}
	for topic, payload := range map[string]string{
		"nabos/nabos_test/sleep/set":     "maybe",
		"nabos/nabos_test/volume/set":    "250",
		"nabos/nabos_test/right_ear/set": "-1",
		"nabos/other/volume/set":         "10",
		"nabos/nabos_test/reboot/press":  "",
	} {
		if _, ok := b.ParseCommand(topic, []byte(payload)); ok {
			t.Fatalf("%s %s accepted", topic, payload)
		}
	}
	if len(b.Discovery("homeassistant", "Nabaztag")) != 17 {
		t.Fatal("discovery entities")
	}
	for _, name := range []string{"taichi", "surprise", "eightball", "airquality", "carrot", "birthday", "autopromo", "weather_tomorrow"} {
		if _, ok := b.ParseCommand("nabos/nabos_test/"+name+"/press", []byte("PRESS")); !ok {
			t.Fatal("voice action refused", name)
		}
	}
}

func TestDelayedAcknowledgement(t *testing.T) {
	b := &Bridge{Node: "test"}
	events := make(chan *packets.Publish, 10)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	discoveryBroker(t, b, 0, "test", func(p *packets.Publish) bool {
		if strings.HasPrefix(p.Topic, "homeassistant/") {
			return true
		}
		events <- p
		if p.Topic == b.topic("button") {
			<-release
		}
		return true
	})
	defer unblock()
	expect := func(sub, body string, retain bool) {
		t.Helper()
		select {
		case got := <-events:
			if got.Topic != b.topic(sub) || got.Retain != retain || !strings.Contains(string(got.Payload), body) {
				t.Fatalf("want %s %s retained=%t, got %s %s retained=%t", sub, body, retain, got.Topic, got.Payload, got.Retain)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("missing", sub)
		}
	}
	expect("availability", "online", true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.Button("click")
		tag := map[string]any{"id": "first"}
		b.Tag(tag)
		tag["id"] = "changed"
		b.Button("hold")
		b.State("asleep", 42, 1, 2)
	}()
	expect("button", "click", false)
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		unblock()
		<-done
		t.Fatal("publication blocked on PUBACK")
	}
	unblock()
	expect("rfid", "first", true)
	expect("button", "hold", false)
	expect("state", "asleep", true)
	b.Stop()
	expect("availability", "offline", true)
}

func TestSwitchDiscardsPendingEventsAndReplaysState(t *testing.T) {
	b := &Bridge{Node: "switch"}
	blocked := make(chan struct{}, 1)
	online := make(chan struct{})
	discoveryBroker(t, b, 0, "first", func(p *packets.Publish) bool {
		if p.Topic == b.topic("availability") && string(p.Payload) == "online" {
			close(online)
		}
		if p.Topic == b.topic("button") {
			blocked <- struct{}{}
			return false
		}
		return true
	})
	b.State("idle", 1, 2, 3)
	// Wait until the first session can take events, then stall it on a PUBACK.
	select {
	case <-online:
	case <-time.After(2 * time.Second):
		t.Fatal("not connected")
	}
	b.Button("click")
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("first event missing")
	}
	b.Tag(map[string]any{"id": "private"})
	b.State("asleep", 4, 5, 6)
	received := make(chan *packets.Publish, 5)
	discoveryBroker(t, b, 0, "second", func(p *packets.Publish) bool {
		if strings.HasPrefix(p.Topic, b.topic("")) && p.Topic != b.topic("availability") {
			received <- p
		}
		return true
	})
	select {
	case got := <-received:
		if got.Topic != b.topic("state") || !got.Retain || !strings.Contains(string(got.Payload), "asleep") {
			t.Fatal(got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no state on new session")
	}
	b.Button("hold")
	select {
	case got := <-received:
		if got.Topic != b.topic("button") || !strings.Contains(string(got.Payload), "hold") {
			t.Fatal(got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no new event")
	}
}

func TestOutboxOverload(t *testing.T) {
	var out outbox
	out.enqueue("state", []byte("old"))
	out.enqueue("rfid", []byte("tag"))
	for i := range 2 * maxPending {
		out.enqueue("button", []byte{byte(i)})
	}
	out.enqueue("state", []byte("new"))
	if len(out.pending) != maxPending || string(out.pending[0].raw) != "tag" || string(out.pending[maxPending-1].raw) != "new" {
		t.Fatal(out.pending)
	}
	for i, p := range out.pending[1 : maxPending-1] {
		if p.sub != "button" || int(p.raw[0]) != maxPending+2+i {
			t.Fatal(out.pending)
		}
	}
}
