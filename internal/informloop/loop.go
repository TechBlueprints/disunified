// Package informloop drives the device side of the UniFi inform protocol for
// one emulated switch: it POSTs an inform packet to the controller on an
// interval, feeds every reply through the unifi-emu session state machine,
// and records every reply to disk so a controller behaviour none of the
// prior-art projects ever saw becomes visible instead of silently ignored.
//
// The wire format, crypto, and adoption state machine come from
// github.com/jamesbraid/unifi-emu/inform (MIT). This package owns only the
// HTTP loop and the recording.
package informloop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/TechBlueprints/disunified/internal/device"
	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/logredact"
	"github.com/TechBlueprints/disunified/internal/powerevent"
	"github.com/TechBlueprints/disunified/internal/unificfg"
	"github.com/jamesbraid/unifi-emu/inform"
)

// maxReply is the longest inform reply read.
const maxReply = 16 << 20

// State is the device-side view of the adoption lifecycle.
type State int

const (
	StatePending State = iota
	StateAdopting
	StateConnected
)

func (s State) String() string {
	switch s {
	case StatePending:
		return "PENDING"
	case StateAdopting:
		return "ADOPTING"
	case StateConnected:
		return "CONNECTED"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Config is everything the loop needs beyond the session.
type Config struct {
	Interval  time.Duration // initial inform cadence; the controller may change it
	RecordDir string        // "" disables reply recording
	// StateDir is the device's state directory (the one holding
	// device.json): the loop keeps its own files there -- the MAC learn
	// times (LearnTimesFile). "" = they are kept in memory only.
	StateDir string
	// RecordMaxSize caps the live reply log, <RecordDir>/<mac>.ndjson: a
	// record that would take it past this many bytes first rotates it to
	// <mac>.ndjson.1 (.1 -> .2 and so on). 0 = DefaultRecordMaxSize; < 0 =
	// no cap (the file grows without bound, as before 2026-11-05).
	RecordMaxSize int64
	// RecordKeep is how many rotated generations are kept (.1 .. .N); the
	// oldest is dropped. 0 = DefaultRecordKeep.
	RecordKeep     int
	Collector      devicemodel.Collector // nil = report the model's synthetic table
	CollectTimeout time.Duration
	// ApplyTimeout bounds one write to the device -- a port/VLAN/device
	// apply, the SSH keys, the address, a port cycle, a reboot -- apart
	// from the collect budget: a driver whose writes are many CLI calls
	// (SONiC: ~250 ms per `config` call, a first push of dozens of them)
	// needs far longer than a 60 ms read. Unset: what the driver asks for
	// (devicemodel.ApplyBudget; sonic: 90 s), else the collect budget. An
	// apply cut short is finished by the next reconcile (applies are diffs).
	ApplyTimeout time.Duration
	Logger       *log.Logger

	// Controller applies controller-pushed port config to the switch. nil =
	// read-only: pushes are accepted (cfgversion echoed) but never written.
	Controller devicemodel.Controller
	// ControlPorts restricts writes to these port indexes; nil = every port.
	ControlPorts map[int]bool
	// OutletController applies controller-pushed outlet state to a power
	// device (a rack PDU). nil = read-only, like Controller. A device has
	// one or the other: outlets are what ports are to a switch.
	OutletController devicemodel.OutletController
	// ControlOutlets restricts writes to these outlet indexes; nil = every
	// outlet. An outlet carries real load, so an operator who wants to try
	// one outlet first can say so.
	ControlOutlets map[int]bool
	// AddressController applies the controller's IP Settings to the device
	// itself. nil = the device keeps whatever address it has.
	AddressController devicemodel.AddressController
	// SyslogController applies the controller's remote syslog host to a
	// power device the bridge controls (a switch takes it through
	// DeviceController with ControlSyslog). nil = the device's own syslog
	// settings are left alone.
	SyslogController devicemodel.SyslogController
	// ClockController applies the controller's time zone, DST rule and NTP
	// servers to a power device the bridge controls (a switch takes them
	// through DeviceController). nil = the device's clock is left alone.
	ClockController devicemodel.ClockController
	// ManagementIPv6 says whether the controller runs IPv6 on the network
	// with that VLAN (the push's switch.managementvlan, 1 when absent): a
	// REST read, unifiapi.Client.ManagementIPv6. The loop asks it only for
	// a driver that implements devicemodel.ManagementIPv6Controller; nil
	// leaves that device's management IPv6 as it is.
	ManagementIPv6 func(ctx context.Context, vlan int) (bool, error)
	// ControlIGMP, ControlNTP, ControlSyslog, ControlHostname, ControlReboot,
	// ControlSNMP and ControlSSHKeys hand the device-wide settings UniFi owns
	// to the driver. The bridge sets them all whenever it controls the
	// switch's ports -- UniFi is the device's configuration, as on its own
	// switches, so the controller's IGMP snooping per network, NTP servers,
	// syslog host, name (resolv.host.1.name, the UniFi name without spaces),
	// Restart, SNMP community and SSH keys replace the device's -- and they
	// stay separate here only so tests can drive each one. Off, a setting is
	// left as the device has it (a reboot is emulated).
	ControlIGMP     bool
	ControlNTP      bool
	ControlSyslog   bool
	ControlHostname bool
	// JumboAlwaysOn: the switch forwards jumbo frames unconditionally, so a
	// controller asking for jumbo off is logged rather than applied.
	JumboAlwaysOn bool
	// ControlReboot: the controller's reboot command really reloads the
	// switch (see ControlIGMP; off, it is emulated).
	ControlReboot bool
	// NUT, when set, receives the controller's nutserver block on every
	// applied and reconciled push (a push without the block means "off").
	// The bridge's NUT server implements it; nil ignores the block.
	NUT NUTApplier
	// StaleAfter is how many consecutive collect failures the loop tolerates
	// before it stops informing: the controller then shows the device
	// Disconnected, as it would a real device whose management went away,
	// instead of hours of frozen numbers. 0 = the default (5, about five
	// minutes at the controller's interval); -1 = never withhold.
	StaleAfter int
	// ControlSNMP: the controller's SNMP v1/v2c community is configured on
	// the switch (read-only) and removed when UniFi turns SNMP off (see
	// ControlIGMP).
	ControlSNMP bool
	// ControlSSHKeys: install the SSH keys the controller pushes on the
	// switch (see ControlIGMP).
	ControlSSHKeys bool
	// AllowInitialChanges lets the first push after adoption change ports.
	// Off by default: a freshly adopted device has no port config in the
	// controller, so its first push says "every port at its defaults" and
	// would strip whatever the switch had. The loop holds such a push (the
	// device keeps reporting the old cfgversion, the controller keeps
	// re-sending) until a push arrives that changes nothing — which is what
	// seeding the controller from the switch on adoption produces — or the
	// operator sets the ports. Needs a driver that implements
	// devicemodel.Planner; others apply as before.
	AllowInitialChanges bool
	// DefaultPortNames maps port_idx to the names that mean "unedited"; a
	// UniFi port name in that set is written as "no description".
	DefaultPortNames map[int][]string
	// OnHeld runs each time a first push is held (see AllowInitialChanges),
	// with the current snapshot: the bridge retries seeding the controller.
	OnHeld func(snap *devicemodel.Snapshot)
	// OnConnected runs once each time the adoption handshake completes
	// (state -> CONNECTED), with the current snapshot: first-provision work
	// such as naming the device and its ports through the REST API belongs
	// here, because a device adopted after the bridge started has no other
	// trigger (found 2026-09-20: a re-adopted switch stayed "USW Leaf").
	OnConnected func(snap *devicemodel.Snapshot)
	// OnUnadopted runs once each time the controller takes the adoption
	// back: its `setdefault` (a Forget of a connected device), after which
	// the session is on the default key and pending again. An automatic
	// lane switch hands its lanes back to its parent here
	// (docs/drivers/breakout.md 16).
	OnUnadopted func()
	// ForgetOnRejectedKey reads a sustained run of empty-body HTTP 400s on
	// the adopted key as the Forget whose one setdefault the bridge missed,
	// and applies that setdefault (rejectedkey.go). Only lane switches
	// (automatic and declared) set it; every other device logs the run once and keeps its
	// key.
	ForgetOnRejectedKey bool

	// OnLayoutChange runs after a collect whose port layout (lane counts,
	// interface names) differs from the previous one — a cage split or joined.
	OnLayoutChange func(snap *devicemodel.Snapshot)
	// DeviceHost is the address the bridge reaches the switch at, for the
	// out-of-band management warning ("" = unknown).
	DeviceHost string
	// GatewayIP is the controller/gateway address; the switch's ARP entry
	// for it is reported as gateway_mac ("" = skip).
	GatewayIP string

	// OnSystemCfg runs with every system_cfg the controller pushes (and the
	// last applied one at startup): the SSH gateway takes its credentials
	// from it.
	OnSystemCfg func(cfg *unificfg.Config)

	// DeviceName is the bridge's name for the device (its config entry),
	// written as device= on power-event lines; "" = its MAC.
	DeviceName string

	// Children are devices reported below this device's ports (children.go).
	Children []Child

	// FanMode is the operator's fan mode for the device (config fan_mode);
	// "" leaves the fans alone. Applied from the collect through a driver
	// implementing devicemodel.FanModeController (fanmode.go).
	FanMode devicemodel.FanMode
}

// Loop is one device's inform loop.
type Loop struct {
	desc    inform.Descriptor
	cfg     Config
	client  *http.Client
	session *device.Session

	collectFailures int
	staleSilenced   bool // informs withheld because collection keeps failing
	applyFailures   int
	dhcpFailures    int // attempts at a switch to DHCP still pending
	reconciledOnce  bool
	layoutSig       string
	pendingCycles   []int
	pendingRecover  []int
	// pendingOutletCycles holds relayctl outlet indexes, in the controller's
	// numbering, until the driver runs them after the inform.
	pendingOutletCycles []int
	pendingReboot       bool
	// pendingLocate is the last set-locate/unset-locate ("on"/"off") for a
	// driver that implements devicemodel.Locator, run after the reply is
	// handled; "" = none.
	pendingLocate string
	// driverAddr is the address the driver (devicemodel.AddressReporter)
	// last reported, from start-up on: the device's reported address
	// follows it only when it changes.
	driverAddr    string
	warnedVersion string
	oddWords      map[string]string // what -> the value oneWord last refused
	// stormRateNoted holds the port:bcast/mcast/ucast combinations whose
	// Rate-mode storm control has been logged as not applicable, so the
	// note is written once per setting, not once per cycle.
	stormRateNoted map[string]bool
	aclHeld        string // the switch ACL rules last logged as held, to log on change only
	l3Held         string // what the push's routing could not translate, last logged
	oobWarned      string // last out-of-band warning state, to log on change only
	uplinkPort     int    // the port last marked as uplink from the snapshot
	everApplied    bool   // a system_cfg has been applied to this device (this run or a previous one)
	heldVersion    string // the first push being held, to log once
	// heldOutletVersion / everOutletApplied: the outlet counterpart of the
	// ports' hold, per process rather than from state (see holdInitialOutletPush).
	heldOutletVersion string
	everOutletApplied bool
	// freshPorts are ports that appeared (a new guest, a new interface) since
	// the last applied config: the controller knows nothing about them yet,
	// so its config for them is the defaults. They are not written until a
	// push matches their live state (see withholdFreshPorts).
	freshPorts   map[int]string // port -> interface name, for the log
	freshWarned  map[int]bool
	layoutByPort map[int]string
	// storedHeld are the ports the push stored in device.json is held from
	// (port -> its identity now, for the log): their identity differs from
	// the one the push was applied under (State.AppliedLayout), so its
	// config for them was written for another occupant (stored.go). Set at
	// the start; cleared by the controller's next push, a port by a return
	// to its old identity.
	storedHeld map[int]string
	// storedUnder is the layout the stored push was applied under, as read
	// at the start (device.json, else layout.json): the held ports' baseline.
	storedUnder map[int]string
	// storedPendingVer is the cfgversion of a push that was pending in
	// device.json at the start ("" for none): held like the applied one.
	// Any other version is the controller's next push.
	storedPendingVer string
	// layoutSaveErr is the last error saving the layout record (layout.go),
	// to log on change only.
	layoutSaveErr string
	// wrotePorts are the ports a port apply wrote from the controller's
	// config since the last collect: a layout change on one of them (a
	// breakout the push asked for, or one the driver's own rule made for the
	// push's auto speed: devicemodel.LayoutPlanner) is the controller's own
	// doing, not a port it knows nothing about, so it does not make the
	// port fresh.
	wrotePorts map[int]bool
	faultSig   string
	childNoted map[int]string // per child's port, the condition last logged (children.go)
	learn      *learnTimes    // learn times for MAC entries the driver reports without one (learntimes.go)
	fanNoted   string         // the fan-mode refusal last logged, to log on change only (fanmode.go)
	ipv6Noted  string         // the management network's IPv6 (or the error reading it) last logged (ipv6.go)
	// power logs a power device's transitions when its driver asks for it
	// (devicemodel.PowerEventSource); nil otherwise.
	power *powerevent.Tracker

	mu       sync.Mutex
	state    State
	interval time.Duration
	// loggedInterval is the last inform interval written to the log
	// (intervalWorthLogging).
	loggedInterval time.Duration
	lastStatus     int
	statusRun      int
	lastMgmt       string

	// rejectRun counts the empty-body HTTP 400s answered to the adopted
	// key in a row, since rejectSince; rejectWarned: the run was logged
	// (rejectedkey.go). Touched by informOnce only.
	rejectRun    int
	rejectSince  time.Time
	rejectWarned bool
	// unhandled follows each unhandled command's and reply type's run of
	// repeats (unhandled.go). Touched by informOnce only.
	unhandled map[string]*unhandledRun
	// now is the loop's clock (time.Now; tests replay recorded times).
	now func() time.Time

	recorder *recorder
}

// New builds a loop driving sess. A session resumed from persisted state
// that is already adopted starts CONNECTED; the controller decides on the
// first reply whether it still agrees.
func New(desc inform.Descriptor, sess *device.Session, cfg Config) (*Loop, error) {
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Second
	}
	if cfg.CollectTimeout <= 0 {
		cfg.CollectTimeout = 20 * time.Second
	}
	if cfg.ApplyTimeout <= 0 {
		cfg.ApplyTimeout = cfg.CollectTimeout
		for _, dev := range []any{cfg.Collector, cfg.Controller, cfg.OutletController, cfg.AddressController} {
			if b, ok := dev.(devicemodel.ApplyBudget); ok && b.ApplyTimeout() > 0 {
				cfg.ApplyTimeout = b.ApplyTimeout()
				break
			}
		}
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	l := &Loop{
		desc:     desc,
		cfg:      cfg,
		client:   &http.Client{Timeout: 30 * time.Second},
		session:  sess,
		state:    StatePending,
		interval: cfg.Interval,
		now:      time.Now,
	}
	if sess.Adopted() {
		l.state = StateConnected
	}
	for _, c := range cfg.Children {
		what := "in its MAC table, and as its LLDP neighbour while it has none"
		switch c.Report {
		case "lldp":
			what = "as its LLDP neighbour only, while it has none"
		case "mac":
			what = "in its MAC table only"
		}
		cfg.Logger.Printf("[%s] child %s (%s) reported on port %d: %s", desc.MAC, c.Name, c.MAC, c.Port, what)
	}
	l.learn = newLearnTimes(cfg.StateDir, func(format string, args ...any) {
		cfg.Logger.Printf("[%s] "+format, append([]any{desc.MAC}, args...)...)
	})
	// The startup snapshot is the one the controller was provisioned from:
	// the first collect is compared with it (or with the previous run's
	// record), not taken as the baseline itself.
	l.seedLayout(sess.Snapshot())
	l.seedStoredHold(sess.Snapshot())
	if snap := sess.Snapshot(); snap != nil {
		sess.SetSnapshot(l.learn.apply(l.withChildren(snap)))
	}
	if ar, ok := cfg.Collector.(devicemodel.AddressReporter); ok {
		l.driverAddr = ar.CurrentAddress()
	}
	if _, _, ok := sess.Applied(); ok {
		l.everApplied = true
	}
	// Every device gets a power-event tracker: it is what decides a
	// battery's reported overload (Battery.OverloadAlarm, debounced), and
	// it does nothing for a device with no battery. Only a device that asks
	// for power-event lines (no log of its own) gets them written.
	{
		name := cfg.DeviceName
		if name == "" {
			name = desc.MAC
		}
		l.power = &powerevent.Tracker{Device: name, Name: l.controllerName}
		if ps, ok := cfg.Collector.(devicemodel.PowerEventSource); ok {
			l.power.Settings, l.power.Logf = ps.PowerEvents(), cfg.Logger.Printf
		}
	}
	if cfg.RecordDir != "" {
		r, err := newRecorder(cfg.RecordDir, desc.MAC, cfg.RecordMaxSize, cfg.RecordKeep)
		if err != nil {
			return nil, err
		}
		l.recorder = r
	}
	return l, nil
}

// State returns the current adoption state.
func (l *Loop) State() State {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

// Run informs until ctx is cancelled. The interval is re-read every cycle
// because the controller can change it through a reply.
func (l *Loop) Run(ctx context.Context) {
	l.cfg.Logger.Printf("[%s] informing %s as %s (%s), state %s, gcm=%v",
		l.desc.MAC, l.session.InformURL(), l.desc.Model, l.desc.ModelDisplay, l.State(), l.session.UseAESGCM())
	l.reconcile(ctx)
	for {
		l.informOnce(ctx)
		l.mu.Lock()
		interval := l.interval
		l.mu.Unlock()
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			if l.recorder != nil {
				l.recorder.Close()
			}
			return
		case <-t.C:
		}
	}
}

// informOnce sends one inform and applies the reply.
//
// HTTP 404 is the normal answer while pending: the controller has nothing
// queued for a device nobody has adopted. It is logged on transition only.
// The ADOPTING -> CONNECTED transition is taken when a reply arrives to an
// inform that was *sent* adopted, so the state is sampled before Apply.
//
// The cycle reconciles whether or not the controller answered: a failed
// POST, an unreadable reply or an error status must not leave the device
// drifting from the last applied push. The bridge on a SONiC switch found
// it (2026-11-02): a swss restart recreated the VLAN netdevs at an MTU the
// uplink could not carry, every inform from then on failed, and the
// reconcile that would have restored the MTU ran only after an answered
// inform. The reconcile is a diff, so a converged device costs nothing.
func (l *Loop) informOnce(ctx context.Context) {
	l.collect(ctx)
	if l.stale() {
		return
	}
	replied := false
	defer func() {
		if !replied && ctx.Err() == nil {
			l.reconcile(ctx)
		}
	}()
	now := l.now()
	enc, err := l.session.EncodeInform(now)
	if l.cfg.RecordDir != "" {
		// The last payload as sent, for diagnosis (overwritten every cycle):
		// the encoded one itself, since a second build would see no counter
		// growth (Session.LastPayload).
		// Its x_authkey is the device's inform key: redacted like the
		// reply log (unificfg.RedactJSON).
		if err == nil {
			last, _ := unificfg.RedactJSON(l.session.LastPayload())
			_ = os.WriteFile(filepath.Join(l.cfg.RecordDir, "payload-last.json"), last, 0o600)
		}
	}
	url := l.session.InformURL()
	key := l.session.AuthKey()
	wasAdopted := l.session.Adopted()
	wasGCM := l.session.UseAESGCM()
	if err != nil {
		l.cfg.Logger.Printf("[%s] encode inform: %v", l.desc.MAC, err)
		return
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(enc))
	if err != nil {
		l.cfg.Logger.Printf("[%s] build request: %v", l.desc.MAC, err)
		return
	}
	req.Header.Set("Content-Type", "application/x-binary")
	req.Header.Set("User-Agent", "AirControl Agent v1.0")

	resp, err := l.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			l.cfg.Logger.Printf("[%s] POST %s: %v", l.desc.MAC, url, err)
			l.record(record{At: now, Error: err.Error(), SentAdopted: wasAdopted, SentGCM: wasGCM})
		}
		return
	}
	defer resp.Body.Close()
	// A push is some tens of KB; the reply is plain HTTP and nothing vouches
	// for it before it is decrypted, so its size is bounded first.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err == nil && len(raw) > maxReply {
		err = fmt.Errorf("longer than %d bytes", maxReply)
	}
	if err != nil {
		l.cfg.Logger.Printf("[%s] read reply: %v", l.desc.MAC, err)
		return
	}

	rec := record{At: now, Status: resp.StatusCode, BodyLen: len(raw), SentAdopted: wasAdopted, SentGCM: wasGCM}
	l.noteStatus(resp.StatusCode)
	missed := l.noteRejectedKey(now, resp.StatusCode, len(raw), wasAdopted)

	var payload []byte
	switch {
	case resp.StatusCode == http.StatusNotFound:
		l.record(rec)
		return
	case missed:
		// The refused key stands for the Forget's setdefault, which this
		// bridge never received (rejectedkey.go).
		l.cfg.Logger.Printf("[%s] inform got %s: %s", l.desc.MAC, resp.Status, raw)
		rec.Inferred = "setdefault"
		payload = missedForget
	case resp.StatusCode != http.StatusOK:
		rec.RawBody = string(raw)
		l.cfg.Logger.Printf("[%s] inform got %s: %s", l.desc.MAC, resp.Status, raw)
		l.record(rec)
		return
	case len(raw) == 0:
		l.record(rec)
		return
	}

	if payload == nil {
		// The key vouches for a reply only if the reply was sealed with it:
		// the decoder takes a packet that says it is not encrypted as it
		// stands, and anyone on the way could send that.
		err := checkSealed(raw, wasAdopted, wasGCM)
		keep := raw // what of a reply that is no use goes into the record
		if err != nil && len(raw) > informHeader {
			keep = raw[:informHeader] // the rest is readable, a key in it too
		}
		var dec *inform.Packet
		if err == nil {
			dec, err = inform.Decode(raw, key)
		}
		if err != nil {
			rec.Error = "decode: " + err.Error()
			rec.RawBodyHex = fmt.Sprintf("%x", keep)
			l.cfg.Logger.Printf("[%s] decode reply: %v", l.desc.MAC, err)
			l.record(rec)
			return
		}
		if json.Valid(dec.Payload) {
			rec.Payload = json.RawMessage(dec.Payload)
		} else {
			rec.RawBody = string(dec.Payload)
		}
		// The push's secrets are masked in every log line from here on
		// (internal/logredact); the recorder redacts its own copy.
		_, secrets := unificfg.RedactJSON(dec.Payload)
		if rec.RawBody != "" {
			secrets = unificfg.Secrets(rec.RawBody)
		}
		logredact.Remember(secrets...)
		payload = dec.Payload
	}

	effects := l.session.Apply(l.now(), payload)
	l.mu.Lock()
	wasAdopting := l.state == StateAdopting
	var lines []string
	for _, e := range effects {
		rec.Effects = append(rec.Effects, effectRecord{Kind: effectName(e.Kind), Text: e.Text, Interval: e.Interval.String()})
		switch e.Kind {
		case inform.EffectAdoptingViaSetAdopt:
			l.state = StateAdopting
			lines = append(lines, fmt.Sprintf("set-adopt received, key rotated, informing %s, now ADOPTING", e.Text))
		case inform.EffectAdoptingViaMgmtCfg:
			l.state = StateAdopting
			lines = append(lines, "authkey adopted from mgmt_cfg, now ADOPTING")
		case inform.EffectFactoryReset:
			l.state = StatePending
			// The session dropped the controller's config with the
			// adoption; the next adoption's first push is held as a first
			// push again.
			l.everApplied, l.heldVersion = false, ""
			l.everOutletApplied, l.heldOutletVersion = false, ""
			// The config the fresh ports were measured against went with
			// the adoption; that hold covers every port.
			if len(l.freshPorts) > 0 {
				l.freshPorts, l.freshWarned = nil, nil
				l.saveLayout()
			}
			l.storedHeld = nil // the stored push went with it
			if missed {
				lines = append(lines, "forgotten (the setdefault missed), factory reset, back to PENDING")
			} else {
				lines = append(lines, "setdefault received, factory reset, back to PENDING")
			}
		case inform.EffectRebooted:
			if _, ok := deviceAs[devicemodel.Rebooter](l); ok && l.cfg.ControlReboot {
				lines = append(lines, "reboot requested: reloading the switch")
				l.pendingReboot = true
			} else {
				lines = append(lines, "reboot requested (emulated: this driver cannot reload its device)")
			}
		case inform.EffectUpgraded:
			lines = append(lines, fmt.Sprintf("upgrade to %q requested (emulated reboot)", e.Text))
		case inform.EffectInterval:
			if e.Interval > 0 && e.Interval != l.interval {
				l.interval = e.Interval
				if intervalWorthLogging(l.loggedInterval, e.Interval) {
					l.loggedInterval = e.Interval
					lines = append(lines, fmt.Sprintf("inform interval now %s", e.Interval))
				}
			}
		case inform.EffectMgmtCfg:
			if e.Text != l.lastMgmt {
				l.lastMgmt = e.Text
				lines = append(lines, fmt.Sprintf("mgmt_cfg: %q", maskAuthKey(e.Text)))
			}
		case inform.EffectUnknownCmd:
			lines = append(lines, l.noteUnhandled(now, "cmd", e.Text, payload))
		case inform.EffectUnknownType:
			lines = append(lines, l.noteUnhandled(now, "_type", e.Text, payload))
		case inform.EffectDecodeError:
			lines = append(lines, fmt.Sprintf("undecodable reply payload: %s", e.Text))
		case device.EffectPersist:
			lines = append(lines, fmt.Sprintf("WARNING: the state file could not be written (tried again with the next reply; a restart before that uses the old one): %s", e.Text))
		case device.EffectSystemCfg:
			lines = append(lines, fmt.Sprintf("system_cfg received, cfgversion %s, pending apply", e.Text))
		case device.EffectLocate:
			if _, ok := deviceAs[devicemodel.Locator](l); ok {
				lines = append(lines, fmt.Sprintf("locate %s (reported as locating; the driver drives the device's LED)", e.Text))
				l.pendingLocate = e.Text
			} else {
				lines = append(lines, fmt.Sprintf("locate %s (reported as locating; this switch has no LED control)", e.Text))
			}
		case device.EffectPortCycle:
			lines = append(lines, fmt.Sprintf("port-cycle requested for port %s", e.Text))
			if idx, err := strconv.Atoi(e.Text); err == nil {
				pending := l.pendingCycles
				l.pendingCycles = append(pending, idx)
			}
		case device.EffectPortRecovery:
			lines = append(lines, fmt.Sprintf("port-recovery requested for port %s", e.Text))
			if idx, err := strconv.Atoi(e.Text); err == nil {
				l.pendingRecover = append(l.pendingRecover, idx)
			}
		case device.EffectBlockedClients:
			if e.Text == "" {
				lines = append(lines, "blocked clients: none")
			} else {
				lines = append(lines, fmt.Sprintf("blocked clients: %s", e.Text))
			}
		case device.EffectOutletCycle:
			lines = append(lines, fmt.Sprintf("relayctl: power-cycle requested for outlet(s) %s", e.Text))
			for _, s := range strings.Split(e.Text, ",") {
				if idx, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
					l.pendingOutletCycles = append(l.pendingOutletCycles, idx)
				}
			}
		}
	}
	unadoptedNow := false
	for _, e := range effects {
		if e.Kind == inform.EffectFactoryReset {
			unadoptedNow = true
		}
	}
	connectedNow := false
	if wasAdopting && l.session.Adopted() && l.state == StateAdopting {
		l.state = StateConnected
		connectedNow = true
		lines = append(lines, "adoption handshake complete -> CONNECTED")
	}
	rec.StateAfter = l.state.String()
	l.mu.Unlock()

	for _, s := range lines {
		l.cfg.Logger.Printf("[%s] %s", l.desc.MAC, s)
	}
	l.record(rec)
	if connectedNow && l.cfg.OnConnected != nil {
		l.cfg.OnConnected(l.session.Snapshot())
	}
	if unadoptedNow && l.cfg.OnUnadopted != nil {
		l.cfg.OnUnadopted()
	}
	replied = true
	l.cyclePorts(ctx)
	if !l.applyPending(ctx) {
		l.reconcile(ctx)
	}
}

