package main

import (
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/ptudor/navlistener/internal/ingest"
)

// Use one bucket per UTC second. Multiple reports share the highest severity.
// A gap contributes no seconds, even for a receiver polled only twice a minute.
var interferenceStates = []string{"clear", "canceled", "warning", "unmitigated", "critical"}

type rfSecond struct {
	second   int64
	severity int
	closed   bool
}

type networkSample struct {
	at      time.Time
	session string
	uptime  uint64
	values  map[string]uint64
	budget  *ingest.SpoolBudget
}

type bootSample struct {
	at      time.Time
	session string
}

var diagnostics = struct {
	sync.Mutex
	rf      map[string]rfSecond
	network map[string]networkSample
	boots   map[string]bootSample
}{rf: make(map[string]rfSecond), network: make(map[string]networkSample), boots: make(map[string]bootSample)}

var stationResets = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "navlistener_station_resets_total",
	Help: "Changes of ESP32 boot session between live board reports by reported reset cause.",
}, []string{"station", "cause"})

// Only tag 31 establishes ESP boot semantics. A portable feeder can replay
// several disk sessions, and a collector restart has no previous observation.
func recordBoot(f *ingest.RawFrame) {
	at := f.ObservationTime()
	if f.Session == "" || at.IsZero() {
		return
	}
	diagnostics.Lock()
	defer diagnostics.Unlock()
	prev, known := diagnostics.boots[f.Source]
	if !at.After(prev.at) {
		return
	}
	diagnostics.boots[f.Source] = bootSample{at, f.Session}
	if !known {
		for _, cause := range []string{"power_on", "brownout", "power_glitch", "software", "panic", "watchdog", "cpu_lockup", "other"} {
			stationResets.WithLabelValues(f.Source, cause)
		}
		return
	}
	if prev.session == f.Session {
		return
	}
	cause := f.Details.Boot.ResetReason
	switch cause {
	case "power_on", "brownout", "power_glitch", "software", "panic", "cpu_lockup":
	case "watchdog", "interrupt_watchdog", "task_watchdog":
		cause = "watchdog"
	default:
		cause = "other"
	}
	stationResets.WithLabelValues(f.Source, cause).Inc()
}

func recordRFSecond(f *ingest.RawFrame, state string) {
	at := f.ObservationTime()
	if at.IsZero() {
		return
	}
	rank := -1
	for i, value := range interferenceStates {
		if value == state {
			rank = i
			break
		}
	}
	if rank < 0 {
		return
	}
	diagnostics.Lock()
	defer diagnostics.Unlock()
	prev, ok := diagnostics.rf[f.Source]
	if !ok {
		for _, v := range interferenceStates {
			receiverReports.WithLabelValues(f.Source, "observed_second", v)
			receiverReports.WithLabelValues(f.Source, "transition", v)
		}
	} else if at.Unix() < prev.second {
		return
	} else if at.Unix() == prev.second {
		if prev.closed {
			return
		}
		rank = max(rank, prev.severity)
	} else if !prev.closed {
		receiverReports.WithLabelValues(f.Source, "observed_second", interferenceStates[prev.severity]).Inc()
	}
	diagnostics.rf[f.Source] = rfSecond{second: at.Unix(), severity: rank}
}

// Finish a sparse or stopped stream without waiting for its next poll.
func flushRFSeconds(now time.Time) {
	diagnostics.Lock()
	defer diagnostics.Unlock()
	for station, prev := range diagnostics.rf {
		if !prev.closed && prev.second < now.Unix()-1 {
			receiverReports.WithLabelValues(station, "observed_second", interferenceStates[prev.severity]).Inc()
			prev.closed = true
			diagnostics.rf[station] = prev
		}
	}
}

var networkEvents = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "navlistener_station_network_events_total",
	Help: "Increments between board network reports in the same boot, recorded when observed by the collector.",
}, []string{"station", "kind"})

// Board counters survive a transport outage. Keep the baseline across gaps,
// never across a boot or a collector restart. Only allow known wire names.
var networkKeys = []string{"wifi_disconnects", "wifi_associations", "ethernet_link_downs", "ip_losses", "connect_attempts", "collector_connections", "collector_disconnects", "dns_failures", "tcp_failures", "tls_failures", "handshake_failures", "read_failures", "write_failures", "ack_stalls"}

