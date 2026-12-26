package levelup

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	BotQQ         int64  `json:"bot_qq"`
	BotProtocolID *int64 `json:"bot_protocol_id"`
	// PadProtocolID is the v0.3.x single login protocol; read only while login_protocols is absent.
	PadProtocolID   *int64 `json:"pad_protocol_id"`
	LinuxProtocolID *int64 `json:"linux_protocol_id"`
	// LoginProtocols: nil keeps the legacy defaults, an empty list closes self-service login.
	LoginProtocols       []LoginProtocol   `json:"login_protocols"`
	AdminURL             string            `json:"admin_url"`
	DataDir              string            `json:"data_dir"`
	SessionMinutes       int               `json:"session_minutes"`
	QuickLogin           bool              `json:"quick_login"`
	SliderBackend        bool              `json:"slider_backend"`
	DisableUserAutoLogin bool              `json:"disable_user_auto_login"`
	NewAccountAutoLogin  string            `json:"new_account_auto_login,omitempty"`
	WebListen            string            `json:"web_listen"`
	TaskAliases          map[string]string `json:"task_aliases,omitempty"`
	ReplyTemplates       map[string]string `json:"reply_templates,omitempty"`
}

func selector(qq, pid int64) Object { return Object{"self_id": qq, "protocol_id": pid} }
func stringsList(v any) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, v := range Arr(v) {
		s := Str(v)
		if s != "" && !seen[s] {
			out = append(out, s)
			seen[s] = true
		}
	}
	return out
}
func includes(a []string, s string) bool {
	for _, v := range a {
		if v == s {
			return true
		}
	}
	return false
}

type Session struct {
	Kind, Stage                        string
	PID                                int64
	NT                                 bool
	Label                              string
	Expires                            time.Time
	Sign, Mobile, Area, QRToken, QRURL string
	CaptchaUUID                        string
	VerifyType                         int64
	Methods                            Object
	Options                            []LoginOption
}
type Engine struct {
	API         API
	Store       *Store
	Config      Config
	mu          sync.Mutex
	users       map[int64]*sync.Mutex
	flows       map[int64]*Session
	last        map[int64]time.Time
	running     map[int64]bool
	provisionMu sync.Mutex
	configGate  sync.RWMutex
	// background runs long official calls (task runs, slider polling) off the message path.
	background func(func())
	pollEvery  time.Duration
	// settle is how long to wait for the account status after a login reports next=done.
	settle time.Duration
}

func NewEngine(api API, store *Store, c Config) *Engine {
	if c.SessionMinutes < 1 || c.SessionMinutes > 30 {
		c.SessionMinutes = 15
	}
	return &Engine{API: api, Store: store, Config: c, users: map[int64]*sync.Mutex{}, flows: map[int64]*Session{}, last: map[int64]time.Time{}, running: map[int64]bool{},
		background: func(f func()) { go f() }, pollEvery: 3 * time.Second, settle: time.Second}
}
func (e *Engine) acquire(qq int64) (func(), bool) {
	e.mu.Lock()
	l := e.users[qq]
	if l == nil {
		l = &sync.Mutex{}
		e.users[qq] = l
	}
	if !l.TryLock() {
		e.mu.Unlock()
		return nil, false
	}
	e.mu.Unlock()
	return func() { e.mu.Lock(); l.Unlock(); delete(e.users, qq); e.mu.Unlock() }, true
}
func (e *Engine) flow(qq int64) *Session {
	e.mu.Lock()
	defer e.mu.Unlock()
	f := e.flows[qq]
	if f != nil && time.Now().After(f.Expires) {
		delete(e.flows, qq)
		return nil
	}
	return f
}
func (e *Engine) setFlow(qq int64, f *Session) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f == nil {
		delete(e.flows, qq)
	} else {
		e.flows[qq] = f
	}
}
func (e *Engine) dir() (Directory, error) {
	v, err := Call(e.API, "get_account_management_context", Object{})
	if err != nil {
		return Directory{}, err
	}
	return directory(v)
}