// cyclePorts runs queued port-cycle, outlet-cycle and reboot commands
// through the driver.
func (l *Loop) cyclePorts(ctx context.Context) {
	l.mu.Lock()
	queue := l.pendingCycles
	l.pendingCycles = nil
	outlets := l.pendingOutletCycles
	l.pendingOutletCycles = nil
	reboot := l.pendingReboot
	l.pendingReboot = false
	locate := l.pendingLocate
	l.pendingLocate = ""
	recover := l.pendingRecover
	l.pendingRecover = nil
	l.mu.Unlock()
	l.recoverPorts(ctx, recover)
	if locate != "" {
		if lc, ok := deviceAs[devicemodel.Locator](l); ok {
			cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
			err := lc.SetLocate(cctx, locate == "on")
			cancel()
			if err != nil {
				l.cfg.Logger.Printf("[%s] locate %s: %v (still reported as locating=%v)", l.desc.MAC, locate, err, locate == "on")
			}
		}
	}
	l.cycleOutlets(ctx, outlets)
	if reboot {
		if rb, ok := deviceAs[devicemodel.Rebooter](l); ok {
			cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
			err := rb.Reboot(cctx)
			cancel()
			if err != nil {
				l.cfg.Logger.Printf("[%s] reboot: %v", l.desc.MAC, err)
			} else {
				l.cfg.Logger.Printf("[%s] reboot: switch reload issued", l.desc.MAC)
			}
		}
	}
	if len(queue) == 0 {
		return
	}
	pc, ok := l.cfg.Controller.(devicemodel.PortCycler)
	if !ok {
		l.cfg.Logger.Printf("[%s] port-cycle: driver cannot bounce ports; ignored", l.desc.MAC)
		return
	}
	for _, idx := range queue {
		cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
		err := pc.CyclePort(cctx, idx)
		cancel()
		if err != nil {
			l.cfg.Logger.Printf("[%s] port-cycle %d: %v", l.desc.MAC, idx, err)
		} else {
			l.cfg.Logger.Printf("[%s] port-cycle %d: done", l.desc.MAC, idx)
		}
	}
}

