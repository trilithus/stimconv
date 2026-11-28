// Package mapping turns analysed features into restim funscript axes for
// FOC-Stim, using the configurable strategies in config.Config.
package mapping

import (
	"fmt"
	"math"
	"sort"

	"github.com/trilithus/stimconv/internal/analysis"
	"github.com/trilithus/stimconv/internal/circuit"
	"github.com/trilithus/stimconv/internal/config"
	"github.com/trilithus/stimconv/internal/funscript"
	"github.com/trilithus/stimconv/internal/physio"
	"github.com/trilithus/stimconv/internal/threephase"
)

// Rendering modes of a channel's rhythm.
const (
	ModeSilent = iota
	ModeSteady // no fast rhythm: continuous-style pulses, volume follows the full envelope
	ModePulses // rhythm rendered as FOC pulse parameters
	ModeVolume // rhythm rendered through the volume axis
	ModeIFC    // joined: interferential beat rendered as pulse rate
	numModes
)

var modeNames = [numModes]string{"silent", "continuous", "pulses", "volume", "ifc"}

// Result is the mapped output.
type Result struct {
	Axes     []*funscript.Axis
	Warnings []string
	// ModeTime is the fraction of time spent in each rendering mode.
	ModeTime map[string]float64
	// Multiplexed is the fraction of time the A/B pairs were alternated.
	Multiplexed float64
}

type chanState struct {
	level    float64 // intensity driving volume/position
	carrier  float64 // original carrier (Hz)
	mode     int
	pf, w, r float64 // FOC pulse frequency (Hz), width (cycles), rise (cycles)
	rnd      float64
}

type counters struct {
	n                 int
	carrierLow, carHi int
	widthClamp        int
	pauseClamp        int
	rateConflict      int
	riseClamp         int
}

