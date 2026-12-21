package audience

import (
	"testing"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/navlistener/internal/config"
	"github.com/ptudor/navlistener/internal/identity"
	"github.com/ptudor/navlistener/internal/ingest"
)

func contextFor(mode identity.AggregateUse, metadata identity.StationMetadata) identity.ObserverContext {
	c := identity.NewPrivateContext("board-observer", identity.CredentialToken)
	c.OrganizationID = "institution-c"
	c.Publication.AggregateUse = mode
	c.Publication.StationMetadata = metadata
	c.Publication.Revision = "policy-7"
	return c
}

func TestProjectPublicFailsClosedAndDoesNotMutateInput(t *testing.T) {
	rf := &ingest.RawFrame{Source: "private", Recv: time.Now(), RF: &ingest.RawRF{}}
	if got, ok := ProjectPublic(rf); ok || got != nil {
		t.Fatalf("private frame projected: %#v", got)
	}
	if rf.RF == nil || rf.Source != "private" {
		t.Fatal("projection mutated private input")
	}

	legacy := &ingest.RawFrame{Source: "legacy", Recv: time.Now()}
	if _, ok := ProjectPublic(legacy); ok {
		t.Fatal("zero/legacy context projected publicly")
	}
}

func TestRFDiagnosticsRemainPrivate(t *testing.T) {
	f := &ingest.RawFrame{Observer: contextFor(identity.AggregatePublicAttributed, identity.MetadataFull),
		MsgType: ingest.TelemJammingStats, Bytes: []byte{2, 0x51, 0}, RF: &ingest.RawRF{}}
	if public, ok := ProjectPublic(f); ok || public != nil {
		t.Fatal("RF diagnostic bytes projected publicly")
	}
}

func TestProjectPublicAnonymousContributesWithoutStationEvidence(t *testing.T) {
	in := &ingest.RawFrame{
		Source: "hardware-id", Recv: time.Now(), GnssID: gnss.GPS, SvID: 5,
		Observer: contextFor(identity.AggregatePublicAnonymous, identity.MetadataNone),
		Obs:      &ingest.RawObs{PrM: 20_000_000}, RF: &ingest.RawRF{},
	}
	out, ok := ProjectPublic(in)
	if !ok {
		t.Fatal("anonymous public frame rejected")
	}
	if out.Source != AnonymousPublicSource || out.Obs != nil || out.RF != nil {
		t.Fatalf("anonymous projection leaks station evidence: %+v", out)
	}
	if in.Source != "hardware-id" || in.Obs == nil || in.RF == nil {
		t.Fatal("projection mutated authenticated input")
	}
}

func TestProjectPublicAttributedKeepsGeometryButNotRF(t *testing.T) {
	in := &ingest.RawFrame{
		Source: "presented-name", Recv: time.Now(),
		Observer: contextFor(identity.AggregatePublicAttributed, identity.MetadataCoarse),
		Obs:      &ingest.RawObs{PrM: 20_000_000}, RF: &ingest.RawRF{},
	}
	out, ok := ProjectPublic(in)
	if !ok {
		t.Fatal("attributed public frame rejected")
	}
	if out.Source != "board-observer" || out.Obs == nil || out.RF != nil {
		t.Fatalf("attributed projection wrong: %+v", out)
	}
}

// A Septentrio ReceiverStatus is RF telemetry like any other: the public projection
// carries none of it, whatever the station's attribution, and leaves the input whole.
func TestProjectPublicDropsReceiverStatus(t *testing.T) {
	gain := 40
	in := &ingest.RawFrame{
		Source: "presented-name", Recv: time.Now(), MsgType: ingest.SBFReceiverStatusBlock,
		Observer: contextFor(identity.AggregatePublicAttributed, identity.MetadataFull),
		RF: &ingest.RawRF{Status: &ingest.SBFReceiverStatus{UptimeS: 9,
			FrontEnds: []ingest.SBFFrontEnd{{ID: 0, Locked: true, GainDB: &gain}}}},
	}
	out, ok := ProjectPublic(in)
	if !ok {
		t.Fatal("attributed public frame rejected")
	}
	if out.RF != nil {
		t.Fatalf("public projection carries receiver status: %+v", out.RF)
	}
	if in.RF == nil || in.RF.Status == nil || len(in.RF.Status.FrontEnds) != 1 {
		t.Fatal("projection mutated authenticated input")
	}
}