// recoverPorts runs queued port-recovery commands through the driver.
func (l *Loop) recoverPorts(ctx context.Context, queue []int) {
	if len(queue) == 0 {
		return
	}
	pr, ok := deviceAs[devicemodel.PortRecoverer](l)
	if !ok {
		l.cfg.Logger.Printf("[%s] port-recovery: driver holds no port down; ignored", l.desc.MAC)
		return
	}
	for _, idx := range queue {
		cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
		err := pr.RecoverPort(cctx, idx)
		cancel()
		if err != nil {
			l.cfg.Logger.Printf("[%s] port-recovery %d: %v", l.desc.MAC, idx, err)
		} else {
			l.cfg.Logger.Printf("[%s] port-recovery %d: done", l.desc.MAC, idx)
		}
	}
}

// reconcile re-applies the last applied system_cfg — at startup and after
// every inform that carried no new push — so the switch converges to the
// controller's intent even if it drifted while the bridge was down, the
// bridge's translation changed, or a breakout split created lanes that
// need the cage's VLAN/FEC/storm config. ApplyPorts is a diff, so a
// converged switch costs nothing and logs nothing.
func (l *Loop) reconcile(ctx context.Context) {
	ver, text, ok := l.session.Applied()
	if !ok {
		return
	}
	if l.cfg.Controller == nil && l.cfg.OutletController == nil {
		// Read-only for ports and outlets, but the device-level settings a
		// driver does honour (its own address, the NUT server, its syslog
		// host) still follow the controller's last push.
		cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
		defer cancel()
		l.applyAddress(cctx, "", text)
		l.applyNUT(text)
		l.applySyslog(cctx, text)
		l.applyClock(cctx, text)
		l.applyDeviceSettings(cctx, text)
		l.installSSHKeys(cctx, text)
		return
	}
	if !l.reconciledOnce && l.cfg.OnSystemCfg != nil {
		l.cfg.OnSystemCfg(unificfg.Parse(text))
	}
	cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
	defer cancel()
	if l.cfg.Controller == nil {
		l.applyAddress(cctx, "", text)
		l.applyNUT(text) // before the outlet branch returns: the NUT block is independent of outlets
		l.applySyslog(cctx, text)
		l.applyClock(cctx, text)
		l.applyDeviceSettings(cctx, text)
		l.installSSHKeys(cctx, text)
		outlets := l.desiredOutlets(text)
		if l.holdInitialOutletPush(ver, outlets) {
			return
		}
		changed, err := l.cfg.OutletController.ApplyOutlets(cctx, outlets)
		if err != nil {
			l.cfg.Logger.Printf("[%s] reconcile system_cfg %s: %v", l.desc.MAC, ver, err)
			return
		}
		l.everOutletApplied = l.everOutletApplied || len(outlets) > 0
		if changed > 0 || !l.reconciledOnce {
			l.cfg.Logger.Printf("[%s] reconciled system_cfg %s: %d of %d outlets changed", l.desc.MAC, ver, changed, len(outlets))
		}
		l.reconciledOnce = true
		return
	}
	l.ensureVLANs(cctx, text)
	l.applyDeviceSettings(cctx, text)
	l.applyNUT(text)
	l.installSSHKeys(cctx, text)
	l.applyAddress(cctx, "", text)
	desired := l.withholdFreshPorts(text, l.withholdStoredPorts(l.desiredPorts(text)))
	changed, err := l.applyPorts(cctx, desired)
	if err != nil {
		l.cfg.Logger.Printf("[%s] reconcile system_cfg %s: %v", l.desc.MAC, ver, err)
		return
	}
	l.noteAppliedLayout()
	if changed > 0 || !l.reconciledOnce {
		l.cfg.Logger.Printf("[%s] reconciled system_cfg %s: %d of %d ports changed", l.desc.MAC, ver, changed, len(desired))
	}
	l.reconciledOnce = true
}

