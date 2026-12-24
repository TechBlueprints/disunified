package arubamas

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The switch's description is authoritative, and LLDP corrects it only when
// the description does not already name the neighbour. An operator's
// annotation around the name survives; a stale name or a generated interface
// name is replaced.
func TestReconcileDescriptions(t *testing.T) {
	ifaces := map[string]*ifaceBlock{
		"GE0/0/0": {Name: "GE0/0/0", Desc: "Drogon01 10GBE"}, // annotation, keep
		"GE0/0/1": {Name: "GE0/0/1", Desc: "crow.got.com"},   // short name case, keep
		"GE0/0/2": {Name: "GE0/0/2", Desc: ""},               // undescribed, write
		"GE0/0/3": {Name: "GE0/0/3", Desc: "drogron02"},      // stale typo, write
		"GE0/0/4": {Name: "GE0/0/4", Desc: "Drogon04 | PP4"}, // annotation, keep
		"GE0/0/5": {Name: "GE0/0/5", Desc: "GE0/0/5"},        // generated name, never in Desc
	}
	lldp := []lldpRow{
		{Local: "GE0/0/0", SystemName: "drogon01.gravyflex.ca"},
		{Local: "GE0/0/1", SystemName: "Crow"},
		{Local: "GE0/0/2", SystemName: "drogon02.gravyflex.ca"},
		{Local: "GE0/0/3", SystemName: "drogon02.gravyflex.ca"},
		{Local: "GE0/0/4", SystemName: "drogon04.gravyflex.ca"},
		{Local: "GE0/0/5", SystemName: "nettles-uplink"},
		{Local: "MGMT", SystemName: "should-be-ignored"},
	}
	changed := reconcileDescriptions(ifaces, lldp)
	want := map[string]string{
		"GE0/0/2": "drogon02.gravyflex.ca",
		"GE0/0/3": "drogon02.gravyflex.ca",
		"GE0/0/5": "nettles-uplink",
	}
	if len(changed) != len(want) {
		t.Fatalf("reconcileDescriptions = %+v, want %d rewrites", changed, len(want))
	}
	for _, ch := range changed {
		if want[ch.IfName] != ch.Want {
			t.Errorf("%s: want %q, got %q (had %q)", ch.IfName, want[ch.IfName], ch.Want, ch.Had)
		}
	}
}

// A neighbour that advertises no name names nothing, and silence is not
// evidence that a description is wrong.
func TestReconcileNeedsAName(t *testing.T) {
	ifaces := map[string]*ifaceBlock{"GE0/0/1": {Name: "GE0/0/1", Desc: "truenas"}}
	if got := reconcileDescriptions(ifaces, []lldpRow{{Local: "GE0/0/1"}}); len(got) != 0 {
		t.Errorf("rewrote a description from an unnamed neighbour: %+v", got)
	}
	if got := reconcileDescriptions(ifaces, nil); len(got) != 0 {
		t.Errorf("rewrote a description with no LLDP at all: %+v", got)
	}
}

func TestShortName(t *testing.T) {
	for in, want := range map[string]string{
		"Crow":                  "Crow",
		"Crow.got.com":          "Crow",
		"drogon02.gravyflex.ca": "drogon02",
		"  spaced  ":            "spaced",
	} {
		if got := shortName(in); got != want {
			t.Errorf("shortName(%q) = %q, want %q", in, got, want)
		}
	}
}

// recordingTransport is a Transport that records the descriptions written.
type recordingTransport struct {
	FixtureTransport
	writes []string
	saves  int
	fail   error
}

func (r *recordingTransport) SetDescription(_ context.Context, ifName, desc string) error {
	if r.fail != nil {
		return r.fail
	}
	r.writes = append(r.writes, ifName+"="+desc)
	return nil
}

func (r *recordingTransport) SaveConfig(context.Context) error {
	r.saves++
	return nil
}

