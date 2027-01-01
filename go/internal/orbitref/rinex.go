// Package orbitref supplies independent geometry for the monitoring map and the
// alarm-only gross-error orbit comparison. Reference orbits are never ingested
// as receiver observations, and delayed/coasted positions remain map-only.
package orbitref

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ptudor/gnss"
	"github.com/ptudor/gnss/glonass"
	"github.com/ptudor/gnss/gnsstime"
	"github.com/ptudor/gnss/kepler"
)

// RINEX 3 navigation layouts: reference/RINEX-3.05, Appendix A. GPS,
// Galileo and QZSS week numbers use the GPS origin; BeiDou uses the BDT origin.
// Epochs are constellation time except GLONASS, whose record epoch is UTC.
type orbitRecord struct {
	Name   string
	Stream bool `json:"stream,omitempty"` // BKG stream product, retained across mixed-source refreshes
	GNSS   gnss.GNSSID
	Epoch  time.Time // absolute UTC toe/tb, not the clock epoch
	Kepler kepler.Ephemeris
	GLO    glonass.Ephemeris
}

// Keep the newest record in the original cache fields. The descending
// history spans the two-hour future allowance and the collector's two-minute
// comparison lookback even with a new broadcast every few minutes.
const maxCandidates = 64

type orbit struct {
	orbitRecord
	Previous []orbitRecord `json:"previous,omitempty"`
}

// For the same epoch, prefer the merged record and break further ties by
// canonical encoding. Neither arrival order nor download boundaries matter.
func preferRecord(a, b orbitRecord) bool {
	if a.Stream != b.Stream {
		return !a.Stream
	}
	if a == b {
		return false
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Compare(x, y) < 0
}

// add runs on the parser's private roster or under the catalogue write lock.
func (o *orbit) add(next orbitRecord) {
	if o.Name == "" {
		o.orbitRecord = next
		return
	}
	if next.Epoch.Equal(o.Epoch) {
		if preferRecord(next, o.orbitRecord) {
			o.orbitRecord = next
		}
		return
	}
	if next.Epoch.After(o.Epoch) {
		o.orbitRecord, next = next, o.orbitRecord
	}
	i := sort.Search(len(o.Previous), func(i int) bool { return !o.Previous[i].Epoch.After(next.Epoch) })
	if i == maxCandidates-1 {
		return
	}
	if i < len(o.Previous) && next.Epoch.Equal(o.Previous[i].Epoch) {
		if preferRecord(next, o.Previous[i]) {
			o.Previous[i] = next
		}
		return
	}
	o.Previous = slices.Insert(o.Previous, i, next)
	if len(o.Previous) >= maxCandidates {
		o.Previous = o.Previous[:maxCandidates-1]
	}
}

// Fit limits depend only on constellation. Once a candidate's fit has
// started, older records cannot extend its end. The caller checks the end
// and decides whether delayed map-only extrapolation is permitted.
func (o orbit) candidate(at time.Time) orbitRecord {
	earliest, _ := o.fitWindow()
	if at.Sub(o.Epoch) < earliest {
		for _, prior := range o.Previous {
			if at.Sub(prior.Epoch) >= earliest {
				return prior
			}
		}
	}
	return o.orbitRecord
}

var systems = map[byte]gnss.GNSSID{'G': gnss.GPS, 'E': gnss.Galileo, 'C': gnss.BeiDou, 'J': gnss.QZSS, 'R': gnss.GLONASS}

var slotLimits = map[gnss.GNSSID]int{gnss.GPS: 32, gnss.Galileo: 36, gnss.BeiDou: 63, gnss.QZSS: 10, gnss.GLONASS: 24}

func rosterLimit() int {
	total := 0
	for _, limit := range slotLimits {
		total += limit
	}
	return total
}

// Satellite identifiers are exactly a system letter and two decimal digits.
// Report the slot even outside the supported range for commissioning records.
func satelliteID(name string) (gnss.GNSSID, int, bool) {
	if len(name) != 3 || name[1] < '0' || name[1] > '9' || name[2] < '0' || name[2] > '9' {
		return 0, 0, false
	}
	g, known := systems[name[0]]
	n := int(name[1]-'0')*10 + int(name[2]-'0')
	return g, n, known && n >= 1 && n <= slotLimits[g]
}

func parseRINEX(r io.Reader, leapSeconds int) (map[string]orbit, error) {
	return parseNavigation(r, leapSeconds, nil)
}

// The stream product carries the generation time in the fixed-width RINEX
// program header. A fresh HTTP response alone cannot date a stream snapshot.
func parseNavigation(r io.Reader, leapSeconds int, generated *time.Time) (map[string]orbit, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1024), 4096)
	if !sc.Scan() || len(sc.Text()) < 21 {
		return nil, fmt.Errorf("missing RINEX header")
	}
	first := sc.Text()
	version, err := strconv.ParseFloat(strings.TrimSpace(first[:9]), 64)
	if err != nil || version < 3 || version >= 4 || first[20] != 'N' {
		return nil, fmt.Errorf("expected RINEX 3 navigation data")
	}
	headerDone := false
	for n := 0; n < 1000 && sc.Scan(); n++ {
		line := sc.Text()
		if generated != nil && len(line) >= 60 && strings.TrimSpace(line[60:]) == "PGM / RUN BY / DATE" {
			stamp, err := time.Parse("20060102 150405 UTC", strings.TrimSpace(line[40:60]))
			if err != nil || !generated.IsZero() {
				return nil, fmt.Errorf("invalid stream generation timestamp")
			}
			*generated = stamp
		}
		if strings.Contains(line, "END OF HEADER") {
			headerDone = true
			break
		}
	}
	if !headerDone {
		return nil, fmt.Errorf("unfinished RINEX header")
	}
	if generated != nil && generated.IsZero() {
		return nil, fmt.Errorf("missing stream generation timestamp")
	}
	out := map[string]orbit{}
	var lines []string
	flush := func() error {
		if len(lines) == 0 {
			return nil
		}
		o, supported, err := parseRecord(lines, leapSeconds)
		if err != nil {
			return err
		}
		if supported {
			o.Stream = generated != nil
			series := out[o.Name]
			series.add(o)
			out[o.Name] = series
		}
		return nil
	}
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		if line[0] != ' ' {
			if err := flush(); err != nil {
				return nil, err
			}
			lines = nil
		}
		lines = append(lines, line)
		if len(lines) > 9 {
			return nil, fmt.Errorf("oversized RINEX record")
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("reference has no supported satellites")
	}
	return out, nil
}