// cycleOutlets runs relayctl through the driver. The controller names outlets
// in the claimed model's numbering; the driver knows only its device's own,
// so the index is translated here, the same way desiredOutlets does it, and
// an outlet the model has but the device does not (the USP-PDU-Pro's USB
// four) is declined rather than mapped onto a real relay.
func (l *Loop) cycleOutlets(ctx context.Context, queue []int) {
	if len(queue) == 0 {
		return
	}
	oc, ok := l.cfg.OutletController.(devicemodel.OutletCycler)
	if !ok {
		l.cfg.Logger.Printf("[%s] relayctl: driver cannot cycle outlets; ignored", l.desc.MAC)
		return
	}
	base := device.OutletIndexBase(l.desc.Model)
	for _, idx := range queue {
		own := idx - base + 1
		if own < 1 {
			l.cfg.Logger.Printf("[%s] relayctl outlet %d: the device has no such outlet; ignored", l.desc.MAC, idx)
			continue
		}
		if l.cfg.ControlOutlets != nil && !l.cfg.ControlOutlets[own] {
			l.cfg.Logger.Printf("[%s] relayctl outlet %d: not under control; ignored", l.desc.MAC, idx)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
		err := oc.CycleOutlet(cctx, own)
		cancel()
		if err != nil {
			l.cfg.Logger.Printf("[%s] relayctl outlet %d: %v", l.desc.MAC, idx, err)
		} else {
			l.cfg.Logger.Printf("[%s] relayctl outlet %d: power cycle issued (device outlet %d)", l.desc.MAC, idx, own)
		}
	}
}

// desiredOutlets translates a system_cfg into per-outlet intent for the
// outlets this bridge is allowed to write.
//
// The name travels one way only. A power device must not report outlet names
// back on its inform -- the controller merges its own onto the row and drops
// the whole table when that merge changes nothing -- so the controller is the
// only source of a name, and the driver pushes it down to the device.
func (l *Loop) desiredOutlets(text string) []devicemodel.OutletDesired {
	cfg := unificfg.Parse(text)
	// The controller addresses outlets in the claimed model's index space,
	// where the first AC outlet may not be 1; the driver knows only its own
	// device's numbering. Translate here, at the boundary, so neither side
	// has to carry the other's offset.
	base := device.OutletIndexBase(l.desc.Model)
	var desired []devicemodel.OutletDesired
	for _, idx := range cfg.OutletIndexes() {
		own := idx - base + 1
		if own < 1 {
			continue // an outlet the model has (a USB one) that this device does not
		}
		if l.cfg.ControlOutlets != nil && !l.cfg.ControlOutlets[own] {
			continue
		}
		o := cfg.Outlets[idx]
		desired = append(desired, devicemodel.OutletDesired{Index: own, On: o.RelayOn, Name: o.Name})
	}
	return desired
}

// desiredPorts translates a system_cfg into per-port intent for the ports
// this bridge is allowed to write.
func (l *Loop) desiredPorts(text string) []devicemodel.PortDesired {
	cfg := unificfg.Parse(text)
	routed := routedPorts(cfg)
	var desired []devicemodel.PortDesired
	for _, idx := range cfg.PortIndexes() {
		if l.cfg.ControlPorts != nil && !l.cfg.ControlPorts[idx] {
			continue
		}
		p := cfg.Ports[idx]
		d := devicemodel.PortDesired{Index: idx, Enabled: p.Enabled}
		if !l.isDefaultName(idx, p.Name) {
			d.Description = p.Name
		}
		if !p.AutoNeg && p.SpeedMbps > 0 {
			d.SpeedMbps = p.SpeedMbps
		}
		d.VLANSet = true
		if p.VLANExplicit {
			d.NativeVLAN = p.NativeVLAN
			d.TaggedVLANs = p.TaggedVLANs
		} else {
			d.NativeVLAN = 1
			d.TaggedAll = true
		}
		switch p.FEC {
		case "cl-91", "rs-fec":
			f := devicemodel.FECRS
			d.FEC = &f
		case "cl-74", "fc-fec":
			f := devicemodel.FECFC
			d.FEC = &f
		case "disabled", "none", "off":
			f := devicemodel.FECDisabled
			d.FEC = &f
		}
		if p.StormCtrl.Enabled && p.StormCtrl.Type == "rate" {
			// UniFi's Rate mode is a packets-per-second ceiling; the drivers
			// (SONiC's storm-control, EOS's storm-control) take a share of
			// the port's bandwidth only. Once per cfgversion, not per cycle.
			k := fmt.Sprintf("%d:%d/%d/%d", idx, p.StormCtrl.Bcast, p.StormCtrl.Mcast, p.StormCtrl.Ucast)
			if !l.stormRateNoted[k] {
				if l.stormRateNoted == nil {
					l.stormRateNoted = map[string]bool{}
				}
				l.stormRateNoted[k] = true
				l.cfg.Logger.Printf("[%s] NOTE: port %d storm control in Rate mode (packets/s) is not something this switch can apply; only Level (percent of bandwidth) is written -- storm control left off on the port", l.desc.MAC, idx)
			}
		} else if p.StormCtrl.Enabled {
			spec := &devicemodel.StormControlSpec{}
			if p.StormCtrl.Bcast >= 0 {
				v := float64(p.StormCtrl.Bcast)
				spec.BroadcastPct = &v
			}
			if p.StormCtrl.Mcast >= 0 {
				v := float64(p.StormCtrl.Mcast)
				spec.MulticastPct = &v
			}
			if p.StormCtrl.Ucast >= 0 {
				v := float64(p.StormCtrl.Ucast)
				spec.UnknownUnicastPct = &v
			}
			d.StormCtrl = spec
		}
		if cfg.JumboSet {
			// Jumbo on is the pushed switch.mtu (UniFi's 9216 when absent),
			// off is standard frames.
			d.MTU = 1500
			if cfg.JumboFrames {
				d.MTU = cfg.MTU
				if d.MTU <= 0 {
					d.MTU = 9216
				}
			}
		}
		d.BPDUGuard = p.BPDUGuard
		d.STPEdge = !p.STPPortMode
		d.STPEdgeMode = p.STPEdge
		d.LoopProtect = p.Keepalive
		d.Isolation = p.Isolation
		d.EgressKbps = p.EgressKbps
		d.LLDPMED = p.LLDPMED
		d.VoiceVLAN = p.VoiceVLAN
		if cfg.Dot1X != nil && cfg.Dot1X.Enabled {
			d.Dot1X = dot1xMode(p.Dot1XMode)
			d.Dot1XIdleTimeout = p.Dot1XIdleTimeout
		}
		if p.PortSecurity {
			d.PortSecurity = true
			for _, m := range p.SecurityMACs {
				if m != "" {
					d.AllowedMACs = append(d.AllowedMACs, m)
				}
			}
		}
		switch p.OpMode {
		case "aggregate":
			d.LAG = p.LAG
		case "mirror":
			d.MirrorSource = p.MirrorPort
		}
		if routed[idx] {
			// A routed port or a routed aggregate's member: the controller
			// pushes a routed port's keys as a switching port's, native
			// VLAN included (2026-11-08); it carries no VLAN.
			d.Routed = true
			d.NativeVLAN, d.TaggedAll, d.TaggedVLANs, d.VoiceVLAN = 0, false, nil, 0
		}
		desired = append(desired, d)
	}
	return desired
}

// unsupportedFeatures are config keys no driver honours; when the
// controller sends them the operator gets a log line naming the port and
// feature, because the UI otherwise looks like it worked.
var unsupportedFeatures = map[string]string{
	".isolation":                "port isolation",
	".dot1x":                    "802.1X",
	".egress_rate":              "egress rate limit",
	".port-security":            "port security (MAC restriction)",
	".poe":                      "PoE",
	".voice_vlan":               "voice VLAN", // never seen: the voice VLAN arrives as switch.vlan.<slot>.port.N.voice (2026-11-07)
	".lldpmed.opmode=":          "",           // handled below (informational)
	"switch.dot1x":              "802.1X",
	"switch.dhcp_snoop":         "DHCP snooping (rogue DHCP server detection)",
	"switch.routing_interface.": "L3 routing (a network routed on this switch)",
	"switch.bgp.":               "BGP",
	"switch.ospf.":              "OSPF",
	".ospf":                     "OSPF",
}

func (l *Loop) warnUnsupported(ver, text string) {
	cfg := unificfg.Parse(text)
	feats := map[string]string{}
	for k, v := range unsupportedFeatures {
		if v != "" {
			feats[k] = v
		}
	}
	if c, ok := deviceAs[devicemodel.Capable](l); ok {
		caps := c.Capabilities()
		for key, on := range map[string]bool{"switch.dhcp_snoop": caps.DHCPSnooping, ".isolation": caps.PortIsolation, ".egress_rate": caps.EgressRateLimit, ".port-security": caps.PortSecurity, ".dot1x": caps.Dot1X, "switch.dot1x": caps.Dot1X, "switch.routing_interface.": caps.L3Routing, "switch.bgp.": caps.BGP, "switch.ospf.": caps.OSPF, ".ospf": caps.OSPF} {
			if on {
				delete(feats, key)
			}
		}
	}
	for feature, keys := range cfg.Unsupported(feats) {
		l.cfg.Logger.Printf("[%s] UNSUPPORTED by this switch: %s requested in system_cfg %s (%s) — the UI setting has no effect", l.desc.MAC, feature, ver, strings.Join(keys, ", "))
	}
	if !cfg.JumboFrames && l.cfg.JumboAlwaysOn {
		l.cfg.Logger.Printf("[%s] NOTE: controller has jumbo frames off; this switch always forwards jumbo frames at layer 2 and cannot turn that off", l.desc.MAC)
	}
	for _, idx := range cfg.PortIndexes() {
		if _, ok := deviceAs[devicemodel.LLDPMEDSwitcher](l); ok {
			break
		}
		if p := cfg.Ports[idx]; p.LLDPMED != nil && !*p.LLDPMED {
			l.cfg.Logger.Printf("[%s] NOTE: LLDP-MED disabled on port %d in the controller; this switch has no per-port LLDP-MED toggle, left as is", l.desc.MAC, idx)
			break
		}
	}
}

// dot1xMode maps switch.port.N.dot1x.mode (captured on 11.0.99) to the
// model; anything else is no port control.
func dot1xMode(m string) devicemodel.Dot1XMode {
	switch devicemodel.Dot1XMode(m) {
	case devicemodel.Dot1XForceAuthorized, devicemodel.Dot1XForceUnauthorized, devicemodel.Dot1XAuto,
		devicemodel.Dot1XMultiHost, devicemodel.Dot1XMACBased:
		return devicemodel.Dot1XMode(m)
	}
	return ""
}

// desiredDevice translates the switch-wide keys.
func (l *Loop) desiredDevice(text string) devicemodel.DeviceDesired {
	cfg := unificfg.Parse(text)
	d := devicemodel.DeviceDesired{
		STPSet: cfg.STP.Set, STPEnabled: cfg.STP.Enabled, STPMode: cfg.STP.Version, STPPriority: cfg.STP.Priority,
		ManageNTP: l.cfg.ControlNTP, NTPServers: l.oneWord("NTP server", cfg.NTPServers),
		ManageSyslog: l.cfg.ControlSyslog, SyslogHosts: l.oneWord("syslog host", cfg.SyslogHosts),
		DHCPSnooping: cfg.DHCPSnoop,
		DHCPGuards:   desiredGuards(cfg),
		Timezone:     cfg.Timezone,
	}
	if cfg.Dot1X != nil {
		d.Dot1X = &devicemodel.Dot1X{Enabled: cfg.Dot1X.Enabled, DynVLAN: cfg.Dot1X.DynVLAN, FallbackVLAN: cfg.Dot1X.GuestVLAN}
		for _, s := range cfg.Dot1X.Servers {
			d.Dot1X.Servers = append(d.Dot1X.Servers, devicemodel.RADIUSServer{Addr: s.IP, Port: s.Port, Secret: s.Secret})
		}
	}
	l.noteHeldACLs(desiredACLs(cfg, &d))
	// The client Block is no system_cfg key: it rides every setparam as
	// blocked_sta, which the session keeps (docs/feature-map.md §3).
	if l.session != nil {
		d.BlockedClients, d.BlockedSet = l.session.BlockedClients()
	}
	if c, ok := deviceAs[devicemodel.Capable](l); ok && c.Capabilities().L3Routing {
		notes := desiredL3(cfg, &d)
		if c.Capabilities().BGP {
			notes = append(notes, desiredBGP(cfg, &d)...)
		}
		if c.Capabilities().OSPF {
			notes = append(notes, desiredOSPF(cfg, &d)...)
		}
		l.noteL3(notes)
	}
	if l.cfg.ControlHostname {
		d.Hostname = cfg.Hostname
	}
	if l.cfg.ControlSNMP {
		// UniFi pushes switch.snmp.* only while the site's SNMP is on, so a
		// push without the block is SNMP off: no community on the device.
		d.SNMPSet = true
		if cfg.SNMP != nil && cfg.SNMP.Enabled && strings.HasPrefix(cfg.SNMP.Version, "1") {
			if c := l.oneWord("SNMP community", []string{cfg.SNMP.Community}); len(c) == 1 {
				d.SNMPCommunity = c[0]
			} else {
				d.SNMPSet = false // the device's own stays: this is not "SNMP off"
			}
		}
	}
	if l.cfg.ControlIGMP && len(cfg.IGMPSnooping) > 0 {
		d.IGMPSnooping = cfg.IGMPSnooping
		// VLANs the controller lists without an igmp key are "off" in UniFi.
		for _, id := range cfg.VLANIDs() {
			if _, ok := d.IGMPSnooping[id]; !ok {
				d.IGMPSnooping[id] = false
			}
		}
		for id, g := range cfg.IGMP {
			if !d.IGMPSnooping[id] {
				continue
			}
			if d.IGMP == nil {
				d.IGMP = map[int]devicemodel.IGMPVLAN{}
			}
			d.IGMP[id] = devicemodel.IGMPVLAN{
				Querier: g.Querier, QuerierAddress: g.QuerierAddr, FastLeave: g.FastLeave,
				MaxResponse: g.MaxResponse, Membership: g.Membership, RouterExpiry: g.RouterExpiry,
				Suppression: g.Suppression, FloodUnknown: g.FloodUnknown, RouterPorts: g.RouterPorts,
			}
		}
		d.IGMPFloodReserved = cfg.Multicast.FloodKnownProtocols
		d.IGMPUnknownToRouters = cfg.Multicast.ForwardUnknownToRouterPorts
	}
	return d
}

// installSSHKeys puts the controller's pushed keys on the switch when enabled.
func (l *Loop) installSSHKeys(ctx context.Context, text string) {
	if !l.cfg.ControlSSHKeys {
		return
	}
	inst, ok := deviceAs[devicemodel.SSHKeyInstaller](l)
	if !ok {
		return
	}
	cfg := unificfg.Parse(text)
	keys := make([]devicemodel.SSHKey, 0, len(cfg.SSHKeys))
	for _, k := range cfg.SSHKeys {
		keys = append(keys, devicemodel.SSHKey{Type: k.Type, Value: k.Value, Comment: k.Comment})
	}
	n, err := inst.InstallSSHKeys(ctx, keys)
	if err != nil {
		l.cfg.Logger.Printf("[%s] install controller SSH keys: %v", l.desc.MAC, err)
		return
	}
	if n > 0 {
		l.cfg.Logger.Printf("[%s] installed %d controller SSH keys on the switch (%d pushed)", l.desc.MAC, n, len(keys))
	}
}

// NUTApplier is what the loop hands the controller's NUT Server settings
// to: the bridge's NUT server, which starts, reconfigures or stops its
// listener to match. A nil spec means the block is absent: off.
type NUTApplier interface {
	ApplyNUT(spec *unificfg.NUTServer) error
}

// applyNUT hands the push's nutserver block to the NUT server, if the
// bridge runs one. Idempotent on the server side; errors are logged.
func (l *Loop) applyNUT(text string) {
	if l.cfg.NUT == nil {
		return
	}
	if err := l.cfg.NUT.ApplyNUT(unificfg.Parse(text).NUTServer); err != nil {
		l.cfg.Logger.Printf("[%s] NUT server: %v", l.desc.MAC, err)
	}
}

// deviceAs finds a write capability on the driver: on the port or outlet
// controller, else on the device itself. The device-wide settings UniFi
// owns (STP, IGMP, NTP, syslog, SNMP, the hostname, SSH keys, Restart)
// follow the controller whenever the driver can apply them, whether or not
// the bridge writes the device's ports.
func deviceAs[T any](l *Loop) (T, bool) {
	if v, ok := l.cfg.Controller.(T); ok {
		return v, true
	}
	if v, ok := l.cfg.OutletController.(T); ok {
		return v, true
	}
	if v, ok := l.cfg.Collector.(T); ok {
		return v, true
	}
	var zero T
	return zero, false
}

// applyDeviceSettings writes the device-wide settings (STP, IGMP, NTP,
// syslog, SNMP, time zone, hostname); errors are logged, and the port apply
// still proceeds (they are independent).
func (l *Loop) applyDeviceSettings(ctx context.Context, text string) {
	l.applyManagementIPv6(ctx, text)
	sc, ok := deviceAs[devicemodel.DeviceController](l)
	if !ok {
		return
	}
	n, err := sc.ApplyDevice(ctx, l.desiredDevice(text))
	if err != nil {
		l.cfg.Logger.Printf("[%s] apply switch settings: %v", l.desc.MAC, err)
		return
	}
	if n > 0 {
		l.cfg.Logger.Printf("[%s] applied %d switch-level settings (STP/IGMP/NTP/syslog/SNMP/timezone/hostname)", l.desc.MAC, n)
	}
}

// applyAddress hands the controller's IP Settings to a driver that can set
// its device's own address. The push says "DHCP" as netconf.1.ip=0.0.0.0 with
// the DHCP client enabled, or a static address with it disabled; a push with
// no netconf at all is left alone. Errors are reported, not fatal.
func (l *Loop) applyAddress(ctx context.Context, prev, text string) {
	if l.cfg.AddressController == nil {
		return
	}
	d, reason, ok := addressIntent(prev, text)
	if a := unificfg.Parse(text).Address; a == nil || !a.DHCP {
		// Static, or no IP Settings at all: a switch to DHCP still waiting
		// to be written is no longer what the controller wants.
		l.setDHCPPending(false)
	} else if !ok && l.session.DHCPPending() {
		// The switch to DHCP was made by an earlier push and its write
		// failed: this push (or this reconcile) still says DHCP, so ask again.
		d, ok = devicemodel.AddressDesired{DHCP: true}, true
	}
	if !ok {
		if reason != "" {
			l.cfg.Logger.Printf("[%s] IP Settings: %s", l.desc.MAC, reason)
		}
		return
	}
	changed, err := l.cfg.AddressController.ApplyAddress(ctx, d)
	if err != nil {
		if d.DHCP && !devicemodel.IsAddressDeclined(err) {
			l.setDHCPPending(true)
			l.dhcpFailures++
			if l.dhcpFailures == 1 || l.dhcpFailures%10 == 0 {
				l.cfg.Logger.Printf("[%s] apply IP Settings (%d attempts): %v; the switch to DHCP is asked again every cycle until it is written", l.desc.MAC, l.dhcpFailures, err)
			}
			return
		}
		if d.DHCP {
			l.setDHCPPending(false)
		}
		l.cfg.Logger.Printf("[%s] apply IP Settings: %v", l.desc.MAC, err)
		return
	}
	if d.DHCP {
		l.setDHCPPending(false)
	}
	if !changed {
		return
	}
	if d.DHCP {
		l.cfg.Logger.Printf("[%s] applied IP Settings: the device now takes its address from DHCP; the address this bridge is configured with is now stale -- update it once the lease is known", l.desc.MAC)
	} else {
		l.cfg.Logger.Printf("[%s] applied IP Settings: the device now has %s/%d via %s", l.desc.MAC, d.IP, d.PrefixLen, d.Gateway)
		l.setDeviceIP(d.IP, "the controller's IP Settings were applied")
	}
}

// setDHCPPending records whether a switch to DHCP is still to be written.
func (l *Loop) setDHCPPending(pending bool) {
	if !pending {
		l.dhcpFailures = 0
	}
	if err := l.session.SetDHCPPending(pending); err != nil {
		l.cfg.Logger.Printf("[%s] persist state: %v", l.desc.MAC, err)
	}
}

// oneWord leaves out the values that are not one plain word: they end up in a
// device's own command lines and config files, where a blank, a quote or a
// line break would end the value and begin something else. The value itself is
// not logged: a community is a credential.
func (l *Loop) oneWord(what string, values []string) []string {
	var out []string
	for _, v := range values {
		if v != "" && !strings.HasPrefix(v, "!") && !strings.ContainsFunc(v, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r) || r == '"' || r == '\''
		}) {
			out = append(out, v)
		} else if v != "" && l.oddWords[what] != v {
			if l.oddWords == nil {
				l.oddWords = map[string]string{}
			}
			l.oddWords[what] = v
			l.cfg.Logger.Printf("[%s] the pushed %s has a blank, a quote or a control character in it: not applied", l.desc.MAC, what)
		}
	}
	return out
}

