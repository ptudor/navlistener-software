package frame

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"reflect"
	"testing"
)

// Published 250-bit messages are printed with two or six trailing pad bits.
func publishedL1S(t *testing.T, wire string) *QZSSL1S {
	t.Helper()
	if len(wire) == 63 {
		wire += "0"
	}
	buf, err := hex.DecodeString(wire)
	if err != nil || len(buf) != 32 {
		t.Fatalf("bad test vector %q", wire)
	}
	words := make([]uint32, 8)
	for i := range words {
		words[i] = binary.BigEndian.Uint32(buf[4*i:])
	}
	return l1sDecode(t, words)
}

func TestDCRPublishedNotoReports(t *testing.T) {
	// QZSS DC Report user manual v3, p. 12: two reports issued by JMA on 1 January 2024.
	quake := publishedL1S(t, "9AAC8884E3009324000009C60539619DC0000100000000010000001065F294C").ReportBody()
	if quake == nil || quake.Time == nil || *quake.Time.Day != 1 || *quake.Time.Hour != 7 || *quake.Time.Minute != 6 ||
		quake.Epicenter.Name != "石川県能登地方" || *quake.DepthKM.Value != 10 || *quake.Magnitude.Value != 5.7 ||
		quake.IntensityLower.Name != "震度5強" || quake.IntensityUpper.Name != "震度5強" ||
		quake.LongPeriodLower.Name != "長周期地震動階級1" || quake.LongPeriodUpper.Name != "長周期地震動階級1" ||
		len(quake.Areas) != 2 || quake.Areas[0].Region.Name != "石川" || quake.Areas[1].Region.Name != "北陸" {
		t.Fatalf("earthquake early warning = %+v", quake)
	}
	tsunami := publishedL1S(t, "53ACA884EB0001E4F47B57FF45A00000000000000000000000000011B37F2B4").ReportBody()
	if tsunami == nil || tsunami.Warning.Name != "大津波警報：発表" || len(tsunami.Areas) != 1 {
		t.Fatalf("tsunami = %+v", tsunami)
	}
	area := tsunami.Areas[0]
	if area.Arrival.Status != "arrived" || area.Height.Name != "5m" || area.Region.Name != "石川県能登" {
		t.Fatalf("tsunami area = %+v", area)
	}
}

type reportField struct {
	pos, width int
	value      uint64
}

func reportWith(t *testing.T, typ int, fields ...reportField) *QZSSL1S {
	t.Helper()
	return l1sDecode(t, l1sBuilt(typ, func(b []byte) {
		for _, f := range fields {
			setBits(b, f.pos, f.width, f.value)
		}
	}))
}

