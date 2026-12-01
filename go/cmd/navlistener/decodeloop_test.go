package main

import (
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ptudor/navlistener/internal/audience"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
	"github.com/ptudor/navlistener/internal/state"
)

func TestSeptentrioMeasurementLastSeen(t *testing.T) {
	// Synthetic CRC-valid MeasEpoch with a primary range and a secondary sub-block.
	block, err := hex.DecodeString("2440c35ebb2f380050d41200fd0801180c00000000000b0140e20100000000000000007a0000000100000000000000000000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	operator, public, events := state.New(1), state.NewProjection(1), state.NewProjection(1)
	frames := make(chan *ingest.RawFrame, 8)
	for _, tc := range []struct {
		id         string
		age        time.Duration
		mode       identity.AggregateUse
		metadata   identity.StationMetadata
		restricted bool
	}{
		{"public-mosaic", 7 * time.Second, identity.AggregatePublicAttributed, identity.MetadataCoarse, false},
		{"public-mosaic", 30 * time.Second, identity.AggregatePublicAttributed, identity.MetadataCoarse, false},
		{"private-mosaic", time.Second, identity.AggregatePrivate, identity.MetadataNone, false},
		{"replayed-mosaic", 90 * time.Second, identity.AggregatePublicAttributed, identity.MetadataCoarse, false},
		{"restricted-mosaic", time.Second, identity.AggregatePublicAttributed, identity.MetadataCoarse, true},
		{"anonymous-mosaic", time.Second, identity.AggregatePublicAnonymous, identity.MetadataNone, false},
	} {
		f := scanOne(t, block, now)
		f.Source, f.Recv, f.RecvLocal, f.RecvStamped = tc.id, now.Add(-tc.age), now, true
		f.Observer = identity.NewPrivateContext(tc.id, identity.CredentialToken)
		f.Observer.Publication.AggregateUse = tc.mode
		f.Observer.Publication.StationMetadata = tc.metadata
		if tc.restricted {
			f.Observer.Publication.Signals = []identity.Signal{{GnssID: 0, SigID: 0}}
		}
		frames <- f
	}
	close(frames)
	var last atomic.Int64
	decodeLoop(frames, operator, public, events, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), &last, nil, nil, nil)
	ages := public.ReceiverLastSeen(now)
	if age, ok := ages["public-mosaic"]; !ok || age != 7 || len(ages) != 1 {
		t.Fatalf("public station ages = %v", ages)
	}
	if _, ok := operator.ReceiverLastSeen(now)["private-mosaic"]; !ok {
		t.Fatal("private measurement missing from operator view")
	}
	// A station whose row says it is reporting is counted as reporting, and stops
	// being counted when its age passes the same five minutes.
	if got := public.FeedGlobal(now).TotalLiveReceivers; got != 1 {
		t.Fatalf("public reporting receivers = %d, want the one measuring station", got)
	}
	if got := operator.FeedGlobal(now).TotalLiveReceivers; got != 4 {
		t.Fatalf("operator reporting receivers = %d, want every station with a current measurement", got)
	}
	if got := public.FeedGlobal(now.Add(6 * time.Minute)).TotalLiveReceivers; got != 0 {
		t.Fatalf("public reporting receivers after six silent minutes = %d", got)
	}
	if len(public.FeedCapabilityReports(now)) != 0 || len(public.FeedStationRF(now)) != 0 {
		t.Fatal("station timestamp created capability or RF evidence")
	}
	if got := public.MonitoringSatellites(now); len(got) != 0 {
		t.Fatalf("ranging measurement counted on coverage map: %+v", got)
	}
	public.Reset()
	if len(public.ReceiverLastSeen(now)) != 0 {
		t.Fatal("measurement survived authorization reset")
	}
}