// Map converts features into axes.
func Map(f *analysis.Features, cfg config.Config) (*Result, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	step := cfg.StepMS / 1000
	n := int(f.Duration/step) + 1
	times := make([]float64, n)
	vol := make([]float64, n)
	carrier := make([]float64, n)
	pf := make([]float64, n)
	pw := make([]float64, n)
	pr := make([]float64, n)
	rnd := make([]float64, n)
	modes := make([]int, n)
	var e [4][]float64
	for i := range e {
		e[i] = make([]float64, n)
	}
	alpha := make([]float64, n)
	beta := make([]float64, n)
	var modeCount [numModes]int
	var cnt counters
	tau := cfg.TauUS * 1e-6
	foc := cfg.Limits()
	prevAlpha, prevBeta := 0.0, 0.0
	var prevE = [4]float64{1, 1, 1, 1}

	// pass 1: per-channel states and A/B independence
	states := make([][2]chanState, n)
	indep := make([]bool, n)
	for i := 0; i < n; i++ {
		t := float64(i) * step
		times[i] = t
		// the clamp counters are per step: a step counts once, whichever
		// channels and limits it hits
		var sc counters
		for c := 0; c < 2; c++ {
			states[i][c] = channelAt(f, c, t, step, cfg, tau, foc, &sc)
		}
		cnt.widthClamp += min(sc.widthClamp, 1)
		cnt.riseClamp += min(sc.riseClamp, 1)
		indep[i] = independent(f, states[i], t, cfg)
	}
	if cfg.Overlap == "auto" {
		indep = majority(indep, int(math.Round(cfg.AutoWindowS/step)))
	}
	muxSteps := 0

	// pass 2: render
	for i := 0; i < n; i++ {
		t := times[i]
		cs := states[i]
		dom := 0
		if cs[1].level > cs[0].level {
			dom = 1
		}
		lA, lB := cs[0].level, cs[1].level
		v := math.Max(lA, lB)
		mux := cfg.Topology == "dual" && v > 0 &&
			((cfg.Overlap == "multiplex" && math.Min(lA, lB) > 0.05*v) ||
				(cfg.Overlap == "auto" && indep[i] && math.Min(lA, lB) > 0.2*v))

		// shared carrier / pulse parameters
		var sh chanState
		switch cfg.Params {
		case "dominant", "constant":
			sh = cs[dom]
		case "weighted":
			sh = cs[dom]
			if lA+lB > 0 && cs[0].mode == cs[1].mode {
				wa, wb := lA/(lA+lB), lB/(lA+lB)
				sh.carrier = wa*cs[0].carrier + wb*cs[1].carrier
				sh.w = wa*cs[0].w + wb*cs[1].w
				sh.r = wa*cs[0].r + wb*cs[1].r
				sh.rnd = wa*cs[0].rnd + wb*cs[1].rnd
				if !mux && sh.mode == ModePulses && math.Min(lA, lB) > 0.2*v &&
					math.Abs(cs[0].pf-cs[1].pf) > 0.2*math.Max(cs[0].pf, cs[1].pf) {
					cnt.rateConflict++
				}
			} else if !mux && lA+lB > 0 && cs[1-dom].level > 0.2*v && cs[0].mode != cs[1].mode {
				cnt.rateConflict++
			}
		}

		switch cfg.Topology {
		case "dual":
			var pos [4]float64
			switch {
			case v <= 0:
				pos = prevE
			case cfg.Overlap == "dominant":
				pos = pairPos(dom, 0)
			case mux:
				muxSteps++
				c := 0
				if math.Mod(t*cfg.MuxHz, 1) >= 0.5 {
					c = 1
				}
				pos = pairPos(c, 0)
				v = cs[c].level
				sh.carrier = cs[c].carrier
				sh.mode, sh.pf, sh.w, sh.r, sh.rnd = cs[c].mode, cs[c].pf, cs[c].w, cs[c].r, cs[c].rnd
			default: // blend (also multiplex/auto when A and B are not independent)
				pos = pairPos(dom, math.Min(lA, lB)/v)
			}
			for k := range pos {
				e[k][i] = pos[k]
			}
			prevE = pos
		case "joined":
			ll := analysis.At(f.CLL, analysis.HopRate, t)
			lr := analysis.At(f.CLR, analysis.HopRate, t)
			rr := analysis.At(f.CRR, analysis.HopRate, t)
			if cfg.Position == "ab" {
				// FOC-Stim's A-B edge: currents (1, 1, 0) on outputs A, B, C
				prevAlpha, prevBeta = 0.5, math.Sqrt(3)/2
			} else if a, b, ok := threephase.Inverse(ll, lr, rr); ok && v > 0 {
				prevAlpha, prevBeta = a, b
			}
			alpha[i], beta[i] = prevAlpha, prevBeta
			// one current path: no common on which A and B could beat
			if cfg.IFC == "beat" && cfg.Position != "ab" && math.Min(lA, lB) > 0.2*v && v > 0 {
				beat := physio.Beat(cs[0].carrier, cs[1].carrier)
				// half-period pulses keep the minimum pause up to this beat
				if beat >= 3 && beat <= math.Min(cfg.MaxPulseHz(), 1/(2*cfg.MinPauseS())) {
					fc := clamp(sh.carrier, foc["frequency"])
					sh.mode = ModeIFC
					sh.pf = beat
					sh.w = clamp(0.5*fc/beat, foc["pulse_width"])
					sh.r = clamp(0.25*fc/beat, foc["pulse_rise_time"])
					sh.rnd = 0
				}
			}
		}
		if v <= 0 {
			sh.mode = ModeSilent
		}
		modeCount[sh.mode]++
		modes[i] = sh.mode
		vol[i] = v
		carrier[i] = clampCount(sh.carrier, foc["frequency"], &cnt.carrierLow, &cnt.carHi)
		if sh.mode != ModeSilent {
			var fit bool
			sh.pf, sh.w, fit = fitPause(sh.pf, sh.w, carrier[i], cfg)
			if fit && (sh.mode == ModePulses || sh.mode == ModeIFC) {
				cnt.pauseClamp++
			}
		}
		pf[i], pw[i], pr[i], rnd[i] = sh.pf, sh.w, sh.r, sh.rnd
		cnt.n++
	}
	holdThroughSilence(vol, carrier, pf, pw, pr, rnd)
	normalizeVolume(vol, cfg)
	var capped, capWorst float64
	if cfg.RestimDefaults() {
		capped, capWorst = compensateRestim(vol, carrier, pf, pw, modes, cfg)
	}

	res := &Result{ModeTime: map[string]float64{}, Multiplexed: float64(muxSteps) / float64(n)}
	for m, c := range modeCount {
		res.ModeTime[modeNames[m]] = float64(c) / float64(n)
	}
	add := func(name string, vals []float64) {
		r := cfg.Ranges[name]
		res.Axes = append(res.Axes, &funscript.Axis{Name: name, Min: r.Min, Max: r.Max, Times: times, Values: vals})
	}
	add("volume", vol)
	if cfg.Topology == "dual" {
		for k := 0; k < 4; k++ {
			add(fmt.Sprintf("e%d", k+1), e[k])
		}
	} else {
		add("alpha", alpha)
		add("beta", beta)
	}
	if cfg.Params != "constant" {
		add("frequency", carrier)
		add("pulse_frequency", pf)
		add("pulse_width", pw)
		add("pulse_rise_time", pr)
		add("pulse_interval_random", rnd)
	}
	res.Warnings = append(res.Warnings, cnt.warnings(cfg, foc)...)
	if capped >= 0.001 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("%.1f%% of the active time restim's default tau and pulse-frequency scaling could not be fully undone (volume capped at 100%%); those moments play up to %.1f dB weaker than recorded (lower restim_gain to keep them, at the cost of overall level)", 100*capped, 20*math.Log10(capWorst)))
	}
	res.Warnings = append(res.Warnings, rangeWarnings(res.Axes)...)
	return res, nil
}

