package levelup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const robot int64 = 10000001
const user int64 = 20000002
const other int64 = 30000003

type invocation struct {
	action string
	params Object
}
type fakeAPI struct {
	mu             sync.Mutex
	calls          []invocation
	accounts       []any
	protocols      []any
	settings       Object
	supported      []any
	taskRows       []any
	membershipRows []any
	runResults     map[string]Object
	addUnknown     bool
	addCreates     bool
	addErr         error
	loginErr       error
	levelReply     Object
	loginReply     Object
	queryErr       error
	scanReply      Object
	restrict       bool
	captcha        Object
	captchaOnce    bool
	loginDone      bool
	// onlineAfter brings user's account online after this many more context reads.
	onlineAfter int
	autoLogin   map[string]string
	unexpected  []string
}

func protocolEntry(id int64, platform, typ, version string) Object {
	return Object{"id": id, "platform": platform, "type": typ, "version": version, "state": true}
}

// Mirrors the Mengka 3.8.4 catalog shape (get_protocol_list); IDs are fixture values.
func defaultProtocols() []any {
	return []any{protocolEntry(0, "Android", "Phone", "9.3.95"), protocolEntry(1, "Android", "Pad", "9.3.95"), protocolEntry(2, "PC", "Linux", "3.2.32")}
}
func account(qq, pid, device, status int64, kind string) Object {
	platform, typ, version := "Android", "Pad", "9.3.95"
	if kind == "linux" {
		platform, typ, version = "PC", "Linux", "3.2.32"
	}
	if kind == "phone" {
		typ = "Phone"
	}
	return Object{"self_id": qq, "protocol": Object{"id": pid, "platform": platform, "type": typ, "version": version}, "device": Object{"id": device}, "status": status, "nt": int64(1), "level": int64(100)}
}
func copyObject(m Object) Object { raw, _ := json.Marshal(m); v, _ := decode(raw); return v }
func (f *fakeAPI) find(qq, pid int64) Object {
	for _, v := range f.accounts {
		b := Obj(v)
		if Int(b["self_id"]) == qq && Int(Obj(b["protocol"])["id"]) == pid {
			return b
		}
	}
	return nil
}
func (f *fakeAPI) protocolObject(pid int64) Object {
	for _, p := range f.protocols {
		if Int(Obj(p)["id"]) == pid {
			m := copyObject(Obj(p))
			delete(m, "state")
			return m
		}
	}
	return nil
}
func (f *fakeAPI) setStatus(qq, pid, status int64) {
	if b := f.find(qq, pid); b != nil {
		b["status"] = status
	}
}
func (f *fakeAPI) Call(ctx context.Context, action string, p Object) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, invocation{action, copyObject(p)})
	if !allowed[action] {
		// Every call the plugin makes must be declared in mengka-plugin.json.
		f.unexpected = append(f.unexpected, action)
		return nil, errors.New("ACTION_NOT_DECLARED")
	}
	qq, pid := Int(p["self_id"]), Int(p["protocol_id"])
	switch action {
	case "get_account_management_context":
		if f.onlineAfter > 0 {
			if f.onlineAfter--; f.onlineAfter == 0 {
				f.setStatus(user, 1, 1)
			}
		}
		return Object{"api_version": int64(2), "scope": "framework", "accounts": f.accounts, "protocols": f.protocols}, nil
	case "send_friend_msg":
		return Object{"success": true, "message_id": int64(42)}, nil
	case "add_account":
		if f.addErr != nil {
			return nil, f.addErr
		}
		if _, ok := p["device_profile_id"]; ok {
			return nil, errors.New("device_profile_id removed in Mengka 3.4.2")
		}
		if f.find(qq, pid) != nil {
			return nil, &RemoteError{Code: "ACCOUNT_EXISTS"}
		}
		if f.addUnknown && !f.addCreates {
			return nil, &RemoteError{Code: "IPC_TIMEOUT", Uncertain: true}
		}
		f.accounts = append(f.accounts, Object{"self_id": qq, "protocol": f.protocolObject(pid), "device": Object{"id": int64(len(f.accounts) + 100)}, "status": int64(0), "nt": Int(p["nt"]), "level": int64(100)})
		if f.addUnknown {
			return nil, &RemoteError{Code: "IPC_TIMEOUT", Uncertain: true}
		}
		return Object{"self_id": qq, "protocol_id": pid, "nt": Int(p["nt"])}, nil
	case "update_account":
		if _, ok := p["device_profile_id"]; ok {
			return nil, errors.New("device_profile_id removed in Mengka 3.4.2")
		}
		if b := f.find(qq, pid); b != nil {
			b["status"] = int64(0)
			b["nt"] = Int(p["nt"])
			b["protocol"] = f.protocolObject(Int(p["new_protocol_id"]))
		}
		return nil, nil
	case "login_account":
		if f.loginErr != nil {
			return nil, f.loginErr
		}
		f.setStatus(qq, pid, 2)
		if Str(Obj(Obj(f.find(qq, pid))["protocol"])["platform"]) == "PC" {
			return Object{"code": int64(0), "next": "qr", "url": "https://ssl.ptlogin2.qq.com/qr?k=fixture"}, nil
		}
		if f.loginReply != nil {
			return f.loginReply, nil
		}
		if f.loginDone {
			return Object{"code": int64(0), "next": "done"}, nil
		}
		return Object{"code": int64(140022008), "next": "slider", "slider_url": "https://ti.qq.com/fixture"}, nil
	case "offline_account":
		f.setStatus(qq, pid, 0)
		return nil, nil
	case "register_captcha":
		return Object{"uuid": "fixture-uuid", "captcha_url": "https://mengka.example.com/openapi/captcha/fixture-uuid"}, nil
	case "captcha_heartbeat":
		if f.captcha != nil {
			r := f.captcha
			if f.captchaOnce {
				f.captcha = Object{"status": "pending"}
			}
			return r, nil
		}
		return Object{"status": "pending"}, nil
	case "ntlogin_submit_slider", "wtlogin_submit_slider", "check_sms", "wtlogin_check_sms", "confirm_identity_sms":
		f.setStatus(qq, pid, 1)
		return Object{"code": int64(0), "next": "done"}, nil
	case "get_security_verify_methods":
		return Object{"next": "security", "methods": Object{"verify_list": []any{int64(3), int64(4), int64(10)}, "sign": "initial-private-sign"}}, nil
	case "wtlogin_get_security_verify_methods":
		return Object{"next": "security", "reason": Object{"prompt": "需要短信验证"}, "methods": Object{"verify_list": []any{int64(4)}, "mobile": "138****8000", "country_code": "86"}}, nil
	case "get_sms":
		return Object{"next": "security", "sign": "new-private-sign", "sms": "fixture-content", "send_to": "1069"}, nil
	case "wtlogin_get_sms":
		return Object{"code": int64(0), "next": "security", "mobile": "138****8000", "country_code": "86", "time_limit": int64(60)}, nil
	case "submit_identity_phone":
		return Object{"next": "identity", "sms": "fixture-content", "send_to": "1069"}, nil
	case "get_security_verify_qr":
		return Object{"next": "security", "guarantee_token": "private-security-token", "qr_url": "https://ssl.ptlogin2.qq.com/security?fixture=1"}, nil
	case "query_security_verify_qr":
		return Object{"next": "security", "status": "waiting"}, nil
	case "scan_qr":
		if f.scanReply != nil {
			return f.scanReply, nil
		}
		return nil, &RemoteError{Code: "UPSTREAM_REJECTED"}
	case "auth_qr":
		return Object{"code": int64(0), "success": true}, nil
	case "query_login_qr":
		if f.queryErr != nil {
			return nil, f.queryErr
		}
		return Object{"code": int64(0), "next": "qr", "state": "waiting_for_confirm", "url": "https://ssl.ptlogin2.qq.com/qr?k=fixture"}, nil
	case "get_account_auto_login", "set_account_auto_login":
		k := key(qq, pid)
		if action == "set_account_auto_login" {
			f.autoLogin[k] = Str(p["mode"])
		}
		mode := f.autoLogin[k]
		if mode == "" {
			mode = "inherit"
		}
		return Object{"self_id": qq, "protocol_id": pid, "mode": mode, "enable": mode == "on", "global_enabled": false, "cache_enabled": true, "effective": mode == "on"}, nil
	case "get_qq_level_active_days":
		if f.levelReply != nil {
			return f.levelReply, nil
		}
		return Object{"self_id": qq, "protocol_id": pid, "level": json.Number("32"), "active_days": json.Number("1165.5")}, nil
	case "level_task_management":
		if f.restrict && Str(p["operation"]) != "status" {
			return nil, &RemoteError{Code: "QQ_LEVEL_TOO_LOW", Status: "restricted", RequiredLevel: 32, CurrentLevel: 20, Message: "当前 QQ 等级为 20 级，此 API 至少需要 32 级"}
		}
		switch Str(p["operation"]) {
		case "settings":
			f.settings["selected_tasks"] = copyObject(p)["tasks"]
			f.settings["schedule_enabled"] = p["schedule_enabled"]
			return Object{"settings": f.settings}, nil
		case "panel":
			return Object{"payload": Object{"uin": qq, "tasks": f.taskRows}, "state": Object{"supported_tasks": f.supported, "settings": f.settings, "membership_tasks": f.membershipRows}}, nil
		case "run":
			results := []any{}
			for _, task := range stringsList(copyObject(p)["tasks"]) {
				row := Object{"task": task, "success": true, "status": "confirmed"}
				if custom, ok := f.runResults[task]; ok {
					row = copyObject(custom)
					row["task"] = task
				}
				results = append(results, row)
			}
			return Object{"settings": f.settings, "status": "completed", "results": results, "supported_tasks": f.supported}, nil
		default:
			return Object{"settings": f.settings, "supported_tasks": f.supported}, nil
		}
	case "file_transfer":
		switch Str(p["operation"]) {
		case "start_upload":
			return Object{"token": "private-transfer"}, nil
		case "finish":
			return Object{"file": "transfer://private-transfer"}, nil
		default:
			return Object{}, nil
		}
	case "upload_friend_image":
		return Object{"type": "image", "data": Object{"file_id": "per-recipient-media"}}, nil
	}
	f.unexpected = append(f.unexpected, action)
	return nil, errors.New("UNEXPECTED_ACTION")
}
func fixture(t *testing.T) (*Engine, *fakeAPI, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	api := &fakeAPI{accounts: []any{account(robot, 1, 1, 1, "pad")}, protocols: defaultProtocols(), autoLogin: map[string]string{}, runResults: map[string]Object{},
		settings: Object{"selected_tasks": []any{}, "schedule_enabled": false, "schedule_time": "07:30"}, supported: []any{"签到", "浏览动态", "电脑QQ在线"},
		taskRows: []any{Object{"title": "签到", "is_done": false}, Object{"title": "浏览动态", "is_done": false}, Object{"title": "电脑QQ在线", "is_done": false}}}
	e := NewEngine(api, store, Config{BotQQ: robot, SessionMinutes: 15, QuickLogin: true})
	e.background = func(f func()) { f() }
	e.pollEvery = 0
	e.settle = 0
	t.Cleanup(func() {
		if len(api.unexpected) > 0 {
			t.Errorf("undeclared or unknown actions called: %v", api.unexpected)
		}
	})
	return e, api, dir
}
func count(api *fakeAPI, a string) int {
	api.mu.Lock()
	defer api.mu.Unlock()
	n := 0
	for _, c := range api.calls {
		if c.action == a {
			n++
		}
	}
	return n
}
func last(api *fakeAPI, a string) Object {
	api.mu.Lock()
	defer api.mu.Unlock()
	for i := len(api.calls) - 1; i >= 0; i-- {
		if api.calls[i].action == a {
			return api.calls[i].params
		}
	}
	return nil
}
func message(api *fakeAPI) string {
	return Str(Obj(Obj(Arr(last(api, "send_friend_msg")["message"])[0])["data"])["text"])
}
func messages(api *fakeAPI) []string {
	api.mu.Lock()
	defer api.mu.Unlock()
	out := []string{}
	for _, c := range api.calls {
		if c.action == "send_friend_msg" {
			out = append(out, Str(Obj(Obj(Arr(c.params["message"])[0])["data"])["text"]))
		}
	}
	return out
}

