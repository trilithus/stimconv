package pipeline

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/trilithus/stimconv/internal/config"
	"github.com/trilithus/stimconv/internal/funscript"
)

// writeWAV writes a 16-bit stereo 650 Hz square burst train (20 Hz) on L and
// a steady 800 Hz square on R.
func writeWAV(t *testing.T, path string, seconds float64) {
	const sr = 44100
	n := int(seconds * sr)
	var pcm bytes.Buffer
	for i := 0; i < n; i++ {
		ts := float64(i) / sr
		l, r := 0.0, 0.5*math.Copysign(1, math.Sin(2*math.Pi*800*ts))
		if math.Mod(ts*20, 1) < 0.5 {
			l = 0.8 * math.Copysign(1, math.Sin(2*math.Pi*650*ts))
		}
		binary.Write(&pcm, binary.LittleEndian, [2]int16{int16(l * 32767), int16(r * 32767)})
	}
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+pcm.Len()))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(2), uint32(sr), uint32(sr * 4), uint16(4), uint16(16)} {
		binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(pcm.Len()))
	b.Write(pcm.Bytes())
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConvertWritesFunscripts(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "track.wav")
	writeWAV(t, in, 4)
	for _, topo := range []string{"dual", "joined"} {
		cfg := config.Tuned()
		cfg.Topology = topo
		var log bytes.Buffer
		res, err := Convert(context.Background(), cfg, Options{Input: in, Preset: "p_" + topo, Subfolder: true, PresetSuffix: true}, &log)
		if err != nil {
			t.Fatalf("%s: %v\n%s", topo, err, log.String())
		}
		out := filepath.Join(dir, "track.p_"+topo)
		if len(res.Files) == 0 || res.OutDir != out {
			t.Fatalf("%s: no files written (%+v)", topo, res)
		}
		want := "track.e1.funscript"
		if topo == "joined" {
			want = "track.alpha.funscript"
		}
		if _, err := os.Stat(filepath.Join(out, want)); err != nil {
			t.Errorf("%s: %v", topo, err)
		}
		if !strings.Contains(log.String(), res.Hints) {
			t.Errorf("%s: hints missing from log", topo)
		}
	}
}

func TestConvertCancelled(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "track.wav")
	writeWAV(t, in, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Convert(ctx, config.Tuned(), Options{Input: in}, &bytes.Buffer{}); err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestDefaultOutDir(t *testing.T) {
	in := filepath.Join("music", "song.mp3")
	if got, want := DefaultOutDir(in, "", "", false), "music"; got != want {
		t.Errorf("DefaultOutDir without sub-folder = %q, want the input's folder %q", got, want)
	}
	if got, want := DefaultOutDir(in, "", FolderPreset("", true), true), filepath.Join("music", "song.default"); got != want {
		t.Errorf("DefaultOutDir = %q, want %q", got, want)
	}
	if got, want := DefaultOutDir(in, "", FolderPreset("soft", false), true), filepath.Join("music", "song"); got != want {
		t.Errorf("DefaultOutDir without preset suffix = %q, want %q", got, want)
	}
}

func TestOutName(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "PEP11.fr.wav")
	writeWAV(t, in, 2)
	res, err := Convert(context.Background(), config.Tuned(), Options{Input: in, OutName: "PEP11", Subfolder: true}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "PEP11"); res.OutDir != want {
		t.Errorf("OutDir = %q, want %q", res.OutDir, want)
	}
	for _, f := range res.Files {
		if b := filepath.Base(f); !strings.HasPrefix(b, "PEP11.") || strings.Contains(b, ".fr.") {
			t.Errorf("funscript %q not named after OutName", b)
		}
	}
	out := t.TempDir()
	if _, err := Convert(context.Background(), config.Tuned(), Options{Input: in, OutDir: out, OutName: "PEP11"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "PEP11.md")); err != nil {
		t.Errorf("report not named after OutName: %v", err)
	}
	for _, bad := range []string{"a/b", `a\b`, "..", "x:y", "trail."} {
		if ValidateOutName(bad) == nil {
			t.Errorf("ValidateOutName(%q) accepted", bad)
		}
	}
	if _, err := Convert(context.Background(), config.Tuned(), Options{Input: in, OutName: "../x"}, &bytes.Buffer{}); err == nil {
		t.Error("Convert accepted a path as OutName")
	}
}

