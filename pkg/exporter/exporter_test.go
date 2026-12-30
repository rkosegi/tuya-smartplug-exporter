/*
Copyright 2026 Richard Kosegi

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package exporter

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rkosegi/tuya-proto/proto"
	"github.com/rkosegi/tuya-smartplug-exporter/pkg/internal"
)

var testKey = []byte("0123456789abcdef")

// fakePlug emulates v3.5 smart plug: performs session negotiation, answers heartbeats and DP queries.
type fakePlug struct {
	t  *testing.T
	ln net.Listener

	mu      sync.Mutex
	conn    net.Conn
	key     []byte
	seq     uint32
	queries int
	// payload of DP query response
	status string
}

func newFakePlug(t *testing.T, status string) *fakePlug {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &fakePlug{t: t, ln: ln, status: status, seq: 100}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()
	return p
}

func (p *fakePlug) write(cmd proto.CmdIdType, payload string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	pkt, err := proto.NewBuilder35().ResponseAny(p.key, payload, p.seq, cmd)
	if err != nil {
		p.t.Error(err)
		return
	}
	_, _ = p.conn.Write(pkt.Encoded())
}

func (p *fakePlug) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	mb := proto.NewBuilder35()
	key := testKey
	read := func() (*proto.Packet, error) {
		buf, err := proto.ReadFrame(r, proto.Version35)
		if err != nil {
			return nil, err
		}
		pkt := &proto.Packet{Version: proto.Version35}
		return pkt, pkt.Decode(buf, key)
	}
	devNonce := []byte("fedcba9876543210")
	start, err := read()
	if err != nil {
		return
	}
	res, err := mb.SessKeyNegResult(key, devNonce, start.DecryptedPayload, 1)
	if err != nil {
		p.t.Error(err)
		return
	}
	_, _ = conn.Write(res.Encoded())
	if _, err = read(); err != nil {
		return
	}
	if key, err = mb.MakeSessionKey(start.DecryptedPayload, devNonce, key); err != nil {
		p.t.Error(err)
		return
	}
	p.mu.Lock()
	p.conn, p.key = conn, key
	p.mu.Unlock()

	for {
		pkt, err := read()
		if err != nil {
			return
		}
		switch pkt.CmdId {
		case proto.CmdIdTypeHeartBeat:
			p.write(proto.CmdIdTypeHeartBeat, "")
		case proto.CmdIdTypeDpQueryNew:
			p.mu.Lock()
			p.queries++
			status := p.status
			p.mu.Unlock()
			p.write(proto.CmdIdTypeDpQueryNew, status)
		}
	}
}

func gather(t *testing.T, c prometheus.Collector) map[string]float64 {
	r := prometheus.NewRegistry()
	r.MustRegister(c)
	mfs, err := r.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			switch {
			case m.Gauge != nil:
				out[mf.GetName()] = m.Gauge.GetValue()
			case m.Counter != nil:
				out[mf.GetName()] = m.Counter.GetValue()
			}
		}
	}
	return out
}

func TestExporterSession(t *testing.T) {
	plug := newFakePlug(t, `{"dps":{"1":true,"18":93,"19":86,"20":2429}}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := New(ctx, &internal.ConfigSpec{
		Devices: internal.DevicesContainer{
			"plug1": {
				Id:                "bf27c19ef5c8278ad83tbh",
				Key:               string(testKey),
				Address:           plug.ln.Addr().String(),
				Protocol:          "tuya3.5",
				ReadTimeout:       time.Second,
				HeartbeatInterval: 50 * time.Millisecond,
			},
		},
	}, slog.New(slog.DiscardHandler))
	d := e.(*exporter).devices["plug1"]

	deadline := time.Now().Add(2 * time.Second)
	for !d.sess.Connected() {
		if time.Now().After(deadline) {
			t.Fatal("device did not connect")
		}
		time.Sleep(5 * time.Millisecond)
	}

	m := gather(t, e)
	expect := map[string]float64{
		"tuya_smartplug_switch_on":         1,
		"tuya_smartplug_current":           0.093,
		"tuya_smartplug_power":             8.6,
		"tuya_smartplug_voltage":           242.9,
		"tuya_smartplug_connected":         1,
		"tuya_smartplug_connections_total": 1,
		"tuya_smartplug_last_scrape_error": 0,
	}
	for k, v := range expect {
		if got, ok := m[k]; !ok || got != v {
			t.Errorf("%s: expected %v, got %v (present: %v)", k, v, got, ok)
		}
	}

	// unsolicited v3.4+ status update with only changed DP is merged into state
	// real v3.5 devices prefix it with version header (return code is added by encoder)
	plug.write(proto.CmdIdTypeStatus, "3.5\x00\x00\x00\x00\x00\x00\x0e\x0f\x00\x00\x00\x01"+
		`{"protocol":4,"t":1,"data":{"dps":{"1":false}}}`)
	deadline = time.Now().Add(2 * time.Second)
	for {
		d.mu.Lock()
		on := d.dps["1"]
		d.mu.Unlock()
		if on == false {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("status update was not applied")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// next query reports only metering DPs, switch state from status update must be kept
	plug.mu.Lock()
	plug.status = `{"dps":{"18":100,"19":200,"20":2300}}`
	plug.mu.Unlock()
	m = gather(t, e)
	if m["tuya_smartplug_switch_on"] != 0 || m["tuya_smartplug_power"] != 20 {
		t.Errorf("unexpected merged state: %v", m)
	}
	// session survived several heartbeat intervals and scrapes on single connection
	time.Sleep(200 * time.Millisecond)
	m = gather(t, e)
	if m["tuya_smartplug_connections_total"] != 1 {
		t.Errorf("expected single connection, got %v", m["tuya_smartplug_connections_total"])
	}
	// 50ms interval, session is up for well over 200ms
	if sent, recv := m["tuya_smartplug_heartbeats_sent_total"], m["tuya_smartplug_heartbeats_received_total"]; sent < 3 || recv < 2 || recv > sent {
		t.Errorf("unexpected heartbeat counters: sent=%v, received=%v", sent, recv)
	}
}

func TestExporterDeviceDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := New(ctx, &internal.ConfigSpec{
		Devices: internal.DevicesContainer{
			"plug1": {Key: string(testKey), Address: addr, Protocol: "tuya3.5", ConnectTimeout: 100 * time.Millisecond},
		},
	}, slog.New(slog.DiscardHandler))

	m := gather(t, e)
	if m["tuya_smartplug_last_scrape_error"] != 1 || m["tuya_smartplug_connected"] != 0 {
		t.Errorf("unexpected metrics: %v", m)
	}
	if _, ok := m["tuya_smartplug_power"]; ok {
		t.Error("no value should be reported for unreachable device")
	}
	if got, ok := m["tuya_smartplug_scrape_errors_total"]; !ok || got != 1 {
		t.Errorf("scrape_errors_total after 1 failed scrape: expected 1, got %v (present: %v)", got, ok)
	}
	// counter must accumulate across scrapes, not reset with per-scrape metrics
	m = gather(t, e)
	if got := m["tuya_smartplug_scrape_errors_total"]; got != 2 {
		t.Errorf("scrape_errors_total after 2 failed scrapes: expected 2, got %v", got)
	}
}
