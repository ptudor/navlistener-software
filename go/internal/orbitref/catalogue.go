package orbitref

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/ptudor/gnss"
)

const Source = "BKG merged broadcast navigation"
const streamSource = "BKG stream-derived broadcast navigation"
const mergedProduct = "BRDC00WRD_R"
const streamProduct = "BRDC00WRD_S"
const sourceRoot = "https://igs.bkg.bund.de/root_ftp/IGS/BRDC"
const maxDownload = 8 << 20
const maxExpanded = 64 << 20

type Satellite struct {
	Source   string      `json:"-"` // provenance of the exact orbit used in a comparison
	Name     string      `json:"name"`
	GNSS     int         `json:"gnssid"`
	Epoch    time.Time   `json:"orbit_epoch"`
	Position *[3]float64 `json:"ecef_m,omitempty"`
	// Extrapolated marks a position propagated past its orbit's fit window
	// while downloads are delayed.
	Extrapolated bool `json:"extrapolated,omitempty"`
}

type Snapshot struct {
	Product     string      `json:"product,omitempty"`
	GeneratedAt *time.Time  `json:"generated_at,omitempty"`
	SourceDay   string      `json:"source_day,omitempty"`
	Source      string      `json:"source"`
	Status      string      `json:"status"` // unavailable, current, delayed
	FetchedAt   *time.Time  `json:"fetched_at,omitempty"`
	Satellites  []Satellite `json:"satellites"`
}

type diskCatalogue struct {
	Product     string           `json:"product,omitempty"`
	GeneratedAt *time.Time       `json:"generated_at,omitempty"`
	SourceDay   string           `json:"source_day,omitempty"`
	Orbits      map[string]orbit `json:"orbits"`
	FetchedAt   time.Time        `json:"fetched_at"`
}

// Catalogue retains the expected roster independently of receiver liveness.
// Losing an orbit drops its coordinates, not its identity. It can therefore
// never turn a missing satellite into apparent complete monitoring.
type Catalogue struct {
	mu        sync.RWMutex
	data      diskCatalogue
	client    *http.Client
	root      string
	cachePath string
	leaps     int
}

func New(cachePath string, leapSeconds int) *Catalogue {
	if leapSeconds == 0 {
		leapSeconds = 18
	}
	return &Catalogue{data: diskCatalogue{Orbits: map[string]orbit{}}, client: &http.Client{Timeout: 45 * time.Second}, root: sourceRoot, cachePath: cachePath, leaps: leapSeconds}
}

func (c *Catalogue) fetch(ctx context.Context, day, now time.Time) error {
	return c.fetchProduct(ctx, mergedProduct, day, now)
}

func (c *Catalogue) fetchProduct(ctx context.Context, product string, day, now time.Time) error {
	y, d := day.UTC().Year(), day.UTC().YearDay()
	u := fmt.Sprintf("%s/%d/%03d/%s_%d%03d0000_01D_MN.rnx.gz", c.root, y, d, product, y, d)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "NavListen-orbit-map/1.0")
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%s %04d-%03d: %w", product, y, d, errNotPublished)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %04d-%03d HTTP %d", product, y, d, resp.StatusCode)
	}
	compressed := &io.LimitedReader{R: resp.Body, N: maxDownload + 1}
	zr, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	defer zr.Close()
	expanded := &io.LimitedReader{R: zr, N: maxExpanded + 1}
	var generated *time.Time
	if product == streamProduct {
		generated = new(time.Time)
	}
	orbits, err := parseNavigation(expanded, c.leaps, generated)
	if err != nil {
		return err
	}
	if compressed.N <= 0 || expanded.N <= 0 {
		return fmt.Errorf("orbit reference exceeds size limit")
	}
	today := day.UTC().Format(time.DateOnly) == now.UTC().Format(time.DateOnly)
	if generated != nil && (generated.Format(time.DateOnly) != day.UTC().Format(time.DateOnly) ||
		(today && !referenceCurrent(*generated, now))) {
		return fmt.Errorf("stream generation time outside requested day or freshness window: %s", generated.UTC())
	}
	for _, o := range orbits {
		if o.Epoch.After(now.Add(2*time.Hour)) || o.Epoch.Before(day.UTC().Truncate(24*time.Hour).Add(-24*time.Hour)) {
			return fmt.Errorf("orbit reference epoch outside requested day")
		}
	}
	c.mu.Lock()
	for name, o := range orbits {
		series := c.data.Orbits[name]
		series.add(o.orbitRecord)
		for _, prior := range o.Previous {
			if !prior.Epoch.Before(day.UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)) {
				series.add(prior)
			}
		}
		c.data.Orbits[name] = series
	}
	// A roster bootstrap can supply geometry across midnight but cannot
	// refresh the current daily product or replace its success timestamp.
	if today {
		c.data.Product = product
		c.data.GeneratedAt = generated
		c.data.FetchedAt = now
		c.data.SourceDay = day.UTC().Format(time.DateOnly)
	}
	c.mu.Unlock()
	return c.save()
}