// By default the funscripts go next to the input with a <name>.md report,
// and a run with other options removes the axes it no longer writes, but no
// other files.
func TestNextToInputAndStaleRemoval(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "track.wav")
	writeWAV(t, in, 2)
	keep := []string{"track.funscript", "other.e1.funscript", "track.e1.notes"}
	for _, k := range keep {
		os.WriteFile(filepath.Join(dir, k), []byte("{}"), 0o644)
	}
	cfg := config.Tuned()
	cfg.Topology = "dual"
	res, err := Convert(context.Background(), cfg, Options{Input: in}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if res.OutDir != dir {
		t.Fatalf("OutDir = %q, want the input's folder %q", res.OutDir, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "track.md")); err != nil {
		t.Errorf("report next to the input should be track.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "track.e1.funscript")); err != nil {
		t.Fatal(err)
	}
	cfg.Topology = "joined"
	// without permission nothing is touched: an error listing the files,
	// or ErrDeclined when Confirm says no
	_, err = Convert(context.Background(), cfg, Options{Input: in}, &bytes.Buffer{})
	var ef *ExistingFilesError
	if !errors.As(err, &ef) || !strings.Contains(err.Error(), "track.e1.funscript (delete)") || !strings.Contains(err.Error(), "track.volume.funscript (overwrite)") {
		t.Fatalf("err = %v, want an ExistingFilesError listing overwrites and deletes", err)
	}
	asked := 0
	_, err = Convert(context.Background(), cfg, Options{Input: in, Confirm: func(c []Conflict) bool { asked = len(c); return false }}, &bytes.Buffer{})
	if err != ErrDeclined || asked != len(ef.Conflicts) {
		t.Fatalf("declined: err = %v, asked about %d files, want ErrDeclined and %d", err, asked, len(ef.Conflicts))
	}
	if _, err := os.Stat(filepath.Join(dir, "track.e1.funscript")); err != nil {
		t.Fatalf("a refused run changed files: %v", err)
	}
	var log bytes.Buffer
	if _, err := Convert(context.Background(), cfg, Options{Input: in, OverwriteFiles: true}, &log); err != nil {
		t.Fatal(err)
	}
	for _, ax := range []string{"e1", "e2", "e3", "e4"} {
		if _, err := os.Stat(filepath.Join(dir, "track."+ax+".funscript")); !os.IsNotExist(err) {
			t.Errorf("stale track.%s.funscript not removed (%v)", ax, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "track.alpha.funscript")); err != nil {
		t.Error(err)
	}
	if !strings.Contains(log.String(), "removed track.e1.funscript") {
		t.Errorf("removal not logged:\n%s", log.String())
	}
	for _, k := range append(keep, "track.wav") {
		if _, err := os.Stat(filepath.Join(dir, k)); err != nil {
			t.Errorf("%s must be kept: %v", k, err)
		}
	}
	// a dry run removes nothing
	cfg.Topology = "dual"
	if _, err := Convert(context.Background(), cfg, Options{Input: in, DryRun: true}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "track.alpha.funscript")); err != nil {
		t.Errorf("dry run removed a file: %v", err)
	}
}

func TestReadme(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "my track.wav")
	writeWAV(t, in, 2)
	cfg := config.Tuned()
	cfg.Topology, cfg.Gamma = "joined", 1.5

	// default folder -> README.md
	res, err := Convert(context.Background(), cfg, Options{Input: in, Preset: "soft", Subfolder: true}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(res.OutDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	md := string(b)
	for _, want := range []string{
		"converted from the audio drive signal in `my track.wav`",
		"restim " + RestimVersion, "FOC-Stim firmware " + FOCStimVersion, "Authored against FOC-Stim firmware " + config.CurrentFirmware.String(),
		"| Device wizard | Device type | FOC-Stim 3-phase |",
		"| Preset | soft |",
		"| `topology` | joined | yes |",
		"| `gamma` | 1.5 | no (default 1) |",
		"| `overlap` | auto (not used) | yes |", // dual-only option, topology is joined
		"| `ifc` | beat | yes |",
		"| `ranges.frequency.min` | 300 | no (default 500) |", // a tuned config against the restim-defaults default
		"`my track.alpha.funscript`",
		"## Setup",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("README lacks %q", want)
		}
	}
	// it gets shared, so no local paths
	if strings.Contains(md, dir) || strings.Contains(md, filepath.ToSlash(dir)) {
		t.Error("README contains the local input path")
	}
	// the recipient's part comes before the converter's
	if strings.Index(md, "## Setup") > strings.Index(md, "### stimconv settings") {
		t.Error("restim setup is not ahead of the stimconv settings")
	}
	// the settings block at the end reads back as the exact configuration
	if e, err := config.DecodePEM(b); err != nil || !reflect.DeepEqual(e.Config, cfg) || e.Preset != "soft" || e.Version == "" {
		t.Errorf("settings block: %v, %+v", err, e)
	}
	if c, err := config.Load(filepath.Join(res.OutDir, "README.md")); err != nil || !reflect.DeepEqual(c, cfg) {
		t.Errorf("config.Load of the report: %v", err)
	}
	if !strings.HasSuffix(strings.TrimSpace(md), "-----END "+config.PEMType+"-----\n```") {
		t.Error("the settings block is not the end of the report")
	}
	// every option is listed
	for _, o := range config.Options {
		if !strings.Contains(md, "`"+o.Key+"`") {
			t.Errorf("README lacks setting %s", o.Key)
		}
	}

	// chosen folder -> <name>.md
	out := filepath.Join(dir, "chosen")
	if _, err := Convert(context.Background(), cfg, Options{Input: in, OutDir: out}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "my track.md")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(out, "README.md")); err == nil {
		t.Error("README.md written to a chosen folder")
	}

	// dry run writes nothing
	dry := filepath.Join(dir, "dry")
	if _, err := Convert(context.Background(), cfg, Options{Input: in, OutDir: dry, DryRun: true}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dry); err == nil {
		t.Error("dry run created the output folder")
	}
}