// applySyslog hands the controller's remote syslog host to a driver that can
// set it on a device without port control. Remote logging switched off in
// UniFi arrives as no host at all. Errors are reported, not fatal.
func (l *Loop) applySyslog(ctx context.Context, text string) {
	if l.cfg.SyslogController == nil {
		return
	}
	hosts := l.oneWord("syslog host", unificfg.Parse(text).SyslogHosts)
	changed, err := l.cfg.SyslogController.ApplySyslog(ctx, hosts)
	if err != nil {
		l.cfg.Logger.Printf("[%s] apply syslog host: %v", l.desc.MAC, err)
		return
	}
	if !changed {
		return
	}
	if len(hosts) == 0 {
		l.cfg.Logger.Printf("[%s] applied syslog: remote logging is off in the controller; the device's syslog was switched off", l.desc.MAC)
	} else {
		l.cfg.Logger.Printf("[%s] applied syslog: the device was given %s as its syslog host", l.desc.MAC, strings.Join(hosts, ", "))
	}
}

// applyClock hands the controller's time zone and NTP servers to a driver
// that can set them on a device without port control. Errors are reported,
// not fatal; a setting the device cannot express is the driver's to log.
func (l *Loop) applyClock(ctx context.Context, text string) {
	if l.cfg.ClockController == nil {
		return
	}
	cfg := unificfg.Parse(text)
	c := devicemodel.Clock{Timezone: cfg.Timezone, NTPServers: cfg.NTPServers}
	changed, err := l.cfg.ClockController.ApplyClock(ctx, c)
	if err != nil {
		l.cfg.Logger.Printf("[%s] apply time zone and NTP: %v", l.desc.MAC, err)
		return
	}
	if changed {
		l.cfg.Logger.Printf("[%s] applied the clock: the device was given time zone %q and NTP servers %v", l.desc.MAC, c.Timezone, c.NTPServers)
	}
}