// say delivers one private message as a separate, rate-limit-clean user turn.
func say(e *Engine, qq, id int64, text string) {
	e.mu.Lock()
	delete(e.last, qq)
	e.mu.Unlock()
	e.Handle(event(qq, id, text))
}
func event(qq int64, id int64, text string) Object {
	return Object{"post_type": "friend_message", "self_id": robot, "protocol_id": int64(1), "sender": Object{"user_id": qq}, "message_id": id, "message": []any{Object{"type": "text", "data": Object{"text": text}}}}
}

// multiProtocol opens QQ 9.3.95 Pad (NT), QQ 9.3.90 Pad and TIM 4.1.0 Pad (WT).
func multiProtocol(e *Engine, api *fakeAPI) {
	api.protocols = append(api.protocols, protocolEntry(3, "Android", "Pad", "9.3.90"), protocolEntry(4, "Android", "Pad", "4.1.0"))
	e.Config.LoginProtocols = []LoginProtocol{{ID: 1, Mode: "nt"}, {ID: 3, Mode: "wt"}, {ID: 4, Mode: "wt", Name: "TIM平板"}}
}

func TestOnlyConfiguredBotFriendAndSenderScope(t *testing.T) {
	e, api, _ := fixture(t)
	for _, mutate := range []func(Object){func(m Object) { m["post_type"] = "group_message" }, func(m Object) { m["post_type"] = "group_temp_message" }, func(m Object) { m["self_id"] = other }, func(m Object) { m["protocol_id"] = int64(0) }, func(m Object) { m["sender"] = Object{"user_id": robot} }} {
		v := event(user, 1, "等级菜单")
		mutate(v)
		e.Handle(v)
	}
	if count(api, "send_friend_msg") != 0 {
		t.Fatal("foreign event replied")
	}
	v := event(user, 2, "等级菜单")
	e.Handle(v)
	e.Handle(v)
	if count(api, "send_friend_msg") != 1 {
		t.Fatal("event replay was not suppressed")
	}
	p := last(api, "send_friend_msg")
	if Int(p["self_id"]) != robot || Int(p["user_id"]) != user || !strings.Contains(message(api), "电脑登录") || !strings.Contains(message(api), "自动登录") {
		t.Fatal("menu identity")
	}
}
func TestWTRobotAndPhoneRobotAreAccepted(t *testing.T) {
	e, api, _ := fixture(t)
	bot := Obj(api.accounts[0])
	bot["nt"] = int64(0)
	bot["protocol"] = Object{"id": int64(0), "platform": "Android", "type": "Phone", "version": "9.3.90"}
	v := event(user, 3, "等级菜单")
	v["protocol_id"] = int64(0)
	e.Handle(v)
	if count(api, "send_friend_msg") != 1 || Int(last(api, "send_friend_msg")["protocol_id"]) != 0 {
		t.Fatal("WT phone robot could not answer")
	}
}
func TestPasswordOwnershipNoDeviceAndNoPersistedSecret(t *testing.T) {
	e, api, dir := fixture(t)
	api.accounts = append(api.accounts, account(other, 0, 9, 1, "phone"))
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	if e.flow(user).Stage != "password" {
		t.Fatal("single open protocol must ask for the password directly")
	}
	secret := " fixture-private-password "
	if err := e.password(user, secret); err != nil {
		t.Fatal(err)
	}
	p := last(api, "add_account")
	if Int(p["self_id"]) != user || Int(p["protocol_id"]) != 1 || Str(p["password"]) != secret || Int(p["nt"]) != 1 || len(p) != 4 {
		t.Fatalf("wrong creation params: %v", p)
	}
	if e.flow(user).Stage != "slider" || !strings.Contains(message(api), "https://mengka.example.com/openapi/captcha/fixture-uuid") {
		t.Fatal("slider link not sent to the user")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "state.enc"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatal("secret stored in state")
	}
	stateRaw, _ := json.Marshal(e.Store.Snapshot())
	if strings.Contains(string(stateRaw), secret) {
		t.Fatal("password persisted")
	}
	for _, text := range messages(api) {
		if strings.Contains(text, secret) {
			t.Fatal("password echoed")
		}
	}
}
func TestProtocolChoiceInChatUsesAdministratorMode(t *testing.T) {
	e, api, _ := fixture(t)
	multiProtocol(e, api)
	e.Handle(event(user, 1, "开始登录"))
	list := message(api)
	for _, want := range []string{"1. QQ 9.3.95 平板（NT）", "2. QQ 9.3.90 平板（WT）", "3. TIM平板（WT）"} {
		if !strings.Contains(list, want) {
			t.Fatalf("protocol list %q lacks %q", list, want)
		}
	}
	say(e, user, 2, "9")
	if e.flow(user).Stage != "protocol" || !strings.Contains(message(api), "序号") {
		t.Fatal("invalid choice accepted")
	}
	say(e, user, 3, "3")
	if f := e.flow(user); f.Stage != "password" || f.PID != 4 || f.NT || !strings.Contains(message(api), "TIM平板（WT）") {
		t.Fatal("choice not applied")
	}
	if err := e.password(user, "fixture"); err != nil {
		t.Fatal(err)
	}
	if p := last(api, "add_account"); Int(p["protocol_id"]) != 4 || Int(p["nt"]) != 0 {
		t.Fatalf("WT account params: %v", p)
	}
	if e.Store.Snapshot().Preferred["20000002"] != 4 {
		t.Fatal("chosen protocol not remembered")
	}
}
func TestClosedProtocolIsRefusedAtPasswordStep(t *testing.T) {
	e, api, _ := fixture(t)
	multiProtocol(e, api)
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	if err := e.chooseProtocol(user, e.flow(user), "2"); err != nil {
		t.Fatal(err)
	}
	e.Config.LoginProtocols = []LoginProtocol{{ID: 1, Mode: "nt"}}
	if err := e.password(user, "fixture"); err != nil {
		t.Fatal(err)
	}
	if count(api, "add_account") != 0 || e.flow(user) != nil || !strings.Contains(message(api), "不再开放") {
		t.Fatal("closed protocol was used")
	}
	e.Config.LoginProtocols = []LoginProtocol{}
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	if e.flow(user) != nil || !strings.Contains(message(api), "暂未开放") {
		t.Fatal("empty protocol list must close self-service login")
	}
}
func TestSameEndpointSwitchesProtocolWithUpdateAccount(t *testing.T) {
	e, api, _ := fixture(t)
	multiProtocol(e, api)
	api.accounts = append(api.accounts, account(user, 1, 2, 0, "pad"))
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	if err := e.chooseProtocol(user, e.flow(user), "2"); err != nil {
		t.Fatal(err)
	}
	if err := e.password(user, "fixture"); err != nil {
		t.Fatal(err)
	}
	p := last(api, "update_account")
	if count(api, "add_account") != 0 || Int(p["protocol_id"]) != 1 || Int(p["new_protocol_id"]) != 3 || Int(p["nt"]) != 0 || Str(p["password"]) != "fixture" {
		t.Fatalf("pad switch must reuse the instance: %v", p)
	}
	if Int(last(api, "login_account")["protocol_id"]) != 3 {
		t.Fatal("login used the old protocol")
	}
	// A busy instance on the same endpoint is never switched underneath the user.
	api.setStatus(user, 3, 2)
	if _, err := e.provision(user, 1, "fixture", true); err == nil {
		t.Fatal("busy endpoint switched")
	} else if _, ok := err.(*slotBusyError); !ok {
		t.Fatal(err)
	}
}
func TestUncertainCreateIsResolvedByRefreshAndSafelyRetried(t *testing.T) {
	e, api, _ := fixture(t)
	api.addUnknown = true
	if _, err := e.provision(user, 1, "fixture", true); !uncertain(err) {
		t.Fatal(err)
	}
	api.addUnknown, api.addCreates = true, true
	b, err := e.provision(user, 1, "fixture", true)
	if err != nil || b == nil || b.PID != 1 {
		t.Fatal("created account not found after uncertain reply", err)
	}
	if _, err = e.provision(user, 1, "fixture", true); err != nil || count(api, "add_account") != 2 || count(api, "update_account") != 1 {
		t.Fatal("existing account must be updated, never added again", err)
	}
}
func TestExistingAccountAndManualValidationEnablesNewTasks(t *testing.T) {
	e, api, _ := fixture(t)
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	if err := e.password(user, "fixture"); err != nil {
		t.Fatal(err)
	}
	api.setStatus(user, 1, 1)
	if err := e.continueLogin(user); err != nil {
		t.Fatal(err)
	}
	if e.flow(user) != nil {
		t.Fatal("flow not completed")
	}
	if len(stringsList(api.settings["selected_tasks"])) != 3 || Bool(api.settings["schedule_enabled"]) || Str(api.settings["schedule_time"]) != "07:30" {
		t.Fatal("new defaults/schedule preservation")
	}
	if !strings.Contains(message(api), "QQ 9.3.95 平板已确认登录成功") {
		t.Fatalf("unexpected success text %q", message(api))
	}
}
func TestProjectsPreserveOtherSelectionsAndGlobalSchedule(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
	api.settings["selected_tasks"] = []any{"签到", "浏览动态"}
	api.settings["schedule_enabled"] = true
	if err := e.toggle(user, "签到", false); err != nil {
		t.Fatal(err)
	}
	if includes(stringsList(api.settings["selected_tasks"]), "签到") || !includes(stringsList(api.settings["selected_tasks"]), "浏览动态") || !Bool(api.settings["schedule_enabled"]) {
		t.Fatal("toggle damaged other settings")
	}
	if err := e.toggle(user, "不存在", true); err != nil {
		t.Fatal(err)
	}
	if count(api, "add_account") != 0 {
		t.Fatal("toggle provisioned")
	}
}
func TestRepairRunsOfficialBatchIncludingPCAndReportsResults(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"), account(user, 2, 3, 0, "linux"))
	api.settings["selected_tasks"] = []any{"签到", "浏览动态", "电脑QQ在线"}
	Obj(api.taskRows[0])["is_done"] = true
	api.runResults["电脑QQ在线"] = Object{"success": false, "status": "failed", "error": "Linux 免扫登录失败"}
	api.runResults["浏览动态"] = Object{"success": true, "status": "submitted"}
	if err := e.repair(user); err != nil {
		t.Fatal(err)
	}
	run := last(api, "level_task_management")
	if Str(run["operation"]) != "run" || Int(run["pc_protocol_id"]) != 2 {
		t.Fatalf("unexpected run: %v", run)
	}
	if batch := stringsList(run["tasks"]); len(batch) != 2 || batch[0] != "浏览动态" || batch[1] != "电脑QQ在线" {
		t.Fatalf("batch semantics: %v", batch)
	}
	all := messages(api)
	if len(all) != 2 || !strings.Contains(all[0], "执行完成后会把结果") {
		t.Fatalf("submission reply: %v", all)
	}
	result := all[1]
	for _, want := range []string{"浏览动态：已执行，等待QQ确认", "电脑QQ在线：未完成❌（Linux 免扫登录失败）", "电脑登录"} {
		if !strings.Contains(result, want) {
			t.Fatalf("result %q lacks %q", result, want)
		}
	}
	if err := e.repair(user); err != nil {
		t.Fatal(err)
	}
	if count(api, "level_task_management") != 5 || !strings.Contains(message(api), "30秒") {
		t.Fatal("cooldown bypass")
	}
}
func TestRepairWhileRunningIsRefused(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
	api.settings["selected_tasks"] = []any{"签到"}
	var pending func()
	e.background = func(f func()) { pending = f }
	if err := e.repair(user); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Update(func(s *State) error { s.LastBatch = map[string]int64{}; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := e.repair(user); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message(api), "仍在执行") {
		t.Fatal("second batch started while the first is running")
	}
	pending()
	if !strings.Contains(message(api), "签到：已确认完成") {
		t.Fatalf("result not reported: %q", message(api))
	}
}
func TestRestrictedNeverRunsTasksAndShowsFrameworkReason(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
	api.settings["selected_tasks"] = []any{"签到"}
	api.restrict = true
	err := e.repair(user)
	if err == nil {
		t.Fatal("restriction ignored")
	}
	for _, c := range api.calls {
		if c.action == "level_task_management" && Str(c.params["operation"]) == "run" {
			t.Fatal("restricted task submitted")
		}
	}
	if err = e.replyError(user, err); err != nil {
		t.Fatal(err)
	}
	if got := message(api); !strings.Contains(got, "32") {
		t.Fatalf("level reply: %q", got)
	}
	if err = e.replyError(user, &RemoteError{Code: "SOMETHING", Message: "账号未在线\n请稍后"}); err != nil {
		t.Fatal(err)
	}
	if got := message(api); !strings.Contains(got, "框架提示：账号未在线 请稍后。") || strings.Contains(got, "SOMETHING") {
		t.Fatalf("framework text: %q", got)
	}
	if err = e.replyError(user, &RemoteError{Code: "API_REMOVED", Status: "removed"}); err != nil || !strings.Contains(message(api), "升级插件") {
		t.Fatal("removed API reply")
	}
}
func TestLinuxPasswordlessFailureFallsBackToUploadedImage(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
	if err := e.startLinux(user); err != nil {
		t.Fatal(err)
	}
	p := last(api, "add_account")
	if Str(p["password"]) != "" || Int(p["protocol_id"]) != 2 || Int(p["nt"]) != 1 {
		t.Fatal("Linux/password/mode")
	}
	if count(api, "scan_qr") != 1 || count(api, "auth_qr") != 0 || count(api, "upload_friend_image") != 1 || count(api, "file_transfer") != 4 {
		t.Fatal("QR transfer or retry behavior")
	}
	image := last(api, "send_friend_msg")
	if Int(image["user_id"]) != user || Str(Obj(Arr(image["message"])[0])["type"]) != "image" {
		t.Fatal("image recipient")
	}
	if err := e.continueLogin(user); err != nil {
		t.Fatal(err)
	}
	if count(api, "upload_friend_image") != 1 {
		t.Fatal("poll resent QR")
	}
}
func TestCancelNeverOfflinesCompletedSession(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
	e.setFlow(user, e.newSession("android", "backend", 1))
	if err := e.cancel(user); err != nil {
		t.Fatal(err)
	}
	if count(api, "offline_account") != 0 || e.flow(user) != nil {
		t.Fatal("cancel interrupted logged in account")
	}
}
func TestCorruptStateStopsInsteadOfForgettingOwnership(t *testing.T) {
	_, _, dir := fixture(t)
	if err := os.WriteFile(filepath.Join(dir, "state.enc"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(dir); err == nil {
		t.Fatal("corrupt state accepted")
	}
}
func TestLegacyDeviceStateIsDroppedOnOpen(t *testing.T) {
	e, _, dir := fixture(t)
	if err := e.Store.Update(func(s *State) error {
		s.Profiles["9"] = "20000002:1"
		s.Intents["20000002:1"] = Intent{QQ: user, PID: 1, Phase: "device_creating"}
		s.Initialized["20000002:1"] = true
		s.Preferred = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := store.Snapshot()
	if len(st.Profiles) != 0 || len(st.Intents) != 0 || !st.Initialized["20000002:1"] || st.Preferred == nil {
		t.Fatalf("legacy migration: %+v", st)
	}
	if again, err := OpenStore(dir); err != nil || len(again.Snapshot().Intents) != 0 {
		t.Fatal("migration not persisted", err)
	}
}
func TestSenderCannotChooseAnotherAccountInPasswordOrCommand(t *testing.T) {
	e, api, _ := fixture(t)
	e.Handle(event(user, 1, "开始登录 30000003"))
	if count(api, "login_account") != 0 || count(api, "add_account") != 0 {
		t.Fatal("target injection")
	}
	e.setFlow(user, e.newSession("android", "sms_code", 1))
	if err := e.handle(user, "30000003 登录", "30000003 登录"); err != nil {
		t.Fatal(err)
	}
	if count(api, "check_sms") != 0 {
		t.Fatal("unvalidated SMS")
	}
}
func TestExpiredSessionLegacyDefaultsAndProtocolZero(t *testing.T) {
	e, _, _ := fixture(t)
	f := e.newSession("android", "password", 0)
	f.Expires = time.Now().Add(-time.Second)
	e.setFlow(user, f)
	if e.flow(user) != nil {
		t.Fatal("session did not expire")
	}
	d := Directory{Protocols: []Protocol{{ID: 0, Platform: "Android", Type: "Pad", Version: "9.3.95", Enabled: true}, {ID: 5, Platform: "Android", Type: "Pad", Version: "4.1.0", Enabled: true}, {ID: 6, Platform: "Android", Type: "Phone", Version: "9.3.95", Enabled: true}}}
	opts := loginOptions(Config{}, d)
	if len(opts) != 2 || opts[0].ID != 0 || !opts[0].NT || opts[1].ID != 5 || opts[1].NT || opts[1].Label != "TIM 4.1.0 平板" {
		t.Fatalf("legacy defaults: %+v", opts)
	}
	zero := int64(0)
	if opts = loginOptions(Config{PadProtocolID: &zero}, d); len(opts) != 1 || opts[0].ID != 0 {
		t.Fatal("legacy pad protocol zero lost")
	}
	if opts = loginOptions(Config{LoginProtocols: []LoginProtocol{{ID: 5, Mode: "nt"}}}, d); len(opts) != 0 {
		t.Fatal("NT accepted for a WT-only protocol")
	}
	if err := validateLoginProtocols(Config{LoginProtocols: []LoginProtocol{{ID: 5, Mode: "nt"}}}, d, nil); err == nil {
		t.Fatal("admin validation accepted NT for TIM")
	}
	if err := validateLoginProtocols(Config{LoginProtocols: []LoginProtocol{{ID: 6, Mode: "wt"}}}, d, nil); err != nil {
		t.Fatal(err)
	}
}

func TestSMSUsesCurrentReturnedSignAndUserIdentity(t *testing.T) {
	e, api, dir := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 2, "pad"))
	e.setFlow(user, e.newSession("android", "backend", 1))
	if err := e.acceptLogin(user, Object{"next": "security", "code": int64(140022010)}); err != nil {
		t.Fatal(err)
	}
	if err := e.startSMS(user, 4); err != nil {
		t.Fatal(err)
	}
	if e.flow(user).Sign != "new-private-sign" || e.flow(user).Stage != "sms_code" {
		t.Fatal("SMS sign/session not saved")
	}
	if err := e.checkSMS(user, "123456"); err != nil {
		t.Fatal(err)
	}
	p := last(api, "check_sms")
	if Int(p["self_id"]) != user || Str(p["sign"]) != "new-private-sign" || Str(p["code"]) != "123456" {
		t.Fatal("SMS identity or stale sign")
	}
	if e.flow(user) != nil {
		t.Fatal("login not finalized")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "state.enc"))
	if strings.Contains(string(raw), "private-sign") {
		t.Fatal("sign persisted")
	}
}
func TestWTSecurityUsesWTLoginSMSOnly(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 2, "pad"))
	f := e.newSession("android", "backend", 1)
	f.NT = false
	e.setFlow(user, f)
	if err := e.acceptLogin(user, Object{"next": "security"}); err != nil {
		t.Fatal(err)
	}
	if count(api, "wtlogin_get_security_verify_methods") != 1 || count(api, "get_security_verify_methods") != 0 {
		t.Fatal("WT must not call NT verification")
	}
	if got := message(api); !strings.Contains(got, "接收短信") || strings.Contains(got, "发送短信") || strings.Contains(got, "安全扫码") {
		t.Fatalf("WT choices: %q", got)
	}
	if err := e.startSMS(user, 3); err != nil || count(api, "get_sms")+count(api, "wtlogin_get_sms") != 0 {
		t.Fatal("WT accepted send-SMS")
	}
	if err := e.startSMS(user, 4); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message(api), "138****8000") || e.flow(user).Stage != "sms_code" {
		t.Fatal("WT SMS not requested")
	}
	e.Handle(event(user, 50, "654321"))
	if p := last(api, "wtlogin_check_sms"); Str(p["code"]) != "654321" || Int(p["self_id"]) != user || count(api, "check_sms") != 0 {
		t.Fatalf("WT check params: %v", p)
	}
	if e.flow(user) != nil {
		t.Fatal("WT login not finalized")
	}
}
func TestSliderLinkHeartbeatAndModeSpecificSubmit(t *testing.T) {
	for _, nt := range []bool{true, false} {
		e, api, _ := fixture(t)
		api.accounts = append(api.accounts, account(user, 1, 2, 2, "pad"))
		f := e.newSession("android", "backend", 1)
		f.NT = nt
		e.setFlow(user, f)
		if err := e.acceptLogin(user, Object{"next": "slider", "slider_url": "https://ti.qq.com/x", "uuid": "u-1", "captcha_url": "https://bot.example.com/openapi/captcha/u-1"}); err != nil {
			t.Fatal(err)
		}
		if count(api, "register_captcha") != 0 || !strings.Contains(message(api), "https://bot.example.com/openapi/captcha/u-1") {
			t.Fatal("3.3.2 captcha fields not used")
		}
		if err := e.continueLogin(user); err != nil || !strings.Contains(message(api), "尚未完成") {
			t.Fatal("pending slider")
		}
		api.captcha = Object{"status": "ready", "ticket": "private-ticket", "randstr": "private-rand"}
		if err := e.continueLogin(user); err != nil {
			t.Fatal(err)
		}
		action, unused := "ntlogin_submit_slider", "wtlogin_submit_slider"
		if !nt {
			action, unused = unused, action
		}
		if p := last(api, action); Str(p["ticket"]) != "private-ticket" || Str(p["randstr"]) != "private-rand" || count(api, unused) != 0 {
			t.Fatalf("slider submit for nt=%v: %v", nt, p)
		}
		if e.flow(user) != nil || !strings.Contains(message(api), "登录成功") {
			t.Fatal("login did not continue after slider")
		}
	}
}
func TestSliderExpiredAndBackendFallback(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 2, "pad"))
	e.setFlow(user, e.newSession("android", "backend", 1))
	if err := e.acceptLogin(user, Object{"next": "slider", "slider_url": "https://ti.qq.com/x"}); err != nil {
		t.Fatal(err)
	}
	if Str(last(api, "register_captcha")["slider_url"]) != "https://ti.qq.com/x" {
		t.Fatal("older frameworks must register the captcha")
	}
	api.captcha = Object{"status": "expired"}
	if err := e.continueLogin(user); err != nil || !strings.Contains(message(api), "已过期") || e.flow(user).Stage != "backend" {
		t.Fatal("expired captcha")
	}
	e.Config.SliderBackend = true
	before := count(api, "register_captcha")
	if err := e.acceptLogin(user, Object{"next": "slider", "slider_url": "https://ti.qq.com/x"}); err != nil {
		t.Fatal(err)
	}
	if count(api, "register_captcha") != before || !strings.Contains(message(api), "后台") {
		t.Fatal("backend fallback")
	}
}
func TestSliderWatcherContinuesWithoutUserMessage(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 2, "pad"))
	e.background = func(f func()) { go f() }
	e.pollEvery = 5 * time.Millisecond
	release, _ := e.acquire(user)
	e.setFlow(user, e.newSession("android", "backend", 1))
	if err := e.acceptLogin(user, Object{"next": "slider", "uuid": "u-2", "captcha_url": "https://bot.example.com/openapi/captcha/u-2"}); err != nil {
		t.Fatal(err)
	}
	release()
	api.mu.Lock()
	// The ticket must be taken from the heartbeat that reported it, not polled for again.
	api.captcha = Object{"status": "ready", "ticket": "t", "randstr": "r"}
	api.captchaOnce = true
	api.mu.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for e.flow(user) != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if e.flow(user) != nil || count(api, "ntlogin_submit_slider") != 1 || Str(last(api, "ntlogin_submit_slider")["ticket"]) != "t" {
		t.Fatal("watcher did not continue the login")
	}
}
func TestIdentityPhoneRequiresActualIdentityStep(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 2, "pad"))
	e.setFlow(user, e.newSession("android", "backend", 1))
	if err := e.handle(user, "身份手机号", "身份手机号"); err != nil {
		t.Fatal(err)
	}
	if e.flow(user).Stage != "backend" {
		t.Fatal("wrong step accepted")
	}
	if err := e.acceptLogin(user, Object{"next": "identity"}); err != nil {
		t.Fatal(err)
	}
	if err := e.handle(user, "身份手机号", "身份手机号"); err != nil {
		t.Fatal(err)
	}
	if err := e.handle(user, "86 13800138000", "86 13800138000"); err != nil {
		t.Fatal(err)
	}
	if e.flow(user).Stage != "identity_sent" {
		t.Fatal("identity phone not accepted")
	}
	if err := e.checkSent(user); err != nil {
		t.Fatal(err)
	}
	p := last(api, "confirm_identity_sms")
	if Str(p["mobile"]) != "13800138000" || Str(p["area_code"]) != "86" || Int(p["self_id"]) != user {
		t.Fatal("identity confirmation mismatch")
	}
}
func TestAutoLoginCommandOnlyTouchesOwnAccounts(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"), account(user, 2, 3, 0, "linux"), account(other, 1, 4, 1, "pad"))
	e.Handle(event(user, 1, "自动登录"))
	if count(api, "get_account_auto_login") != 2 || !strings.Contains(message(api), "QQ 9.3.95 平板：跟随框架默认") || !strings.Contains(message(api), "Linux电脑") {
		t.Fatalf("status: %q", message(api))
	}
	say(e, user, 2, "自动登录 开启")
	for _, c := range api.calls {
		if c.action == "set_account_auto_login" && (Int(c.params["self_id"]) != user || Str(c.params["mode"]) != "on") {
			t.Fatal("changed another account")
		}
	}
	if count(api, "set_account_auto_login") != 2 || !strings.Contains(message(api), "已将自动登录设为开启") {
		t.Fatalf("set: %q", message(api))
	}
	if count(api, "level_task_management") != 0 {
		t.Fatal("auto-login command was treated as a project toggle")
	}
	e.Config.DisableUserAutoLogin = true
	say(e, user, 3, "自动登录 关闭")
	if count(api, "set_account_auto_login") != 2 || !strings.Contains(message(api), "未开放") {
		t.Fatal("disabled self-service still changed auto-login")
	}
}
func TestNewAccountAutoLoginAppliedOnlyOnCreation(t *testing.T) {
	e, api, _ := fixture(t)
	e.Config.NewAccountAutoLogin = "off"
	if _, err := e.provision(user, 1, "fixture", true); err != nil {
		t.Fatal(err)
	}
	if p := last(api, "set_account_auto_login"); Str(p["mode"]) != "off" || Int(p["self_id"]) != user || Int(p["protocol_id"]) != 1 {
		t.Fatalf("auto-login not applied: %v", p)
	}
	if _, err := e.provision(user, 1, "fixture", true); err != nil || count(api, "set_account_auto_login") != 1 {
		t.Fatal("existing account auto-login changed", err)
	}
}
func TestNewDefaultDoesNotOverwriteExistingAndRobotCannotBecomeTarget(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
	api.settings["selected_tasks"] = []any{"签到"}
	if err := e.showProjects(user); err != nil {
		t.Fatal(err)
	}
	if count(api, "level_task_management") != 1 || len(stringsList(api.settings["selected_tasks"])) != 1 {
		t.Fatal("existing plan was replaced")
	}
	e.Handle(event(robot, 999, "开始登录"))
	if count(api, "add_account") != 0 {
		t.Fatal("robot managed itself")
	}
}
func TestFrameworkContextRejectsLegacyAndSkipsOfficialBots(t *testing.T) {
	for _, ctx := range []Object{
		{"api_version": int64(2), "scope": "node", "accounts": []any{}, "protocols": []any{}},
		{"api_version": int64(2), "scope": "framework", "protocols": []any{}},
	} {
		if _, err := directory(ctx); err == nil {
			t.Fatal("invalid context accepted")
		}
	}
	official := Object{"self_id": int64(102000001), "protocol": Object{"id": int64(9), "platform": "OfficialBot", "type": "WebSocket"}, "status": int64(1)}
	d, err := directory(Object{"api_version": int64(2), "scope": "framework", "accounts": []any{official, account(user, 1, 0, 1, "pad")}, "protocols": []any{}})
	if err != nil || len(d.Bots) != 1 || d.Bots[0].Kind != "android" {
		t.Fatal("official bot or device-less account handling", err)
	}
}
func TestConcurrentProvisioningCreatesIndependentAccounts(t *testing.T) {
	e, api, _ := fixture(t)
	errs := make(chan error, 2)
	for _, qq := range []int64{user, other} {
		go func(qq int64) { _, err := e.provision(qq, 1, "fixture", true); errs <- err }(qq)
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if count(api, "add_account") != 2 {
		t.Fatal("concurrent provisioning")
	}
}
func TestLinuxAuthorizationRejectionNeverFallsThroughToQR(t *testing.T) {
	e, api, _ := fixture(t)
	api.loginErr = &RemoteError{Code: "QQ_LEVEL_UNKNOWN", Status: "restricted"}
	if err := e.startLinux(user); err == nil {
		t.Fatal("ignored Linux login restriction")
	}
	if count(api, "scan_qr") != 0 || count(api, "file_transfer") != 0 || count(api, "query_login_qr") != 0 {
		t.Fatal("restricted login continued")
	}
	if err := e.continueLogin(user); err != nil {
		t.Fatal(err)
	}
	if count(api, "login_account") != 1 {
		t.Fatal("replayed restricted login")
	}
}
func TestLinuxQueryRestrictionDoesNotReplayLoginOrSendQR(t *testing.T) {
	e, api, _ := fixture(t)
	if err := e.startLinux(user); err != nil {
		t.Fatal(err)
	}
	api.queryErr = &RemoteError{Code: "QQ_LEVEL_UNKNOWN", Status: "restricted"}
	if err := e.continueLogin(user); err == nil {
		t.Fatal("ignored Linux query restriction")
	}
	if count(api, "login_account") != 1 || count(api, "upload_friend_image") != 1 {
		t.Fatal("replayed login or QR")
	}
}

func TestLevelMenuReplacesOldTrigger(t *testing.T) {
	e, api, _ := fixture(t)
	old := "代" + "练菜单"
	e.Handle(event(user, 800, old))
	if count(api, "send_friend_msg") != 0 {
		t.Fatal("old menu trigger still active")
	}
	e.Handle(event(user, 801, "等级菜单"))
	if count(api, "send_friend_msg") != 1 || !strings.HasPrefix(message(api), "等级菜单\n") {
		t.Fatal("new trigger failed")
	}
}

func TestLinuxQuickLoginHonorsScanNeedA1(t *testing.T) {
	for _, tc := range []struct {
		name     string
		needA1   any
		wantAuth bool
	}{
		{"false", false, true},
		{"true", true, true},
		{"missing", nil, false},
		{"invalid", "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, api, _ := fixture(t)
			api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
			api.scanReply = Object{"code": int64(0)}
			if tc.needA1 != nil {
				api.scanReply["need_a1"] = tc.needA1
			}
			if err := e.startLinux(user); err != nil {
				t.Fatal(err)
			}
			if p := last(api, "auth_qr"); tc.wantAuth {
				if p["need_a1"] != tc.needA1 || Int(p["self_id"]) != user || Int(p["protocol_id"]) != 1 || Str(p["k"]) != "fixture" {
					t.Fatalf("incorrect QR authorization params: %v", p)
				}
				if _, ok := p["skip_phone_confirm"]; ok {
					t.Fatal("framework must decide whether phone confirmation is needed")
				}
			} else if p != nil {
				t.Fatal("authorized without a valid scan flag")
			}
			if count(api, "upload_friend_image") != 1 || count(api, "login_account") != 1 {
				t.Fatal("should fall back to the current login QR without opening another session")
			}
		})
	}
}

