package config

import "sort"

// Kind is the value type of an Option.
type Kind int

const (
	Enum  Kind = iota // string, one of Choices
	Float             // float64
	Bool              // bool
)

// Choice is one allowed value of an Enum option.
type Choice struct {
	Value, Label string
}

// Option describes one Config field for a user interface: label, help text,
// grouping and accessors. The CLI flags are defined separately in main.go.
type Option struct {
	Key      string // JSON path, e.g. "gamma" or "circuit.turns"
	Label    string
	Help     string
	Group    string
	Kind     Kind
	Choices  []Choice
	Advanced bool              // only shown in expert mode
	OnlyIf   func(Config) bool // nil = always relevant
	Get      func(*Config) any
	Set      func(*Config, any)
}

// Option groups, in display order.
const (
	GroupOutput   = "Output type"
	GroupBasic    = "Basic"
	GroupMixing   = "Rhythm and A/B mixing"
	GroupLevel    = "Intensity and envelope"
	GroupSampling = "Output sampling"
	GroupCircuit  = "Original circuit model"
	GroupRanges   = "Funscript ranges (must match restim's funscript kit)"
)

func isDual(c Config) bool   { return c.Topology == "dual" }
func isJoined(c Config) bool { return c.Topology == "joined" }

func str(name, label, help, group string, adv bool, only func(Config) bool, p func(*Config) *string, ch ...Choice) Option {
	return Option{Key: name, Label: label, Help: help, Group: group, Kind: Enum, Choices: ch, Advanced: adv, OnlyIf: only,
		Get: func(c *Config) any { return *p(c) }, Set: func(c *Config, v any) { *p(c) = v.(string) }}
}

func num(name, label, help, group string, adv bool, only func(Config) bool, p func(*Config) *float64) Option {
	return Option{Key: name, Label: label, Help: help, Group: group, Kind: Float, Advanced: adv, OnlyIf: only,
		Get: func(c *Config) any { return *p(c) }, Set: func(c *Config, v any) { *p(c) = v.(float64) }}
}

func circ(name, label, help string, p func(*Circuit) *float64) Option {
	return num("circuit."+name, label, help, GroupCircuit, true,
		func(c Config) bool { return c.Circuit.Enabled }, func(c *Config) *float64 { return p(&c.Circuit) })
}

// Options lists every Config field in display order. The first entry is the
// output type (topology), the most commonly changed setting.
var Options = buildOptions()