func TestSeptentrioNavigationCardAndMapUsePermittedPages(t *testing.T) {
	// GALRawINAV blocks for E28. The E1 and E5b pages are word type 2 as a
	// mosaic-G5 sent them; both pass the collector's I/NAV check. The mixed page
	// and the page the receiver failed are synthetic, encoded with Python's
	// binascii.crc_hqx: neither is decoded.
	const e1 = "24405deab70f3400489b1c0f8f096201001100133f850902ae4996610b58685609e02eb0000000d0aaaa0a0070746e9d00000040"
	const mixed = "24408ce9b70f3400000000000000620100310000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	const failed = "2440eb3ab70f3400000000000000620000110000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	const e5b = "2440510bb70f340080e51c0f8f096201001500133f850902ae4996610b58685609e02eb0000000d0aaaa0a001feba7ad000000d0"
	gps := []identity.Signal{{GnssID: 0, SigID: 0}}
	e1only := []identity.Signal{{GnssID: 2, SigID: 1}}
	both := []identity.Signal{{GnssID: 2, SigID: 0}, {GnssID: 2, SigID: 5}}
	now := time.Now()
	op, public, events := state.New(1), state.NewProjection(1), state.NewProjection(1)
	frames := make(chan *ingest.RawFrame, 16)
	for _, tc := range []struct {
		id, wire string
		mode     identity.AggregateUse
		signals  []identity.Signal
		age      time.Duration
	}{
		{"mosaic", e1, identity.AggregatePublicAttributed, nil, 10 * time.Second},
		{"mosaic", mixed, identity.AggregatePublicAttributed, nil, 3 * time.Second},
		{"mosaic", e5b, identity.AggregatePublicAttributed, nil, time.Second},
		{"mosaic", failed, identity.AggregatePublicAttributed, nil, 0},
		{"mosaic", e1, identity.AggregatePublicAttributed, nil, 90 * time.Second},
		{"e1-only", e1, identity.AggregatePublicAttributed, e1only, 0},
		{"e1-only", mixed, identity.AggregatePublicAttributed, e1only, 0},
		{"e1-only", e5b, identity.AggregatePublicAttributed, e1only, 0},
		{"both", mixed, identity.AggregatePublicAttributed, both, 0},
		{"gps-only", e1, identity.AggregatePublicAttributed, gps, 0},
		{"private", e1, identity.AggregatePrivate, nil, 0},
		{"anon", e1, identity.AggregatePublicAnonymous, nil, 0},
	} {
		b, err := hex.DecodeString(tc.wire)
		if err != nil {
			t.Fatal(err)
		}
		f := scanOne(t, b, now)
		f.Source, f.Recv, f.RecvStamped, f.RecvLocal = tc.id, now.Add(-tc.age), true, now
		f.Observer = identity.NewPrivateContext(tc.id, identity.CredentialToken)
		f.Observer.Publication.AggregateUse = tc.mode
		f.Observer.Publication.Signals = tc.signals
		if tc.mode == identity.AggregatePublicAttributed {
			f.Observer.Publication.StationMetadata = identity.MetadataCoarse
		}
		frames <- f
	}
	receptionContext := identity.NewPrivateContext("mosaic", identity.CredentialToken)
	receptionContext.Publication.AggregateUse = identity.AggregatePublicAttributed
	receptionContext.Publication.StationMetadata = identity.MetadataCoarse
	frames <- &ingest.RawFrame{
		Source: "mosaic", Observer: receptionContext, Recv: now, RecvLocal: now, RecvStamped: true,
		RF: &ingest.RawRF{Sats: []ingest.SatCN0{{GnssID: 2, SvID: 28, Cn0: 44, Used: true}}},
	}
	close(frames)
	var last atomic.Int64
	decodeLoop(frames, op, public, events, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), &last, nil, nil, nil)
	caps := public.FeedStationCapabilities(now)
	m := caps["mosaic"]
	// A decoded page is stamped on the collector's clock, as a u-blox frame is.
	if len(caps) != 3 || len(m) != 2 || m[0].Gnss != 2 || m[0].Sig != 0 || m[0].Count != 2 || m[0].LastSeen != now.Unix() || m[1].Sig != 5 || m[1].Count != 1 {
		t.Fatalf("incorrect published navigation counts: %+v", caps)
	}
	for _, id := range []string{"e1-only", "both"} {
		c := caps[id]
		if len(c) != 1 || c[0].Gnss != 2 || c[0].Sig != 0 || c[0].Count != 1 {
			t.Fatalf("grant %s: %+v", id, c)
		}
	}
	if len(op.FeedStationCapabilities(now)["private"]) != 1 {
		t.Fatal("operator lost private page")
	}
	if len(public.FeedStationRF(now)) != 0 {
		t.Fatal("navigation page published RF telemetry")
	}
	sats := public.MonitoringSatellites(now)
	want := []int64{now.Unix(), now.Unix(), now.Add(-time.Second).Unix()}
	if len(sats) != 1 || sats[0].Name != "E28" || !slices.Equal(sats[0].WitnessTimes, want) || sats[0].Position != nil {
		t.Fatalf("coverage from permitted pages = %+v, want E28 times %v", sats, want)
	}
	svs := public.FeedSVs(now)
	e1row, e5row := svs["E28@0"], svs["E28@5"]
	if len(svs) != 2 || e1row.Name != "E28" || e1row.LastSeenS != 0 ||
		e5row.SigID != 5 || e5row.LastSeenS != 0 || e5row.HealthCode != 0 || e5row.IOD != nil {
		t.Fatalf("published per-signal reception: %+v", svs)
	}
	perrecv := e1row.Perrecv["mosaic"]
	if perrecv == nil || perrecv.Cn0DBHz == nil || *perrecv.Cn0DBHz != 44 || perrecv.Used == nil || !*perrecv.Used {
		t.Fatalf("public reception did not reach canonical SV row: %+v", perrecv)
	}
	if g := public.FeedGlobal(now); g.TotalLiveSVs != 1 || g.TotalLiveSignals != 2 {
		t.Fatalf("published navigation counts: %+v", g)
	}
	// One word of an ephemeris is no health, orbit or clock yet.
	if len(public.DecodedSVs(now)) != 0 {
		t.Fatal("a single page created decoded integrity data")
	}
	public.Reset()
	if len(public.FeedStationCapabilities(now)) != 0 || len(public.MonitoringSatellites(now)) != 0 ||
		len(public.FeedSVs(now)) != 0 || public.FeedGlobal(now).TotalLiveSignals != 0 {
		t.Fatal("page evidence survived policy reset")
	}
}