func TestPublicViewsStripReceiverBodies(t *testing.T) {
	c := contextFor(identity.AggregatePublicAttributed, identity.MetadataFull)
	c.Publication.EventVisibility = identity.EventsPublic
	for _, msg := range []int{ingest.SBFRFStatusBlock, ingest.SBFReceiverStatusBlock, ingest.SBFPVTGeodeticBlock, ingest.TelemReceptionData} {
		f := &ingest.RawFrame{Source: c.ObserverID, Observer: c, MsgType: msg, Bytes: []byte{1, 2, 3}}
		if msg == ingest.TelemReceptionData {
			f.RF = &ingest.RawRF{Sats: []ingest.SatCN0{{Cn0: 41}}}
		} else {
			f.SBFHeader = make([]byte, 8)
		}
		for _, project := range []func(*ingest.RawFrame) (*ingest.RawFrame, bool){ProjectPublic, ProjectPublicEvents} {
			if out, ok := project(f); ok && (out.Bytes != nil || out.SBFHeader != nil || out.RF != nil) {
				t.Fatalf("public view retained receiver body for %d", msg)
			}
			if len(f.Bytes) != 3 {
				t.Fatal("lost private evidence")
			}
		}
	}
}

func TestProjectPublicEventsIsIndependentlyGatedAndRedacted(t *testing.T) {
	in := &ingest.RawFrame{
		Source: "hardware-id", Recv: time.Now(),
		Observer: contextFor(identity.AggregatePublicAttributed, identity.MetadataFull),
		Obs:      &ingest.RawObs{PrM: 20_000_000},
	}
	if _, ok := ProjectPublicEvents(in); ok {
		t.Fatal("default private event policy entered public detector state")
	}

	in.Observer.Publication.EventVisibility = identity.EventsPublicRedacted
	redacted, ok := ProjectPublicEvents(in)
	if !ok || redacted.Source != AnonymousPublicSource || redacted.Obs != nil {
		t.Fatalf("redacted event projection wrong: %+v, %v", redacted, ok)
	}

	in.Observer.Publication.EventVisibility = identity.EventsPublic
	public, ok := ProjectPublicEvents(in)
	if !ok || public.Source != "board-observer" || public.Obs == nil {
		t.Fatalf("public event projection wrong: %+v, %v", public, ok)
	}
}

func TestProjectPublicHonorsSignalAllowList(t *testing.T) {
	c := contextFor(identity.AggregatePublicAnonymous, identity.MetadataNone)
	c.Publication.Signals = []identity.Signal{{GnssID: int(gnss.Galileo), SigID: 0}}
	if _, ok := ProjectPublic(&ingest.RawFrame{Source: "obs", Observer: c, GnssID: gnss.GPS, SigID: 0}); ok {
		t.Fatal("disallowed GPS signal entered public state")
	}
	if _, ok := ProjectPublic(&ingest.RawFrame{Source: "obs", Observer: c, GnssID: gnss.Galileo, SigID: 0}); !ok {
		t.Fatal("allowed Galileo signal rejected")
	}
	// Real receivers deliver Galileo E1-B I/NAV pages tagged sigId 1; the
	// documented "2:0" grant must admit them, and the projected frame keeps
	// its raw sigId (the per-SV feed keys are not canonicalized).
	out, ok := ProjectPublic(&ingest.RawFrame{Source: "obs", Observer: c, GnssID: gnss.Galileo, SigID: 1})
	if !ok {
		t.Fatal("Galileo E1-B frame (raw sigId 1) refused under the 2:0 public grant")
	}
	if out.SigID != 1 {
		t.Fatalf("projected sigId = %d, want the raw 1 preserved", out.SigID)
	}
	if _, ok := ProjectPublic(&ingest.RawFrame{Source: "obs", Observer: c, GnssID: gnss.Galileo, SigID: 3}); ok {
		t.Fatal("E5a F/NAV (sigId 3) entered public state under a 2:0-only grant")
	}
	// The declared-capability narrowing uses the same canonical comparison.
	c.DeclaredCapabilities = []identity.Signal{{GnssID: int(gnss.Galileo), SigID: 1}, {GnssID: int(gnss.GPS), SigID: 0}}
	out, ok = ProjectPublic(&ingest.RawFrame{Source: "obs", Observer: c, GnssID: gnss.Galileo, SigID: 1})
	if !ok || len(out.Observer.DeclaredCapabilities) != 1 || out.Observer.DeclaredCapabilities[0] != (identity.Signal{GnssID: 2, SigID: 0}) {
		t.Fatalf("public declared capabilities = %+v, want only the canonical Galileo 2:0", out.Observer.DeclaredCapabilities)
	}
}