func TestDCRCategoryFields(t *testing.T) {
	body := func(category int, fields ...reportField) *DCReportBody {
		return reportWith(t, 43, append([]reportField{{17, 4, uint64(category)}, {214, 6, 1}}, fields...)...).ReportBody()
	}
	h := body(2, reportField{96, 9, 501}, reportField{105, 7, 126}, reportField{122, 1, 1}, reportField{123, 7, 10}, reportField{130, 6, 30}, reportField{143, 8, 140})
	if h.DepthKM.Qualifier != "greater_than" || h.Magnitude.Qualifier != "greater_than_moment_magnitude_unknown" || h.Position.Latitude != -10.5 || h.Position.Longitude != 140 {
		t.Fatalf("hypocenter = %+v", h)
	}
	assumed := body(1, reportField{96, 9, 10}, reportField{105, 7, 10})
	if !assumed.AssumedHypocenter || assumed.Magnitude.Value != nil || assumed.DepthKM.Value != nil {
		t.Fatalf("assumed hypocenter = %+v", assumed)
	}
	intensity := body(3, reportField{204, 3, 4}, reportField{207, 6, 27}).Areas
	if len(intensity) != 1 || intensity[0].Intensity.Name != "震度5強" || intensity[0].Region.Name != "大阪府" {
		t.Fatalf("intensity = %+v", intensity)
	}
	page := body(4, reportField{53, 4, 4}, reportField{57, 24, 0xe59cb0}, reportField{201, 6, 2}, reportField{207, 6, 3})
	if page.Page.Text != "地" || page.Page.Number != 2 || page.Page.Total != 3 || page.Serial.Name != "巨大地震警戒" {
		t.Fatalf("Nankai text = %+v", page)
	}
	split := body(4, reportField{57, 8, 0xe5}).Page
	if split.Text != "" || split.Bytes != "e5" {
		t.Fatalf("partial UTF-8 = %+v", split)
	}
	pacific := body(6, reportField{168, 1, 1}, reportField{169, 5, 31}, reportField{174, 6, 63}, reportField{180, 9, 508}, reportField{189, 7, 1}).Areas
	if len(pacific) != 1 || pacific[0].Arrival.Status != "arrived_or_unknown" || !pacific[0].Arrival.NextDay || pacific[0].Height.Code != 508 || pacific[0].Region.Name == "" {
		t.Fatalf("Pacific tsunami = %+v", pacific)
	}
	volcano := body(8, reportField{50, 3, 5}, reportField{53, 5, 12}, reportField{76, 12, 101}, reportField{180, 23, 1310400})
	if *volcano.Time.Day != 12 || volcano.Time.Hour != nil || volcano.Volcano.Name != "知床硫黄山" || len(volcano.Areas) != 1 || volcano.Areas[0].Region.Name != "東京都新宿区" {
		t.Fatalf("volcano = %+v", volcano)
	}
	ash := body(9, reportField{69, 2, 2}, reportField{170, 3, 4}, reportField{173, 3, 3}, reportField{176, 23, 1310400})
	if ash.Warning.Name != "detailed" || len(ash.Areas) != 1 || *ash.Areas[0].HoursAfterActivity != 4 || ash.Areas[0].Warning.Name == "" {
		t.Fatalf("ash = %+v", ash)
	}
	weather := body(10, reportField{176, 5, 31}, reportField{181, 19, 130000})
	if len(weather.Areas) != 1 || weather.Areas[0].Warning.Code != 31 || weather.Areas[0].Region.Name == "" {
		t.Fatalf("weather = %+v", weather)
	}
	flood := body(11, reportField{141, 4, 3}, reportField{145, 40, 880802000103}).Areas
	if len(flood) != 1 || flood[0].Warning.Name != "氾濫危険情報" || flood[0].Region != (ReportCode{880802000103, "肱川水系肱川（菅田～鹿野川）(愛媛県)"}) {
		t.Fatalf("flood = %+v", flood)
	}
	// An unlisted municipal or river code still identifies its geographic prefix.
	if city, river := dcrCity(1310499), dcrFloodRegion(889999999998); city.Name != "東京都の市町村(コード番号：1310499)" || river.Name != "四国地方の河川(コード番号：889999999998)" {
		t.Fatalf("fallback area names = %q, %q", city.Name, river.Name)
	}
	typhoon := body(12, reportField{69, 3, 3}, reportField{80, 7, 24}, reportField{87, 7, 18}, reportField{103, 7, 32}, reportField{123, 8, 130}, reportField{143, 11, 970}, reportField{154, 7, 35}, reportField{161, 7, 127})
	if typhoon.Position.Latitude != 32 || typhoon.Position.Longitude != 130 || typhoon.Typhoon.ReferenceType.Name != "forecast" ||
		typhoon.Typhoon.ElapsedHours != 24 || *typhoon.Typhoon.Number != 18 || *typhoon.Typhoon.PressureHPa != 970 || *typhoon.Typhoon.MaxWindMS != 35 || typhoon.Typhoon.MaxGustMS != nil {
		t.Fatalf("typhoon = %+v", typhoon)
	}
	marine := l1sDecode(t, l1sDCReport).ReportBody().Areas
	if len(marine) != 4 || marine[0].Region != (ReportCode{2020, "三陸沖西部"}) || marine[0].Warning.Name != "海上強風警報" || marine[3].Region.Code != 6030 {
		t.Fatalf("captured marine areas = %+v", marine)
	}
	unknown := body(14, reportField{58, 14, 16383}).Areas
	if len(unknown) != 1 || unknown[0].Region.Code != 16383 || unknown[0].Region.Name != "" || unknown[0].Warning.Name != "海上警報解除" {
		t.Fatalf("unassigned region = %+v", unknown)
	}
	if body(13) != nil || reportWith(t, 43, reportField{17, 4, 14}, reportField{214, 6, 2}).ReportBody() != nil {
		t.Fatal("interpreted an unassigned category or version")
	}
}

