package frame

import (
	"fmt"
	"math"
)

// DCXDesignation is the satellite designation sent even in MT44 NULL
// (IS-QZSS-DCX-004 §§4.2.2, 4.3). Bit 8 of Mask describes satellite 1.
type DCXDesignation struct {
	Type string `json:"type"`
	Mask int    `json:"mask"`
}

func (m *QZSSL1S) DCXDesignation() *DCXDesignation {
	if m.Type != L1STypeDCX {
		return nil
	}
	d := m.reader()
	kind := "service_type"
	if d.u(14, 1) == 1 {
		kind = "transmission_status"
	}
	return &DCXDesignation{kind, int(d.u(15, 9))}
}

// IsDCXNull matches the entire fixed CAMF and extension pattern in Table
// 4.3-1. Test messages (A1=0) with report content are distinct from NULL.
func (m *QZSSL1S) IsDCXNull() bool {
	d := m.reader()
	return m.Type == L1STypeDCX && d.u(24, 11) == 111 && d.u(35, 64) == 0 && d.u(99, 64) == 0 && d.u(163, 57) == 0
}

// HasDCXReport applies the message-type selection in IS-QZSS-DCX-004 §5.7.
// All MT44 transmissions still carry the independently usable SD field.
func (m *QZSSL1S) HasDCXReport() bool {
	if m.Type != L1STypeDCX || m.IsDCXNull() {
		return false
	}
	d := m.reader()
	provider := d.u(35, 5)
	return d.u(26, 9) != 111 || (provider >= 1 && provider <= 4)
}

type DCXEllipse struct {
	Latitude  float64 `json:"latitude_deg"`
	Longitude float64 `json:"longitude_deg"`
	SemiMajor float64 `json:"semi_major_km"`
	SemiMinor float64 `json:"semi_minor_km"`
	Azimuth   float64 `json:"azimuth_deg"` // east toward north
}

type DCXInstruction struct {
	Library    string      `json:"library"`
	Version    int         `json:"version"` // 1..8
	Code       int         `json:"code"`
	Text       string      `json:"text,omitempty"`       // known Japanese library
	General    *ReportCode `json:"general,omitempty"`    // international list A
	Monitoring *ReportCode `json:"monitoring,omitempty"` // international list B
}

type DCXReport struct {
	MessageType string         `json:"message_type"`
	Country     ReportCode     `json:"country"`
	Provider    ReportCode     `json:"provider"`
	Hazard      ReportCode     `json:"hazard"`
	Severity    string         `json:"severity"`
	OnsetWeek   string         `json:"onset_week"`
	OnsetCode   int            `json:"onset_code"`
	OnsetMinute *int           `json:"onset_minute,omitempty"` // zero-based minutes from Monday 00:00 UTC
	Duration    string         `json:"duration"`
	Instruction DCXInstruction `json:"instruction"`
	Ellipse     *DCXEllipse    `json:"ellipse,omitempty"`
	Settings    *DCXSettings   `json:"specific_settings,omitempty"`
	Extension   DCXExtension   `json:"extension"`
}

type DCXSettings struct {
	Type string `json:"type"`
	Code int    `json:"code"` // original 15 bits of A18
	// B1 refines Ellipse directly. B2 offsets are from its centre.
	LatitudeOffset  *float64 `json:"latitude_offset_deg,omitempty"`
	LongitudeOffset *float64 `json:"longitude_offset_deg,omitempty"`
	// B3 describes a second ellipse relative to the first.
	ShiftFactor *int        `json:"shift_factor,omitempty"`
	ScaleFactor *float64    `json:"scale_factor,omitempty"`
	Bearing     *float64    `json:"bearing_deg,omitempty"`
	Instruction *ReportCode `json:"instruction,omitempty"`
	// B4 fields are the hazard-specific CAMF Annex C code indices.
	HazardDetails map[string]ReportCode `json:"hazard_details,omitempty"`
}

type DCXExtension struct {
	Service string `json:"service"`
	Version int    `json:"version"`
	// Raw is the 68 bits before Vn, including locally defined and reserved bits.
	Raw               string       `json:"raw_hex"`
	TargetType        string       `json:"target_type,omitempty"`
	Areas             []ReportCode `json:"areas,omitempty"`
	AdditionalEllipse *DCXEllipse  `json:"additional_ellipse,omitempty"`
	Direction         string       `json:"direction,omitempty"`
}

