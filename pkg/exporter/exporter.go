/*
Copyright 2022 Richard Kosegi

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
	"log/slog"
	"maps"
	"runtime/debug"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rkosegi/tuya-smartplug-exporter/pkg/internal"
)

type exporter struct {
	m       GlobalMetrics
	cfg     *internal.ConfigSpec
	l       *slog.Logger
	devices map[string]*device
}

func (e *exporter) Describe(ch chan<- *prometheus.Desc) {
	e.m.Error.Describe(ch)
	e.m.TotalScrapes.Describe(ch)
}

func (e *exporter) Collect(ch chan<- prometheus.Metric) {
	e.m.Error.Set(0)
	startAny := time.Now()
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		e.m.TotalScrapes.Observe(time.Since(startAny).Seconds())
		e.m.Error.Collect(ch)
		e.m.TotalScrapes.Collect(ch)
	}()
	for _, d := range e.devices {
		wg.Add(1)
		go e.collectDevice(d, ch, &wg)
	}
}

func (e *exporter) collectDevice(d *device, ch chan<- prometheus.Metric, wg *sync.WaitGroup) {
	defer wg.Done()
	m := e.newDeviceMetrics()
	start := time.Now()
	labels := prometheus.Labels{"device": d.name}
	if d.cfg.ExtraLabels != nil {
		maps.Copy(labels, *d.cfg.ExtraLabels)
	}

	scrapeFailed := func() {
		d.scrapeErrors.Add(1)
		e.m.Error.Set(1)
		d.mu.Lock()
		d.lastFailedReadTs = time.Now()
		d.mu.Unlock()
	}

	func() {
		defer func() {
			if err := recover(); err != nil {
				d.l.Error("unhandled error during scrape", "error", err, "stack", string(debug.Stack()))
				scrapeFailed()
			}
		}()
		dps, err := d.query(context.Background())
		if err != nil {
			d.l.Warn("error during scrape", "error", err)
			scrapeFailed()
			return
		}
		d.mu.Lock()
		d.lastSuccessReadTs = time.Now()
		d.mu.Unlock()

		d.l.Debug("Status of device", "status", dps)
		if v, ok := dpNumber(dps, dpCurrent); ok {
			m.Current.With(labels).Set(v / 1000)
		}
		// sometimes it reports 0 volts, but that is impossible in reality
		if v, ok := dpNumber(dps, dpVoltage); ok && v != 0 {
			m.Voltage.With(labels).Set(v / 10)
		}
		if v, ok := dpNumber(dps, dpPower); ok {
			m.Power.With(labels).Set(v / 10)
		}
		if on, ok := dps[dpSwitchOn].(bool); ok {
			ison := 0
			if on {
				ison = 1
			}
			m.SwitchOn.With(labels).Set(float64(ison))
		}
	}()

	stats := d.sess.Stats()
	m.ReadPackets.With(labels).Add(float64(stats.ReadPkts))
	m.SentPackets.With(labels).Add(float64(stats.SentPkts))
	if stats.ReadErrs > 0 {
		m.ReadErrors.With(labels).Add(float64(stats.ReadErrs))
	}
	if stats.SentErrs > 0 {
		m.SentErrors.With(labels).Add(float64(stats.SentErrs))
	}
	m.Connections.With(labels).Add(float64(d.connects.Load()))
	m.ScrapeErrors.With(labels).Add(float64(d.scrapeErrors.Load()))
	m.HeartbeatsSent.With(labels).Add(float64(stats.HeartbeatsSent))
	m.HeartbeatsRecv.With(labels).Add(float64(stats.HeartbeatsReceived))
	connected := 0
	if d.sess.Connected() {
		connected = 1
	}
	m.Connected.With(labels).Set(float64(connected))

	m.ScrapeDuration.With(labels).Observe(time.Since(start).Seconds())

	d.mu.Lock()
	lastSuccess, lastFailed := d.lastSuccessReadTs, d.lastFailedReadTs
	d.mu.Unlock()
	if !lastSuccess.IsZero() {
		m.LastSuccessRead.With(labels).Set(float64(lastSuccess.Unix()))
		m.LastSuccessRead.Collect(ch)
	}
	if !lastFailed.IsZero() {
		m.LastFailedRead.With(labels).Set(float64(lastFailed.Unix()))
		m.LastFailedRead.Collect(ch)
	}
	m.SwitchOn.Collect(ch)
	m.Current.Collect(ch)
	m.Voltage.Collect(ch)
	m.Power.Collect(ch)
	m.ReadPackets.Collect(ch)
	m.SentPackets.Collect(ch)
	m.ReadErrors.Collect(ch)
	m.SentErrors.Collect(ch)
	m.Connected.Collect(ch)
	m.Connections.Collect(ch)
	m.HeartbeatsSent.Collect(ch)
	m.HeartbeatsRecv.Collect(ch)
	m.ScrapeDuration.Collect(ch)
	m.ScrapeErrors.Collect(ch)
}

// New creates collector and starts long-running session to every configured device.
// Sessions are kept alive (heartbeats, reconnects) until ctx is cancelled.
func New(ctx context.Context, cfg *internal.ConfigSpec, logger *slog.Logger) prometheus.Collector {
	e := &exporter{
		m:       newCommonMetrics(),
		cfg:     cfg,
		l:       logger,
		devices: make(map[string]*device, len(cfg.Devices)),
	}
	for name, dc := range cfg.Devices {
		d := newDevice(name, dc, logger)
		e.devices[name] = d
		go d.run(ctx)
	}
	return e
}
