package ingest

import (
	"encoding/binary"
	"encoding/hex"

	"github.com/ptudor/navlistener/internal/boardid"
	"github.com/ptudor/navlistener/internal/reception"
)

const TelemObserverDetails = 0x04

// ObserverDetails is a complete low-rate board snapshot, not a navigation frame.
// Missing components were not reported. Nil measurements mean unavailable, not zero.
// No field can select an observer, organization, or publication scope.
type ObserverDetails struct {
	Boot           *BoardBoot           `json:"boot,omitempty"`
	UploadWithheld *uint8               `json:"upload_withheld,omitempty"`
	Attention      *BoardAttention      `json:"attention,omitempty"`
	Version        uint8                `json:"version"`
	Reason         uint8                `json:"reason"`
	UptimeMS       uint64               `json:"uptime_ms"`
	EventCount     uint32               `json:"event_count"`
	EventUptimeMS  uint64               `json:"event_uptime_ms"`
	EventFlags     uint8                `json:"event_flags"`
	EventStates    uint8                `json:"event_states"`
	Environment    *BoardEnvironment    `json:"environment,omitempty"`
	Heater         *BoardHumidityHeater `json:"humidity_heater,omitempty"`
	Barometer      *BoardBarometer      `json:"barometer,omitempty"`
	Thermocouple   *BoardThermocouple   `json:"thermocouple,omitempty"`
	Motion         *BoardMotion         `json:"motion,omitempty"`
	// HumiditySensor is the part the manifest lists at 0x40: "hdc2080" or "hdc2022" (which
	// chose the temperature formula behind hdc2080_c), "not_listed" (not measured, as on an
	// unconfigured board) or "conflicting" (both listed; not measured).
	HumiditySensor string `json:"humidity_sensor,omitempty"`
	// PressureSensor is the barometer the manifest lists for the environment's barometer
	// slot: "bmp388", "bmp384", "bmp580" or "bmp581" (each pair shares a chip ID, so the
	// manifest is what tells them apart), "not_listed" or "conflicting" (more than one
	// listed; none measured). bmp388_bmp384_c and pressure_pa are that part's readings,
	// whichever of the four it is.
	PressureSensor string          `json:"pressure_sensor,omitempty"`
	Rails          *BoardRails     `json:"rails,omitempty"`
	Regulator      *BoardRegulator `json:"regulator,omitempty"`
	// SHT3x and HIH8121 are the humidity sensors beside the HDC (tags 24 and 25), each
	// present when the manifest lists it.
	SHT3x   *BoardExtraHumidity `json:"sht3x,omitempty"`
	HIH8121 *BoardExtraHumidity `json:"hih8121,omitempty"`
	RTC     *BoardRTC           `json:"rtc,omitempty"`
	// RTCBackup is tag 27, present once a board with an RTC has read it.
	RTCBackup *BoardRTCBackup `json:"rtc_backup,omitempty"`
	// RTCTemperature is tag 26, present when the manifest lists a DS3231M or MAX31328.
	RTCTemperature *BoardRTCTemperature `json:"rtc_temperature,omitempty"`
	ATECC          *BoardATECC          `json:"atecc,omitempty"`
	EEPROM         *BoardEEPROM         `json:"eeprom,omitempty"`
	Resources      *BoardResources      `json:"resources,omitempty"`
	Network        *BoardNetwork        `json:"network,omitempty"`
	Receiver       *BoardReceiver       `json:"receiver,omitempty"`
	Firmware       string               `json:"firmware,omitempty"`
	Update         *BoardUpdate         `json:"update,omitempty"`
	// UpdateStatusRejected records a tag 9 this collector could not decode: a
	// state, trust profile, error domain or security bit from newer firmware,
	// or progress past the artifact length. The tag is skippable by design, so
	// the rest of the report stands and Update stays nil; the push session
	// counts and logs the rejection. Never served or stored.
	UpdateStatusRejected bool                      `json:"-"`
	Timing               *BoardTiming              `json:"timing,omitempty"`
	Reception            *reception.Sample         `json:"reception,omitempty"`
	ReceptionEvent       *reception.Sample         `json:"reception_event,omitempty"`
	ReceptionPower       *reception.PowerSample    `json:"reception_power,omitempty"`
	ReceptionPowerEvent  *reception.PowerEvent     `json:"reception_power_event,omitempty"`
	Snapshot             *reception.SnapshotResult `json:"snapshot,omitempty"`
}
type BoardEnvironment struct {
	ReadyMask       uint8    `json:"ready_mask"`
	MCP9808C        *float64 `json:"mcp9808_c"`
	HDC2080C        *float64 `json:"hdc2080_c"`
	BMP3C           *float64 `json:"bmp388_bmp384_c"`
	HumidityPercent *float64 `json:"humidity_percent"`
	PressurePa      *uint32  `json:"pressure_pa"`
}
type BoardRTC struct {
	Flags     uint8   `json:"flags"`
	Epoch     *uint64 `json:"unix_seconds"`
	SampledMS uint64  `json:"sampled_uptime_ms"`
}
type BoardATECC struct {
	CheckedMS  uint64 `json:"checked_uptime_ms"`
	Revision   string `json:"revision,omitempty"`
	ConfigLock string `json:"config_lock"`
	DataLock   string `json:"data_lock"`
	RNG        string `json:"rng_screening"`
}
type BoardEEPROM struct {
	Action            string `json:"action"`
	BoardUIDKind      string `json:"board_uid_kind,omitempty"`
	BoardUID          string `json:"board_uid,omitempty"`
	CapabilitiesValid bool   `json:"capabilities_valid"`
	Revision          uint8  `json:"revision"`
	ComponentCount    uint8  `json:"component_count"`
}
type BoardResources struct {
	SpoolPSRAM   bool   `json:"spool_psram"`
	Used         uint32 `json:"spool_used_bytes"`
	Capacity     uint32 `json:"spool_capacity_bytes"`
	Queued       uint32 `json:"spool_records"`
	Dropped      uint64 `json:"spool_dropped_records"`
	InternalFree uint32 `json:"internal_free_bytes"`
	PSRAMFree    uint32 `json:"psram_free_bytes"`
}
type BoardReceiver struct {
	Supported uint8    `json:"supported_mask"`
	Expected  uint8    `json:"expected_mask"`
	Tracked   [8]uint8 `json:"tracked"`
	Valid     uint8    `json:"valid_mask"`
	Jamming   uint8    `json:"jamming_state"`
	Spoofing  uint8    `json:"spoofing_state"`
	RFMS      uint64   `json:"rf_uptime_ms"`
	StatusMS  uint64   `json:"status_uptime_ms"`
}

