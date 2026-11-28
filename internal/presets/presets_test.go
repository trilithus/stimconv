package presets

import (
	"reflect"
	"strings"
	"testing"

	"github.com/trilithus/stimconv/internal/config"
)

func TestRoundTrip(t *testing.T) {
	Dir = t.TempDir()
	defer func() { Dir = "" }()
	c := config.Default()
	c.Topology, c.Gamma = "joined", 2
	if err := Save("mine", c); err != nil {
		t.Fatal(err)
	}
	nb := len(Builtins)
	if got := List(); len(got) != nb+1 || got[0] != Default || got[nb] != "mine" {
		t.Fatalf("List = %v", got)
	}
	l, err := Load("mine")
	if err != nil || l.Topology != "joined" || l.Gamma != 2 {
		t.Fatalf("Load = %+v, %v", l, err)
	}
	if d, _ := Load(Default); d.Gamma != config.Default().Gamma {
		t.Fatal("default preset not default")
	}
	for _, b := range Builtins {
		if Save(b.Name, c) == nil || Delete(b.Name) == nil || Save(FolderName(b.Name), c) == nil {
			t.Fatalf("built-in preset %s must be read-only", b.Name)
		}
	}
	if err := Delete("mine"); err != nil || len(List()) != nb {
		t.Fatal("delete failed")
	}
}

func TestValidateName(t *testing.T) {
	for _, ok := range []string{"mine", "Quad_soft-2", "a", strings.Repeat("x", 64)} {
		if err := ValidateName(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "has space", "dot.name", "../up", `back\slash`, "colon:", "ümlaut",
		strings.Repeat("x", 65), "default", "Default", "CON", "nul", "com1", "LPT9"} {
		if ValidateName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if FolderName(Default) != "tri-original-defaults" || FolderName("[tri-original]") != "tri-original" ||
		FolderName("my-preset") != "my-preset" || FolderName("bad name") != "tri-original-defaults" {
		t.Error("FolderName")
	}
}

// The built-ins differ only in what they are meant to: topology, the
// original (abs, gamma 1, no circuit, current) vs normalized (p99, gamma
// 0.85, circuit, effective) volume, and the beat imitation of tri-original.
func TestBuiltins(t *testing.T) {
	if c, _ := Load(Default); !reflect.DeepEqual(c, config.Default()) {
		t.Errorf("default built-in %s differs from config.Default", Default)
	}
	for _, c := range []struct {
		name, topology, normalize, intensity, ifc string
		gamma                                     float64
		circuit                                   bool
	}{
		{"[quad-original]", "dual", "abs", "current", "beat", 1, false},
		{"[quad-normalized]", "dual", "p99", "effective", "beat", 0.85, true},
		{"[tri-original]", "joined", "abs", "current", "beat", 1, false},
		{"[tri-original-smooth]", "joined", "abs", "current", "off", 1, false},
		{"[tri-normalized]", "joined", "p99", "effective", "beat", 0.85, true},
		{"[mono-original]", "joined", "abs", "current", "off", 1, false},
	} {
		b, ok := Lookup(c.name)
		if !ok {
			t.Errorf("%s missing", c.name)
			continue
		}
		g := b.Config()
		if g.Topology != c.topology || g.Normalize != c.normalize || g.Intensity != c.intensity || g.IFC != c.ifc ||
			g.Gamma != c.gamma || g.Circuit.Enabled != c.circuit || g.RefLevel != 0 || g.Validate() != nil {
			t.Errorf("%s = %+v", c.name, g)
		}
		if b.Desc == "" || ValidateName(FolderName(c.name)) == nil {
			t.Errorf("%s: needs a description and a reserved folder name", c.name)
		}
	}
	for _, b := range Builtins {
		if want := map[bool]string{true: "ab", false: "track"}[strings.HasPrefix(b.Name, "[mono-original")]; b.Config().Position != want {
			t.Errorf("%s: position %q, want %q", b.Name, b.Config().Position, want)
		}
	}
	// every base built-in has a -fw2-70hz copy with restim's pulse width range
	// and a -defaults copy for an untouched restim
	base := Builtins[len(Builtins)/3 : 2*len(Builtins)/3] // -defaults copies come first
	for _, b := range base {
		c, ok := Lookup(strings.TrimSuffix(b.Name, "]") + "-defaults]")
		if !ok {
			t.Errorf("%s: no -defaults copy", b.Name)
			continue
		}
		want, got := b.Config(), c.Config()
		if got.RestimTarget != "defaults" || got.Validate() != nil {
			t.Errorf("%s copy = %+v", b.Name, got)
		}
		for k, r := range got.Ranges {
			if r != config.RestimKitRanges[k] {
				t.Errorf("%s copy: range %s = %v, want restim's %v", b.Name, k, r, config.RestimKitRanges[k])
			}
		}
		if !got.Circuit.Enabled {
			t.Errorf("%s copy: circuit model off", b.Name)
		}
		got.RestimTarget, got.Ranges, got.Circuit.Enabled = want.RestimTarget, want.Ranges, want.Circuit.Enabled
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s copy differs in more than the restim target and circuit model", b.Name)
		}
	}
	for _, b := range base {
		c, ok := Lookup(strings.TrimSuffix(b.Name, "]") + "-fw2-70hz]")
		if !ok {
			t.Errorf("%s: no -fw2-70hz copy", b.Name)
			continue
		}
		want := b.Config()
		got := c.Config()
		if want.ContinuousPulse != "rate" || got.ContinuousPulse != "rate" || got.ContinuousPulseHz != 70 ||
			got.Firmware != config.CurrentFirmware || got.Ranges["pulse_width"] != (config.Range{Min: 4, Max: 10}) || got.Validate() != nil {
			t.Errorf("%s copy = %+v", b.Name, got)
		}
		got.ContinuousPulse, got.Ranges = want.ContinuousPulse, want.Ranges
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s copy differs in more than the pulse train", b.Name)
		}
	}
	if _, ok := Lookup("tri-original"); !ok {
		t.Error("Lookup without brackets")
	}
}
