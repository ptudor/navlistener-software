package frame

import (
	"bytes"
	"encoding/hex"
	"strconv"
	"unicode/utf8"
)

// ReportCode preserves the broadcast code even when a future or reserved
// value has no name in the receiver's edition of the table.
type ReportCode struct {
	Code uint64 `json:"code"`
	Name string `json:"name,omitempty"`
}

type codeTable map[uint64]string

func (t codeTable) lookup(n uint64) *ReportCode {
	return &ReportCode{Code: n, Name: t[n]}
}

// Tables 4.1.2-33 and -45 give a geographic prefix even for unlisted local
// codes. Include the code in the fallback label as specified by the tables.
func dcrAreaCode(code, divisor uint64, names, prefixes codeTable) *ReportCode {
	area := names.lookup(code)
	if region := prefixes[code/divisor]; area.Name == "" && region != "" {
		area.Name = region + "(コード番号：" + strconv.FormatUint(code, 10) + ")"
	}
	return area
}

func dcrCity(code uint64) *ReportCode {
	return dcrAreaCode(code, 100_000, dcrMunicipality, dcrMunicipalityPrefix)
}

func dcrFloodRegion(code uint64) *ReportCode {
	return dcrAreaCode(code, 10_000_000_000, dcrRiver, dcrRiverPrefix)
}

// l1sData reads fields at zero-based offsets in the ICD's complete message.
// Keeping the offsets in that coordinate system makes the figures directly
// comparable with the code even when decoding a stored 212-bit data field.
type l1sData struct{ *BitReader }

func (m *QZSSL1S) reader() l1sData {
	return l1sData{NewBitReaderN(m.Data[:], l1sDataBits)}
}

func (d l1sData) u(pos, bits int) uint64 {
	v, _ := d.Bits(pos-l1sDataStart, bits)
	return v
}

func (d l1sData) code(pos, bits int, t codeTable) *ReportCode {
	return t.lookup(d.u(pos, bits))
}

func (d l1sData) intInRange(pos, bits, min, max int) *int {
	v := int(d.u(pos, bits))
	if v < min || v > max {
		return nil
	}
	return &v
}

func ptr[T any](v T) *T { return &v }

// DCRTime is the part of a UTC date sent in a report body. The precision
// of a volcano's activity time determines which components are meaningful.
type DCRTime struct {
	Day    *int `json:"day,omitempty"`
	Hour   *int `json:"hour,omitempty"`
	Minute *int `json:"minute,omitempty"`
}

func (d l1sData) time(pos int, ambiguity uint64) *DCRTime {
	day, hour, minute := int(d.u(pos, 5)), int(d.u(pos+5, 5)), int(d.u(pos+10, 6))
	if ambiguity >= 6 || day == 0 {
		return nil
	}
	t := &DCRTime{Day: &day}
	if ambiguity < 5 && hour < 24 {
		t.Hour = &hour
		if ambiguity < 4 && minute < 60 {
			t.Minute = &minute
		}
	}
	return t
}

type DCRPosition struct {
	Latitude  float64 `json:"latitude_deg"`
	Longitude float64 `json:"longitude_deg"`
}

func (d l1sData) position(pos int) *DCRPosition {
	coordinate := func(p, n int, limit uint64) (float64, bool) {
		deg, min, sec := d.u(p+1, n), d.u(p+1+n, 6), d.u(p+7+n, 6)
		v := float64(deg) + float64(min)/60 + float64(sec)/3600
		if d.u(p, 1) != 0 {
			v = -v
		}
		return v, deg < limit && min < 60 && sec < 60
	}
	lat, latOK := coordinate(pos, 7, 90)
	lon, lonOK := coordinate(pos+20, 8, 180)
	if !latOK || !lonOK {
		return nil
	}
	return &DCRPosition{lat, lon}
}