func TestSBFNavigationSignalGrantsApplyToSatelliteFeed(t *testing.T) {
	block, err := hex.DecodeString("24404e31b30f3c0000000000000005010004000000a0148b00041e010000c8000000000000000000000000000000000000000000b605000000006093")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		mode    identity.AggregateUse
		signals []identity.Signal
		want    int
	}{
		{"public-l5", identity.AggregatePublicAttributed, []identity.Signal{{GnssID: 0, SigID: 6}}, 1},
		{"only-l1", identity.AggregatePublicAttributed, []identity.Signal{{GnssID: 0, SigID: 0}}, 0},
		{"private", identity.AggregatePrivate, nil, 0},
		{"anonymous", identity.AggregatePublicAnonymous, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			f := scanOne(t, block, now)
			f.Source, f.Recv, f.RecvStamped, f.RecvLocal = "station", now, true, now
			f.Observer = identity.NewPrivateContext(f.Source, identity.CredentialToken)
			f.Observer.Publication.AggregateUse = tc.mode
			f.Observer.Publication.Signals = tc.signals
			if tc.mode == identity.AggregatePublicAttributed {
				f.Observer.Publication.StationMetadata = identity.MetadataCoarse
			}
			frames := make(chan *ingest.RawFrame, 1)
			frames <- f
			close(frames)
			op, public := state.New(1), state.NewProjection(1)
			var last atomic.Int64
			decodeLoop(frames, op, public, state.NewProjection(1), nil, slog.New(slog.NewTextHandler(io.Discard, nil)), &last, nil, nil, nil)
			if op.FeedSVs(now)["G05@6"].HealthCode != 3 {
				t.Fatal("operator did not decode the L5 health bit")
			}
			if len(public.FeedSVs(now)) != tc.want || public.FeedGlobal(now).TotalLiveSignals != tc.want {
				t.Fatal("satellite row or signal count disagrees with the publication grant")
			}
		})
	}
}

