package levelup

import (
	"errors"
	"regexp"
	"strings"
)

// Protocol is one entry of the official get_protocol_list catalog (also embedded in
// get_account_management_context). Mengka only exposes platform, type, version and state;
// which login modes a version accepts is not published by the API, so the documented framework
// rules (Mengka 3.8.0+: QQ 9.3.95 takes NT or WT, TIM 4.1.0 is WT-only, Linux is NT-only) live
// here. QQ 9.3.90 left the catalog in 3.6.3; its WT-only rule only describes leftover accounts.
type Protocol struct {
	ID       int64
	Platform string
	Type     string
	Version  string
	Enabled  bool
}

// LoginProtocol is an administrator's choice of a protocol that users may log in with.
type LoginProtocol struct {
	ID   int64  `json:"id"`
	Mode string `json:"mode"`
	Name string `json:"name,omitempty"`
}

// LoginOption is a LoginProtocol resolved against the live framework catalog.
type LoginOption struct {
	ID    int64
	NT    bool
	Label string
}

var versionNumber = regexp.MustCompile(`\d+(?:\.\d+)+`)

func parseProtocol(v any) Protocol {
	p := Obj(v)
	return Protocol{ID: Int(p["id"]), Platform: Str(p["platform"]), Type: Str(p["type"]), Version: Str(p["version"]), Enabled: Bool(p["state"])}
}
func (p Protocol) Android() bool { return strings.EqualFold(p.Platform, "Android") }
func (p Protocol) Linux() bool {
	return !p.Android() && (strings.EqualFold(p.Platform, "PC") || strings.Contains(strings.ToLower(p.Type), "linux"))
}
func (p Protocol) number() string {
	if n := versionNumber.FindString(p.Version); n != "" {
		return n
	}
	return strings.TrimSpace(p.Version)
}
func (p Protocol) TIM() bool {
	if !p.Android() {
		return false
	}
	text := strings.ToLower(p.Type + " " + p.Version)
	return strings.Contains(text, "tim") || strings.HasPrefix(p.number(), "4.")
}
func (p Protocol) Pad() bool { return strings.Contains(strings.ToLower(p.Type), "pad") }

// Slot follows Mengka 3.5.5: one instance per QQ for each of Android phone, Android pad,
// Linux and TIM, whatever the version.
func (p Protocol) Slot() string {
	switch {
	case p.Linux():
		return "linux"
	case !p.Android():
		return "other"
	case p.TIM():
		return "tim"
	case p.Pad():
		return "pad"
	}
	return "phone"
}
func (p Protocol) NTAllowed() bool {
	if p.Linux() {
		return true
	}
	return p.Android() && !p.TIM() && p.number() != "9.3.90"
}
func (p Protocol) WTAllowed() bool { return p.Android() }
func (p Protocol) DefaultMode() string {
	if p.NTAllowed() {
		return "nt"
	}
	return "wt"
}
func (p Protocol) Label() string {
	if p.Linux() {
		return strings.TrimSpace("Linux QQ " + p.number())
	}
	app, device := "QQ", "手机"
	if p.TIM() {
		app = "TIM"
	}
	if p.Pad() {
		device = "平板"
	}
	return strings.TrimSpace(app + " " + p.number() + " " + device)
}
func (p Protocol) Kind() string {
	switch {
	case p.Android():
		return "android"
	case p.Linux():
		return "linux"
	}
	return "other"
}
func modeName(nt bool) string {
	if nt {
		return "NT"
	}
	return "WT"
}

type Bot struct {
	QQ, PID, Device, Status, NT, Level int64
	Kind                               string
	Protocol                           Protocol
	Raw                                Object
}
type Directory struct {
	Bots      []Bot
	Protocols []Protocol
}

