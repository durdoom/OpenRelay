// Package metrics aggregates process counters exposed through /stats.
// Values are aggregate-only: /stats never exposes device details.
package metrics

import (
	"runtime"
	"sync/atomic"
	"time"

	"openrelay/internal/version"
)

// Metrics holds atomic counters safe for concurrent use.
type Metrics struct {
	startedAt time.Time

	hostsOnline       atomic.Int64
	controllersOnline atomic.Int64
	hellosTotal       atomic.Int64
	relayedTotal      atomic.Int64
	relayErrorsTotal  atomic.Int64
}

// New creates an empty metrics set anchored at the current time.
func New() *Metrics { return &Metrics{startedAt: time.Now()} }

// HostOnline adjusts the connected-hosts gauge by delta.
func (m *Metrics) HostOnline(delta int64) { m.hostsOnline.Add(delta) }

// ControllerOnline adjusts the connected-controllers gauge by delta.
func (m *Metrics) ControllerOnline(delta int64) { m.controllersOnline.Add(delta) }

// Hello counts an accepted hello handshake.
func (m *Metrics) Hello() { m.hellosTotal.Add(1) }

// Relayed counts a successfully relayed envelope.
func (m *Metrics) Relayed() { m.relayedTotal.Add(1) }

// RelayError counts a failed relay attempt (offline peer, write error, ...).
func (m *Metrics) RelayError() { m.relayErrorsTotal.Add(1) }

// Connections is the per-role online gauge.
type Connections struct {
	Hosts       int64 `json:"hosts"`
	Controllers int64 `json:"controllers"`
}

// Messages carries cumulative signaling counters.
type Messages struct {
	HelloTotal       int64 `json:"hello_total"`
	RelayedTotal     int64 `json:"relayed_total"`
	RelayErrorsTotal int64 `json:"relay_errors_total"`
}

// Snapshot is the JSON shape served by /stats.
type Snapshot struct {
	Version       string      `json:"version"`
	GoVersion     string      `json:"go_version"`
	UptimeSeconds int64       `json:"uptime_seconds"`
	Connections   Connections `json:"connections"`
	Messages      Messages    `json:"messages"`
}

// Snapshot returns the current aggregate values.
func (m *Metrics) Snapshot() Snapshot {
	return Snapshot{
		Version:       version.String(),
		GoVersion:     runtime.Version(),
		UptimeSeconds: int64(time.Since(m.startedAt).Seconds()),
		Connections: Connections{
			Hosts:       m.hostsOnline.Load(),
			Controllers: m.controllersOnline.Load(),
		},
		Messages: Messages{
			HelloTotal:       m.hellosTotal.Load(),
			RelayedTotal:     m.relayedTotal.Load(),
			RelayErrorsTotal: m.relayErrorsTotal.Load(),
		},
	}
}