// DCRQuantity distinguishes a measured value from a bound, unknown value,
// or reserved code. The field containing it names the unit.
type DCRQuantity struct {
	Code      uint64   `json:"code"`
	Value     *float64 `json:"value,omitempty"`
	Qualifier string   `json:"qualifier,omitempty"`
}

type DCRArrival struct {
	NextDay bool   `json:"next_day"`
	Hour    *int   `json:"hour,omitempty"`
	Minute  *int   `json:"minute,omitempty"`
	Status  string `json:"status,omitempty"`
}

type DCRArea struct {
	Region             ReportCode  `json:"region"`
	Warning            *ReportCode `json:"warning,omitempty"`
	Intensity          *ReportCode `json:"intensity,omitempty"`
	Height             *ReportCode `json:"height,omitempty"`
	Arrival            *DCRArrival `json:"arrival,omitempty"`
	HoursAfterActivity *int        `json:"hours_after_activity,omitempty"`
}

type DCRTextPage struct {
	Number int    `json:"number"`
	Total  int    `json:"total"`
	Text   string `json:"text,omitempty"`
	// Bytes are the unpadded fragment, including any partial UTF-8 character.
	Bytes string `json:"bytes_hex"`
}

type DCRTyphoon struct {
	ReferenceType ReportCode `json:"reference_type"`
	ElapsedHours  int        `json:"elapsed_hours"`
	Number        *int       `json:"number,omitempty"`
	Scale         ReportCode `json:"scale"`
	Intensity     ReportCode `json:"intensity"`
	PressureHPa   *int       `json:"pressure_hpa,omitempty"`
	MaxWindMS     *int       `json:"max_wind_m_s,omitempty"`
	MaxGustMS     *int       `json:"max_gust_m_s,omitempty"`
}

// DCReportBody holds the category-defined fields of one JMA report.
// An area and its warning, arrival, intensity or height occupy one slot.
type DCReportBody struct {
	Notices           []ReportCode `json:"notices,omitempty"`
	Time              *DCRTime     `json:"event_time_utc,omitempty"`
	TimePrecision     *ReportCode  `json:"time_precision,omitempty"`
	Epicenter         *ReportCode  `json:"epicenter,omitempty"`
	DepthKM           *DCRQuantity `json:"depth_km,omitempty"`
	Magnitude         *DCRQuantity `json:"magnitude,omitempty"`
	AssumedHypocenter bool         `json:"assumed_hypocenter,omitempty"`
	Position          *DCRPosition `json:"position,omitempty"`
	IntensityLower    *ReportCode  `json:"intensity_lower,omitempty"`
	IntensityUpper    *ReportCode  `json:"intensity_upper,omitempty"`
	LongPeriodLower   *ReportCode  `json:"long_period_lower,omitempty"`
	LongPeriodUpper   *ReportCode  `json:"long_period_upper,omitempty"`
	Serial            *ReportCode  `json:"information_serial,omitempty"`
	Page              *DCRTextPage `json:"page,omitempty"`
	Warning           *ReportCode  `json:"warning,omitempty"`
	Volcano           *ReportCode  `json:"volcano,omitempty"`
	Areas             []DCRArea    `json:"areas,omitempty"`
	Typhoon           *DCRTyphoon  `json:"typhoon,omitempty"`
}