func decodeObserverDetails(b []byte) (*ObserverDetails, error) {
	if len(b) < 24 || len(b) > 1024 || b[0] != 1 || b[1] == 0 || b[1]&^15 != 0 {
		return nil, ErrBadTelemetry
	}
	u16, u32, u64 := binary.BigEndian.Uint16, binary.BigEndian.Uint32, binary.BigEndian.Uint64
	d := &ObserverDetails{Version: 1, Reason: b[1], UptimeMS: u64(b[2:]), EventCount: u32(b[10:]), EventUptimeMS: u64(b[14:]), EventFlags: b[22], EventStates: b[23]}
	if d.EventUptimeMS > d.UptimeMS || d.EventFlags > 3 || d.EventStates > 15 || (d.EventCount == 0 && (d.EventFlags != 0 || d.EventStates != 0 || d.EventUptimeMS != 0)) {
		return nil, ErrBadTelemetry
	}
	var budget *SpoolBudget
	var seen [256]bool
	known := 0
	for off := 24; off < len(b); {
		if len(b)-off < 3 {
			return nil, ErrBadTelemetry
		}
		tag, n := b[off], int(u16(b[off+1:]))
		off += 3
		if tag == 0 || seen[tag] || n > len(b)-off {
			return nil, ErrBadTelemetry
		}
		seen[tag] = true
		v := b[off : off+n]
		off += n
		switch tag {
		case 31:
			// An unsupported boot extension must not discard the other measurements.
			if d.Boot = decodeBoardBoot(v); d.Boot == nil {
				continue
			}
		case 30:
			if n != 2 || v[0] != 1 || v[1] > 127 {
				continue
			}
			mask := v[1]
			d.UploadWithheld = &mask
		case 22:
			var err error
			d.Network, err = decodeNetwork(v, d.UptimeMS)
			if err != nil {
				return nil, err
			}
		case 17, 18:
			sample, err := reception.DecodeSample(v)
			if err != nil {
				return nil, ErrBadTelemetry
			}
			if tag == 17 {
				d.Reception = &sample
			} else {
				if sample.Boot == 0 || sample.Event == 0 {
					return nil, ErrBadTelemetry
				}
				d.ReceptionEvent = &sample
			}
		case 19:
			if n != 12 || v[0] != 1 || v[1] < 1 || v[1] > 4 || v[2]&^7 != 0 || v[3] != 0 || u64(v[4:]) == 0 {
				return nil, ErrBadTelemetry
			}
			d.Snapshot = &reception.SnapshotResult{ID: u64(v[4:]), Status: v[1], Scopes: v[2]}
		case 20:
			sample, err := reception.DecodePowerSample(v)
			if err != nil {
				return nil, ErrBadTelemetry
			}
			d.ReceptionPower = &sample
		case 21:
			event, err := reception.DecodePowerEvent(v)
			if err != nil {
				return nil, ErrBadTelemetry
			}
			d.ReceptionPowerEvent = &event
		case 1:
			if n != 14 || v[0]&^v[1] != 0 || v[1] > 7 {
				return nil, ErrBadTelemetry
			}
			e := &BoardEnvironment{ReadyMask: v[1]}
			temps := []**float64{&e.MCP9808C, &e.HDC2080C, &e.BMP3C}
			for i, dest := range temps {
				raw := int16(u16(v[2+2*i:]))
				valid := v[0]&(1<<i) != 0
				max := int16(12500)
				if i == 2 {
					max = 8500
				}
				if (valid && (raw < -4000 || raw > max)) || (!valid && raw != 0) {
					return nil, ErrBadTelemetry
				}
				if valid {
					value := float64(raw) / 100
					*dest = &value
				}
			}
			rh, pressure := u16(v[8:]), u32(v[10:])
			if rh > 10000 || (v[0]&2 == 0 && rh != 0) || (v[0]&4 == 0 && pressure != 0) || (v[0]&4 != 0 && (pressure < 30000 || pressure > 125000)) {
				return nil, ErrBadTelemetry
			}
			if v[0]&2 != 0 {
				value := float64(rh) / 100
				e.HumidityPercent = &value
			}
			if v[0]&4 != 0 {
				e.PressurePa = &pressure
			}
			d.Environment = e
		case 2:
			if n != 17 || v[0] > 31 || u64(v[9:]) > d.UptimeMS {
				return nil, ErrBadTelemetry
			}
			rtc := &BoardRTC{Flags: v[0], SampledMS: u64(v[9:])}
			epoch := u64(v[1:])
			if v[0]&16 != 0 {
				if v[0]&3 != 3 || epoch < 946684800 || epoch >= 4102444800 {
					return nil, ErrBadTelemetry
				}
				rtc.Epoch = &epoch
			} else if epoch != 0 {
				return nil, ErrBadTelemetry
			}
			d.RTC = rtc
		case 3:
			if n != 16 || u64(v) > d.UptimeMS || v[8] > 1 || v[13] > 3 || v[14] > 3 || v[15] > 3 {
				return nil, ErrBadTelemetry
			}
			locks := []string{"unknown", "unlocked", "locked", "invalid"}
			c := &BoardATECC{CheckedMS: u64(v), ConfigLock: locks[v[13]], DataLock: locks[v[14]], RNG: []string{"untested", "screening_pass", "repeating_output", "io_error"}[v[15]]}
			if v[8] != 0 {
				c.Revision = hex.EncodeToString(v[9:13])
			}
			d.ATECC = c
		case 4:
			const caps = 2 + boardid.Size // capabilities-valid, then revision and count
			if n != caps+3 || v[0] > 6 || v[1] > 1 || v[caps] > 1 {
				return nil, ErrBadTelemetry
			}
			m := &BoardEEPROM{Action: []string{"io_error", "initialization_required", "recovery_required", "replacement_confirmation_required", "invalid_manifest", "use_manifest", "absent"}[v[0]], CapabilitiesValid: v[caps] != 0, Revision: v[caps+1], ComponentCount: v[caps+2]}
			var uid boardid.ID
			copy(uid[:], v[2:caps])
			if v[1] != 0 {
				if uid.Validate() != nil || v[0] == 6 {
					return nil, ErrBadTelemetry
				}
				m.BoardUIDKind, m.BoardUID = uid.KindName(), uid.Hex()
			} else if uid != (boardid.ID{}) {
				return nil, ErrBadTelemetry
			}
			if (v[caps] != 0 && v[0] != 0 && v[0] != 3 && v[0] != 5) || (v[caps] != 0 && v[1] == 0) || (v[caps] == 0 && (v[caps+1] != 0 || v[caps+2] != 0)) || (v[0] == 5 && v[caps] == 0) {
				return nil, ErrBadTelemetry
			}
			d.EEPROM = m
		case 5:
			if n != 29 || v[0] > 1 || u32(v[1:]) > u32(v[5:]) {
				return nil, ErrBadTelemetry
			}
			d.Resources = &BoardResources{SpoolPSRAM: v[0] != 0, Used: u32(v[1:]), Capacity: u32(v[5:]), Queued: u32(v[9:]), Dropped: u64(v[13:]), InternalFree: u32(v[21:]), PSRAMFree: u32(v[25:])}
		case 6:
			if n != 29 || v[10] > 15 || v[11] > 3 || v[12] > 3 || v[1]&^v[0] != 0 || u64(v[13:]) > d.UptimeMS || u64(v[21:]) > d.UptimeMS {
				return nil, ErrBadTelemetry
			}
			r := &BoardReceiver{Supported: v[0], Expected: v[1], Valid: v[10], Jamming: v[11], Spoofing: v[12], RFMS: u64(v[13:]), StatusMS: u64(v[21:])}
			copy(r.Tracked[:], v[2:10])
			d.Receiver = r
		case 7:
			if n == 0 || n > 32 {
				return nil, ErrBadTelemetry
			}
			for _, c := range v {
				if c < 32 || c > 126 {
					return nil, ErrBadTelemetry
				}
			}
			d.Firmware = string(v)
		case 9:
			// Update status was made a skippable tag so an older collector keeps
			// the rest of the report; a value this collector's strict decoder
			// refuses (an enum from newer firmware, received > total after a
			// failed download) is treated as absent for the same reason — the
			// timing, firmware and environment tags beside it stay usable, and
			// the updates manager never sees the undecodable status.
			update, err := DecodeBoardUpdate(v)
			if err != nil {
				d.UpdateStatusRejected = true
				continue
			}
			d.Update = update
		case 8:
			var err error
			d.Timing, err = decodeBoardTiming(v, d.UptimeMS)
			if err != nil {
				return nil, err
			}
		case 10:
			var err error
			d.Heater, err = decodeHumidityHeater(v, d.UptimeMS)
			if err != nil {
				return nil, err
			}
		case 11:
			var err error
			if d.Barometer, err = decodeBarometer(v); err != nil {
				return nil, err
			}
		case 12:
			var err error
			if d.Thermocouple, err = decodeThermocouple(v); err != nil {
				return nil, err
			}
		case 13:
			var err error
			if d.Motion, err = decodeMotion(v, d.UptimeMS); err != nil {
				return nil, err
			}
		case 14:
			if n != 2 || v[0] != 1 || v[1] > 3 {
				return nil, ErrBadTelemetry
			}
			d.HumiditySensor = []string{"not_listed", "hdc2080", "hdc2022", "conflicting"}[v[1]]
		case 15:
			if n != 2 || v[0] != 1 || v[1] > 5 {
				return nil, ErrBadTelemetry
			}
			d.PressureSensor = []string{"not_listed", "bmp388", "bmp580", "bmp581", "conflicting", "bmp384"}[v[1]]
		case 16:
			var err error
			if d.Rails, err = decodeRails(v); err != nil {
				return nil, err
			}
		case 23:
			var err error
			if d.Regulator, err = decodeRegulator(v); err != nil {
				return nil, err
			}
		case 24, 25:
			h, err := decodeExtraHumidity(v, tag == 25)
			if err != nil {
				return nil, err
			}
			if tag == 24 {
				d.SHT3x = h
			} else {
				d.HIH8121 = h
			}
		case 26:
			var err error
			if d.RTCTemperature, err = decodeRTCTemperature(v); err != nil {
				return nil, err
			}
		case 29:
			// A budget augments a network snapshot and cannot stand alone.
			budget = decodeBudget(v)
			continue
		case 28:
			// A future or malformed lamp extension must not discard valid clock data.
			if n != 20 || v[0] != 1 || v[1]&^3 != 0 || v[2] > 2 || v[3] > 3 {
				continue
			}
			d.Attention = &BoardAttention{Panel: v[1]&1 != 0, Matched: v[1]&2 != 0,
				Lamp: []string{"off", "steady", "flashing"}[v[2]], Mode: []string{"normal", "three_seconds", "one_second", "record_only"}[v[3]],
				Active: u16(v[4:]), Displayed: u16(v[6:]), PeriodMS: u16(v[8:]), Crossings: u16(v[10:]), Signature: u32(v[12:]), Matches: u32(v[16:])}
		case 27:
			var err error
			if d.RTCBackup, err = decodeRTCBackup(v); err != nil {
				return nil, err
			}
		default:
			continue // bounded unknown extensions are skipped, not interpreted
		}
		known++
	}
	if d.Network != nil {
		d.Network.Budget = budget
	}
	if known == 0 {
		return nil, ErrBadTelemetry
	}
	return d, nil
}

// BoardAttention is a commanded state. Panel distinguishes boards without an LED.
type BoardAttention struct {
	Panel     bool   `json:"panel"`
	Lamp      string `json:"lamp"`
	Active    uint16 `json:"active"`
	Displayed uint16 `json:"displayed"`
	Mode      string `json:"mode"`
	Matched   bool   `json:"matched"`
	PeriodMS  uint16 `json:"period_ms"`
	Crossings uint16 `json:"crossings"`
	Signature uint32 `json:"signature"`
	Matches   uint32 `json:"matches"`
}