func TestRestimSettings(t *testing.T) {
	cfg := config.Tuned()
	cfg.Intensity = "effective" // tau-matched volume
	axes := []*funscript.Axis{
		{Name: "frequency", Min: 300, Max: 2000, Values: []float64{250, 800, 2000}},
		{Name: "pulse_frequency", Min: 0, Max: 100, Values: []float64{20}},
		{Name: "volume", Min: 0, Max: 1, Values: []float64{0.5}},
	}
	got := map[string]RestimSetting{}
	for _, s := range RestimSettings(cfg, axes) {
		got[s.Name] = s
	}
	for name, change := range map[string]bool{
		"Minimum frequency [Hz]":                   true, // 300 written, restim 500
		"Maximum frequency [Hz]":                   true, // tau-matched to 2000, restim 1000
		"Nerve time constant [µs]":                 false,
		"Normalize intensity for pulse frequency":  true,
		"Use burst gap instead of pulse frequency": true,
		"frequency limit min – max":                true,
		"volume limit min – max":                   false,
		"Waveform amplitude [mA]":                  false,
	} {
		s, ok := got[name]
		if !ok {
			t.Errorf("%s missing", name)
		} else if s.Change != change {
			t.Errorf("%s: change = %v, want %v (%+v)", name, s.Change, change, s)
		}
	}
	// with plain peak current the volume is the recorded level, so restim's
	// carrier derating must be off (tau 0)
	cur := config.Tuned()
	for _, s := range RestimSettings(cur, axes) {
		if s.Name == "Nerve time constant [µs]" && (!s.Change || !strings.HasPrefix(s.Need, "0 ")) {
			t.Errorf("current intensity: tau row %+v, want 0 and a change", s)
		}
	}
	if s := got["Minimum frequency [Hz]"]; s.Need != "300 or lower" {
		t.Errorf("min carrier need %q: values must be clamped to the written range", s.Need)
	}
}

// A -defaults output asks only for the device wizard: the volume tab and
// the funscript kit stay at restim's defaults.
func TestRestimSettingsDefaultsTarget(t *testing.T) {
	cfg := config.Default()
	var axes []*funscript.Axis
	for _, n := range []string{"volume", "alpha", "beta", "frequency", "pulse_frequency", "pulse_width", "pulse_rise_time", "pulse_interval_random"} {
		r := cfg.Ranges[n]
		axes = append(axes, &funscript.Axis{Name: n, Min: r.Min, Max: r.Max, Values: []float64{r.Min, r.Max}})
	}
	for _, s := range RestimSettings(cfg, axes) {
		wantChange := s.Name == "Maximum frequency [Hz]" // tau derating is relative to it
		if s.Change != wantChange {
			t.Errorf("%s: change = %v, want %v (%+v)", s.Name, s.Change, wantChange, s)
		}
		if s.Change && s.Where != "Device wizard" {
			t.Errorf("%s: only the device wizard may change", s.Name)
		}
		if s.Name == "Waveform amplitude [mA]" && !strings.Contains(s.Need, "48%") {
			t.Errorf("amplitude row %q should give the headroom (48%%)", s.Need)
		}
	}
}

// The restim defaults in restim.go were read from the reference submodules;
// a submodule bump must update the versions (and re-check the defaults).
func TestReferenceVersions(t *testing.T) {
	const restim, foc = "../../reference/restim", "../../reference/FOC-Stim"
	if _, err := os.Stat(filepath.Join(foc, ".git")); err != nil {
		t.Logf("%s absent, skipped", foc)
	} else if out, err := exec.Command("git", "-C", foc, "describe", "--tags", "--always").Output(); err != nil {
		t.Skipf("git describe: %v", err)
	} else if got := strings.TrimSpace(string(out)); got != FOCStimVersion {
		t.Errorf("%s is at %s, restim.go says %s: re-check the defaults there and update the version", foc, got, FOCStimVersion)
	}
	if FOCStimVersion != config.CurrentFirmware.String() {
		t.Errorf("FOCStimVersion %s and config.CurrentFirmware %s differ", FOCStimVersion, config.CurrentFirmware)
	}
	// a fork with commits of its own and no release tags, so its version file
	b, err := os.ReadFile(filepath.Join(restim, "version.py"))
	if err != nil {
		t.Logf("%s absent, skipped", restim)
		return
	}
	if want := `VERSION = "` + RestimVersion + `"`; !strings.Contains(string(b), want) {
		t.Errorf("%s/version.py is %q, restim.go says %s: re-check the defaults there and update the version", restim, b, RestimVersion)
	}
}