// setDeviceIP makes the informs report ip as the device's address (`ip`,
// `connect_request_ip`, if_table, netmask) when it is an IP literal and
// differs from what they report now. The descriptor's address is set once
// at start from the configured target; without this, a device whose
// address moved under the bridge kept the stale one in the controller.
func (l *Loop) setDeviceIP(ip, why string) {
	if net.ParseIP(ip) == nil || ip == l.session.IP() {
		return
	}
	old := l.session.IP()
	l.session.SetIP(ip)
	l.desc.IP = ip
	l.cfg.DeviceHost = ip
	l.cfg.Logger.Printf("[%s] reporting the device's address as %s (was %s): %s", l.desc.MAC, ip, old, why)
}

// addressIntent turns the controller's IP Settings into an address to apply,
// or says why there is nothing to do. prev is the previously applied
// system_cfg ("" when there is none, or on a reconcile, where no transition
// can have happened).
//
// A static setting is applied whenever it is pushed: someone typed it. "Using
// DHCP" needs more care. It is also the controller's default for every device
// it adopts, and a chosen DHCP and the default DHCP are the same push --
// netconf.1.ip=0.0.0.0 with the DHCP client enabled -- so the push alone
// cannot say whether anyone meant it. What can: the transition. The previous
// push having carried a static address means the setting was changed by
// hand, and only then is DHCP applied. A device that was never static keeps
// its address (the first push to the PDU said DHCP; honouring it would have
// moved the card off its address the moment address control was switched
// on -- the replay shows exactly that push arriving first).
func addressIntent(prev, text string) (d devicemodel.AddressDesired, reason string, ok bool) {
	a := unificfg.Parse(text).Address
	if a == nil {
		return d, "", false
	}
	if a.DHCP {
		if prev == "" {
			return d, "", false
		}
		p := unificfg.Parse(prev).Address
		if p == nil || p.DHCP {
			return d, "", false
		}
		return devicemodel.AddressDesired{DHCP: true}, "", true
	}
	if a.IP == "" || a.Netmask == "" {
		return d, "static without an address and mask; ignored", false
	}
	bits, ok := prefixLenOf(a.Netmask)
	if !ok {
		return d, fmt.Sprintf("static with a netmask that is none (%q); ignored", a.Netmask), false
	}
	// These end up on command lines: only addresses go on.
	if net.ParseIP(a.IP) == nil || (a.Gateway != "" && net.ParseIP(a.Gateway) == nil) {
		return d, fmt.Sprintf("static with an address or gateway that is none (%q, %q); ignored", a.IP, a.Gateway), false
	}
	var dns []string
	for _, s := range a.DNS {
		if net.ParseIP(s) != nil {
			dns = append(dns, s)
		}
	}
	return devicemodel.AddressDesired{IP: a.IP, PrefixLen: bits, Gateway: a.Gateway, DNS: dns}, "", true
}

// prefixLenOf turns a dotted mask into a prefix length; false for text that
// is no netmask, or one that is not contiguous.
func prefixLenOf(mask string) (int, bool) {
	ip := net.ParseIP(mask).To4()
	if ip == nil {
		return 0, false
	}
	ones, bits := net.IPMask(ip).Size()
	return ones, bits == 32 && ones > 0
}

// Flag bits of an inform packet's header (bytes 14-15, big-endian;
// unifi-emu's PROTOCOL.md), and the header's length.
const (
	informHeader    = 40
	informEncrypted = 1 << 0
	informGCM       = 1 << 3
)

// checkSealed refuses a reply that does not claim the protection the
// session is owed: an adopted device's replies are encrypted, and once it
// informs with AES-GCM they are GCM (which also authenticates them). Read
// from the live controller on 2026-12-28 (Network 11.0.104): every reply to
// a GCM inform carried flags 0x0009, these two bits. Before the adoption the
// key is the public default one and proves nothing either way.
func checkSealed(raw []byte, adopted, gcm bool) error {
	if !adopted || len(raw) < 16 {
		return nil // the decoder rejects a short packet
	}
	flags := int(raw[14])<<8 | int(raw[15])
	if flags&informEncrypted == 0 {
		return fmt.Errorf("REFUSED: not encrypted (flags %#04x); an adopted device's controller always encrypts, so something else answered", flags)
	}
	if gcm && flags&informGCM == 0 {
		return fmt.Errorf("REFUSED: not AES-GCM (flags %#04x) although the session is; something else may have answered", flags)
	}
	return nil
}

// ensureVLANs creates the site's VLANs on the switch before ports reference
// them. Errors are reported, not fatal: ports whose VLANs exist still apply.
func (l *Loop) ensureVLANs(ctx context.Context, text string) {
	vc, ok := l.cfg.Controller.(devicemodel.VLANController)
	if !ok {
		return
	}
	ids := unificfg.Parse(text).VLANIDs()
	n, err := vc.EnsureVLANs(ctx, ids)
	if err != nil {
		l.cfg.Logger.Printf("[%s] ensure vlans: %v", l.desc.MAC, err)
		return
	}
	if n > 0 {
		l.cfg.Logger.Printf("[%s] created %d VLANs on the switch", l.desc.MAC, n)
	}
}

func (l *Loop) isDefaultName(idx int, name string) bool {
	if name == "" {
		return true
	}
	for _, d := range l.cfg.DefaultPortNames[idx] {
		if name == d {
			return true
		}
	}
	return false
}

// applyPending writes a controller config push to the switch, then lets the
// session report its cfgversion. A failure leaves the push pending: the
// device keeps reporting the old cfgversion, the controller keeps re-sending,
// and the next inform retries. Without a Controller the push is accepted
// as-is (read-only mode). Runs after every inform so a push persisted
// across a restart is applied too.
func (l *Loop) applyPending(ctx context.Context) bool {
	ver, text, ok := l.session.Pending()
	if !ok {
		return false
	}
	_, prevText, _ := l.session.Applied() // what the device was following before this push
	if l.cfg.Controller == nil && l.cfg.OutletController == nil {
		// No port or outlet control; the device-level settings a driver
		// honours (address, NUT server, syslog host) are still applied
		// before the push is marked as followed.
		cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
		l.applyAddress(cctx, prevText, text)
		l.applyNUT(text)
		l.applySyslog(cctx, text)
		l.applyClock(cctx, text)
		l.applyDeviceSettings(cctx, text)
		l.installSSHKeys(cctx, text)
		cancel()
		l.cfg.Logger.Printf("[%s] system_cfg %s followed: no port or outlet writes; the device-wide settings the driver takes are applied", l.desc.MAC, ver)
		if err := l.session.MarkApplied(ver); err != nil {
			l.cfg.Logger.Printf("[%s] persist state: %v", l.desc.MAC, err)
		}
		return true
	}
	if l.warnedVersion != ver {
		l.warnedVersion = ver
		l.warnUnsupported(ver, text)
		if l.cfg.OnSystemCfg != nil {
			l.cfg.OnSystemCfg(unificfg.Parse(text))
		}
	}
	// A power device has outlets where a switch has ports: apply them and
	// stop, rather than running the port, VLAN and STP machinery against a
	// device that has none of it.
	if l.cfg.Controller == nil {
		cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
		defer cancel()
		l.applyAddress(cctx, prevText, text)
		l.applyNUT(text) // before the outlet branch returns: the NUT block is independent of outlets
		l.applySyslog(cctx, text)
		l.applyClock(cctx, text)
		l.applyDeviceSettings(cctx, text)
		l.installSSHKeys(cctx, text)
		outlets := l.desiredOutlets(text)
		if l.holdInitialOutletPush(ver, outlets) {
			return true
		}
		changed, err := l.cfg.OutletController.ApplyOutlets(cctx, outlets)
		if err != nil {
			l.applyFailures++
			if l.applyFailures == 1 || l.applyFailures%10 == 0 {
				l.cfg.Logger.Printf("[%s] apply system_cfg %s (%d attempts): %v", l.desc.MAC, ver, l.applyFailures, err)
			}
			return true
		}
		l.applyFailures = 0
		l.everApplied = true
		// A push that names no outlet says nothing about them: the first
		// one that does is still the first.
		l.everOutletApplied = l.everOutletApplied || len(outlets) > 0
		l.cfg.Logger.Printf("[%s] applied system_cfg %s to the device: %d of %d outlets changed", l.desc.MAC, ver, changed, len(outlets))
		if err := l.session.MarkApplied(ver); err != nil {
			l.cfg.Logger.Printf("[%s] persist state: %v", l.desc.MAC, err)
		}
		return true
	}

	desired := l.desiredPorts(text)
	stored := ver == l.storedPendingVer
	if stored {
		// Stored before the start, like the applied push: held from the
		// ports whose occupant changed since.
		desired = l.withholdStoredPorts(desired)
	}
	if held := l.holdInitialPush(ver, text, desired); held {
		return true
	}
	desired = l.withholdFreshPorts(text, desired)
	cctx, cancel := context.WithTimeout(ctx, l.cfg.ApplyTimeout)
	defer cancel()
	l.ensureVLANs(cctx, text)
	l.applyDeviceSettings(cctx, text)
	l.applyNUT(text)
	l.installSSHKeys(cctx, text)
	l.applyAddress(cctx, prevText, text)
	changed, err := l.applyPorts(cctx, desired)
	if err != nil {
		l.applyFailures++
		if l.applyFailures == 1 || l.applyFailures%10 == 0 {
			l.cfg.Logger.Printf("[%s] apply system_cfg %s (%d attempts): %v", l.desc.MAC, ver, l.applyFailures, err)
		}
		return true
	}
	l.applyFailures = 0
	l.everApplied = true
	l.cfg.Logger.Printf("[%s] applied system_cfg %s to the switch: %d of %d ports changed", l.desc.MAC, ver, changed, len(desired))
	if err := l.session.MarkApplied(ver); err != nil {
		l.cfg.Logger.Printf("[%s] persist state: %v", l.desc.MAC, err)
	}
	if !stored {
		l.releaseStoredHold(ver)
	}
	l.noteAppliedLayout()
	return true
}

