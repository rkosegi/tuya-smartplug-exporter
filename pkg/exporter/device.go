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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rkosegi/tuya-proto/client"
	"github.com/rkosegi/tuya-proto/dto"
	"github.com/rkosegi/tuya-proto/proto"
	"github.com/rkosegi/tuya-smartplug-exporter/pkg/internal"
)

const (
	dpSwitchOn = "1"
	dpCurrent  = "18"
	dpPower    = "19"
	dpVoltage  = "20"
)

var errQueryTimeout = errors.New("timeout waiting for device status")

// device holds long-running session to single smart plug and last known state of its DPs.
type device struct {
	name     string
	cfg      internal.DeviceConnectionSpec
	ver      proto.Version
	l        *slog.Logger
	sess     client.Session
	connects atomic.Int64
	// cumulative failed scrapes; DeviceMetrics are rebuilt per scrape,
	// so the total must live on the device (like connects)
	scrapeErrors atomic.Int64

	mu  sync.Mutex
	dps dto.DpsMap
	// closed and replaced every time dps are updated, so waiters can be notified
	updated chan struct{}

	// last scrape outcome, persisted across scrapes
	lastSuccessReadTs time.Time
	lastFailedReadTs  time.Time
}

func protoVersion(p internal.Proto) proto.Version {
	switch p {
	case internal.ProtoTuya34:
		return proto.Version34
	case internal.ProtoTuya35:
		return proto.Version35
	default:
		return proto.Version31
	}
}

func newDevice(name string, dc internal.DeviceConnectionSpec, logger *slog.Logger) *device {
	if dc.ConnectTimeout == 0 {
		dc.ConnectTimeout = time.Second * 10
	}
	if dc.ReadTimeout == 0 {
		dc.ReadTimeout = time.Second * 10
	}
	if dc.WriteTimeout == 0 {
		dc.WriteTimeout = time.Second * 10
	}
	d := &device{
		name:    name,
		cfg:     dc,
		ver:     protoVersion(dc.Protocol),
		l:       logger.With("device", name, "address", dc.Address, "protocol", dc.Protocol),
		dps:     dto.DpsMap{},
		updated: make(chan struct{}),
	}
	opts := []client.SessionOpt{
		client.WithSessionLogger(d.l),
		client.WithDeviceId(dc.Id),
		client.WithClientOpts(
			client.WithTimeout(dc.ConnectTimeout),
			client.WithWriteTimeout(dc.WriteTimeout),
		),
		client.WithOnConnect(func(_ context.Context, s client.Session) {
			d.connects.Add(1)
			d.l.Info("connected to device")
			// populate state right away, rather than waiting for first scrape
			if err := d.sendQuery(s); err != nil {
				d.l.Warn("initial status query failed", "error", err)
			}
		}),
	}
	if dc.HeartbeatInterval > 0 {
		opts = append(opts, client.WithHeartbeatInterval(dc.HeartbeatInterval))
	}
	d.sess = client.NewSession(d.ver, dc.Address, []byte(dc.Key), opts...)
	return d
}

// run keeps session to device alive and consumes packets until ctx is cancelled.
func (d *device) run(ctx context.Context) {
	go func() {
		_ = d.sess.Run(ctx)
	}()
	for pkt := range d.sess.Packets() {
		d.handlePacket(pkt)
	}
}

// statusPayload covers both DP query response {"dps":{...}}
// and v3.4+ status update {"protocol":4,"t":123,"data":{"dps":{...}}}.
type statusPayload struct {
	Dps  dto.DpsMap `json:"dps"`
	Data *struct {
		Dps dto.DpsMap `json:"dps"`
	} `json:"data"`
}

func (d *device) handlePacket(pkt *proto.Packet) {
	switch pkt.CmdId {
	case proto.CmdIdTypeDpQuery, proto.CmdIdTypeDpQueryNew, proto.CmdIdTypeStatus:
	default:
		// ACKs and other packets carry no state
		return
	}
	var sp statusPayload
	if err := pkt.GetJsonPayload(&sp); err != nil {
		d.l.Warn("unable to parse status payload", "cmdId", pkt.CmdId, "payload", string(pkt.DecryptedPayload), "error", err)
		return
	}
	dps := sp.Dps
	if sp.Data != nil && sp.Data.Dps != nil {
		dps = sp.Data.Dps
	}
	if len(dps) == 0 {
		return
	}
	d.l.Debug("status update", "cmdId", pkt.CmdId, "dps", dps)
	d.mu.Lock()
	defer d.mu.Unlock()
	// status updates only contain changed DPs, so merge rather than replace
	maps.Copy(d.dps, dps)
	close(d.updated)
	d.updated = make(chan struct{})
}

func (d *device) sendQuery(s client.Session) error {
	if d.ver == proto.Version34 || d.ver == proto.Version35 {
		return s.Send(proto.CmdIdTypeDpQueryNew, map[string]any{})
	}
	return s.Send(proto.CmdIdTypeDpQuery, internal.DpQueryRequest{
		GwId:  d.cfg.Id,
		DevId: d.cfg.Id,
	})
}

// query asks device for current status over established session and waits for state to be updated.
func (d *device) query(ctx context.Context) (dto.DpsMap, error) {
	if !d.sess.Connected() {
		return nil, client.ErrNotConnected
	}
	d.mu.Lock()
	ch := d.updated
	d.mu.Unlock()
	if err := d.sendQuery(d.sess); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.cfg.ReadTimeout)
	defer cancel()
	select {
	case <-ch:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w after %v", errQueryTimeout, d.cfg.ReadTimeout)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.dps), nil
}

// dpNumber returns numeric DP value, false if DP is missing or has unexpected type.
func dpNumber(dps dto.DpsMap, key string) (float64, bool) {
	v, ok := dps[key].(float64)
	return v, ok
}