// TestDecodeLoopDrainsAllFramesBeforeClose guards decodeLoop must apply
// every frame a producer sends, including ones sent concurrently right up until
// the frames channel is closed. It no longer has its own shutdown logic (no ctx,
// no drain-until-momentarily-empty) — it simply ranges frames to closure, and the
// owner (run, in main.go) is responsible for closing frames only once every
// producer has confirmed (via ingestWG.Wait()) it will never send again. This
// test plays the producer's part directly: an unbuffered channel means a send
// only returns once decodeLoop has received it, so closing frames right after the
// producer goroutine finishes is exactly the same handoff run() performs, and any
// frame decodeLoop failed to apply would show up as a missing station below.
func TestDecodeLoopDrainsAllFramesBeforeClose(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	live := state.New(1)
	publicLive := state.New(1)
	publicEventsLive := state.New(1)
	frames := make(chan *ingest.RawFrame)

	const n = 50
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		for i := 0; i < n; i++ {
			frames <- &ingest.RawFrame{
				Recv:   time.Now(),
				Source: fmt.Sprintf("st%d", i),
				RF:     &ingest.RawRF{Bands: []ingest.RFBand{{Block: 0, AGC: 100}}},
			}
		}
	}()

	var lastFrame atomic.Int64
	decodeDone := make(chan struct{})
	go func() {
		defer close(decodeDone)
		decodeLoop(frames, live, publicLive, publicEventsLive, nil, log, &lastFrame, nil, nil, nil)
	}()

	select {
	case <-producerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("producer never finished sending — test setup broken")
	}
	close(frames) // safe only because producerDone confirms nothing will send again

	select {
	case <-decodeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("decodeLoop did not return after frames was closed")
	}

	rf := live.FeedStationRF(time.Now())
	if len(rf) != n {
		t.Fatalf("live state has %d stations, want %d — some concurrently-emitted frames were never applied", len(rf), n)
	}
	// the decode funnel must stamp ingest liveness for the /healthz probe.
	if lastFrame.Load() == 0 {
		t.Error("decodeLoop applied frames but never stamped the last-frame liveness signal")
	}
}

func TestDecodeLoopFencesHistoricalReceiptsFromEveryLiveAudience(t *testing.T) {
	for _, kind := range []string{"navigation", "rf", "board"} {
		for _, age := range []string{"fresh", "replay", "unstamped", "future", "queued"} {
			t.Run(kind+"/"+age, func(t *testing.T) {
				now := time.Now()
				c := identity.NewPrivateContext("freshness-observer", identity.CredentialToken)
				c.OrganizationID = "freshness-org"
				c.CollectionIDs = []string{"freshness-fleet"}
				c.Publication.AggregateUse = identity.AggregatePublicAttributed
				c.Publication.StationMetadata = identity.MetadataFull
				c.Publication.EventVisibility = identity.EventsPublic
				f := lifecycleCNAV(10, now, c)
				switch kind {
				case "rf":
					f.Words = nil
					f.RF = &ingest.RawRF{Bands: []ingest.RFBand{{Block: 0, AGC: 100}}}
				case "board":
					f.Words = nil
					f.Details = &ingest.ObserverDetails{UptimeMS: 100}
				}
				switch age {
				case "replay":
					f.Recv = now.Add(-12 * time.Hour)
				case "unstamped":
					f.RecvStamped = false
				case "future":
					f.Recv = now.Add(time.Minute)
				case "queued":
					f.Recv = now.Add(-2 * time.Minute)
					f.RecvLocal = f.Recv
				}
				live, public, events := state.New(1), state.NewProjection(1), state.NewProjection(1)
				registry := audience.NewRegistry(1, nil)
				frames := make(chan *ingest.RawFrame, 1)
				frames <- f
				close(frames)
				var last atomic.Int64
				decodeLoop(frames, live, public, events, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), &last, registry, nil, nil)
				if age == "fresh" {
					if last.Load() == 0 || len(registry.Views()) != 2 {
						t.Fatal("fresh receipt did not reach private projections or liveness")
					}
					return
				}
				if last.Load() != 0 || len(registry.Views()) != 0 {
					t.Fatal("historical receipt refreshed liveness or created private projection")
				}
				for _, s := range []*state.Store{live, public, events} {
					if len(s.MonitoringSatellites(now)) != 0 || len(s.FeedStationRF(now)) != 0 || len(s.FeedStationBoards(now)) != 0 {
						t.Fatal("historical receipt contaminated live state")
					}
				}
			})
		}
	}
}