func (c *Catalogue) Snapshot(now time.Time) Snapshot {
	c.mu.RLock()
	data := c.data
	orbits := make([]orbitRecord, 0, len(data.Orbits))
	for _, o := range data.Orbits {
		orbits = append(orbits, o.candidate(now))
	}
	c.mu.RUnlock()
	s := Snapshot{Source: Source, Status: "unavailable", Satellites: []Satellite{}}
	if len(orbits) > 0 {
		s.Status = "delayed"
	}
	if !data.FetchedAt.IsZero() {
		at := data.FetchedAt
		s.FetchedAt = &at
		s.SourceDay = data.SourceDay
		s.Product = data.Product
		if data.GeneratedAt != nil {
			generated := *data.GeneratedAt
			s.GeneratedAt = &generated
			s.Source = streamSource
		}
		if data.current(now) {
			s.Status = "current"
		}
	}
	// A delayed reference keeps placing satellites from their last orbits so an
	// upstream outage does not erase known gaps from the map. A current
	// reference never extrapolates: an orbit it has stopped refreshing belongs
	// to a satellite whose geometry is genuinely unknown.
	coast := s.Status == "delayed"
	sort.Slice(orbits, func(i, j int) bool { return orbits[i].Name < orbits[j].Name })
	for _, o := range orbits {
		sv := Satellite{Name: o.Name, GNSS: int(o.GNSS), Epoch: o.Epoch}
		p, ok := o.position(now)
		if !ok && coast {
			p, ok = o.extrapolate(now)
			sv.Extrapolated = ok
		}
		if ok {
			sv.Position = &[3]float64{p.X, p.Y, p.Z}
		}
		s.Satellites = append(s.Satellites, sv)
	}
	return s
}

// CurrentPosition evaluates one independently downloaded broadcast orbit at
// the exact epoch of a collector position. It deliberately refuses delayed
// references and coasted geometry: the map may keep using those coordinates
// for continuity, but an integrity alarm must never compare live data with a
// stale external orbit. now determines reference freshness; at is the position
// epoch and is returned only when the reference orbit's own fit window covers
// it.
func (c *Catalogue) CurrentPosition(name string, now, at time.Time) (Satellite, bool) {
	c.mu.RLock()
	current := c.data.current(now)
	series, ok := c.data.Orbits[name]
	o := series.candidate(at)
	c.mu.RUnlock()
	if !ok || at.IsZero() || at.After(now) || !current {
		return Satellite{}, false
	}
	p, ok := o.position(at)
	if !ok {
		return Satellite{}, false
	}
	source := Source
	if o.Stream {
		source = streamSource
	}
	return Satellite{
		Source: source, Name: name, GNSS: int(o.GNSS), Epoch: o.Epoch,
		Position: &[3]float64{p.X, p.Y, p.Z},
	}, true
}