// bot is the configured robot: any online Android account (phone or pad, NT or WT).
func (e *Engine) bot() (Bot, error) {
	d, err := e.dir()
	if err != nil {
		return Bot{}, err
	}
	b, err := configuredRobot(d, e.Config)
	if err != nil || b == nil {
		return Bot{}, errors.New("BOT_NOT_FOUND")
	}
	if b.Status != 1 {
		return Bot{}, errors.New("BOT_UNAVAILABLE")
	}
	return *b, nil
}
func (e *Engine) send(qq int64, text string) error {
	b, err := e.bot()
	if err != nil {
		return err
	}
	p := selector(b.QQ, b.PID)
	p["user_id"] = qq
	p["message"] = []any{Object{"type": "text", "data": Object{"text": text}}}
	v, err := Call(e.API, "send_friend_msg", p)
	if err != nil {
		return err
	}
	if !Bool(Obj(v)["success"]) {
		return errors.New("SEND_NOT_CONFIRMED")
	}
	return nil
}

func eventText(event Object) (string, bool) {
	var b strings.Builder
	for _, v := range Arr(event["message"]) {
		s := Obj(v)
		if Str(s["type"]) != "text" {
			return "", false
		}
		b.WriteString(Str(Obj(s["data"])["text"]))
	}
	text := b.String()
	return text, len(text) > 0 && len(text) <= 4096
}
func known(s string) bool {
	return fixedCommands[s] || strings.HasSuffix(s, " 开启") || strings.HasSuffix(s, " 关闭")
}
func (e *Engine) Handle(event Object) {
	e.configGate.RLock()
	defer e.configGate.RUnlock()
	if e.Config.BotQQ == 0 {
		return
	}
	// Never process group/temp messages, self echoes, another bot or another protocol.
	if Str(event["post_type"]) != "friend_message" || Int(event["self_id"]) != e.Config.BotQQ {
		return
	}
	sender := Int(Obj(event["sender"])["user_id"])
	if sender < 10000 || sender == e.Config.BotQQ {
		return
	}
	// Ordinary chat never reaches the framework: only commands and replies to an open session.
	text, ok := eventText(event)
	if !ok {
		return
	}
	command := strings.TrimSpace(text)
	if !known(command) && e.flow(sender) == nil {
		return
	}
	d, err := e.dir()
	if err != nil {
		return
	}
	b, err := configuredRobot(d, e.Config)
	if err != nil || b == nil || b.PID != Int(event["protocol_id"]) {
		return
	}
	msg := Obj(event["msg"])
	messageID := Int(event["message_id"])
	identity := fmt.Sprintf("%d:%d:%d:%d", e.Config.BotQQ, b.PID, sender, messageID)
	if messageID <= 0 {
		if Str(msg["uid"]) == "" {
			return
		}
		identity += fmt.Sprintf(":%s:%v:%v:%v", Str(msg["uid"]), msg["seq"], msg["random"], msg["time"])
	}
	release, ok := e.acquire(sender)
	if !ok {
		return
	}
	defer release()
	if !e.Store.Admit(identity) {
		return
	}
	e.mu.Lock()
	last := e.last[sender]
	e.last[sender] = time.Now()
	e.mu.Unlock()
	if time.Since(last) < time.Second {
		return
	}
	if err = e.handle(sender, command, text); err != nil && !errors.Is(err, errLoginRequired) {
		_ = e.replyError(sender, err)
	}
}
func (e *Engine) handle(qq int64, command, raw string) error {
	switch command {
	case "等级菜单":
		return e.reply(qq, "menu")
	case "取消操作":
		return e.cancel(qq)
	case "开始登录":
		return e.startLogin(qq)
	case "电脑登录":
		return e.startLinux(qq)
	case "立即补挂":
		return e.repair(qq)
	case "项目开关":
		return e.showProjects(qq)
	case "继续验证", "查询二维码":
		return e.continueLogin(qq)
	case "身份手机号":
		f := e.flow(qq)
		if f == nil || f.Kind != "android" || f.Stage != "identity_backend" {
			return e.reply(qq, "identity_unavailable")
		}
		f.Stage = "identity_phone"
		return e.reply(qq, "identity_number")
	case "接收短信":
		return e.startSMS(qq, 4)
	case "发送短信":
		return e.startSMS(qq, 3)
	case "安全扫码":
		return e.securityQR(qq)
	case "已发送":
		return e.checkSent(qq)
	case "我的等级":
		return e.showLevel(qq)
	case "自动登录", "自动登录 开启", "自动登录 关闭", "自动登录 默认":
		return e.autoLogin(qq, strings.TrimSpace(strings.TrimPrefix(command, "自动登录")))
	}
	f := e.flow(qq)
	if f != nil && f.Stage == "protocol" {
		return e.chooseProtocol(qq, f, command)
	}
	if f != nil && f.Stage == "password" {
		if len(raw) == 0 || len(raw) > 256 {
			return e.reply(qq, "password_length")
		}
		return e.password(qq, raw)
	}
	if strings.HasSuffix(command, " 开启") || strings.HasSuffix(command, " 关闭") {
		i := strings.LastIndex(command, " ")
		return e.toggle(qq, command[:i], command[i+1:] == "开启")
	}
	if f == nil {
		return nil
	}
	switch f.Stage {
	case "sms_code":
		if len(command) < 4 || len(command) > 12 || strings.Trim(command, "0123456789") != "" {
			return e.reply(qq, "sms_code_format")
		}
		return e.checkSMS(qq, command)
	case "identity_phone":
		parts := strings.Fields(command)
		if len(parts) != 2 || len(parts[1]) < 5 || len(parts[1]) > 20 || strings.Trim(parts[0]+parts[1], "0123456789") != "" {
			return e.reply(qq, "identity_number")
		}
		p := selector(qq, f.PID)
		p["area_code"] = parts[0]
		p["mobile"] = parts[1]
		v, err := Call(e.API, "submit_identity_phone", p)
		if err != nil {
			return err
		}
		f.Area = parts[0]
		f.Mobile = parts[1]
		f.Stage = "identity_sent"
		return e.smsInstructions(qq, Obj(v))
	default:
		return e.reply(qq, "verify_pending")
	}
}

