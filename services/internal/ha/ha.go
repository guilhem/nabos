// Package ha exposes the rabbit to Home Assistant through MQTT discovery on
// the Home Assistant broker (usually the Mosquitto add-on).
package ha

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
	"github.com/guilhem/nabos/services/internal/config"
)

// Command received from Home Assistant: sleep (ON/OFF), chime, weather,
// volume (0-100), left_ear / right_ear (0-16).
type Command struct {
	Name, Value string
}

type Bridge struct {
	Node, Model, Version string
	OnCommand            func(Command)

	lifecycle sync.Mutex // serialize Start and Stop, never used by local publishers
	mu        sync.Mutex
	cm        *autopaho.ConnectionManager
	cancel    context.CancelFunc
	out       *outbox
	state     []byte
}

func (b *Bridge) topic(s string) string { return "nabos/" + b.Node + "/" + s }

// Discovery returns the retained discovery messages (topic -> payload).
func (b *Bridge) Discovery(prefix, name string) map[string]any {
	device := map[string]any{
		"identifiers": []string{b.Node}, "name": name, "manufacturer": "Violet / TagTagTag",
		"model": b.Model, "sw_version": b.Version,
	}
	base := func(name, obj string) map[string]any {
		return map[string]any{
			"name": name, "unique_id": b.Node + "_" + obj, "object_id": b.Node + "_" + obj,
			"availability_topic": b.topic("availability"), "device": device,
		}
	}
	with := func(m map[string]any, kv ...any) map[string]any {
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	d := func(component, obj string) string {
		return fmt.Sprintf("%s/%s/%s/%s/config", prefix, component, b.Node, obj)
	}
	discovery := map[string]any{
		d("sensor", "state"): with(base("État", "state"), "state_topic", b.topic("state"), "value_template", "{{ value_json.state }}", "icon", "mdi:rabbit"),
		d("switch", "sleep"): with(base("Sommeil", "sleep"), "state_topic", b.topic("state"), "value_template", "{{ 'ON' if value_json.state == 'asleep' else 'OFF' }}",
			"command_topic", b.topic("sleep/set"), "icon", "mdi:sleep"),
		d("button", "chime"):   with(base("Donner l'heure", "chime"), "command_topic", b.topic("chime/press"), "icon", "mdi:clock-outline"),
		d("button", "weather"): with(base("Météo", "weather"), "command_topic", b.topic("weather/press"), "icon", "mdi:weather-partly-cloudy"),
		d("number", "volume"): with(base("Volume", "volume"), "state_topic", b.topic("state"), "value_template", "{{ value_json.volume }}",
			"command_topic", b.topic("volume/set"), "min", 0, "max", 100, "step", 5, "icon", "mdi:volume-high"),
		d("number", "left_ear"): with(base("Oreille gauche", "left_ear"), "state_topic", b.topic("state"), "value_template", "{{ value_json.left_ear }}",
			"command_topic", b.topic("left_ear/set"), "min", 0, "max", 16, "mode", "slider"),
		d("number", "right_ear"): with(base("Oreille droite", "right_ear"), "state_topic", b.topic("state"), "value_template", "{{ value_json.right_ear }}",
			"command_topic", b.topic("right_ear/set"), "min", 0, "max", 16, "mode", "slider"),
		d("event", "button"): with(base("Bouton", "button"), "state_topic", b.topic("button"),
			"event_types", []string{"click", "double_click", "triple_click", "hold", "click_and_hold", "double_click_and_hold"}),
		d("sensor", "tag"): with(base("Dernière étiquette", "tag"), "state_topic", b.topic("rfid"), "value_template", "{{ value_json.uid }}",
			"json_attributes_topic", b.topic("rfid"), "icon", "mdi:nfc"),
	}
	for name, label := range map[string]string{"taichi": "Tai-chi", "surprise": "Surprise", "eightball": "Boule magique", "airquality": "Qualité de l'air", "carrot": "Carotte", "birthday": "Anniversaire", "autopromo": "Autopromotion", "weather_tomorrow": "Météo de demain"} {
		discovery[d("button", name)] = with(base(label, name), "command_topic", b.topic(name+"/press"))
	}
	return discovery
}

// ParseCommand validates a message received on nabos/<node>/<x>/(set|press).
func (b *Bridge) ParseCommand(topic string, payload []byte) (Command, bool) {
	rest, ok := strings.CutPrefix(topic, b.topic(""))
	if !ok {
		return Command{}, false
	}
	v := strings.TrimSpace(string(payload))
	switch rest {
	case "sleep/set":
		return Command{"sleep", v}, v == "ON" || v == "OFF"
	case "chime/press", "weather/press", "weather_tomorrow/press", "taichi/press", "surprise/press", "eightball/press", "airquality/press", "carrot/press", "birthday/press", "autopromo/press":
		return Command{strings.TrimSuffix(rest, "/press"), ""}, true
	case "volume/set", "left_ear/set", "right_ear/set":
		var n float64
		max := 16.0
		if rest == "volume/set" {
			max = 100
		}
		if json.Unmarshal(payload, &n) != nil || n < 0 || n > max {
			return Command{}, false
		}
		return Command{strings.TrimSuffix(rest, "/set"), fmt.Sprint(int(n))}, true
	}
	return Command{}, false
}

// Start (re)connects to the Home Assistant broker described by cfg.
func (b *Bridge) Start(cfg config.HomeAssistant, name string) error {
	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	b.stop()
	if !cfg.Enabled {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	u := &url.URL{Scheme: "mqtt", Host: fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)}
	prefix := cfg.Prefix
	cc := autopaho.ClientConfig{
		ServerUrls:                    []*url.URL{u},
		KeepAlive:                     30,
		CleanStartOnInitialConnection: true,
		ConnectRetryDelay:             10 * time.Second,
		ConnectUsername:               cfg.Username,
		ConnectPassword:               []byte(cfg.Password),
		WillMessage:                   &paho.WillMessage{Topic: b.topic("availability"), Payload: []byte("offline"), QoS: 1, Retain: true},
		OnConnectionUp: func(cm *autopaho.ConnectionManager, _ *paho.Connack) {
			b.mu.Lock()
			defer b.mu.Unlock()
			if ctx.Err() != nil || b.cancel == nil {
				return
			}
			workerCtx, stop := context.WithCancel(ctx)
			out := &outbox{cancel: stop, done: make(chan struct{}), wake: make(chan struct{}, 1)}
			b.out = out
			if b.state != nil {
				out.enqueue("state", b.state)
			}
			go b.run(workerCtx, cm, out, prefix, name)
		},
		OnConnectionDown: func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			if ctx.Err() != nil || b.cancel == nil {
				return false
			}
			if b.out != nil {
				b.out.cancel()
				b.out = nil
			}
			return true
		},
		OnConnectError: func(err error) { slog.Warn("Home Assistant broker", "err", err) },
		ClientConfig: paho.ClientConfig{
			ClientID: b.Node,
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){func(pr paho.PublishReceived) (bool, error) {
				if c, ok := b.ParseCommand(pr.Packet.Topic, pr.Packet.Payload); ok && b.OnCommand != nil {
					b.OnCommand(c)
				}
				return true, nil
			}},
		},
	}
	b.mu.Lock()
	b.cancel = cancel
	b.mu.Unlock()
	cm, err := autopaho.NewConnection(ctx, cc)
	if err != nil {
		cancel()
		b.mu.Lock()
		b.cancel = nil
		b.mu.Unlock()
		return err
	}
	b.mu.Lock()
	b.cm = cm
	b.mu.Unlock()
	return nil
}