var dcxProviders = map[uint64]codeTable{
	111: {1: "FMMC", 2: "FDMA", 3: "Related Ministries", 4: "Local Government"},
	10:  {1: "NEMA", 2: "BOM", 3: "ACS", 4: "GA", 5: "CSIRO", 6: "ABS", 7: "Resilience NSW", 8: "SES", 9: "NSW RFS", 10: "JATWC", 11: "FKC", 12: "ABC"},
	71:  {1: "NDMO", 2: "FMS", 3: "FWA", 4: "MRD", 5: "FBC"},
	219: {1: "DDPM", 2: "TMD", 3: "NDWC", 4: "DMR", 5: "RTN", 6: "DWR", 7: "RID", 8: "DPC", 9: "GISTDA", 10: "EGAT", 11: "RFD", 12: "DPWPC", 13: "WCPC"},
}

// DCXMessage decodes the common alert and the applicable extension. It
// returns nil for messages without a recognized report. Satellite designation
// is available separately and is never part of the identity of an alert.
func (m *QZSSL1S) DCXMessage() *DCXReport {
	if !m.HasDCXReport() {
		return nil
	}
	d := m.reader()
	country := d.code(26, 9, dcxCountry)
	provider := d.code(35, 5, dcxProviders[country.Code])
	out := &DCXReport{
		MessageType: [...]string{"test", "alert", "update", "all_clear"}[d.u(24, 2)],
		Country:     *country, Provider: *provider, Hazard: *d.code(40, 7, dcxHazard),
		Severity:  [...]string{"unknown", "moderate", "severe", "extreme"}[d.u(47, 2)],
		OnsetWeek: [...]string{"current", "next"}[d.u(49, 1)], OnsetCode: int(d.u(50, 14)),
		Duration:    [...]string{"unknown", "under_6h", "6_to_under_12h", "12_to_under_24h"}[d.u(64, 2)],
		Instruction: DCXInstruction{Library: [...]string{"international", "country_region"}[d.u(66, 1)], Version: 1 + int(d.u(67, 3)), Code: int(d.u(70, 10))},
		Extension:   d.extension(country.Code, provider.Code),
	}
	if out.OnsetCode >= 1 && out.OnsetCode <= 10080 {
		out.OnsetMinute = ptr(out.OnsetCode - 1)
	}
	inst := &out.Instruction
	if inst.Version == 1 {
		switch {
		case inst.Library == "country_region" && country.Code == 111:
			inst.Text = dcxJapanInstruction[uint64(inst.Code)]
		case inst.Library == "international":
			inst.General = d.code(70, 5, dcxInstructionA)
			inst.Monitoring = d.code(75, 5, dcxInstructionB)
		}
	}
	// J-Alert fixes A12..A18 to zero. A Japanese local or L-Alert
	// with A12..A16 all zero uses a municipal code for its target area.
	if out.Extension.Service != "j_alert" {
		if d.u(80, 49) != 0 || country.Code != 111 {
			out.Ellipse = d.ellipse(false)
		}
		out.Settings = d.settings(out.Hazard.Code, out.Ellipse)
	}
	return out
}

func axisKM(code uint64) float64 {
	return 0.216 * math.Pow(2500.0/0.216, float64(code)/31)
}

// For EX3..EX7, both coordinates use 17 bits, longitude starts at 45°,
// and the azimuth has seven bits (IS-QZSS-DCX-004 §4.2.4.1).
func (d l1sData) ellipse(additional bool) *DCXEllipse {
	if additional {
		return &DCXEllipse{
			Latitude:  -90 + 180*float64(d.u(163, 17))/131071,
			Longitude: 45 + 180*float64(d.u(180, 17))/131071,
			SemiMajor: axisKM(d.u(197, 5)),
			SemiMinor: axisKM(d.u(202, 5)),
			Azimuth:   -90 + 180*float64(d.u(207, 7))/128,
		}
	}
	return &DCXEllipse{
		Latitude:  -90 + 180*float64(d.u(80, 16))/65535,
		Longitude: -180 + 360*float64(d.u(96, 17))/131071,
		SemiMajor: axisKM(d.u(113, 5)),
		SemiMinor: axisKM(d.u(118, 5)),
		Azimuth:   -90 + 180*float64(d.u(123, 6))/64,
	}
}