// userAccount is the sender's own Android account: online ones first, then the one last
// logged in through the plugin, then the administrator's protocol order.
func (e *Engine) userAccount(d Directory, qq int64) *Bot {
	candidates := []Bot{}
	for _, b := range d.Bots {
		if b.QQ == qq && b.Kind == "android" {
			candidates = append(candidates, b)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	rank := map[int64]int{}
	for i, o := range loginOptions(e.Config, d) {
		rank[o.ID] = i + 1
	}
	preferred, hasPreferred := e.Store.Snapshot().Preferred[strconv.FormatInt(qq, 10)]
	order := func(b Bot) int {
		if hasPreferred && b.PID == preferred {
			return 0
		}
		if r := rank[b.PID]; r > 0 {
			return r
		}
		return 1 << 20
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if (a.Status == 1) != (b.Status == 1) {
			return a.Status == 1
		}
		if order(a) != order(b) {
			return order(a) < order(b)
		}
		return a.PID < b.PID
	})
	return &candidates[0]
}
func (e *Engine) linuxAccount(d Directory, qq int64) *Bot {
	b, err := findConfiguredBot(d, qq, "linux", e.Config.LinuxProtocolID)
	if err != nil {
		return nil
	}
	return b
}
func (e *Engine) prefer(qq, pid int64) error {
	return e.Store.Update(func(s *State) error { s.Preferred[strconv.FormatInt(qq, 10)] = pid; return nil })
}
func (e *Engine) requireAccount(qq int64) (*Bot, error) {
	d, err := e.dir()
	if err != nil {
		return nil, err
	}
	b := e.userAccount(d, qq)
	if b == nil || b.Status != 1 {
		if err = e.reply(qq, "pad_required"); err != nil {
			return nil, err
		}
		return nil, errLoginRequired
	}
	return b, nil
}

// errLoginRequired means the user has already been told to log in first.
var errLoginRequired = errors.New("LOGIN_REQUIRED")
var errStateChanged = errors.New("ACCOUNT_STATE_CHANGED")

type slotBusyError struct{ label string }

func (s *slotBusyError) Error() string { return "SLOT_BUSY" }

// provision makes sure qq has an instance on protocol pid with the given password and mode.
// Mengka 3.4.2+ owns device fingerprints: add_account/update_account take no device ID,
// and a repeated add_account for an existing QQ+protocol is rejected instead of duplicated.
func (e *Engine) provision(qq, pid int64, password string, nt bool) (*Bot, error) {
	e.provisionMu.Lock()
	defer e.provisionMu.Unlock()
	d, err := e.dir()
	if err != nil {
		return nil, err
	}
	target, ok := d.protocolByID(pid)
	if !ok || !target.Enabled || target.Kind() == "other" {
		return nil, errors.New("PROTOCOL_UNAVAILABLE")
	}
	kind := target.Kind()
	mode := int64(0)
	if nt {
		mode = 1
	}
	update := func(from int64) error {
		p := selector(qq, from)
		p["new_protocol_id"] = pid
		p["password"] = password
		p["nt"] = mode
		_, err := Call(e.API, "update_account", p)
		return err
	}
	if b, err := findConfiguredBot(d, qq, kind, &pid); err != nil {
		return nil, err
	} else if b != nil {
		if b.Status != 0 {
			return nil, errStateChanged
		}
		if err = update(pid); err != nil {
			return nil, err
		}
		return b, nil
	}
	// Mengka 3.5.5 keeps one instance per QQ on each endpoint: switch the existing one.
	for _, b := range d.Bots {
		if b.QQ != qq || b.PID == pid || b.Protocol.Slot() != target.Slot() {
			continue
		}
		if b.Status != 0 {
			return nil, &slotBusyError{label: accountLabel(e.Config, &b)}
		}
		if err = update(b.PID); err != nil {
			return nil, err
		}
		return e.refetch(qq, kind, pid, nil)
	}
	p := selector(qq, pid)
	p["password"] = password
	p["nt"] = mode
	_, addErr := Call(e.API, "add_account", p)
	if addErr != nil && !uncertain(addErr) {
		return nil, addErr
	}
	b, err := e.refetch(qq, kind, pid, addErr)
	if err != nil {
		return nil, err
	}
	if kind == "android" {
		if err = e.Store.Update(func(s *State) error { s.Initialized[key(qq, pid)] = true; return nil }); err != nil {
			return nil, err
		}
	}
	e.applyNewAccountAutoLogin(b)
	return b, nil
}
func (e *Engine) refetch(qq int64, kind string, pid int64, cause error) (*Bot, error) {
	d, err := e.dir()
	if err == nil {
		var b *Bot
		if b, err = findConfiguredBot(d, qq, kind, &pid); err == nil && b != nil {
			return b, nil
		}
	}
	if cause != nil {
		return nil, cause
	}
	return nil, &RemoteError{Code: "CREATE_RESULT_UNKNOWN", Uncertain: true}
}
func (e *Engine) applyNewAccountAutoLogin(b *Bot) {
	mode := e.Config.NewAccountAutoLogin
	if mode == "" {
		return
	}
	p := selector(b.QQ, b.PID)
	p["mode"] = mode
	// Best effort: the account itself is usable even if the framework refuses this setting.
	_, _ = Call(e.API, "set_account_auto_login", p)
}

func taskSettings(v any) (Object, []string, []string, error) {
	m := Obj(v)
	settings := Obj(m["settings"])
	if settings == nil || settings["schedule_enabled"] == nil {
		return nil, nil, nil, errors.New("TASK_SETTINGS_SCHEMA")
	}
	return settings, stringsList(m["supported_tasks"]), stringsList(settings["selected_tasks"]), nil
}
func (e *Engine) settings(qq, pid int64) (Object, []string, []string, error) {
	p := selector(qq, pid)
	p["operation"] = "status"
	v, err := Call(e.API, "level_task_management", p)
	if err != nil {
		return nil, nil, nil, err
	}
	return taskSettings(v)
}
func (e *Engine) savePlan(qq, pid int64, settings Object, tasks []string) error {
	p := selector(qq, pid)
	p["operation"] = "settings"
	p["tasks"] = tasks
	p["schedule_enabled"] = Bool(settings["schedule_enabled"])
	p["schedule_time"] = Str(settings["schedule_time"])
	if p["schedule_time"] == "" {
		p["schedule_time"] = "04:00"
	}
	if id := Int(settings["pc_protocol_id"]); id >= 0 {
		p["pc_protocol_id"] = id
	}
	_, err := Call(e.API, "level_task_management", p)
	return err
}
func (e *Engine) initialize(qq, pid int64) error {
	owner := key(qq, pid)
	if !e.Store.Snapshot().Initialized[owner] {
		return nil
	}
	s, supported, _, err := e.settings(qq, pid)
	if err != nil {
		return err
	}
	if len(supported) == 0 {
		return nil
	}
	if err = e.savePlan(qq, pid, s, supported); err != nil {
		return err
	}
	return e.Store.Update(func(st *State) error { delete(st.Initialized, owner); return nil })
}
func (e *Engine) showProjects(qq int64) error {
	b, err := e.requireAccount(qq)
	if err != nil {
		return err
	}
	if err = e.initialize(qq, b.PID); err != nil {
		return err
	}
	_, supported, selected, err := e.settings(qq, b.PID)
	if err != nil {
		return err
	}
	if len(supported) == 0 {
		return e.reply(qq, "project_empty")
	}
	rows := make([]string, 0, len(supported))
	example := e.taskLabel(supported[0], supported)
	for _, name := range supported {
		label := e.taskLabel(name, supported)
		status := "project_disabled"
		if includes(selected, name) {
			status = "project_enabled"
		}
		rows = append(rows, e.replyText("project_row", "项目名称", label, "项目状态", e.replyText(status)))
	}
	return e.reply(qq, "project_list", "项目列表", strings.Join(rows, "\n"), "项目示例", example)
}
func (e *Engine) toggle(qq int64, label string, on bool) error {
	b, err := e.requireAccount(qq)
	if err != nil {
		return err
	}
	if err = e.initialize(qq, b.PID); err != nil {
		return err
	}
	s, supported, selected, err := e.settings(qq, b.PID)
	if err != nil {
		return err
	}
	title := e.taskName(label, supported)
	if title == "" {
		return e.reply(qq, "project_unknown")
	}
	next := []string{}
	for _, v := range selected {
		if v != title && includes(supported, v) {
			next = append(next, v)
		}
	}
	if on {
		next = append(next, title)
	}
	if err = e.savePlan(qq, b.PID, s, next); err != nil {
		return err
	}
	state := "关闭"
	if on {
		state = "开启"
	}
	return e.reply(qq, "project_toggle", "项目名称", e.taskLabel(title, supported), "项目状态", state)
}
func collectTasks(v any, out map[string][]Object) {
	switch value := v.(type) {
	case map[string]any:
		if title := Str(value["title"]); title != "" {
			out[title] = append(out[title], value)
		}
		for _, v := range value {
			collectTasks(v, out)
		}
	case []any:
		for _, v := range value {
			collectTasks(v, out)
		}
	}
}
func taskDone(row Object, today string) bool {
	switch Str(row["status"]) {
	case "1", "completed", "confirmed":
		return true
	}
	if Bool(row["is_done"]) || Int(row["status"]) == 1 {
		return true
	}
	// A sign-in can be complete on a day with no acceleration reward.
	date := Str(row["action_done_date"])
	return Bool(row["action_done"]) && (date == today || date == "")
}
func anyDone(rows []Object, today string) bool {
	for _, row := range rows {
		if taskDone(row, today) {
			return true
		}
	}
	return false
}
func canRepairTask(rows []Object, today string) bool {
	incomplete := false
	for _, row := range rows {
		if taskDone(row, today) || Bool(row["is_paid_task"]) {
			return false
		}
		_, hasDone := row["is_done"].(bool)
		status := row["status"]
		for _, key := range []string{"available", "can_execute", "executable"} {
			if allowed, ok := row[key].(bool); ok && !allowed {
				return false
			}
		}
		incomplete = incomplete || hasDone || Int(status) == 0 || Str(status) == "0"
	}
	return incomplete
}

const pcOnlineTask = "电脑QQ在线"

// repair submits selected, supported and still-incomplete tasks through the official
// level_task_management run. For the PC-online task Mengka itself matches the user's Linux
// instance, or creates one and tries password-free login. Since 3.8.1 an explicit run also brings
// an existing Linux instance back online after today's task is done, so that case is submitted too.
func (e *Engine) repair(qq int64) error {
	b, err := e.requireAccount(qq)
	if err != nil {
		return err
	}
	if err = e.initialize(qq, b.PID); err != nil {
		return err
	}
	_, _, selected, err := e.settings(qq, b.PID)
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		return e.reply(qq, "repair_none_selected")
	}
	e.mu.Lock()
	busy := e.running[qq]
	e.mu.Unlock()
	if busy {
		return e.reply(qq, "repair_running")
	}
	p := selector(qq, b.PID)
	p["operation"] = "panel"
	p["refresh"] = true
	v, err := Call(e.API, "level_task_management", p)
	if err != nil {
		return err
	}
	panel := Obj(v)
	if Int(Obj(panel["payload"])["uin"]) != qq && Str(Obj(panel["payload"])["uin"]) != strconv.FormatInt(qq, 10) {
		return errors.New("PANEL_IDENTITY_MISMATCH")
	}
	tasks := map[string][]Object{}
	collectTasks(panel["payload"], tasks)
	state := Obj(panel["state"])
	collectTasks(state["membership_tasks"], tasks)
	supported := stringsList(state["supported_tasks"])
	today := time.Now().In(time.FixedZone("Asia/Shanghai", 8*60*60)).Format(time.DateOnly)
	var linux *Bot
	if includes(selected, pcOnlineTask) {
		if d, err := e.dir(); err == nil {
			linux = e.linuxAccount(d, qq)
		}
	}
	batch := []string{}
	for _, s := range selected {
		restore := s == pcOnlineTask && linux != nil && linux.Status == 0 && anyDone(tasks[s], today)
		if includes(supported, s) && (restore || canRepairTask(tasks[s], today)) {
			batch = append(batch, s)
		}
	}
	sort.Strings(batch)
	if len(batch) > 100 {
		return errors.New("TASK_BATCH_LIMIT")
	}
	if len(batch) == 0 {
		return e.reply(qq, "repair_empty", "电脑上线提示", "")
	}
	now := time.Now().Unix()
	if now-e.Store.Snapshot().LastBatch[strconv.FormatInt(qq, 10)] < 30 {
		return e.reply(qq, "repair_cooldown")
	}
	e.mu.Lock()
	if e.running[qq] {
		e.mu.Unlock()
		return e.reply(qq, "repair_running")
	}
	e.running[qq] = true
	e.mu.Unlock()
	started := false
	defer func() {
		if !started {
			e.mu.Lock()
			delete(e.running, qq)
			e.mu.Unlock()
		}
	}()
	if err = e.Store.Update(func(s *State) error { s.LastBatch[strconv.FormatInt(qq, 10)] = now; return nil }); err != nil {
		return err
	}
	run := selector(qq, b.PID)
	run["operation"] = "run"
	run["tasks"] = batch
	if includes(batch, pcOnlineTask) && linux != nil {
		run["pc_protocol_id"] = linux.PID
	}
	labels := make([]string, 0, len(batch))
	for _, name := range batch {
		labels = append(labels, e.taskLabel(name, supported))
	}
	if err = e.reply(qq, "repair_submitted", "提交数量", strconv.Itoa(len(batch)),
		"补挂项目", strings.Join(labels, "\n"), "电脑上线提示", ""); err != nil {
		return err
	}
	started = true
	e.background(func() { e.runBatch(qq, run, batch, supported) })
	return nil
}