func recordNetwork(f *ingest.RawFrame, put func(string, int64), flag func(string, bool), emit func(string, int, float64)) {
	d, n := f.Details, f.Details.Network
	at := f.ObservationTime()
	put("network_time", at.Unix())
	put("network_uptime_s", int64(d.UptimeMS/1000))
	iface := func(name string) int64 {
		return map[string]int64{"wifi": 1, "ethernet": 2, "tunnel": 3, "other": 4}[name]
	}
	put("route", iface(n.DefaultInterface))
	if n.Collector.Connected {
		put("socket", iface(n.Collector.Interface))
	}
	flag("reported_connected", n.Collector.Connected)
	flag("via_tunnel", n.Collector.ViaTunnel)
	put("max_ack_gap_ms", int64(n.Collector.MaxACKGap))
	put("connect_ms", int64(n.Collector.ConnectMS))
	if n.WiFi.Configured {
		flag("wifi_associated", n.WiFi.Associated)
		flag("wifi_ip", n.WiFi.HasIP)
	}
	if w := n.WiFi; w.Associated {
		if w.RSSI != nil {
			put("wifi_rssi", int64(*w.RSSI))
		}
		if w.Channel != nil {
			put("wifi_channel", int64(*w.Channel))
		}
		if w.BSSID != nil {
			// Numeric correlation code. Never put a BSSID, IP, SSID or
			// unbounded access point label on a Prometheus time series.
			digest := sha256.Sum256([]byte(*w.BSSID))
			put("wifi_ap", int64(binary.BigEndian.Uint32(digest[:])))
		}
	}
	if reason := n.WiFi.DisconnectReason; reason != nil {
		put("wifi_reason", int64(*reason))
	}
	if e := n.Ethernet; e.Present {
		flag("ethernet_link", e.LinkUp)
		if e.LinkUp && e.Speed != nil {
			put("ethernet_mbps", int64(*e.Speed))
		}
		if e.LinkUp && e.Duplex != nil {
			flag("ethernet_full", *e.Duplex == "full")
		}
	}
	values := map[string]uint64{"drops": n.SpoolDropped}
	for _, key := range networkKeys {
		if v, ok := n.Counters[key]; ok {
			values[key] = uint64(v)
		}
	}
	diagnostics.Lock()
	defer diagnostics.Unlock()
	prev := diagnostics.network[f.Source]
	if !at.After(prev.at) {
		return
	}
	sameBoot := f.Session != "" && prev.session == f.Session && d.UptimeMS > prev.uptime
	if b := n.Budget; b != nil {
		put("queue_peak", int64(b.PeakFrames))
		put("queue_records", int64(b.Queued))
		put("queue_capacity", int64(b.Frames))
		emit("peak_fraction", 0, max(float64(b.PeakBytes)/float64(b.Capacity), float64(b.PeakFrames)/float64(b.Frames)))
		emit("queue_fraction", 0, max(float64(b.Used)/float64(b.Capacity), float64(b.Queued)/float64(b.Frames)))
		// Ingress excludes framing and retransmissions. Both limits matter.
		if old := prev.budget; sameBoot && old != nil && b.BytesIn > old.BytesIn && b.RecordsIn > old.RecordsIn {
			seconds := float64(d.UptimeMS-prev.uptime) / 1000
			bytesPerSecond := float64(b.BytesIn-old.BytesIn) / seconds
			recordsPerSecond := float64(b.RecordsIn-old.RecordsIn) / seconds
			emit("ingress_bps", 0, bytesPerSecond)
			emit("reserve_s", 0, min(float64(b.Capacity-b.Used)/bytesPerSecond, float64(b.Frames-b.Queued)/recordsPerSecond))
		}
	} else {
		put("queue_peak", int64(n.SpoolHighWater))
		put("queue_records", int64(n.SpoolRecords))
	}
	for key, v := range values {
		emit("net_"+key, 0, float64(v))
		c := networkEvents.WithLabelValues(f.Source, key)
		if before, ok := prev.values[key]; ok && sameBoot && v >= before {
			c.Add(float64(v - before))
		}
	}
	diagnostics.network[f.Source] = networkSample{at, f.Session, d.UptimeMS, values, n.Budget}
}