func directory(v any) (Directory, error) {
	m := Obj(v)
	if Int(m["api_version"]) != 2 || Str(m["scope"]) != "framework" || Arr(m["accounts"]) == nil || Arr(m["protocols"]) == nil {
		return Directory{}, errors.New("CONTEXT_SCHEMA")
	}
	d := Directory{}
	for _, v := range Arr(m["protocols"]) {
		d.Protocols = append(d.Protocols, parseProtocol(v))
	}
	for _, v := range Arr(m["accounts"]) {
		r := Obj(v)
		p := parseProtocol(r["protocol"])
		b := Bot{QQ: Int(r["self_id"]), PID: p.ID, Device: Int(Obj(r["device"])["id"]), Status: Int(r["status"]), NT: Int(r["nt"]), Level: Int(r["level"]), Kind: p.Kind(), Protocol: p, Raw: r}
		if b.Kind == "other" {
			// Official bots and future platforms are never managed by this plugin.
			continue
		}
		if b.QQ < 10000 || b.PID < 0 {
			return d, errors.New("ACCOUNT_SCHEMA")
		}
		d.Bots = append(d.Bots, b)
	}
	return d, nil
}
func (d Directory) protocolByID(id int64) (Protocol, bool) {
	for _, p := range d.Protocols {
		if p.ID == id {
			return p, true
		}
	}
	return Protocol{}, false
}
func findBot(d Directory, qq int64, kind string) (*Bot, error) {
	var found *Bot
	for i := range d.Bots {
		b := &d.Bots[i]
		if b.QQ == qq && b.Kind == kind {
			if found != nil {
				return nil, errors.New("AMBIGUOUS_ACCOUNT")
			}
			found = b
		}
	}
	return found, nil
}
func findConfiguredBot(d Directory, qq int64, kind string, pid *int64) (*Bot, error) {
	if pid == nil {
		return findBot(d, qq, kind)
	}
	for i := range d.Bots {
		b := &d.Bots[i]
		if b.QQ == qq && b.Kind == kind && b.PID == *pid {
			return b, nil
		}
	}
	return nil, nil
}

// configuredRobot finds the robot account. Mengka removes protocols now and then (9.3.90 in
// 3.6.3): once the pinned protocol has left the catalog, the only other Android instance of the
// same QQ takes over, so a robot that was logged in again on a current protocol keeps answering.
func configuredRobot(d Directory, c Config) (*Bot, error) {
	if c.BotProtocolID != nil {
		if p, ok := d.protocolByID(*c.BotProtocolID); !ok || !p.Enabled {
			var moved *Bot
			for i := range d.Bots {
				b := &d.Bots[i]
				if b.QQ != c.BotQQ || b.Kind != "android" || b.PID == *c.BotProtocolID {
					continue
				}
				if moved != nil {
					return nil, errors.New("AMBIGUOUS_ACCOUNT")
				}
				moved = b
			}
			if moved != nil {
				return moved, nil
			}
		}
	}
	return findConfiguredBot(d, c.BotQQ, "android", c.BotProtocolID)
}

// protocol picks the enabled Linux protocol (Mengka ships one Linux build).
func protocol(d Directory, kind string, wanted *int64) (int64, error) {
	result := int64(-1)
	for _, p := range d.Protocols {
		if p.Kind() == kind && p.Enabled && p.ID >= 0 && (wanted == nil || *wanted == p.ID) {
			if result >= 0 {
				return -1, errors.New("AMBIGUOUS_PROTOCOL")
			}
			result = p.ID
		}
	}
	if result < 0 {
		return -1, errors.New("PROTOCOL_UNAVAILABLE")
	}
	return result, nil
}

// loginOptions lists, in administrator order, the protocols users may choose in chat.
// Configs from v0.3.x carry no login_protocols: they keep their Pad protocol, or open
// every enabled Android Pad protocol with its default mode.
func loginOptions(c Config, d Directory) []LoginOption {
	out := []LoginOption{}
	add := func(p Protocol, nt bool, name string) {
		if !p.Enabled || !p.Android() || nt && !p.NTAllowed() || !nt && !p.WTAllowed() {
			return
		}
		for _, o := range out {
			if o.ID == p.ID {
				return
			}
		}
		label := name
		if label == "" {
			label = p.Label()
		}
		out = append(out, LoginOption{ID: p.ID, NT: nt, Label: label})
	}
	switch {
	case c.LoginProtocols != nil:
		for _, lp := range c.LoginProtocols {
			if p, ok := d.protocolByID(lp.ID); ok {
				add(p, lp.Mode == "nt", lp.Name)
			}
		}
	case c.PadProtocolID != nil:
		if p, ok := d.protocolByID(*c.PadProtocolID); ok {
			add(p, p.DefaultMode() == "nt", "")
		}
	default:
		for _, p := range d.Protocols {
			if p.Android() && p.Pad() {
				add(p, p.DefaultMode() == "nt", "")
			}
		}
	}
	return out
}

// accountLabel names an existing account the way users saw it when choosing a protocol.
func accountLabel(c Config, b *Bot) string {
	if b.Kind == "linux" {
		return "Linux电脑"
	}
	for _, lp := range c.LoginProtocols {
		if lp.ID == b.PID && lp.Name != "" {
			return lp.Name
		}
	}
	return b.Protocol.Label()
}