// runBatch waits for the official run (up to 15 minutes) and reports what Mengka confirmed.
func (e *Engine) runBatch(qq int64, run Object, batch, supported []string) {
	defer func() { e.mu.Lock(); delete(e.running, qq); e.mu.Unlock() }()
	v, err := CallTimeout(e.API, "level_task_management", run, 16*time.Minute)
	e.configGate.RLock()
	defer e.configGate.RUnlock()
	if err != nil {
		if uncertain(err) {
			_ = e.reply(qq, "repair_result_unknown")
		} else {
			_ = e.replyError(qq, err)
		}
		return
	}
	results := map[string]Object{}
	for _, r := range Arr(Obj(v)["results"]) {
		if row := Obj(r); Str(row["task"]) != "" {
			results[Str(row["task"])] = row
		}
	}
	if len(results) == 0 {
		_ = e.reply(qq, "repair_result_unknown")
		return
	}
	rows := make([]string, 0, len(batch))
	pcHint := ""
	for _, name := range batch {
		row, ok := results[name]
		outcome := "repair_result_missing"
		switch {
		case ok && Str(row["status"]) == "confirmed":
			outcome = "repair_result_confirmed"
		case ok && Bool(row["success"]):
			outcome = "repair_result_pending"
		case ok:
			outcome = "repair_result_failed"
		}
		text := e.replyText(outcome)
		if reason := shortText(Str(row["error"])); outcome == "repair_result_failed" && reason != "" {
			text += "（" + reason + "）"
		}
		if name == pcOnlineTask && outcome != "repair_result_confirmed" {
			pcHint = "\n" + e.replyText("repair_pc_hint")
		}
		rows = append(rows, e.replyText("repair_result_row", "项目名称", e.taskLabel(name, supported), "项目结果", text))
	}
	_ = e.reply(qq, "repair_result", "结果列表", strings.Join(rows, "\n"), "电脑上线提示", pcHint)
}