// channelAt evaluates one channel at time t.
func channelAt(f *analysis.Features, c int, t, step float64, cfg config.Config, tau float64, foc map[string]config.Range, cnt *counters) chanState {
	ch := &f.Ch[c]
	var s chanState
	s.carrier = analysis.At(ch.Carrier, analysis.HopRate, t)
	ff := analysis.At(ch.FormFactor, analysis.HopRate, t)
	if ff <= 0 {
		ff = physio.SineFormFactor
	}
	rate := analysis.At(ch.Rate, analysis.FrameRate, t)
	mode := ModeSteady
	if rate > 0 {
		switch cfg.Rhythm {
		case "pulses":
			mode = ModePulses
		case "volume":
			mode = ModeVolume
		default:
			if physio.Fused(rate, cfg.FusionHz) {
				mode = ModePulses
			} else {
				mode = ModeVolume
			}
		}
	}
	var raw float64
	if mode == ModePulses {
		raw = analysis.At(ch.S, analysis.EnvRate, t)
	} else {
		raw = maxIn(ch.E, analysis.EnvRate, t-step/2, t+step/2)
	}
	if raw <= 0 {
		s.mode = ModeSilent
		s.pf, s.w, s.r = cfg.ContinuousPulseHz, 3, 2
		return s
	}
	if cfg.Intensity == "effective" {
		s.level = physio.Effective(raw, ff, s.carrier, cfg.RefCarrierHz, tau)
	} else {
		s.level = raw
	}
	fc := clamp(s.carrier, foc["frequency"])
	s.mode = mode
	if mode == ModePulses {
		duty := analysis.At(ch.Duty, analysis.FrameRate, t)
		attack := analysis.At(ch.Attack, analysis.FrameRate, t)
		s.pf = clamp(rate, config.Range{Min: foc["pulse_frequency"].Min, Max: cfg.MaxPulseHz()})
		w := duty / rate * fc
		s.w = clamp(w, foc["pulse_width"])
		if config.FOCMaxPulseS*fc < s.w {
			s.w = config.FOCMaxPulseS * fc
		}
		if s.w < w {
			cnt.widthClamp++
		}
		s.r = clampCount(attack*fc, foc["pulse_rise_time"], nil, &cnt.riseClamp)
		if j := analysis.At(ch.Jitter, analysis.FrameRate, t); j > 0.05 {
			s.rnd = math.Min(j, 1)
		}
	} else {
		s.pf, s.w = continuousTrain(fc, cfg, foc)
		s.r = foc["pulse_rise_time"].Min
	}
	return s
}