// ReportBody decodes IS-QZSS-DCR-017 §4.1.2.3, Figures 4.1.2-1 to -12.
// Only version 1 has these layouts. Other versions and categories retain
// their header and broadcast data. Each call returns an independent body.
func (m *QZSSL1S) ReportBody() *DCReportBody {
	if m.Type != L1STypeDCReport || m.Report == nil || m.Report.Version != 1 {
		return nil
	}
	d := m.reader()
	b := new(DCReportBody)
	cat := m.Report.Category
	if cat == 1 || cat == 2 || cat == 5 {
		for i := 0; i < 3; i++ {
			if code := d.u(53+9*i, 9); code != 0 {
				b.Notices = append(b.Notices, *dcrNotice.lookup(code))
			}
		}
	}
	switch cat {
	case 1, 2:
		b.Time = d.time(80, 0)
		depth, magnitude := d.u(96, 9), d.u(105, 7)
		b.DepthKM = &DCRQuantity{Code: depth}
		switch {
		case depth <= 500:
			b.DepthKM.Value = ptr(float64(depth))
		case depth == 501:
			b.DepthKM.Value, b.DepthKM.Qualifier = ptr(500.0), "greater_than"
		case depth == 511:
			b.DepthKM.Qualifier = "unknown"
		default:
			b.DepthKM.Qualifier = "reserved"
		}
		b.Magnitude = &DCRQuantity{Code: magnitude}
		switch {
		case magnitude >= 1 && magnitude <= 100:
			b.Magnitude.Value = ptr(float64(magnitude) / 10)
		case magnitude == 101:
			b.Magnitude.Value, b.Magnitude.Qualifier = ptr(10.0), "greater_than"
		case magnitude == 126 && cat == 2:
			b.Magnitude.Value, b.Magnitude.Qualifier = ptr(8.0), "greater_than_moment_magnitude_unknown"
		case magnitude == 127:
			b.Magnitude.Qualifier = "unknown"
		default:
			b.Magnitude.Qualifier = "reserved"
		}
		b.Epicenter = d.code(112, 10, dcrEpicenter)
		if cat == 2 {
			b.Position = d.position(122)
			break
		}
		b.AssumedHypocenter = depth == 10 && magnitude == 10
		if b.AssumedHypocenter {
			b.DepthKM.Value, b.Magnitude.Value = nil, nil
			b.DepthKM.Qualifier, b.Magnitude.Qualifier = "assumed", "assumed"
		}
		b.LongPeriodLower = d.code(47, 3, dcrLongPeriodLower)
		b.LongPeriodUpper = d.code(50, 3, dcrLongPeriodUpper)
		b.IntensityLower = d.code(122, 4, dcrIntensityLower)
		b.IntensityUpper = d.code(126, 4, dcrIntensityUpper)
		for i := 0; i < 80; i++ {
			if d.u(130+i, 1) != 0 {
				b.Areas = append(b.Areas, DCRArea{Region: *dcrEarlyWarningRegion.lookup(uint64(i + 1))})
			}
		}
	case 3:
		b.Time = d.time(53, 0)
		for p := 69; p < 213; p += 9 {
			if d.u(p, 9) != 0 {
				b.Areas = append(b.Areas, DCRArea{Region: *d.code(p+3, 6, dcrPrefecture), Intensity: d.code(p, 3, dcrIntensity)})
			}
		}
	case 4:
		b.Serial = d.code(53, 4, dcrSerial)
		var raw [18]byte
		for i := range raw {
			raw[i] = byte(d.u(57+i*8, 8))
		}
		fragment := bytes.TrimRight(raw[:], "\x00")
		b.Page = &DCRTextPage{Number: int(d.u(201, 6)), Total: int(d.u(207, 6)), Bytes: hex.EncodeToString(fragment)}
		if utf8.Valid(fragment) {
			b.Page.Text = string(fragment)
		}
	case 5, 6:
		b.tsunami(d, cat)
	case 8:
		b.TimePrecision = d.code(50, 3, dcrTimePrecision)
		b.Time = d.time(53, b.TimePrecision.Code)
		b.Warning = d.code(69, 7, dcrVolcanicWarning)
		b.Volcano = d.code(76, 12, dcrVolcano)
		for p := 88; p < 203; p += 23 {
			if d.u(p, 23) != 0 {
				b.Areas = append(b.Areas, DCRArea{Region: *dcrCity(d.u(p, 23))})
			}
		}
	case 9:
		b.Time = d.time(53, 0)
		b.Warning = d.code(69, 2, dcrAshType)
		b.Volcano = d.code(71, 12, dcrVolcano)
		for p := 83; p < 199; p += 29 {
			if d.u(p, 29) != 0 {
				b.Areas = append(b.Areas, DCRArea{Region: *dcrCity(d.u(p+6, 23)), Warning: d.code(p+3, 3, dcrAshWarning), HoursAfterActivity: ptr(int(d.u(p, 3)))})
			}
		}
	case 10:
		b.Warning = d.code(53, 3, dcrWeatherState)
		b.Areas = d.warningAreas(56, 6, 5, 19, dcrWeatherWarning, dcrWeatherRegion.lookup)
	case 11:
		b.Areas = d.warningAreas(53, 3, 4, 40, dcrFloodLevel, dcrFloodRegion)
	case 12:
		b.Time = d.time(53, 0)
		b.Position = d.position(102)
		b.Typhoon = &DCRTyphoon{
			ReferenceType: *d.code(69, 3, dcrReferenceType),
			ElapsedHours:  int(d.u(80, 7)),
			Number:        d.intInRange(87, 7, 1, 99),
			Scale:         *d.code(94, 4, dcrTyphoonScale),
			Intensity:     *d.code(98, 4, dcrTyphoonIntensity),
			PressureHPa:   d.intInRange(143, 11, 0, 1100),
			MaxWindMS:     d.intInRange(154, 7, 15, 105),
			MaxGustMS:     d.intInRange(161, 7, 15, 105),
		}
	case 14:
		b.Areas = d.warningAreas(53, 8, 5, 14, dcrMarineWarning, dcrMarineRegion.lookup)
	default:
		return nil
	}
	return b
}