// showLevel reports the QQ level and accumulated active days of the user's own online account.
func (e *Engine) showLevel(qq int64) error {
	d, err := e.dir()
	if err != nil {
		return err
	}
	b := e.userAccount(d, qq)
	if b == nil || b.Status != 1 {
		b = e.linuxAccount(d, qq)
	}
	if b == nil || b.Status != 1 {
		return e.reply(qq, "pad_required")
	}
	v, err := Call(e.API, "get_qq_level_active_days", selector(qq, b.PID))
	if err != nil {
		return err
	}
	r := Obj(v)
	level, days := Int(r["level"]), Float(r["active_days"])
	if Int(r["self_id"]) != qq || level < 0 || days < 0 {
		return errors.New("LEVEL_SCHEMA")
	}
	hint := ""
	// Level n takes n²+4n active days. Stay silent when the reported pair does not fit that rule.
	if next := float64((level + 1) * (level + 5)); days >= float64(level*(level+4)) && days < next {
		hint = "\n" + e.replyText("level_next", "剩余天数", daysText(next-days))
	}
	return e.reply(qq, "level_info", "等级", strconv.FormatInt(level, 10), "活跃天数", daysText(days), "升级提示", hint)
}
func daysText(days float64) string {
	return strconv.FormatFloat(math.Round(days*100)/100, 'f', -1, 64)
}