// continuousTrain is the pulse rate and width (cycles) of a steady segment at
// carrier fc. The longest-pulse train plays the longest pulse restim will
// pass on (FOC-Stim's 20 cycles / 35 ms, within the funscript range) and the
// minimum pause, so most of the time carries current; the fixed-rate train
// fills ContinuousPulseHz except for the pause (90% of it on firmware 1.x,
// which has none).
func continuousTrain(fc float64, cfg config.Config, foc map[string]config.Range) (pf, w float64) {
	maxW := math.Min(foc["pulse_width"].Max, config.FOCMaxPulseS*fc)
	if cfg.LongestPulse() {
		// restim reads the carrier and width clipped to the funscript ranges
		f := clamp(fc, cfg.Ranges["frequency"])
		w = math.Min(math.Min(foc["pulse_width"].Max, config.FOCMaxPulseS*f), cfg.Ranges["pulse_width"].Max)
		w = math.Max(w, foc["pulse_width"].Min)
		return math.Min(1/(w/f+cfg.MinPauseS()), cfg.MaxPulseHz()), w
	}
	pf = math.Min(cfg.ContinuousPulseHz, cfg.MaxPulseHz())
	if cfg.FW1() {
		return pf, clamp(0.9*fc/pf, config.Range{Min: foc["pulse_width"].Min, Max: maxW})
	}
	return pf, clamp((1/pf-cfg.MinPauseS())*fc, config.Range{Min: foc["pulse_width"].Min, Max: maxW})
}

// fitPause makes a pulse train playable with FOC-Stim's minimum pause, using
// the carrier and width as restim will read them from the funscripts. The rate
// is the rhythm, which matters more than charge per pulse, so the pulse is
// shortened first; the rate only drops once the pulse is at its minimum width.
// It reports whether anything changed.
func fitPause(pf, w, carrier float64, cfg config.Config) (float64, float64, bool) {
	fc := clamp(carrier, cfg.Ranges["frequency"])
	minW := math.Max(config.FOCLimits["pulse_width"].Min, cfg.Ranges["pulse_width"].Min)
	room := (1/pf - cfg.MinPauseS()) * fc
	if w <= room+1e-9 {
		return pf, w, false
	}
	if room >= minW {
		return pf, room, true
	}
	return 1 / (minW/fc + cfg.MinPauseS()), minW, true
}

// independent reports whether A and B carry different content at time t:
// both active and differing in carrier, rhythm or waveform correlation.
// Mono (or merely scaled) content is not independent; alternating pairs
// would only add an artificial rhythm there.
func independent(f *analysis.Features, cs [2]chanState, t float64, cfg config.Config) bool {
	lA, lB := cs[0].level, cs[1].level
	v := math.Max(lA, lB)
	if v <= 0 || math.Min(lA, lB) < 0.2*v {
		return false
	}
	if math.Abs(cs[0].carrier-cs[1].carrier) > 3 {
		return true
	}
	if cs[0].mode != cs[1].mode {
		return true
	}
	if cs[0].mode == ModePulses && math.Abs(cs[0].pf-cs[1].pf) > 0.2*math.Max(cs[0].pf, cs[1].pf) {
		return true
	}
	ll := analysis.At(f.CLL, analysis.HopRate, t)
	lr := analysis.At(f.CLR, analysis.HopRate, t)
	rr := analysis.At(f.CRR, analysis.HopRate, t)
	if ll > 0 && rr > 0 && lr/math.Sqrt(ll*rr) < cfg.AutoCorr {
		return true
	}
	return false
}