func (b *Bridge) announce(ctx context.Context, cm *autopaho.ConnectionManager, prefix, name string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Consumers can send commands as soon as a discovery entity is published.
	if _, err := cm.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: b.topic("+/set"), QoS: 1}, {Topic: b.topic("+/press"), QoS: 1}}}); err != nil {
		slog.Warn("Home Assistant command subscriptions", "err", err)
		return
	}
	for topic, cfg := range b.Discovery(prefix, name) {
		raw, _ := json.Marshal(cfg)
		if _, err := cm.Publish(ctx, &paho.Publish{Topic: topic, QoS: 1, Retain: true, Payload: raw}); err != nil {
			return
		}
	}
	cm.Publish(ctx, &paho.Publish{Topic: b.topic("availability"), QoS: 1, Retain: true, Payload: []byte("online")})
}

// One FIFO per live connection, protected by Bridge.mu. Never forward a
// previous connection's pending gestures or tags after a reconnect.
const maxPending = 32

type publication struct {
	sub string
	raw []byte
}
type outbox struct {
	pending []publication
	wake    chan struct{}
	cancel  context.CancelFunc
	done    chan struct{}
}

func (o *outbox) enqueue(sub string, raw []byte) {
	// State is a snapshot, not an event. Keep only the newest version.
	if sub == "state" {
		o.pending = slices.DeleteFunc(o.pending, func(p publication) bool { return p.sub == "state" })
	}
	// Drop the oldest event on overload, protecting both retained snapshots.
	if len(o.pending) == maxPending {
		lastTag := -1
		for i, p := range o.pending {
			if p.sub == "rfid" {
				lastTag = i
			}
		}
		oldest := 0
		for oldest == lastTag || o.pending[oldest].sub == "state" {
			oldest++
		}
		o.pending = slices.Delete(o.pending, oldest, oldest+1)
	}
	o.pending = append(o.pending, publication{sub, raw})
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (b *Bridge) run(ctx context.Context, cm *autopaho.ConnectionManager, out *outbox, prefix, name string) {
	defer close(out.done)
	b.announce(ctx, cm, prefix, name)
	for ctx.Err() == nil {
		b.mu.Lock()
		if len(out.pending) == 0 {
			b.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-out.wake:
				continue
			}
		}
		p := out.pending[0]
		out.pending = slices.Delete(out.pending, 0, 1)
		b.mu.Unlock()
		request, cancel := context.WithTimeout(ctx, 5*time.Second)
		cm.Publish(request, &paho.Publish{Topic: b.topic(p.sub), QoS: 1, Retain: p.sub != "button", Payload: p.raw})
		cancel()
	}
}