func TestDCXPublishedExamples(t *testing.T) {
	// IS-QZSS-DCX-004 §§5.3.1–5.3.2, binary rows including the broadcast CRC.
	l := publishedL1S(t, "53b0604de19524cda305b2c1e355b57800000ccc000000000000001022a81880").DCXMessage()
	if l == nil || l.MessageType != "alert" || l.Country.Name != "Japan" || l.Provider.Name != "FMMC" || l.Hazard.Code != 74 || l.Severity != "severe" ||
		*l.OnsetMinute != 9420 || l.Instruction.Code != 773 || l.Instruction.Text != "Keep away from Water area." || l.Extension.Service != "l_alert" ||
		!reflect.DeepEqual(l.Extension.Areas, []ReportCode{{13104, "東京都新宿区"}}) {
		t.Fatalf("L-Alert = %+v", l)
	}
	e := l.Ellipse
	if e == nil || math.Abs(e.Latitude-35.68826) > .0001 || math.Abs(e.Longitude-139.69086) > .0001 || math.Abs(e.SemiMajor-10.933) > .01 || math.Abs(e.SemiMinor-5.979) > .01 || e.Azimuth != 45 {
		t.Fatalf("L-Alert target = %+v", e)
	}
	local := publishedL1S(t, "53b0604de4a524cda000b2c1e355b57800000ccc16582000035780103acea440").DCXMessage()
	if local == nil || local.Provider.Code != 4 || local.Hazard.Code != 82 || local.Extension.Service != "local_government" ||
		local.Extension.Direction != "leave" || local.Extension.AdditionalEllipse == nil || local.Extension.AdditionalEllipse.Longitude != 45 {
		t.Fatalf("local government = %+v", local)
	}
	j := publishedL1S(t, "9ab0604de21102d122030000000000000000000000000004c0000010133c1f00").DCXMessage()
	want := []ReportCode{{1, "北海道"}, {2, "青森県"}, {5, "秋田県"}}
	if j == nil || j.Provider.Name != "FDMA" || j.Hazard.Code != 8 || *j.OnsetMinute != 720 || j.Instruction.Code != 515 ||
		j.Ellipse != nil || j.Extension.Service != "j_alert" || !reflect.DeepEqual(j.Extension.Areas, want) {
		t.Fatalf("J-Alert = %+v", j)
	}
}