// majority smooths a boolean series with a centred majority vote over w
// samples, so the overlap strategy doesn't flicker.
func majority(in []bool, w int) []bool {
	if w <= 1 {
		return in
	}
	n := len(in)
	pre := make([]int, n+1)
	for i, b := range in {
		pre[i+1] = pre[i]
		if b {
			pre[i+1]++
		}
	}
	out := make([]bool, n)
	for i := range out {
		lo, hi := max(i-w/2, 0), min(i+w/2+1, n)
		out[i] = 2*(pre[hi]-pre[lo]) > hi-lo
	}
	return out
}

// pairPos returns the 4-phase position with pair `c` at full power and the
// other pair at `other` (0..1). FOC-Stim constrains positions so that the
// maximum is 1 and the three smallest sum to >= 1; these always satisfy it.
func pairPos(c int, other float64) [4]float64 {
	if c == 0 {
		return [4]float64{1, 1, other, other}
	}
	return [4]float64{other, other, 1, 1}
}

func maxIn(series []float32, rate, t0, t1 float64) float64 {
	i0, i1 := int(t0*rate), int(t1*rate)
	if i0 < 0 {
		i0 = 0
	}
	if i1 >= len(series) {
		i1 = len(series) - 1
	}
	m := 0.0
	for i := i0; i <= i1; i++ {
		if v := float64(series[i]); v > m {
			m = v
		}
	}
	return m
}

func clamp(v float64, r config.Range) float64 {
	return math.Max(r.Min, math.Min(r.Max, v))
}

func clampCount(v float64, r config.Range, lo, hi *int) float64 {
	if v < r.Min {
		if lo != nil {
			*lo++
		}
		return r.Min
	}
	if v > r.Max {
		if hi != nil {
			*hi++
		}
		return r.Max
	}
	return v
}

// holdThroughSilence keeps carrier/pulse parameters constant while silent so
// the parameter axes don't jump around.
func holdThroughSilence(vol []float64, series ...[]float64) {
	last := -1
	for i := range vol {
		if vol[i] > 0 {
			if last < 0 {
				for j := 0; j < i; j++ {
					for _, s := range series {
						s[j] = s[i]
					}
				}
			}
			last = i
			continue
		}
		if last >= 0 {
			for _, s := range series {
				s[i] = s[last]
			}
		}
	}
}

// RefLevel is the level abs normalisation maps to volume 1: cfg.RefLevel, or
// when that is 0 the level of full-scale audio. That is a full-scale square
// wave, the strongest signal the audio can carry, at FOC-Stim's lowest
// carrier: longer phases count as stronger in effective intensity, so no
// playable full-scale signal exceeds it. Its edges drive current spikes
// through the skin capacitance, so it is measured through the circuit model
// the way the analysis measures (peak and mean/peak form factor) rather than
// taken from the steady-state sine gain. Without the circuit model the audio
// is the level itself (peak 1, form factor 1).
func RefLevel(cfg config.Config) float64 {
	if cfg.RefLevel > 0 {
		return cfg.RefLevel
	}
	return fullScaleLevel(cfg, config.FOCLimits["frequency"].Min)
}

// fullScaleLevel is the analysis level of a full-scale square wave at f Hz
// through the circuit model: its peak current, or with effective intensity
// that peak weighted by form factor and phase efficacy like chanState does.
func fullScaleLevel(cfg config.Config, f float64) float64 {
	tau := cfg.TauUS * 1e-6
	if !cfg.Circuit.Enabled {
		if cfg.Intensity != "effective" {
			return 1
		}
		return physio.Effective(1, 1, f, cfg.RefCarrierHz, tau)
	}
	const sr = 48000
	m := circuit.New(cfg.Circuit, sr)
	n := int(0.2 * sr) // settle, then measure the last half
	var peak, sum float64
	for i := 0; i < n; i++ {
		x := 1.0
		if math.Mod(float64(i)*f/sr, 1) >= 0.5 {
			x = -1
		}
		y := math.Abs(m.Step(x))
		if i >= n/2 {
			peak = math.Max(peak, y)
			sum += y
		}
	}
	if peak <= 0 {
		return 1
	}
	if cfg.Intensity != "effective" {
		return peak
	}
	ff := sum / float64(n-n/2) / peak
	return physio.Effective(peak, ff, f, cfg.RefCarrierHz, tau)
}

