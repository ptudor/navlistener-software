package frame

// CAMF v1.2 §3.7.4 and Annex C §§18.4.1–18.4.35. A4 selects the
// sequence of D-fields in A18. Any remaining low bits are reserved.
var dcxHazardLayout = map[uint64][]int{
	4: {32, 33}, 5: {31}, 6: {34}, 9: {30}, 10: {30}, 11: {30},
	15: {28}, 16: {24}, 18: {24}, 19: {27}, 21: {24}, 23: {25},
	27: {23}, 30: {23}, 32: {20}, 33: {19}, 36: {1, 2, 3, 4}, 37: {21},
	43: {5}, 44: {5}, 47: {8, 5}, 51: {26, 35}, 53: {26, 35},
	55: {29}, 56: {29}, 57: {29}, 58: {29}, 60: {29},
	63: {6}, 64: {8, 9, 16, 11}, 65: {18}, 68: {15}, 69: {17, 13},
	70: {12}, 71: {6}, 72: {16}, 74: {9, 13}, 75: {13, 8}, 76: {14, 13},
	77: {8, 9, 10, 16}, 79: {8, 9, 11}, 80: {7, 8, 9}, 81: {8, 6}, 82: {36, 8, 9}, 103: {22},
}

var dcxDetailFields = [...]struct {
	name string
	bits int
}{
	1: {"magnitude", 4}, 2: {"seismic_coefficient", 3}, 3: {"epicenter_azimuth_deg", 4}, 4: {"epicenter_distance_factor", 4},
	5: {"wave_height_m", 3}, 6: {"temperature_c", 4}, 7: {"hurricane_category", 3}, 8: {"wind_speed", 4},
	9: {"rainfall_mm_per_hour", 3}, 10: {"damage_category", 3}, 11: {"tornado_probability", 3}, 12: {"hail_scale", 4},
	13: {"visibility", 4}, 14: {"snow_depth_cm", 5}, 15: {"flood_severity", 2}, 16: {"lightning_intensity", 3},
	17: {"fog_level", 3}, 18: {"drought_level", 2}, 19: {"avalanche_warning_level", 3}, 20: {"ash_fall", 3},
	21: {"geomagnetic_scale", 3}, 22: {"threat_level", 3}, 23: {"fire_risk_level", 3}, 24: {"water_quality", 3},
	25: {"uv_index", 4}, 26: {"cases_per_100000", 5}, 27: {"noise_db", 4}, 28: {"air_quality_index", 3},
	29: {"outage_duration", 5}, 30: {"nuclear_event_scale", 4}, 31: {"chemical_hazard_type", 4}, 32: {"biohazard_level", 2},
	33: {"biohazard_type", 2}, 34: {"explosive_hazard_type", 2}, 35: {"infection_type", 6}, 36: {"typhoon_category", 3},
}