func (d l1sData) warningAreas(start, count, w, r int, warnings codeTable, region func(uint64) *ReportCode) []DCRArea {
	var areas []DCRArea
	for i := 0; i < count; i++ {
		p := start + i*(w+r)
		if d.u(p, w+r) != 0 {
			areas = append(areas, DCRArea{Region: *region(d.u(p+w, r)), Warning: d.code(p, w, warnings)})
		}
	}
	return areas
}

func (b *DCReportBody) tsunami(d l1sData, category int) {
	start, heightBits, regionBits := 84, 4, 10
	heights, regions := dcrTsunamiHeight, dcrTsunamiRegion
	if category == 5 {
		b.Warning = d.code(80, 4, dcrTsunamiWarning)
	} else {
		start, heightBits, regionBits = 56, 9, 7
		heights, regions = dcrPacificHeight, dcrPacificRegion
		b.Warning = d.code(53, 3, dcrTsunamiPotential)
	}
	width := 12 + heightBits + regionBits
	for i := 0; i < 5; i++ {
		p := start + width*i
		if d.u(p, width) == 0 {
			continue
		}
		a := &DCRArrival{NextDay: d.u(p, 1) != 0}
		h, m := int(d.u(p+1, 5)), int(d.u(p+6, 6))
		switch {
		case h < 24 && m < 60:
			a.Hour, a.Minute = &h, &m
		case h == 31 && m == 63 && category == 5:
			a.Status = "arrived"
		case h == 31 && m == 63:
			a.Status = "arrived_or_unknown"
		case h == 30 && m == 62 && category == 5 && !a.NextDay:
			a.Status = "no_data"
		default:
			a.Status = "reserved"
		}
		b.Areas = append(b.Areas, DCRArea{Region: *d.code(p+12+heightBits, regionBits, regions), Height: d.code(p+12, heightBits, heights), Arrival: a})
	}
}

var (
	dcrSerial        = codeTable{1: "調査中A", 2: "調査中B", 3: "調査中C", 4: "巨大地震警戒", 5: "巨大地震注意", 6: "調査終了", 15: "その他"}
	dcrTimePrecision = codeTable{0: "exact", 1: "approximate", 2: "second", 3: "minute", 4: "hour", 5: "day", 6: "month", 7: "year"}
	dcrAshType       = codeTable{1: "preliminary", 2: "detailed"}
	dcrReferenceType = codeTable{1: "analysis", 2: "estimate", 3: "forecast"}
)