func normalizeVolume(vol []float64, cfg config.Config) {
	var ref float64
	switch cfg.Normalize {
	case "abs":
		ref = RefLevel(cfg)
	case "peak", "p99":
		var nz []float64
		for _, v := range vol {
			if v > 0 {
				nz = append(nz, v)
			}
		}
		if len(nz) == 0 {
			return
		}
		sort.Float64s(nz)
		ref = nz[len(nz)-1]
		if cfg.Normalize == "p99" {
			ref = nz[len(nz)*99/100]
		}
	}
	if ref <= 0 {
		return
	}
	for i, v := range vol {
		x := math.Min(v/ref, 1)
		if cfg.Gamma != 1 {
			x = math.Pow(x, cfg.Gamma)
		}
		vol[i] = x
	}
}

func (c counters) warnings(cfg config.Config, lim map[string]config.Range) []string {
	var w []string
	pct := func(k int) float64 { return 100 * float64(k) / float64(max(c.n, 1)) }
	// with restim's default funscript kit, its ranges are the tighter limit
	whose := func(axis string) string {
		if lim[axis] != config.FOCLimits[axis] {
			return "restim's default funscript kit"
		}
		return "FOC-Stim"
	}
	if c.carHi > 0 {
		w = append(w, fmt.Sprintf("%.1f%% of the time the original carrier exceeds %s's %g Hz maximum and was clamped", pct(c.carHi), whose("frequency"), lim["frequency"].Max))
	}
	if c.carrierLow > 0 {
		w = append(w, fmt.Sprintf("%.1f%% of the time the original carrier is below %s's %g Hz minimum and was clamped", pct(c.carrierLow), whose("frequency"), lim["frequency"].Min))
	}
	if c.widthClamp > 0 {
		w = append(w, fmt.Sprintf("%.1f%% of the time rhythm bursts are longer than %s's pulse width limit (%g cycles / 35 ms) and were shortened; --rhythm volume keeps their full length", pct(c.widthClamp), whose("pulse_width"), lim["pulse_width"].Max))
	}
	if pct(c.pauseClamp) >= 0.1 { // a few steps change nothing audible
		src := "FOC-Stim's"
		if cfg.MinPauseS() > config.FOCMinPauseS {
			src = "restim's default burst gap's" // pulse_frequency range max -> minimum gap
		}
		w = append(w, fmt.Sprintf("%.1f%% of the time rhythm bursts left less than %s %g ms minimum pause; they were shortened to keep the rate, or the rate was lowered where they could not be", pct(c.pauseClamp), src, cfg.MinPauseS()*1000))
	}
	if c.riseClamp > 0 {
		w = append(w, fmt.Sprintf("%.1f%% of the time burst attacks exceed FOC-Stim's rise time limit (10 cycles) and were clamped", pct(c.riseClamp)))
	}
	if c.rateConflict > 0 {
		w = append(w, fmt.Sprintf("%.1f%% of the time A and B have different rhythms; FOC-Stim has one pulse rate, the louder channel's was used (--params)", pct(c.rateConflict)))
	}
	return w
}

// rangeWarnings reports values outside the funscript kit range (they are
// clamped when written) and suggests a wider range.
func rangeWarnings(axes []*funscript.Axis) []string {
	var w []string
	for _, a := range axes {
		lo, hi := math.Inf(1), math.Inf(-1)
		out := 0
		for _, v := range a.Values {
			lo, hi = math.Min(lo, v), math.Max(hi, v)
			if v < a.Min-1e-9 || v > a.Max+1e-9 {
				out++
			}
		}
		if out > 0 {
			w = append(w, fmt.Sprintf("%s: %.1f%% of values outside the funscript range %g..%g (data spans %.4g..%.4g); widen with --range %s=%.4g:%.4g and set the same range in restim's funscript kit",
				a.Name, 100*float64(out)/float64(len(a.Values)), a.Min, a.Max, lo, hi, a.Name, math.Min(lo, a.Min), math.Max(hi, a.Max)))
		}
	}
	return w
}