func buildOptions() []Option {
	o := []Option{
		str("topology", "Output", "Quad-phase: channel A on e1/e2 and B on e3/e4 (restim FOC-Stim 4-phase). Tri-phase: commons tied, written as alpha/beta (restim FOC-Stim 3-phase).",
			GroupOutput, false, nil, func(c *Config) *string { return &c.Topology },
			Choice{"dual", "Quad-phase (4 electrodes, FOC-Stim 4-phase)"}, Choice{"joined", "Tri-phase (commons joined, FOC-Stim 3-phase)"}),
		str("restim_target", "restim settings", "tuned: the output expects the restim settings the report lists (tau 0, burst gap and pulse-frequency normalisation off, funscript kit ranges as below); best fidelity. defaults: only the device wizard is changed (carrier limits, maximum at the reference carrier, and the amplitude); restim's volume tab and funscript kit stay at their defaults. The carrier and pulse width then stay inside the kit ranges (500-1000 Hz, 4-10 cycles), pulse_frequency is written as restim's burst gap, and the volume is pre-compensated for restim's tau and pulse-frequency scaling, capped where restim's scaling cannot be undone within volume 100%.",
			GroupOutput, false, nil, func(c *Config) *string { return &c.RestimTarget },
			Choice{"tuned", "tuned (change restim as the report lists)"}, Choice{"defaults", "restim defaults (device wizard only)"}),
		num("restim_gain", "restim volume gain", "restim defaults: scales the volume after restim's default tau and pulse-frequency scaling is undone. 1 plays the recorded level (matched by listening to the original box at DAC 75 %, box knob 45 % against FOC-Stim knob 50 % at 120 mA); moments that would need more than volume 100% are capped. Lower it to keep those moments, at the cost of overall level.",
			GroupOutput, true, func(c Config) bool { return c.RestimDefaults() }, func(c *Config) *float64 { return &c.RestimGain }),
		{Key: "firmware", Label: "FOC-Stim firmware", Help: "The firmware the pulse timing is written for, recorded in the report. 2.x (with restim v1.67) pauses at least 5 ms between pulses; 1.x (with restim v1.66) has no minimum pause and accepts at most 100 pulses/s. " + MinFirmware.String() + " is the oldest supported firmware.",
			Group: GroupOutput, Kind: Enum, Advanced: true, Choices: firmwareChoices(),
			Get: func(c *Config) any {
				if c.Firmware.IsZero() {
					return CurrentFirmware.String()
				}
				return c.Firmware.String()
			},
			Set: func(c *Config, v any) {
				if f, err := ParseFirmware(v.(string)); err == nil {
					c.Firmware = f
				}
			}},

		str("overlap", "When A and B overlap", "auto multiplexes only independent A/B content; blend mixes positions; dominant follows the louder channel; multiplex always alternates.",
			GroupBasic, false, isDual, func(c *Config) *string { return &c.Overlap },
			Choice{"auto", "auto"}, Choice{"blend", "blend"}, Choice{"dominant", "dominant"}, Choice{"multiplex", "multiplex"}),
		str("rhythm", "Render rhythm as", "pulses uses FOC pulse axes; volume modulates the volume axis; auto chooses by the fusion frequency.",
			GroupBasic, false, nil, func(c *Config) *string { return &c.Rhythm },
			Choice{"auto", "auto"}, Choice{"pulses", "pulses"}, Choice{"volume", "volume"}),
		str("intensity", "Volume measure", "effective: strength-duration matched (restim's tau then compensates carrier changes); current: peak electrode current.",
			GroupBasic, false, nil, func(c *Config) *string { return &c.Intensity },
			Choice{"effective", "effective (strength-duration)"}, Choice{"current", "current"}),
		str("normalize", "Volume normalisation", "p99: 99th percentile maps to volume 1; peak: the maximum does; abs: divide by the reference level.",
			GroupBasic, false, nil, func(c *Config) *string { return &c.Normalize },
			Choice{"p99", "p99"}, Choice{"peak", "peak"}, Choice{"abs", "abs"}),
		num("gamma", "Volume gamma", "Volume exponent after normalisation (1 = linear, >1 = quieter low levels).",
			GroupBasic, false, nil, func(c *Config) *float64 { return &c.Gamma }),

		num("mux_hz", "Multiplex rate (Hz)", "A/B alternation rate. restim ramps positions over ~30-45 ms, so keep <= 4.",
			GroupMixing, true, isDual, func(c *Config) *float64 { return &c.MuxHz }),
		num("auto_corr", "Independence correlation", "auto overlap: L/R correlation below which A and B count as independent.",
			GroupMixing, true, isDual, func(c *Config) *float64 { return &c.AutoCorr }),
		num("auto_window_s", "Independence window (s)", "auto overlap: majority window for the multiplex decision.",
			GroupMixing, true, isDual, func(c *Config) *float64 { return &c.AutoWindowS }),
		str("params", "Carrier/rhythm merge", "How differing A/B carrier and rhythm are merged. constant writes no pulse axes.",
			GroupMixing, true, nil, func(c *Config) *string { return &c.Params },
			Choice{"weighted", "weighted"}, Choice{"dominant", "dominant"}, Choice{"constant", "constant"}),
		num("fusion_hz", "Fusion frequency (Hz)", "auto rhythm: rhythms at or above this rate become FOC pulses.",
			GroupMixing, true, nil, func(c *Config) *float64 { return &c.FusionHz }),
		str("continuous_pulse", "Continuous pulse train", "Steady or volume-rendered segments on firmware 2.x. fixed rate (default): continuous_pulse_hz, the pulse filling the period except for FOC-Stim's 5 ms minimum pause (70 Hz: 9.3 ms on); above ~50-66 Hz the rate itself is not felt. longest: the longest pulse FOC-Stim allows (20 cycles, at most 35 ms) and the pause, so more of the time carries current, but the rate (28-55 Hz) is felt and follows the carrier; for comparison.",
			GroupMixing, true, func(c Config) bool { return !c.FW1() }, func(c *Config) *string { return &c.ContinuousPulse },
			Choice{"rate", "fixed rate"}, Choice{"longest", "longest pulses"}),
		num("continuous_pulse_hz", "Continuous pulse rate (Hz)", "Rate of the fixed-rate continuous train. Firmware 2.x: pulses fill the period except for the 5 ms minimum pause (70 Hz plays 9.3 ms on, 100 Hz only 5 ms). Firmware 1.x: pulses fill 90% of the period; 100 Hz was the default then.",
			GroupMixing, true, func(c Config) bool { return !c.LongestPulse() }, func(c *Config) *float64 { return &c.ContinuousPulseHz }),
		str("position", "Tri-phase position", "track: the A/B relation sets the position across three electrodes. ab: current only between FOC-Stim outputs A and B (two electrodes, C unconnected), as the original box played a mono track on one channel.",
			GroupBasic, false, isJoined, func(c *Config) *string { return &c.Position },
			Choice{"track", "from the track (3 electrodes)"}, Choice{"ab", "A-B only (2 electrodes)"}),
		str("ifc", "Interferential beat", "Tri-phase: render the beat |fA-fB| of different carriers as rhythm, or ignore it.",
			GroupMixing, true, isJoined, func(c *Config) *string { return &c.IFC },
			Choice{"beat", "beat"}, Choice{"off", "off"}),

		num("tau_us", "Chronaxie tau (µs)", "Nerve chronaxie; must match restim's tau setting (restim's default is 355).",
			GroupLevel, true, func(c Config) bool { return c.Intensity == "effective" || c.RestimDefaults() }, func(c *Config) *float64 { return &c.TauUS }),
		num("ref_carrier_hz", "Reference carrier (Hz)", "Carrier at which restim applies no tau derating (FOC maximum carrier).",
			GroupLevel, true, func(c Config) bool { return c.Intensity == "effective" || c.RestimDefaults() }, func(c *Config) *float64 { return &c.RefCarrierHz }),
		num("ref_level", "Reference level", "abs normalisation: level mapped to volume 1. 0 = auto: the level of full-scale audio (a full-scale square at FOC-Stim's lowest carrier through the circuit model), so a track peaking at half scale reaches about half volume.",
			GroupLevel, true, func(c Config) bool { return c.Normalize == "abs" }, func(c *Config) *float64 { return &c.RefLevel }),
		num("silence_db", "Silence threshold (dB)", "Envelope below the track maximum by this many dB is silence.",
			GroupLevel, true, nil, func(c *Config) *float64 { return &c.SilenceDB }),
		num("mod_split_hz", "Envelope split (Hz)", "Split between slow (volume/position) and fast (rhythm) envelope.",
			GroupLevel, true, nil, func(c *Config) *float64 { return &c.ModSplitHz }),

		num("step_ms", "Sampling step (ms)", "Funscript sampling step before simplification.",
			GroupSampling, true, nil, func(c *Config) *float64 { return &c.StepMS }),
		num("epsilon", "Simplification tolerance", "Tolerance in funscript position units (0 = off).",
			GroupSampling, true, nil, func(c *Config) *float64 { return &c.Epsilon }),

		{Key: "circuit.enabled", Label: "Model the circuit", Help: "Model the original amplifier, transformer and skin, so analysis runs on electrode current.",
			Group: GroupCircuit, Kind: Bool, Advanced: true,
			Get: func(c *Config) any { return c.Circuit.Enabled }, Set: func(c *Config, v any) { c.Circuit.Enabled = v.(bool) }},
		circ("amp_v_peak", "Amplifier peak (V)", "Amplifier volts at full-scale audio.", func(c *Circuit) *float64 { return &c.AmpVPeak }),
		circ("series_r", "Series resistor (Ω)", "Series resistor.", func(c *Circuit) *float64 { return &c.SeriesR }),
		circ("winding_r", "Winding resistance (Ω)", "Primary winding resistance.", func(c *Circuit) *float64 { return &c.WindingR }),
		circ("turns", "Transformer ratio", "Secondary:primary voltage ratio.", func(c *Circuit) *float64 { return &c.Turns }),
		circ("mag_l", "Magnetising inductance (H)", "Primary magnetising inductance.", func(c *Circuit) *float64 { return &c.MagL }),
		circ("skin_r", "Skin resistance (Ω)", "Series skin/electrode resistance.", func(c *Circuit) *float64 { return &c.SkinR }),
		circ("skin_par_r", "Skin parallel R (Ω)", "Parallel skin resistance.", func(c *Circuit) *float64 { return &c.SkinParR }),
		circ("skin_par_c", "Skin parallel C (F)", "Parallel skin capacitance.", func(c *Circuit) *float64 { return &c.SkinParC }),
	}
	axes := make([]string, 0, len(Default().Ranges))
	for k := range Default().Ranges {
		axes = append(axes, k)
	}
	sort.Strings(axes)
	for _, ax := range axes {
		for _, end := range []string{"min", "max"} {
			o = append(o, rangeOpt(ax, end))
		}
	}
	return o
}