func parseRecord(lines []string, leapSeconds int) (orbitRecord, bool, error) {
	var o orbitRecord
	first := lines[0]
	if len(first) < 23 {
		return o, false, fmt.Errorf("short RINEX epoch")
	}
	g, n, valid := satelliteID(first[:3])
	if _, supported := systems[first[0]]; !supported {
		// SBAS and NavIC are explicitly outside this map's supported scope.
		if (first[0] == 'S' && len(lines) == 4) || (first[0] == 'I' && len(lines) == 8) {
			return o, false, nil
		}
		return o, false, fmt.Errorf("unsupported RINEX record %q", first[:3])
	}
	if !valid {
		// Slots above R24 (R27 and, from 2026-10-08, R30) carry satellites in
		// test or commissioning slots. The collector cannot decode them, so do
		// not claim monitoring support, and do not reject the whole file.
		if first[0] == 'R' && n > slotLimits[gnss.GLONASS] && n <= 99 {
			return o, false, nil
		}
		return o, false, fmt.Errorf("invalid RINEX satellite %q", first[:3])
	}
	if (g != gnss.GLONASS && len(lines) != 8) || (g == gnss.GLONASS && len(lines) != 4 && len(lines) != 5) {
		return o, false, fmt.Errorf("incomplete RINEX record %s", first[:3])
	}
	var year, month, day, hour, minute, second int
	if _, err := fmt.Sscanf(first[3:23], "%d %d %d %d %d %d", &year, &month, &day, &hour, &minute, &second); err != nil {
		return o, false, fmt.Errorf("invalid RINEX epoch: %w", err)
	}
	epoch := time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC)
	if year < 1980 || year > 2200 || int(epoch.Month()) != month || epoch.Day() != day || hour > 23 || minute > 59 || second > 59 || hour < 0 || minute < 0 || second < 0 {
		return o, false, fmt.Errorf("invalid RINEX calendar")
	}
	var err error
	var f []float64
	var present []bool
	for i, line := range lines {
		base, count := 4, 4
		if i == 0 {
			base, count = 23, 3
		}
		for j := 0; j < count; j++ {
			start := base + 19*j
			v, have := 0.0, false
			if start < len(line) {
				end := min(start+19, len(line))
				s := strings.TrimSpace(line[start:end])
				if s != "" {
					have = true
					v, err = strconv.ParseFloat(strings.NewReplacer("D", "e", "d", "e").Replace(s), 64)
					if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
						return o, false, fmt.Errorf("invalid RINEX numeric field in %s", first[:3])
					}
				}
			}
			f, present = append(f, v), append(present, have)
		}
	}
	o = orbitRecord{Name: first[:3], GNSS: g, Epoch: epoch}
	if g == gnss.GLONASS {
		for _, i := range []int{3, 4, 5, 7, 8, 9, 11, 12, 13} {
			if !present[i] {
				return o, false, fmt.Errorf("missing GLONASS state field")
			}
		}
		o.GLO = glonass.Ephemeris{Slot: n, X: f[3], Vx: f[4], Ax: f[5], Y: f[7], Vy: f[8], Ay: f[9], Z: f[11], Vz: f[12], Az: f[13], TodKnown: true}
	} else {
		for _, i := range []int{4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 21} {
			if !present[i] {
				return o, false, fmt.Errorf("missing Kepler field in %s", o.Name)
			}
		}
		if f[21] != math.Trunc(f[21]) || f[21] < 0 || f[21] > 12000 || f[11] < 0 || f[11] >= 604800 {
			return o, false, fmt.Errorf("invalid RINEX week/toe")
		}
		origin, offset := time.Date(1980, 1, 6, 0, 0, 0, 0, time.UTC), leapSeconds
		if g == gnss.BeiDou {
			origin, offset = time.Date(2006, 1, 1, 0, 0, 0, 0, time.UTC), leapSeconds-14
		}
		o.Epoch = origin.Add(time.Duration((f[21]*604800 + f[11] - float64(offset)) * float64(time.Second)))
		if math.Abs(o.Epoch.Sub(epoch.Add(-time.Duration(offset)*time.Second)).Hours()) > 24 {
			return o, false, fmt.Errorf("inconsistent RINEX week/epoch in %s", o.Name)
		}
		o.Kepler = kepler.Ephemeris{ID: g, SVID: n, SqrtA: f[10], Ecc: f[8], M0: f[6], DeltaN: f[5], I0: f[15], IDot: f[19], Omega0: f[13], OmegaDot: f[18], Omega: f[17], Cuc: f[7], Cus: f[9], Crc: f[16], Crs: f[4], Cic: f[12], Cis: f[14], Toe: f[11]}
	}
	if _, ok := o.position(o.Epoch); !ok {
		return o, false, fmt.Errorf("invalid orbit for %s", o.Name)
	}
	return o, true, nil
}