// RestimGain is the factor RestimTarget "defaults" scales the compensated
// volume by (Config.RestimGain; 1 for the "tuned" target). At 1 the volume
// is the recorded level with restim's default scaling undone, which a
// listening test matched to the original box (DAC 75 %, box knob 45 %)
// against FOC-Stim at knob 50 % and 120 mA. A step that would need more
// than volume 1 is capped (see compensateRestim).
func RestimGain(cfg config.Config) float64 {
	if !cfg.RestimDefaults() {
		return 1
	}
	return cfg.RestimGain
}

// compensateRestim makes restim's default volume tab play what the axes
// describe. With "Use burst gap" on, restim reads pulse_frequency as 1 / pause
// (its pulse rate becoming 1 / (width + pause)), so pulse_frequency becomes
// the pause that keeps the intended rate. The volume is divided by the
// pulse-frequency normalisation restim applies at that rate and, for
// "current" intensity, by its tau derating at the carrier, then scaled by
// RestimGain and capped at 1. Width and carrier are taken as restim reads
// them: clipped to the funscript ranges, the width to restim's 3-20 cycles
// and 35 ms.
//
// A steady step (continuous or volume-rendered rhythm) that would need more
// than volume 1 switches to the longest pulse the ranges allow and the
// minimum pause (under restim's defaults 10 cycles + 10 ms: 10 ms on at
// 50 Hz instead of 4.3 ms at 70 Hz at a 1 kHz carrier). Longer bursts lower
// the sensory threshold (physio.BurstEfficacy), so the volume it needs is
// divided by that gain, which keeps the felt level continuous across the
// switch. Rhythm pulses keep their width, which carries the rhythm.
//
// It returns the fraction of active steps still capped and the largest
// shortfall (needed / written volume).
func compensateRestim(vol, carrier, pf, pw []float64, modes []int, cfg config.Config) (capped, worst float64) {
	tau := cfg.TauUS * 1e-6
	gain := RestimGain(cfg)
	pwLim := config.FOCLimits["pulse_width"]
	active, over := 0, 0
	worst = 1
	for i := range vol {
		fc := clamp(carrier[i], cfg.Ranges["frequency"])
		w := math.Min(clamp(clamp(pw[i], cfg.Ranges["pulse_width"]), pwLim)/fc, config.FOCMaxPulseS)
		pause := math.Max(1/pf[i]-w, cfg.MinPauseS())
		pf[i] = 1 / pause
		c := physio.RestimPulseScale(1 / (w + pause))
		if cfg.Intensity != "effective" {
			c *= math.Min(physio.RestimDerating(cfg.RefCarrierHz, fc, tau), 1) // restim clips it
		}
		need := vol[i] * gain / c
		if need > 1 && (modes[i] == ModeSteady || modes[i] == ModeVolume) {
			wl := math.Min(math.Min(cfg.Ranges["pulse_width"].Max, pwLim.Max), config.FOCMaxPulseS*fc) / fc // s
			if wl > w {
				pl := cfg.MinPauseS()
				cl := physio.RestimPulseScale(1/(wl+pl)) * physio.BurstEfficacy(wl) / physio.BurstEfficacy(w)
				if cfg.Intensity != "effective" {
					cl *= math.Min(physio.RestimDerating(cfg.RefCarrierHz, fc, tau), 1)
				}
				pw[i], pf[i] = wl*fc, 1/pl
				need = vol[i] * gain / cl
			}
		}
		if vol[i] > 0 {
			active++
			if need > 1 {
				over++
				worst = math.Max(worst, need)
			}
		}
		vol[i] = math.Min(need, 1)
	}
	if active == 0 {
		return 0, 1
	}
	return float64(over) / float64(active), worst
}