// holdInitialPush keeps the first push after adoption from changing ports
// (see Config.AllowInitialChanges). It reports whether the push is held.
func (l *Loop) holdInitialPush(ver, text string, desired []devicemodel.PortDesired) bool {
	if l.everApplied || l.cfg.AllowInitialChanges {
		return false
	}
	changed, ok := l.planBeforeVLANs(text, withoutMTU(desired))
	if !ok {
		return false
	}
	if len(changed) == 0 {
		return false
	}
	if l.heldVersion != ver {
		l.heldVersion = ver
		l.cfg.Logger.Printf("[%s] HOLDING the first push after adoption (system_cfg %s): it would change %d ports %v, and a new device's controller config is only the defaults. Not applied. Seed the controller from the switch (automatic with api_url), or set these ports in the UI; the push that changes nothing goes through. control.allow_initial_changes: true overrides.", l.desc.MAC, ver, len(changed), changed)
	}
	if l.cfg.OnHeld != nil {
		l.cfg.OnHeld(l.session.Snapshot())
	}
	return true
}

// planBeforeVLANs is the driver's plan for desired as the apply will see
// it, for the checks that run before ensureVLANs (the first-push hold and
// the fresh-port withholding): with the push's VLANs planned as if they
// existed where the driver's plan depends on them (devicemodel.VLANPlanner).
// Planned against the switch's VLANs as they were, a push whose only change
// was tagging VLANs the switch did not have yet showed no change: a lane
// switch's first push, Allow All over the VLANs its parent had pruned, went
// through and tagged ten VLANs on every lane until the seeded push took
// them off (docs/drivers/breakout.md §16.10). ok is false without a Planner.
func (l *Loop) planBeforeVLANs(text string, desired []devicemodel.PortDesired) (changed []int, ok bool) {
	planner, ok := l.cfg.Controller.(devicemodel.Planner)
	if !ok {
		return nil, false
	}
	vp, isVP := l.cfg.Controller.(devicemodel.VLANPlanner)
	if _, isVC := l.cfg.Controller.(devicemodel.VLANController); isVP && isVC {
		ids := unificfg.Parse(text).VLANIDs()
		if ids == nil {
			ids = []int{}
		}
		return vp.PlanPortsWithVLANs(desired, ids), true
	}
	return planner.PlanPorts(desired), true
}

// withoutMTU is desired with every port's MTU left alone, for the first-push
// hold and the fresh-port withholding. Jumbo is a device-wide setting in
// UniFi, like NTP and the hostname, which follow the controller from the
// first push; the hold protects a port's own config (state, VLANs). A port
// MTU in the plan held a new SONiC switch for good: its ports run 9100
// against a new device's jumbo off (1500), and nothing the seed writes
// could match it (docs/drivers/sonic.md §10.2).
func withoutMTU(desired []devicemodel.PortDesired) []devicemodel.PortDesired {
	out := append([]devicemodel.PortDesired(nil), desired...)
	for i := range out {
		out[i].MTU = 0
	}
	return out
}

// holdInitialOutletPush keeps the first outlet push of this run from
// switching anything. Unlike the ports' hold it is per process, not from
// state: a bridge that ran read-only for days has an applied cfgversion,
// yet the moment outlet control is enabled (or after any restart) the
// controller's stored outlet state and the device's real state may
// disagree -- someone toggled at the LCD, or edited a slot in the UI while
// nothing was listening. Silently applying that difference is the one thing
// this must never do: an outlet group is a rack of load. It reports whether
// the push is held. Needs devicemodel.OutletPlanner; AllowInitialChanges
// overrides; a push that changes nothing goes through and ends the hold.
func (l *Loop) holdInitialOutletPush(ver string, desired []devicemodel.OutletDesired) bool {
	if l.everOutletApplied || l.cfg.AllowInitialChanges {
		return false
	}
	planner, ok := l.cfg.OutletController.(devicemodel.OutletPlanner)
	if !ok {
		return false
	}
	changed := planner.PlanOutlets(desired)
	if len(changed) == 0 {
		return false
	}
	if l.heldOutletVersion != ver {
		l.heldOutletVersion = ver
		l.cfg.Logger.Printf("[%s] HOLDING the first outlet push of this run (system_cfg %s): it would switch %d outlets %v, and the controller's outlet state disagrees with the device. Not applied. Set those outlets in the UI to match the device; the push that changes nothing goes through. control.allow_initial_changes: true overrides.", l.desc.MAC, ver, len(changed), changed)
	}
	if l.cfg.OnHeld != nil {
		l.cfg.OnHeld(l.session.Snapshot())
	}
	return true
}

// applyPorts is the driver's ApplyPorts, remembering which ports the plan
// says the controller's config writes (Loop.wrotePorts): the next collect
// may find their layout changed -- a split or a join the push asked for --
// and that is not a new port. Without it the first collect after a split
// marked the cage fresh, and a join pushed in that cycle was withheld for
// good (the controller wants one port, the switch has four, so the two never
// match; found live on the DX010, 2026-11-07, docs/drivers/sonic.md 11.11).
// Recorded whether or not the apply succeeds: a batch that fails after the
// breakout still changed the layout at the controller's request.
//
// The driver's own split or join for the push's auto speed (a module's
// native layout) is the controller's doing too, but PlanPorts leaves it out;
// a driver that can make one says so through LayoutPlanner. Without it the
// DX010's cage 3, split by the module rule after Auto was saved on it, was
// marked fresh and withheld until the next restart (2026-11-16,
// docs/drivers/breakout.md 16.10).
func (l *Loop) applyPorts(ctx context.Context, desired []devicemodel.PortDesired) (int, error) {
	var wrote []int
	if planner, ok := l.cfg.Controller.(devicemodel.Planner); ok {
		wrote = append(wrote, planner.PlanPorts(desired)...)
	}
	if lp, ok := l.cfg.Controller.(devicemodel.LayoutPlanner); ok {
		wrote = append(wrote, lp.PlanLayout(desired)...)
	}
	for _, idx := range wrote {
		if l.wrotePorts == nil {
			l.wrotePorts = map[int]bool{}
		}
		l.wrotePorts[idx] = true
	}
	return l.cfg.Controller.ApplyPorts(ctx, desired)
}

// withholdFreshPorts drops from desired the fresh ports (see Loop.freshPorts)
// that the plan says would change: the controller has not been told about
// them yet (the bridge seeds it on layout change) and its defaults would
// overwrite what they have. A fresh port whose desired state matches its
// live state stops being fresh. Needs a Planner; drivers without one write
// as before. AllowInitialChanges disables the withholding too.
func (l *Loop) withholdFreshPorts(text string, desired []devicemodel.PortDesired) []devicemodel.PortDesired {
	if len(l.freshPorts) == 0 || l.cfg.AllowInitialChanges {
		return desired
	}
	changed, ok := l.planBeforeVLANs(text, withoutMTU(desired))
	if !ok {
		return desired
	}
	wouldChange := map[int]bool{}
	for _, idx := range changed {
		wouldChange[idx] = true
	}
	out := desired[:0:0]
	if before := len(l.freshPorts); before > 0 {
		defer func() {
			if len(l.freshPorts) != before {
				l.saveLayout()
			}
		}()
	}
	for _, d := range desired {
		name, fresh := l.freshPorts[d.Index]
		if !fresh {
			out = append(out, d)
			continue
		}
		if !wouldChange[d.Index] {
			delete(l.freshPorts, d.Index) // controller and switch agree: an ordinary port from now on
			delete(l.freshWarned, d.Index)
			out = append(out, d)
			continue
		}
		if !l.freshWarned[d.Index] {
			if l.freshWarned == nil {
				l.freshWarned = map[int]bool{}
			}
			l.freshWarned[d.Index] = true
			l.cfg.Logger.Printf("[%s] port %d (%s) is new since the controller's config and would be changed by it; not written until the controller's config for it matches the switch (seeded automatically with api_url, or set it in the UI). control.allow_initial_changes: true overrides.", l.desc.MAC, d.Index, name)
		}
	}
	return out
}