// fitWindow is the conservative interval around the orbit epoch in which a
// reference orbit counts as current. GLONASS matches the collector's
// deliberately short fit window.
func (o orbitRecord) fitWindow() (earliest, latest time.Duration) {
	if o.GNSS == gnss.GLONASS {
		return -15 * time.Minute, 30 * time.Minute
	}
	return -2 * time.Hour, 4 * time.Hour
}

// coastLimit bounds how far past its epoch an orbit may still place a
// satellite on the map while reference downloads are delayed. In one sample,
// IGS broadcast orbits from 2026-10-05 propagated against fresh orbits up to
// three days later stayed within 21 km after two days and 36 km after three
// for every system, far inside a 2° map cell. Kepler propagation wraps time of week,
// so its limit must stay below half a week; GLONASS integration refuses
// spans beyond two days.
func (o orbitRecord) coastLimit() time.Duration {
	if o.GNSS == gnss.GLONASS {
		return 48 * time.Hour
	}
	return 72 * time.Hour
}

// position places the satellite only inside its fit window.
func (o orbit) position(at time.Time) (gnss.ECEF, bool) {
	return o.candidate(at).position(at)
}

func (o orbitRecord) position(at time.Time) (gnss.ECEF, bool) {
	earliest, latest := o.fitWindow()
	if age := at.Sub(o.Epoch); age < earliest || age > latest {
		return gnss.ECEF{}, false
	}
	return o.propagate(at.Sub(o.Epoch))
}

// extrapolate places the satellite after its fit window has closed, forward
// in time only and within coastLimit. It is map geometry for an outage, not
// a current orbit.
func (o orbitRecord) extrapolate(at time.Time) (gnss.ECEF, bool) {
	_, latest := o.fitWindow()
	if age := at.Sub(o.Epoch); age <= latest || age > o.coastLimit() {
		return gnss.ECEF{}, false
	}
	return o.propagate(at.Sub(o.Epoch))
}

func (o orbitRecord) propagate(age time.Duration) (gnss.ECEF, bool) {
	var p gnss.ECEF
	var err error
	if o.GNSS == gnss.GLONASS {
		p, err = glonass.Propagate(o.GLO, age.Seconds())
	} else {
		p, err = kepler.Propagate(o.Kepler, math.Mod(o.Kepler.Toe+age.Seconds()+gnsstime.WeekSeconds, gnsstime.WeekSeconds))
	}
	radius := p.Norm()
	return p, err == nil && !math.IsNaN(radius) && radius > 2e7 && radius < 5e7
}