func rangeOpt(axis, end string) Option {
	only := func(c Config) bool {
		switch axis {
		case "e1", "e2", "e3", "e4":
			return isDual(c)
		case "alpha", "beta":
			return isJoined(c)
		}
		return true
	}
	return Option{Key: "ranges." + axis + "." + end, Label: axis + " " + end,
		Help:  "Funscript position 0..100 maps linearly onto this range; set the same range in restim.",
		Group: GroupRanges, Kind: Float, Advanced: true, OnlyIf: only,
		Get: func(c *Config) any {
			r := c.Ranges[axis]
			if end == "min" {
				return r.Min
			}
			return r.Max
		},
		Set: func(c *Config, v any) {
			// copy-on-write so configs sharing the map stay independent
			m := make(map[string]Range, len(c.Ranges))
			for k, r := range c.Ranges {
				m[k] = r
			}
			r := m[axis]
			if end == "min" {
				r.Min = v.(float64)
			} else {
				r.Max = v.(float64)
			}
			m[axis] = r
			c.Ranges = m
		}}
}

// firmwareChoices are the firmware releases the GUI offers: the current one
// and the last 1.x (unsupported, kept for reproducing old output).
func firmwareChoices() []Choice {
	return []Choice{
		{CurrentFirmware.String(), CurrentFirmware.String() + " (2.x, restim v1.67)"},
		{Firmware1.String(), Firmware1.String() + " (1.x, restim v1.66; unsupported)"},
	}
}