func TestPublicSourcesExposeOnlyAttributedPresentation(t *testing.T) {
	private := config.Source{Name: "private", Remark: "secret site"}
	coarse := config.Source{Name: "coarse", Remark: "exact rooftop", ObserverContext: contextFor(identity.AggregatePublicAttributed, identity.MetadataCoarse)}
	full := config.Source{Name: "full", Remark: "approved site", ObserverContext: contextFor(identity.AggregatePublicAttributed, identity.MetadataFull)}
	anon := config.Source{Name: "anon", ObserverContext: contextFor(identity.AggregatePublicAnonymous, identity.MetadataNone)}

	got := PublicSources([]config.Source{private, coarse, full, anon})
	if len(got) != 2 {
		t.Fatalf("got %d public sources, want 2: %+v", len(got), got)
	}
	if got[0].Remark != "" || got[1].Remark != "approved site" {
		t.Fatalf("remark redaction wrong: %+v", got)
	}
}

func TestBoardDetailsNeverProjectPublic(t *testing.T) {
	for _, mode := range []identity.AggregateUse{identity.AggregatePublicAttributed, identity.AggregatePublicAnonymous} {
		f := &ingest.RawFrame{Source: "board", Observer: contextFor(mode, identity.MetadataFull), Details: &ingest.ObserverDetails{}}
		if _, ok := ProjectPublic(f); ok {
			t.Fatal("board leaked publicly")
		}
		if _, ok := ProjectPublicEvents(f); ok {
			t.Fatal("board influenced public events")
		}
	}
}

// TestProjectPublicNeverCarriesReceiverSolution: the receiver's own position, clock
// and status are private station telemetry under every publication policy,
// including public events, like RF.
func TestProjectPublicNeverCarriesReceiverSolution(t *testing.T) {
	for _, use := range []identity.AggregateUse{identity.AggregatePublicAnonymous, identity.AggregatePublicAttributed} {
		in := &ingest.RawFrame{Source: "station", Recv: time.Now(), MsgType: ingest.TelemReceiverSolution,
			Observer: contextFor(use, identity.MetadataCoarse),
			Solution: &ingest.ReceiverSolution{PVT: &ingest.SolutionPVT{LatE7: 374219000, LonE7: -1220841000}}}
		if out, ok := ProjectPublic(in); ok && out.Solution != nil {
			t.Fatalf("%s: public projection carries the receiver solution", use)
		}
		if out, ok := ProjectPublicEvents(in); ok && out.Solution != nil {
			t.Fatalf("%s: public event projection carries the receiver solution", use)
		}
		if in.Solution == nil {
			t.Fatal("projection mutated authenticated input")
		}
	}
}

func TestSBFStationSkyRequiresUnrestrictedAttribution(t *testing.T) {
	for _, block := range []int{ingest.SBFMeasEpochBlock, ingest.SBFSatVisibilityBlock} {
		f := &ingest.RawFrame{MsgType: block, SBFHeader: make([]byte, 8), Observer: contextFor(identity.AggregatePublicAnonymous, identity.MetadataNone)}
		if _, ok := ProjectPublic(f); ok {
			t.Fatal("anonymous receiver sky escaped")
		}
		f.Observer = contextFor(identity.AggregatePublicAttributed, identity.MetadataFull)
		if _, ok := ProjectPublic(f); !ok {
			t.Fatal("attributed sky dropped")
		}
		f.Observer.Publication.Signals = []identity.Signal{{GnssID: 0, SigID: 0}}
		if _, ok := ProjectPublic(f); ok {
			t.Fatal("multi-signal sky escaped restricted grant")
		}
	}
}

func TestRegionalGrants(t *testing.T) {
	for _, tc := range []struct {
		block, size, system, signal int
		sv, source                  byte
	}{
		{4270, 264, 5, ingest.SignalL6D, 181, 1}, {4271, 264, 5, ingest.SignalL6E, 181, 2}, {4093, 52, 7, 0, 191, 15},
	} {
		f := &ingest.RawFrame{MsgType: tc.block, SBFHeader: make([]byte, 8), Bytes: make([]byte, tc.size),
			Observer: contextFor(identity.AggregatePublicAttributed, identity.MetadataFull)}
		f.Bytes[6], f.Bytes[7], f.Bytes[9] = tc.sv, 1, tc.source
		for _, grant := range []identity.Signal{{GnssID: 0, SigID: 0}, {GnssID: tc.system, SigID: tc.signal ^ 1}, {GnssID: tc.system, SigID: tc.signal}} {
			f.Observer.Publication.Signals = []identity.Signal{grant}
			want := grant.GnssID == tc.system && grant.SigID == tc.signal
			if _, ok := ProjectPublic(f); ok != want {
				t.Fatalf("%d grant %+v admitted=%t", tc.block, grant, ok)
			}
		}
		f.Observer = contextFor(identity.AggregatePublicAnonymous, identity.MetadataNone)
		if _, ok := ProjectPublic(f); ok {
			t.Fatal("anonymous regional page escaped")
		}
	}
}