func TestRepairChecksMembershipSignInAndCurrentTaskCatalog(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
	const signIn = "会员官网连续签到奖励"
	const yuanbao = "去元宝提问1次"
	const removed = "去京东浏览15秒商品"
	api.settings["selected_tasks"] = []any{signIn, yuanbao, removed, "状态缺失", "不可补挂"}
	api.supported = []any{signIn, yuanbao, "状态缺失", "不可补挂"}
	api.taskRows = []any{
		Object{"title": signIn, "status": int64(0)},
		Object{"title": yuanbao, "status": "0"},
		Object{"title": removed, "status": int64(0)},
		Object{"title": "状态缺失"},
		Object{"title": "不可补挂", "is_done": false, "executable": false},
	}
	today := time.Now().In(time.FixedZone("Asia/Shanghai", 8*60*60)).Format(time.DateOnly)
	api.membershipRows = []any{Object{"title": signIn, "action_done": true, "action_done_date": today, "reward_status": "not_due", "is_done": false}}
	if err := e.repair(user); err != nil {
		t.Fatal(err)
	}
	if batch := stringsList(last(api, "level_task_management")["tasks"]); len(batch) != 1 || batch[0] != yuanbao {
		t.Fatalf("unexpected batch: %v", batch)
	}
}

func TestOrdinaryChatNeverQueriesFramework(t *testing.T) {
	e, api, _ := fixture(t)
	say(e, user, 1, "你好")
	say(e, user, 2, "今天天气不错")
	if len(api.calls) != 0 {
		t.Fatalf("ordinary chat reached the framework: %v", api.calls)
	}
	say(e, user, 3, "等级菜单")
	if count(api, "send_friend_msg") != 1 {
		t.Fatal("command not handled")
	}
}
func TestOpenSessionTakesPrecedenceOverPendingAccount(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 1, 2, 2, "pad"))
	f := e.newSession("android", "slider", 1)
	e.setFlow(user, f)
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	if e.flow(user) != f || !strings.Contains(message(api), "已有操作尚未完成") {
		t.Fatalf("unexpected reply %q", message(api))
	}
}
func TestDefiniteLoginFailureEndsSessionUncertainKeepsIt(t *testing.T) {
	e, api, _ := fixture(t)
	api.addErr = &RemoteError{Code: "TIER_CAPABILITY_FORBIDDEN", Status: "restricted"}
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	if err := e.password(user, "fixture"); err == nil {
		t.Fatal("rejection ignored")
	}
	if e.flow(user) != nil {
		t.Fatal("a rejected creation must end the session so the user can start again")
	}
	api.addErr = nil
	api.loginErr = &RemoteError{Code: "IPC_TIMEOUT", Uncertain: true}
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	if err := e.password(user, "fixture"); !uncertain(err) {
		t.Fatal(err)
	}
	if f := e.flow(user); f == nil || f.Stage != "backend" || count(api, "login_account") != 1 {
		t.Fatal("an uncertain login must keep the session for 继续验证 and never replay")
	}
}
func TestLoginDoneWaitsBrieflyForOnlineStatus(t *testing.T) {
	e, api, _ := fixture(t)
	e.settle = time.Millisecond
	api.loginDone = true
	if err := e.startLogin(user); err != nil {
		t.Fatal(err)
	}
	// password reads the context twice before login_account; online() then reads it once
	// immediately and again after each settle wait.
	reads := count(api, "get_account_management_context")
	api.onlineAfter = 5
	if err := e.password(user, "fixture"); err != nil {
		t.Fatal(err)
	}
	if e.flow(user) != nil || !strings.Contains(message(api), "登录成功") {
		t.Fatalf("done login not confirmed after %d reads: %q", count(api, "get_account_management_context")-reads, message(api))
	}
}
func TestExistingLinuxInstanceKeepsItsConfiguration(t *testing.T) {
	e, api, _ := fixture(t)
	api.accounts = append(api.accounts, account(user, 2, 3, 0, "linux"))
	if err := e.startLinux(user); err != nil {
		t.Fatal(err)
	}
	if count(api, "update_account")+count(api, "add_account") != 0 || Int(last(api, "login_account")["protocol_id"]) != 2 {
		t.Fatal("existing Linux instance must be logged in as configured")
	}
}
func TestOnlineAccountBeatsRememberedProtocol(t *testing.T) {
	e, api, _ := fixture(t)
	multiProtocol(e, api)
	api.accounts = append(api.accounts, account(user, 1, 2, 0, "pad"), account(user, 0, 3, 1, "phone"))
	if err := e.prefer(user, 1); err != nil {
		t.Fatal(err)
	}
	d, _ := e.dir()
	if b := e.userAccount(d, user); b == nil || b.PID != 0 {
		t.Fatal("offline remembered account hid the online one")
	}
	api.setStatus(user, 0, 0)
	d, _ = e.dir()
	if b := e.userAccount(d, user); b == nil || b.PID != 1 {
		t.Fatal("remembered protocol not preferred among offline accounts")
	}
}
func TestSeenEventsEvictOldestAtCapacity(t *testing.T) {
	e, _, _ := fixture(t)
	old := time.Now().Unix() - 100
	if err := e.Store.Update(func(s *State) error {
		for i := 0; i < 20000; i++ {
			s.Seen[strconv.Itoa(i)] = old
		}
		s.Seen["0"] = old - 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !e.Store.Admit("fresh-event") || e.Store.Admit("fresh-event") {
		t.Fatal("capacity blocked new messages or replay accepted")
	}
	if _, ok := e.Store.Snapshot().Seen["0"]; ok {
		t.Fatal("oldest entry kept")
	}
}

// Mengka 3.8.4: QQ 9.3.95 on 0/1, Linux on 2, TIM on 7/8; 5/6 (QQ 9.3.90) are gone.
func currentCatalog() []any {
	return []any{protocolEntry(0, "Android", "Phone", "9.3.95"), protocolEntry(1, "Android", "Pad", "9.3.95"), protocolEntry(2, "PC", "Linux", "3.2.32"),
		protocolEntry(7, "Android", "Phone", "4.1.0"), protocolEntry(8, "Android", "Pad", "4.1.0"), protocolEntry(9, "OfficialBot", "WebSocket", "v2")}
}
func TestRobotFollowsItsAccountWhenPinnedProtocolIsRetired(t *testing.T) {
	e, api, _ := fixture(t)
	api.protocols = currentCatalog()
	retired := int64(6)
	e.Config.BotProtocolID = &retired
	leftover := account(robot, 6, 9, 0, "pad")
	api.accounts = append(api.accounts, leftover)
	say(e, user, 1, "等级菜单")
	if count(api, "send_friend_msg") != 1 || Int(last(api, "send_friend_msg")["protocol_id"]) != 1 {
		t.Fatal("robot on the current protocol did not answer")
	}
	// Two candidates are never guessed between.
	api.accounts = append(api.accounts, account(robot, 0, 10, 1, "phone"))
	say(e, user, 2, "等级菜单")
	if count(api, "send_friend_msg") != 1 {
		t.Fatal("ambiguous robot answered")
	}
	// A pinned protocol that still exists stays strict.
	pad := int64(0)
	e.Config.BotProtocolID = &pad
	say(e, user, 3, "等级菜单")
	if count(api, "send_friend_msg") != 1 {
		t.Fatal("event from another protocol was answered")
	}
}
func TestRetiredOpenProtocolDoesNotBlockSaving(t *testing.T) {
	e, api, dir := fixture(t)
	api.protocols = currentCatalog()
	e.Config.LoginProtocols = []LoginProtocol{{ID: 6, Mode: "wt"}, {ID: 1, Mode: "nt"}}
	c := e.CurrentConfig()
	c.SessionMinutes = 20
	if err := e.SaveConfig(dir+"/config.json", c); err != nil {
		t.Fatal(err)
	}
	c.LoginProtocols = append(c.LoginProtocols, LoginProtocol{ID: 5, Mode: "wt"})
	if err := e.SaveConfig(dir+"/config.json", c); err == nil {
		t.Fatal("a retired protocol was newly opened")
	}
	d, _ := e.dir()
	if opts := loginOptions(e.Config, d); len(opts) != 1 || opts[0].ID != 1 || opts[0].Label != "QQ 9.3.95 平板" {
		t.Fatalf("users must only see current protocols: %+v", opts)
	}
}
func TestRejectedLinuxLoginClosesSessionButUncertainKeepsIt(t *testing.T) {
	for _, tc := range []struct {
		err  *RemoteError
		open bool
	}{{&RemoteError{Code: "TIER_CAPABILITY_FORBIDDEN", Status: "restricted"}, false}, {&RemoteError{Code: "IPC_TIMEOUT", Uncertain: true}, true}} {
		e, api, _ := fixture(t)
		api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
		api.loginErr = tc.err
		say(e, user, 1, "电脑登录")
		if (e.flow(user) != nil) != tc.open {
			t.Fatalf("%s: session open = %v", tc.err.Code, !tc.open)
		}
	}
}
func TestRepairRestoresOfflineLinuxAfterTaskIsDone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		linux int64
		on    bool
		want  bool
	}{{"offline", 0, true, true}, {"online", 1, true, false}, {"logging in", 2, true, false}, {"none", -1, true, false}, {"switched off", 0, false, false}} {
		e, api, _ := fixture(t)
		api.accounts = append(api.accounts, account(user, 1, 2, 1, "pad"))
		if tc.linux >= 0 {
			api.accounts = append(api.accounts, account(user, 2, 3, tc.linux, "linux"))
		}
		api.settings["selected_tasks"] = []any{"签到"}
		if tc.on {
			api.settings["selected_tasks"] = []any{"签到", pcOnlineTask}
		}
		Obj(api.taskRows[0])["is_done"] = true
		Obj(api.taskRows[2])["is_done"] = true
		Obj(api.taskRows[2])["can_execute"] = false
		say(e, user, 1, "立即补挂")
		run := last(api, "level_task_management")
		if ran := Str(run["operation"]) == "run"; ran != tc.want {
			t.Fatalf("%s: ran = %v", tc.name, ran)
		}
		if tasks := stringsList(run["tasks"]); tc.want && (len(tasks) != 1 || tasks[0] != pcOnlineTask || Int(run["pc_protocol_id"]) != 2) {
			t.Fatalf("%s: %v", tc.name, run)
		}
	}
}
func TestMyLevel(t *testing.T) {
	e, api, _ := fixture(t)
	say(e, user, 1, "我的等级")
	if count(api, "get_qq_level_active_days") != 0 || !strings.Contains(message(api), "开始登录") {
		t.Fatal("level queried without an online account")
	}
	api.accounts = append(api.accounts, account(user, 1, 2, 0, "pad"), account(user, 2, 3, 1, "linux"))
	say(e, user, 2, "我的等级")
	if p := last(api, "get_qq_level_active_days"); Int(p["self_id"]) != user || Int(p["protocol_id"]) != 2 {
		t.Fatalf("online Linux account not used: %v", p)
	}
	api.setStatus(user, 1, 1)
	say(e, user, 3, "我的等级")
	if p := last(api, "get_qq_level_active_days"); Int(p["protocol_id"]) != 1 || message(api) != "当前等级：32级\n累计活跃：1165.5天\n距离下一级约还需 55.5 天活跃。" {
		t.Fatalf("%v %q", p, message(api))
	}
	api.levelReply = Object{"self_id": user, "level": json.Number("32"), "active_days": json.Number("20")}
	say(e, user, 4, "我的等级")
	if message(api) != "当前等级：32级\n累计活跃：20天" {
		t.Fatalf("hint must be dropped when level and days disagree: %q", message(api))
	}
	api.levelReply = Object{"self_id": other, "level": json.Number("32"), "active_days": json.Number("20")}
	say(e, user, 5, "我的等级")
	if !strings.Contains(message(api), "操作未完成") {
		t.Fatal("another account's level was shown")
	}
}
func TestLoginRequiredIsSaidOnce(t *testing.T) {
	e, api, _ := fixture(t)
	say(e, user, 1, "立即补挂")
	if all := messages(api); len(all) != 1 || !strings.Contains(all[0], "请先发送“开始登录”") {
		t.Fatalf("replies: %v", all)
	}
}