// collect refreshes the session's snapshot from the switch. A failure keeps
// the previous snapshot (the controller sees stale-but-plausible data for one
// interval) and is logged on the first failure and every tenth after that.
func (l *Loop) collect(ctx context.Context) {
	if l.cfg.Collector == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, l.cfg.CollectTimeout)
	defer cancel()
	snap, err := l.cfg.Collector.Collect(cctx)
	if l.power != nil {
		if err != nil {
			l.power.Failed(time.Now(), err)
		} else {
			l.power.Observe(time.Now(), snap)
		}
	}
	if err != nil {
		l.collectFailures++
		if l.collectFailures == 1 || l.collectFailures%10 == 0 {
			l.cfg.Logger.Printf("[%s] collect from switch (%d in a row): %v", l.desc.MAC, l.collectFailures, err)
		}
		return
	}
	if l.collectFailures > 0 {
		l.cfg.Logger.Printf("[%s] collect from switch recovered after %d failures", l.desc.MAC, l.collectFailures)
		l.collectFailures = 0
		l.staleSilenced = false
	}
	// The device's own default gateway when its driver reads one, else the
	// controller's address (the same host on a UniFi console).
	gateway := l.cfg.GatewayIP
	if net.ParseIP(snap.System.Gateway) != nil {
		gateway = snap.System.Gateway
	}
	if snap.System.GatewayMAC == "" && gateway != "" {
		own := *snap // the driver keeps the one it returned
		own.System.GatewayMAC = snap.System.ARP[gateway]
		snap = &own
	}
	snap = l.learn.apply(l.withChildren(snap))
	l.session.SetGatewayIP(gateway)
	l.session.SetSnapshot(snap)
	// Follow the driver's address only when it moved since start-up (or
	// since it last moved): the address the device is reported at may have
	// been set explicitly (`ip:`/-ip), and an unchanged driver target says
	// nothing against it.
	if ar, ok := l.cfg.Collector.(devicemodel.AddressReporter); ok {
		if a := ar.CurrentAddress(); a != l.driverAddr {
			l.driverAddr = a
			l.setDeviceIP(a, "the driver now reaches the device there")
		}
	}
	if up := snap.UplinkPort(); up > 0 && up != l.uplinkPort {
		if l.uplinkPort != 0 {
			l.cfg.Logger.Printf("[%s] uplink is now port %d (was %d)", l.desc.MAC, up, l.uplinkPort)
		}
		l.uplinkPort = up
		l.session.SetUplinkPort(up)
	}
	l.warnOOB(snap)
	l.applyFanMode(ctx, snap)
	var faults []string
	for _, p := range snap.Ports {
		if p.Fault != "" {
			faults = append(faults, fmt.Sprintf("%d(%s)", p.Index, p.Fault))
		}
	}
	if fs := strings.Join(faults, " "); fs != l.faultSig {
		l.faultSig = fs
		if fs != "" {
			l.cfg.Logger.Printf("[%s] PORT FAULTS on the switch (shown as down in UniFi): %s", l.desc.MAC, fs)
		} else {
			l.cfg.Logger.Printf("[%s] port faults cleared", l.desc.MAC)
		}
	}
	wrote := l.wrotePorts
	l.wrotePorts = nil // a write shows in the collect right after it, or not at all
	for _, idx := range snap.LayoutWritten {
		// Written through another loop at the controller's request (a lane
		// switch's re-split of its parent's cage): not a new port either.
		if wrote == nil {
			wrote = map[int]bool{}
		}
		wrote[idx] = true
	}
	if sig := layoutSignature(snap); sig != l.layoutSig {
		// "" only for a loop built without a snapshot: its first collect
		// is the baseline. Every other run was seeded (seedLayout), so a
		// first collect that differs from the startup snapshot, or from
		// the previous run's record, is a change like any other.
		changed := l.layoutSig != ""
		l.layoutSig = sig
		byPort := portIdentities(snap)
		if changed {
			var fresh, written []string
			for idx, name := range byPort {
				if name != "" && l.layoutByPort[idx] != name {
					if wrote[idx] {
						// The controller's own split or join: its config
						// for the port is the push that made the layout.
						written = append(written, fmt.Sprintf("%d(%s)", idx, name))
						continue
					}
					if l.freshPorts == nil {
						l.freshPorts = map[int]string{}
					}
					l.freshPorts[idx] = name
					fresh = append(fresh, fmt.Sprintf("%d(%s)", idx, name))
				}
			}
			sort.Strings(fresh)
			sort.Strings(written)
			if len(written) > 0 {
				l.cfg.Logger.Printf("[%s] port layout changed as the controller's config asked: %v", l.desc.MAC, written)
			}
			switch {
			case len(fresh) > 0:
				l.cfg.Logger.Printf("[%s] port layout changed: new, changed or arrived ports %v are not written until the controller's config matches them", l.desc.MAC, fresh)
			case len(written) == 0:
				// Nothing is withheld: the change only freed ports (a
				// guest made a template or gone) or touched no port's
				// identity (its lanes).
				var released []string
				for idx, name := range l.layoutByPort {
					if name != "" && byPort[idx] == "" {
						released = append(released, fmt.Sprintf("%d(%s)", idx, name))
					}
				}
				sort.Strings(released)
				if len(released) > 0 {
					l.cfg.Logger.Printf("[%s] port layout changed: ports %v released, none new, changed or arrived", l.desc.MAC, released)
				} else {
					l.cfg.Logger.Printf("[%s] port layout changed: no port new, changed, arrived or released", l.desc.MAC)
				}
			}
			if l.cfg.OnLayoutChange != nil {
				l.cfg.OnLayoutChange(snap)
			}
		}
		l.layoutByPort = byPort
		l.saveLayout()
	}
}

// controllerName is the device's UniFi name as the controller last pushed
// it (resolv.host.1.name: the name with spaces removed), from the applied
// system_cfg, which is persisted, so it is known from the first cycle after
// a restart; "" before the first push.
func (l *Loop) controllerName() string {
	_, text, ok := l.session.Applied()
	if !ok {
		return ""
	}
	return unificfg.Parse(text).Hostname
}

func layoutSignature(snap *devicemodel.Snapshot) string {
	var b strings.Builder
	for _, p := range snap.Ports {
		fmt.Fprintf(&b, "%d:%s:%d:%s;", p.Index, p.IfName, p.Lanes, strings.Join(p.Interfaces, ","))
	}
	return b.String()
}

// intervalWorthLogging reports whether a new inform interval is far enough
// from the last one logged to be worth a line. The controller moves the
// interval at almost every inform within its own band (65-80 s on Network
// 10.6 and 11.0), which was about 3,100 lines a day on one switch; the loop
// has no debug level, so only the first interval and a move by a factor of
// 1.5 or more (a start-up cadence, a changed site setting) are logged.
func intervalWorthLogging(logged, next time.Duration) bool {
	if logged <= 0 {
		return true
	}
	return next*2 >= logged*3 || next*3 <= logged*2
}

// noteStatus logs HTTP status transitions, never every inform.
func (l *Loop) noteStatus(status int) {
	l.mu.Lock()
	prev, run := l.lastStatus, l.statusRun
	if status == l.lastStatus {
		l.statusRun++
		l.mu.Unlock()
		return
	}
	l.lastStatus, l.statusRun = status, 1
	l.mu.Unlock()
	switch {
	case status == http.StatusNotFound:
		l.cfg.Logger.Printf("[%s] inform: HTTP 404 (pending, nothing queued)", l.desc.MAC)
	case prev == 0:
		l.cfg.Logger.Printf("[%s] inform: HTTP %d", l.desc.MAC, status)
	default:
		l.cfg.Logger.Printf("[%s] inform: HTTP %d after %d x %d", l.desc.MAC, status, run, prev)
	}
}

func effectName(k inform.EffectKind) string {
	switch k {
	case inform.EffectAdoptingViaSetAdopt:
		return "adopting-via-set-adopt"
	case inform.EffectAdoptingViaMgmtCfg:
		return "adopting-via-mgmt-cfg"
	case inform.EffectFactoryReset:
		return "factory-reset"
	case inform.EffectRebooted:
		return "rebooted"
	case inform.EffectUpgraded:
		return "upgraded"
	case inform.EffectInterval:
		return "interval"
	case inform.EffectMgmtCfg:
		return "mgmt-cfg"
	case inform.EffectUnknownCmd:
		return "unknown-cmd"
	case inform.EffectUnknownType:
		return "unknown-type"
	case inform.EffectDecodeError:
		return "decode-error"
	case device.EffectSystemCfg:
		return "system-cfg"
	case device.EffectBlockedClients:
		return "blocked-clients"
	}
	return fmt.Sprintf("effect-%d", int(k))
}

// record is one line of the reply log: what was sent (adopted? GCM?), what
// came back, and what the session made of it.
type record struct {
	At          time.Time       `json:"at"`
	Status      int             `json:"status,omitempty"`
	BodyLen     int             `json:"body_len"`
	SentAdopted bool            `json:"sent_adopted"`
	SentGCM     bool            `json:"sent_gcm"`
	Error       string          `json:"error,omitempty"`
	RawBody     string          `json:"raw_body,omitempty"`
	RawBodyHex  string          `json:"raw_body_hex,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Effects     []effectRecord  `json:"effects,omitempty"`
	StateAfter  string          `json:"state_after,omitempty"`
	// Inferred names the reply the loop applied in place of one it never
	// got: "setdefault" for a missed Forget (rejectedkey.go).
	Inferred string `json:"inferred,omitempty"`
}

type effectRecord struct {
	Kind     string `json:"kind"`
	Text     string `json:"text,omitempty"`
	Interval string `json:"interval,omitempty"`
}

func (l *Loop) record(r record) {
	if l.recorder == nil {
		return
	}
	if err := l.recorder.write(r); err != nil {
		l.cfg.Logger.Printf("[%s] record reply: %v", l.desc.MAC, err)
	}
}

// warnOOB logs, loudly and on every change of state, when the switch's
// dedicated out-of-band management port is in use. A UniFi controller
// expects the management address in-band, behind the uplink: with the
// address on an OOB port it finds the switch's IP behind one UniFi switch and
// its LLDP identity behind another, and never places it in the topology
// (no Uplink, no Parent Device). An OOB port that is merely cabled is a
// milder risk (a second LLDP identity) and gets a note. An address on a
// port taken down on purpose answers nowhere and is not warned about, nor
// is an IPv4 link-local one (169.254/16, the rescue address for a laptop on
// the jack: it names nothing on the LAN), which is treated as no address
// (docs/drivers/sonic.md §10.6).
func (l *Loop) warnOOB(snap *devicemodel.Snapshot) {
	var msgs []string
	for _, o := range snap.System.OOBInterfaces {
		routable := o.IP != "" && !isLinkLocal(o.IP)
		switch {
		case o.IP != "" && o.IP == l.cfg.DeviceHost:
			msgs = append(msgs, fmt.Sprintf("!!! the bridge reaches this switch through its out-of-band management port %s (%s). UniFi expects the management address in-band, behind the uplink; the controller will show no Uplink/Parent and will not place the switch in the topology. Move the address to a VLAN interface and point the bridge at it (docs/adding-a-device.md)", o.Name, o.IP))
		case routable && (o.Up || !o.AdminDown):
			msgs = append(msgs, fmt.Sprintf("!!! out-of-band management port %s carries address %s; the controller may locate the switch behind that port instead of its uplink. Prefer an in-band management address (docs/adding-a-device.md)", o.Name, o.IP))
		case o.Up && o.IP != "":
			msgs = append(msgs, fmt.Sprintf("NOTE: out-of-band management port %s is connected, with only a link-local address (%s); keep LLDP off on it so the controller sees one identity for this switch", o.Name, o.IP))
		case o.Up:
			msgs = append(msgs, fmt.Sprintf("NOTE: out-of-band management port %s is connected but addressless; keep LLDP off on it so the controller sees one identity for this switch", o.Name))
		}
	}
	state := strings.Join(msgs, "\n")
	if state == l.oobWarned {
		return
	}
	l.oobWarned = state
	for _, m := range msgs {
		l.cfg.Logger.Printf("[%s] %s", l.desc.MAC, m)
	}
}

// isLinkLocal: an IPv4 link-local address (169.254/16).
func isLinkLocal(ip string) bool {
	p := net.ParseIP(ip)
	return p != nil && p.To4() != nil && p.IsLinkLocalUnicast()
}

var authKeyRe = regexp.MustCompile(`authkey=[0-9a-fA-F]{32}`)

// maskAuthKey hides the device auth key in logged mgmt_cfg text.
func maskAuthKey(s string) string { return authKeyRe.ReplaceAllString(s, "authkey=<key>") }

// stale reports whether informs are withheld: collection has failed
// StaleAfter times in a row, so what the session holds no longer describes
// the device. Logged once on the way in; collect logs the recovery.
func (l *Loop) stale() bool {
	limit := l.cfg.StaleAfter
	if limit == 0 {
		limit = 5
	}
	if limit < 0 || l.collectFailures < limit {
		return false
	}
	if !l.staleSilenced {
		l.staleSilenced = true
		l.cfg.Logger.Printf("[%s] %d collect failures in a row: informs withheld until the device answers again, so the controller shows it disconnected rather than stale", l.desc.MAC, l.collectFailures)
	}
	return true
}
