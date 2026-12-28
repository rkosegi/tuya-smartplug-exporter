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
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type PlugInfo struct {
	Voltage float64
	Power   float64
	Current float64
	On      float64
}

type Device struct {
	Name    string
	Id      string
	Key     string
	Ip      string
	Timeout *time.Duration
}

type DeviceMetrics struct {
	ScrapeDuration  *prometheus.SummaryVec
	ScrapeErrors    *prometheus.CounterVec
	Current         *prometheus.GaugeVec
	Voltage         *prometheus.GaugeVec
	Power           *prometheus.GaugeVec
	SwitchOn        *prometheus.GaugeVec
	SentPackets     *prometheus.CounterVec
	ReadPackets     *prometheus.CounterVec
	SentErrors      *prometheus.CounterVec
	ReadErrors      *prometheus.CounterVec
	LastSuccessRead *prometheus.GaugeVec
	LastFailedRead  *prometheus.GaugeVec
	Connected       *prometheus.GaugeVec
	Connections     *prometheus.CounterVec
	HeartbeatsSent  *prometheus.CounterVec
	HeartbeatsRecv  *prometheus.CounterVec
}

type GlobalMetrics struct {
	TotalScrapes prometheus.Summary
	Error        prometheus.Gauge
}