func (d l1sData) settings(hazard uint64, ellipse *DCXEllipse) *DCXSettings {
	kind := d.u(129, 2)
	s := &DCXSettings{Type: [...]string{"refined_ellipse", "hazard_position", "secondary_ellipse", "hazard_details"}[kind], Code: int(d.u(131, 15))}
	switch kind {
	case 0: // CAMF §3.7.1, C1..C4. Interpolate down from the base axis.
		if ellipse != nil {
			ellipse.Latitude += float64(d.u(131, 3)) * 180 / (8 * 65535)
			ellipse.Longitude += float64(d.u(134, 3)) * 360 / (8 * 131071)
			refine := func(k, step uint64) float64 {
				upper := axisKM(k)
				var lower float64
				if k > 0 {
					lower = axisKM(k - 1)
				}
				return upper - (upper-lower)*float64(step)/8
			}
			ellipse.SemiMajor = refine(d.u(113, 5), d.u(137, 3))
			ellipse.SemiMinor = refine(d.u(118, 5), d.u(140, 3))
		}
	case 1: // CAMF §3.7.2, C5/C6 omit a zero offset.
		offset := func(pos int) *float64 {
			code := d.u(pos, 7)
			if code >= 64 {
				code++
			}
			return ptr(-10 + float64(code)*20/128)
		}
		s.LatitudeOffset, s.LongitudeOffset = offset(131), offset(138)
	case 2: // CAMF §3.7.3, C7..C10
		s.ShiftFactor = ptr(int(d.u(131, 2)))
		s.ScaleFactor = ptr(float64(d.u(133, 3)+1) / 4)
		s.Bearing = ptr(float64(d.u(136, 5)) * 360 / 32)
		s.Instruction = d.code(141, 5, dcxInstructionC)
	case 3:
		p := 131
		for _, id := range dcxHazardLayout[hazard] {
			field := dcxDetailFields[id]
			if s.HazardDetails == nil {
				s.HazardDetails = make(map[string]ReportCode)
			}
			s.HazardDetails[field.name] = *d.code(p, field.bits, dcxDetailLabels[id])
			p += field.bits
		}
	}
	return s
}

func (d l1sData) extension(country, provider uint64) DCXExtension {
	e := DCXExtension{Version: int(d.u(214, 6)), Raw: fmt.Sprintf("%016x%x", d.u(146, 64), d.u(210, 4))}
	if country != 111 {
		e.Service = "international"
		return e
	}
	switch provider {
	case 1:
		e.Service = "l_alert"
	case 2, 3:
		e.Service = "j_alert"
	case 4:
		e.Service = "local_government"
	default:
		e.Service = "unknown"
		return e
	}
	if e.Version != 1 {
		return e
	}
	// The DCR municipality table uses the same five JIS digits with two
	// more decimal digits. Keep the DCX code in the result.
	addCity := func(code uint64) {
		if code != 0 {
			e.Areas = append(e.Areas, ReportCode{code, dcrMunicipality[code*100]})
		}
	}
	if e.Service == "j_alert" {
		if d.u(146, 1) == 0 {
			e.TargetType = "prefectures"
			for i := 1; i <= 47; i++ {
				if d.u(194-i, 1) != 0 {
					e.Areas = append(e.Areas, *dcrPrefecture.lookup(uint64(i)))
				}
			}
		} else {
			e.TargetType = "municipalities"
			for i := 0; i < 4; i++ {
				addCity(d.u(147+16*i, 16))
			}
		}
	} else {
		e.TargetType = "municipality"
		addCity(d.u(146, 16))
		if provider == 4 && d.u(162, 52) != 0 {
			e.AdditionalEllipse = d.ellipse(true)
			e.Direction = [...]string{"leave", "head_to"}[d.u(162, 1)]
		}
	}
	return e
}