// The fixture's descriptions disagree with its LLDP on six ports; a collect
// writes them all, saves once, and reports the corrected names in the same
// snapshot. A fixture transport that cannot write changes nothing.
func TestCollectRewritesDescriptions(t *testing.T) {
	tr := &recordingTransport{FixtureTransport: *NewFixtureTransport(fixtures)}
	c := &collector{tr: tr, Describe: true}
	snap, err := c.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(tr.writes) != 6 {
		t.Errorf("wrote %d descriptions, want 6: %v", len(tr.writes), tr.writes)
	}
	if tr.saves != 1 {
		t.Errorf("saved %d times, want 1", tr.saves)
	}
	if len(snap.Described) != 6 {
		t.Errorf("Described = %v, want 6 ports", snap.Described)
	}
	// The corrected name is in the inform that follows this same collect.
	byIndex := map[int]string{}
	for _, p := range snap.Ports {
		byIndex[p.Index] = p.Description
	}
	if got := byIndex[27]; got != "host-29" { // GE0/1/2, undescribed
		t.Errorf("port 27 description = %q, want host-29", got)
	}
	// The old text is remembered for the provisioner, which must treat the
	// controller's stale override as ours to replace.
	if got, ok := c.replacedDescription(26); !ok || got != "host-23" { // GE0/1/1
		t.Errorf("replaced[25] = %q, %v; want host-23", got, ok)
	}
}

// descriptions: off leaves the switch's configuration alone.
func TestCollectDescriptionsOff(t *testing.T) {
	tr := &recordingTransport{FixtureTransport: *NewFixtureTransport(fixtures)}
	c := &collector{tr: tr}
	if _, err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(tr.writes) != 0 {
		t.Errorf("wrote %v with descriptions off", tr.writes)
	}
}

// A failed write stops the batch, keeps the reported description the switch
// still has, and saves nothing.
func TestCollectDescriptionWriteFails(t *testing.T) {
	tr := &recordingTransport{FixtureTransport: *NewFixtureTransport(fixtures), fail: errors.New("refused")}
	c := &collector{tr: tr, Describe: true}
	snap, err := c.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(tr.writes) != 0 || tr.saves != 0 {
		t.Errorf("writes=%v saves=%d after a failed write", tr.writes, tr.saves)
	}
	if len(snap.Described) != 0 {
		t.Errorf("Described = %v after a failed write", snap.Described)
	}
	for _, p := range snap.Ports {
		if p.Index == 27 && p.Description != "" {
			t.Errorf("port 27 reports %q, want the switch's own (none)", p.Description)
		}
	}
}

// configSlot is the quoted slot form the switch's config parser accepts.
func TestConfigSlot(t *testing.T) {
	for in, want := range map[string]string{
		"GE0/1/2": `"0/1/2"`,
		"GE0/0/0": `"0/0/0"`,
	} {
		got, ok := configSlot(in)
		if !ok || got != want {
			t.Errorf("configSlot(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"MGMT", "Ethernet1/1", ""} {
		if _, ok := configSlot(bad); ok {
			t.Errorf("configSlot(%q) accepted a non-Aruba interface", bad)
		}
	}
}

// A description carrying a quote would end the config line early.
func TestSetDescriptionRefusesQuotes(t *testing.T) {
	s := &SSH{}
	err := s.SetDescription(context.Background(), "GE0/1/2", `bad "quote"`)
	if err == nil || !strings.Contains(err.Error(), "quote") {
		t.Fatalf("SetDescription accepted a quoted description: %v", err)
	}
}

// The provisioner keeps a name it does not recognise as its own. A
// description this driver rewrote is exactly that, so the port's default
// names include the text it replaced.
func TestDefaultNamesIncludeTheReplacedDescription(t *testing.T) {
	c := &collector{}
	c.noteReplaced(descriptionChange{IfName: "GE0/1/1", Had: "host-23", Want: "host-9"})
	d := &device{c: c}
	def := d.DefaultPortNames(devicemodel.Port{Index: 26, IfName: "GE0/1/1"})
	var has bool
	for _, n := range def {
		if n == "host-23" {
			has = true
		}
	}
	if !has {
		t.Errorf("DefaultPortNames = %v, want the replaced description host-23", def)
	}
	// A port the reconciler never touched offers no such name.
	for _, n := range d.DefaultPortNames(devicemodel.Port{Index: 27, IfName: "GE0/1/2"}) {
		if n == "host-23" {
			t.Errorf("port 27 offers another port's replaced description")
		}
	}
}