// autoLogin lets a user read or change Mengka's per-account auto-login for their own accounts.
func (e *Engine) autoLogin(qq int64, arg string) error {
	if e.Config.DisableUserAutoLogin {
		return e.reply(qq, "autologin_disabled")
	}
	d, err := e.dir()
	if err != nil {
		return err
	}
	accounts := []*Bot{}
	if b := e.userAccount(d, qq); b != nil {
		accounts = append(accounts, b)
	}
	if b := e.linuxAccount(d, qq); b != nil {
		accounts = append(accounts, b)
	}
	if len(accounts) == 0 {
		return e.reply(qq, "pad_required")
	}
	action, mode := "get_account_auto_login", ""
	switch arg {
	case "开启":
		action, mode = "set_account_auto_login", "on"
	case "关闭":
		action, mode = "set_account_auto_login", "off"
	case "默认":
		action, mode = "set_account_auto_login", "inherit"
	}
	rows := []string{}
	for _, b := range accounts {
		p := selector(b.QQ, b.PID)
		if mode != "" {
			p["mode"] = mode
		}
		v, err := Call(e.API, action, p)
		if err != nil {
			return err
		}
		r := Obj(v)
		current := Str(r["mode"])
		if current != "on" && current != "off" {
			current = "inherit"
		}
		state := e.replyText("autologin_mode_" + current)
		if effective, ok := r["effective"].(bool); ok && !effective && Bool(r["enable"]) {
			state += e.replyText("autologin_not_effective")
		}
		rows = append(rows, e.replyText("autologin_row", "账号类型", accountLabel(e.Config, b), "自动登录状态", state))
	}
	if mode == "" {
		return e.reply(qq, "autologin_status", "自动登录列表", strings.Join(rows, "\n"))
	}
	return e.reply(qq, "autologin_set", "自动登录状态", e.replyText("autologin_mode_"+mode), "自动登录列表", strings.Join(rows, "\n"))
}

// Expire ephemeral verification material even when a user never sends another message.
func (e *Engine) Sweep() {
	e.mu.Lock()
	defer e.mu.Unlock()
	at := time.Now()
	for qq, t := range e.last {
		if at.Sub(t) > 24*time.Hour {
			delete(e.last, qq)
		}
	}
	for qq, f := range e.flows {
		if at.After(f.Expires) {
			delete(e.flows, qq)
		}
	}
}

func (e *Engine) VerifyBot() error {
	e.configGate.RLock()
	defer e.configGate.RUnlock()
	_, err := e.bot()
	return err
}