func TestDCXExtensionsAndVersions(t *testing.T) {
	// Test reports from an assigned provider are distinct from idle transmissions.
	test := reportWith(t, 44, reportField{26, 9, 111}, reportField{35, 5, 2}, reportField{219, 1, 1})
	if test.IsDCXNull() || test.DCXMessage().MessageType != "test" {
		t.Fatal("non-NULL test was discarded")
	}
	unassigned := reportWith(t, 44, reportField{26, 9, 111}, reportField{219, 1, 1})
	if unassigned.IsDCXNull() || unassigned.HasDCXReport() || unassigned.DCXMessage() != nil || unassigned.DCXDesignation() == nil {
		t.Fatal("unassigned Japanese provider was accepted or lost its designation")
	}
	cities := reportWith(t, 44, reportField{24, 2, 2}, reportField{26, 9, 111}, reportField{35, 5, 3}, reportField{146, 1, 1}, reportField{195, 16, 13104}, reportField{214, 6, 1}).DCXMessage()
	if cities.MessageType != "update" || cities.Extension.TargetType != "municipalities" || !reflect.DeepEqual(cities.Extension.Areas, []ReportCode{{13104, "東京都新宿区"}}) {
		t.Fatalf("J-Alert municipalities = %+v", cities)
	}
	unknown := reportWith(t, 44, reportField{24, 2, 3}, reportField{26, 9, 111}, reportField{35, 5, 1}, reportField{66, 1, 1}, reportField{67, 3, 2}, reportField{70, 10, 773}, reportField{146, 16, 13104}, reportField{214, 6, 2}).DCXMessage()
	if unknown.MessageType != "all_clear" || unknown.Extension.Version != 2 || unknown.Extension.Raw != "33300000000000000" ||
		len(unknown.Extension.Areas) != 0 || unknown.Instruction.Version != 3 || unknown.Instruction.Text != "" || unknown.OnsetMinute != nil {
		t.Fatalf("unknown library or extension = %+v", unknown)
	}
	intl := reportWith(t, 44, reportField{24, 2, 1}, reportField{26, 9, 10}, reportField{35, 5, 2}, reportField{40, 7, 82}, reportField{70, 5, 1}, reportField{75, 5, 2}, reportField{129, 2, 3}, reportField{131, 3, 2}, reportField{134, 4, 3}, reportField{138, 3, 4}, reportField{213, 1, 1}).DCXMessage()
	if intl.Provider.Name != "BOM" || intl.Extension.Service != "international" || intl.Extension.Raw != "00000000000000001" ||
		intl.Instruction.General.Name == "" || intl.Instruction.Monitoring.Code != 2 || intl.Settings.HazardDetails["typhoon_category"].Code != 2 ||
		intl.Settings.HazardDetails["wind_speed"].Code != 3 || intl.Settings.HazardDetails["rainfall_mm_per_hour"].Code != 4 {
		t.Fatalf("international message = %+v", intl)
	}
}

func TestDCXSpecificSettings(t *testing.T) {
	// CAMF §3.7: the refined centre uses eighths of one coordinate interval.
	// For axis code zero the interpolation interval is the full 0.216 km.
	refined := reportWith(t, 44, reportField{24, 2, 1}, reportField{131, 3, 4}, reportField{134, 3, 2}, reportField{137, 3, 3}, reportField{140, 3, 7}).DCXMessage()
	e := refined.Ellipse
	if math.Abs(e.Latitude-(-90+90.0/65535)) > 1e-9 || math.Abs(e.Longitude-(-180+90.0/131071)) > 1e-9 || math.Abs(e.SemiMajor-.135) > 1e-9 || math.Abs(e.SemiMinor-.027) > 1e-9 {
		t.Fatalf("refined ellipse = %+v", e)
	}
	offset := reportWith(t, 44, reportField{24, 2, 1}, reportField{129, 2, 1}, reportField{131, 7, 63}, reportField{138, 7, 64}).DCXMessage().Settings
	if *offset.LatitudeOffset != -.15625 || *offset.LongitudeOffset != .15625 {
		t.Fatalf("offsets = %+v", offset)
	}
	second := reportWith(t, 44, reportField{24, 2, 1}, reportField{129, 2, 2}, reportField{131, 2, 3}, reportField{133, 3, 7}, reportField{136, 5, 31}, reportField{141, 5, 1}).DCXMessage().Settings
	if *second.ShiftFactor != 3 || *second.ScaleFactor != 2 || *second.Bearing != 348.75 || second.Instruction.Code != 1 || second.Instruction.Name == "" {
		t.Fatalf("secondary ellipse = %+v", second)
	}
}