func (d *diskCatalogue) current(now time.Time) bool {
	return referenceCurrent(d.FetchedAt, now) && (d.Product != streamProduct ||
		(d.GeneratedAt != nil && referenceCurrent(*d.GeneratedAt, now)))
}

func referenceCurrent(fetchedAt, now time.Time) bool {
	age := now.Sub(fetchedAt)
	return !fetchedAt.IsZero() && age >= 0 && age <= 35*time.Minute &&
		fetchedAt.UTC().Truncate(24*time.Hour).Equal(now.UTC().Truncate(24*time.Hour))
}

func (c *Catalogue) load() error {
	if c.cachePath == "" {
		return nil
	}
	f, err := os.Open(c.cachePath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	const maxCache = 16 << 20 // bounded histories for the full supported roster
	raw, err := io.ReadAll(io.LimitReader(f, maxCache+1))
	if err != nil {
		return err
	}
	if len(raw) > maxCache {
		return fmt.Errorf("orbit cache exceeds size limit")
	}
	var data diskCatalogue
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	if len(data.Orbits) > rosterLimit() || data.FetchedAt.After(time.Now().Add(time.Minute)) {
		return fmt.Errorf("invalid orbit cache")
	}
	// Before source_day was recorded, the previous day's download could
	// write fetched_at. Keep the roster but wait for a verified refresh.
	if data.SourceDay == "" {
		data.FetchedAt = time.Time{}
	} else if data.FetchedAt.IsZero() || data.SourceDay != data.FetchedAt.UTC().Format(time.DateOnly) {
		return fmt.Errorf("invalid orbit cache source day")
	}
	switch data.Product {
	case "", mergedProduct:
		// Before stream support every timestamped cache came from the merged file.
		if data.SourceDay != "" {
			data.Product = mergedProduct
		}
		if data.GeneratedAt != nil {
			return fmt.Errorf("unexpected stream generation time")
		}
	case streamProduct:
		if data.GeneratedAt == nil || !referenceCurrent(*data.GeneratedAt, data.FetchedAt) {
			return fmt.Errorf("invalid cached stream generation time")
		}
	default:
		return fmt.Errorf("invalid cached orbit product")
	}
	for name, o := range data.Orbits {
		if err := validateCached(name, &o.orbitRecord); err != nil {
			return err
		}
		if len(o.Previous) >= maxCandidates {
			return fmt.Errorf("too many cached orbit epochs")
		}
		last := o.Epoch
		for i := range o.Previous {
			prior := &o.Previous[i]
			if !prior.Epoch.Before(last) {
				return fmt.Errorf("invalid cached orbit order")
			}
			if err := validateCached(name, prior); err != nil {
				return err
			}
			last = prior.Epoch
		}
		data.Orbits[name] = o
	}
	if data.Orbits == nil {
		data.Orbits = map[string]orbit{}
	}
	c.mu.Lock()
	c.data = data
	c.mu.Unlock()
	return nil
}

func validateCached(name string, o *orbitRecord) error {
	g, n, ok := satelliteID(name)
	if !ok || name != o.Name || g != o.GNSS {
		return fmt.Errorf("invalid cached satellite")
	}
	if g == gnss.GLONASS {
		// Legacy caches stored the slot only in the outer name.
		if o.GLO.Slot == 0 {
			o.GLO.Slot = n
		}
		if o.GLO.Slot != n {
			return fmt.Errorf("invalid cached GLONASS slot")
		}
	} else if o.Kepler.ID != g || o.Kepler.SVID != n {
		return fmt.Errorf("invalid cached Kepler identity")
	}
	if _, ok := o.position(o.Epoch); !ok {
		return fmt.Errorf("invalid cached orbit")
	}
	return nil
}

func (c *Catalogue) save() error {
	if c.cachePath == "" {
		return nil
	}
	c.mu.RLock()
	b, err := json.Marshal(c.data)
	c.mu.RUnlock()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(c.cachePath), ".orbit-cache-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), c.cachePath)
}