func (b *Bridge) publish(sub string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if sub == "state" {
		b.state = raw
	}
	if b.out != nil {
		b.out.enqueue(sub, raw)
	}
}

func (b *Bridge) State(state string, volume, left, right int) {
	b.publish("state", map[string]any{"state": state, "volume": volume, "left_ear": left, "right_ear": right})
}

func (b *Bridge) Button(event string) {
	b.publish("button", map[string]string{"event_type": event})
}

func (b *Bridge) Tag(tag map[string]any) { b.publish("rfid", tag) }

func (b *Bridge) Connected() bool {
	b.mu.Lock()
	cm := b.cm
	b.mu.Unlock()
	if cm == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	return cm.AwaitConnection(ctx) == nil
}

func (b *Bridge) Stop() {
	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	b.stop()
}

func (b *Bridge) stop() {
	b.mu.Lock()
	cm, cancel, out := b.cm, b.cancel, b.out
	b.cm, b.cancel, b.out = nil, nil, nil
	b.mu.Unlock()
	if cm != nil {
		ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
		if out != nil {
			out.cancel()
			select {
			case <-out.done:
			case <-ctx.Done():
			}
		}
		cm.Publish(ctx, &paho.Publish{Topic: b.topic("availability"), QoS: 1, Retain: true, Payload: []byte("offline")})
		cm.Disconnect(ctx)
		c()
		cancel()
	}
}
