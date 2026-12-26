package levelup

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

func (e *Engine) newSession(kind, stage string, pid int64) *Session {
	return &Session{Kind: kind, Stage: stage, PID: pid, NT: true, Expires: time.Now().Add(time.Duration(e.Config.SessionMinutes) * time.Minute)}
}

// startLogin begins a self-service Android login. With several protocols open, the user
// replies with the number of the protocol they want; the administrator decides NT or WT.
func (e *Engine) startLogin(qq int64) error {
	d, err := e.dir()
	if err != nil {
		return err
	}
	if f := e.flow(qq); f != nil {
		return e.reply(qq, "session_busy")
	}
	b := e.userAccount(d, qq)
	if b != nil && b.Status == 1 {
		if err = e.initialize(qq, b.PID); err != nil {
			return err
		}
		return e.reply(qq, "pad_online")
	}
	if b != nil && b.Status == 2 {
		return e.reply(qq, "pad_pending")
	}
	options := loginOptions(e.Config, d)
	if len(options) == 0 {
		return e.reply(qq, "login_no_protocol")
	}
	f := e.newSession("android", "password", options[0].ID)
	f.NT, f.Label = options[0].NT, options[0].Label
	if len(options) == 1 {
		e.setFlow(qq, f)
		if err = e.reply(qq, "pad_start"); err != nil {
			return err
		}
		return e.reply(qq, "pad_password")
	}
	f.Stage = "protocol"
	f.Options = options
	e.setFlow(qq, f)
	rows := make([]string, 0, len(options))
	for i, o := range options {
		rows = append(rows, e.replyText("login_protocol_row", "序号", strconv.Itoa(i+1), "协议名称", o.Label, "登录方式", modeName(o.NT)))
	}
	return e.reply(qq, "login_choose_protocol", "协议列表", strings.Join(rows, "\n"))
}
func (e *Engine) chooseProtocol(qq int64, f *Session, command string) error {
	n, err := strconv.Atoi(command)
	if err != nil || n < 1 || n > len(f.Options) {
		return e.reply(qq, "login_protocol_invalid")
	}
	o := f.Options[n-1]
	f.PID, f.NT, f.Label, f.Stage, f.Options = o.ID, o.NT, o.Label, "password", nil
	return e.reply(qq, "login_protocol_selected", "协议名称", o.Label, "登录方式", modeName(o.NT))
}
func (e *Engine) password(qq int64, password string) error {
	f := e.flow(qq)
	if f == nil || f.Stage != "password" {
		return errors.New("FLOW_MISMATCH")
	}
	d, err := e.dir()
	if err != nil {
		return err
	}
	open := false
	for _, o := range loginOptions(e.Config, d) {
		open = open || o.ID == f.PID && o.NT == f.NT
	}
	if !open {
		e.setFlow(qq, nil)
		return e.reply(qq, "login_protocol_closed")
	}
	// Consume the password step BEFORE any uncertain mutation. Do not replay a password after timeout.
	f.Stage = "backend"
	b, err := e.provision(qq, f.PID, password, f.NT)
	var busy *slotBusyError
	switch {
	case errors.Is(err, errStateChanged):
		return e.reply(qq, "login_state_changed")
	case errors.As(err, &busy):
		e.setFlow(qq, nil)
		return e.reply(qq, "login_slot_busy", "协议名称", busy.label)
	case err != nil:
		e.endUnlessUncertain(qq, err)
		return err
	}
	f.PID = b.PID
	if err = e.prefer(qq, b.PID); err != nil {
		return err
	}
	v, err := Call(e.API, "login_account", selector(qq, b.PID))
	if err != nil {
		e.endUnlessUncertain(qq, err)
		return err
	}
	return e.acceptLogin(qq, Obj(v))
}

// endUnlessUncertain closes the chat session after a definite rejection (nothing is pending in
// the framework, so the user can send “开始登录” again). An uncertain result keeps the session
// so “继续验证” can confirm the real state; nothing is ever replayed.
func (e *Engine) endUnlessUncertain(qq int64, err error) {
	if !uncertain(err) {
		e.setFlow(qq, nil)
	}
}
func (e *Engine) backendHint() string {
	u, err := url.Parse(e.Config.AdminURL)
	if err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil {
		return "\n后台地址：" + u.String()
	}
	return ""
}
func (e *Engine) online(qq int64, f *Session) (bool, error) {
	d, err := e.dir()
	if err != nil {
		return false, err
	}
	b, err := findConfiguredBot(d, qq, f.Kind, &f.PID)
	if err != nil {
		return false, err
	}
	return b != nil && b.PID == f.PID && b.Status == 1, nil
}
func (e *Engine) finish(qq int64, f *Session) error {
	if f.Kind == "android" {
		if err := e.initialize(qq, f.PID); err != nil {
			e.setFlow(qq, nil)
			_ = e.reply(qq, "pad_settings_failed")
			return err
		}
	}
	e.setFlow(qq, nil)
	name := f.Label
	if name == "" {
		name = "QQ"
	}
	return e.reply(qq, "login_success", "账号类型", name)
}

// acceptLogin follows data.next of login_account and every verification step.
// The outer ok only means the call succeeded; only an online account counts as logged in.
func (e *Engine) acceptLogin(qq int64, r Object) error {
	f := e.flow(qq)
	if f == nil {
		return errors.New("FLOW_MISSING")
	}
	online, err := e.online(qq, f)
	if err != nil {
		return err
	}
	next := Str(r["next"])
	for i := 0; !online && next == "done" && i < 3 && e.settle > 0; i++ {
		time.Sleep(e.settle)
		if online, err = e.online(qq, f); err != nil {
			return err
		}
	}
	if online {
		return e.finish(qq, f)
	}
	if next == "" && (Int(r["code"]) == 140022008 || Str(r["slider_url"]) != "") {
		next = "slider"
	}
	switch next {
	case "slider":
		return e.startSlider(qq, f, r)
	case "identity":
		f.Stage = "identity_backend"
		return e.reply(qq, "identity_required", "后台地址", e.backendHint())
	case "security":
		methods := Obj(r["security_verify"])
		if methods == nil {
			action := "get_security_verify_methods"
			if !f.NT {
				action = "wtlogin_get_security_verify_methods"
			}
			v, err := Call(e.API, action, selector(qq, f.PID))
			if err != nil {
				return err
			}
			methods = Obj(v)
		}
		f.Methods = methods
		f.Stage = "security"
		choices := []string{}
		for _, v := range Arr(Obj(methods["methods"])["verify_list"]) {
			switch kind := Int(v); {
			case kind == 4:
				choices = append(choices, "接收短信")
			case kind == 3 && f.NT:
				choices = append(choices, "发送短信")
			case kind == 10 && f.NT:
				choices = append(choices, "安全扫码")
			}
		}
		if len(choices) == 0 {
			f.Stage = "backend"
			return e.reply(qq, "security_backend", "后台地址", e.backendHint())
		}
		return e.reply(qq, "security_choices", "可用验证指令", strings.Join(choices, " | "))
	case "qr":
		if f.QRURL != "" {
			return e.reply(qq, "qr_pending")
		}
		f.Stage = "linux_qr"
		u := Str(r["url"])
		if u == "" {
			u = Str(r["qr_url"])
		}
		return e.sendQR(qq, u, e.replyText("qr_scan"))
	case "failed":
		f.Stage = "backend"
		return e.reply(qq, "login_failed", "框架说明", frameworkNote(Str(r["message"])))
	}
	f.Stage = "backend"
	return e.reply(qq, "login_unconfirmed", "后台地址", e.backendHint())
}

func validLink(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && len(raw) <= 2048
}

// startSlider sends the official Mengka captcha page to the user (3.3.2+: data.captcha_url
// and data.uuid; otherwise register_captcha with this login's slider_url). The page needs
// MENGKA_PUBLIC_URL on the framework; without a usable link the backend fallback is kept.
func (e *Engine) startSlider(qq int64, f *Session, r Object) error {
	if !e.Config.SliderBackend {
		uuid, link := Str(r["uuid"]), Str(r["captcha_url"])
		if (uuid == "" || !validLink(link)) && Str(r["slider_url"]) != "" {
			p := selector(qq, f.PID)
			p["slider_url"] = Str(r["slider_url"])
			if v, err := Call(e.API, "register_captcha", p); err == nil {
				uuid, link = Str(Obj(v)["uuid"]), Str(Obj(v)["captcha_url"])
			}
		}
		if uuid != "" && validLink(link) {
			f.Stage = "slider"
			f.CaptchaUUID = uuid
			if err := e.reply(qq, "slider_link", "验证链接", link); err != nil {
				return err
			}
			e.watchSlider(qq, f, uuid)
			return nil
		}
	}
	f.Stage = "backend"
	return e.reply(qq, "slider_required", "后台地址", e.backendHint())
}

// checkSlider reads the captcha result once; it runs under the user's lock.
func (e *Engine) checkSlider(qq int64, f *Session) error {
	v, err := Call(e.API, "captcha_heartbeat", Object{"uuid": f.CaptchaUUID})
	if err != nil {
		return err
	}
	return e.sliderResult(qq, f, Obj(v))
}

// sliderResult acts on one captcha_heartbeat reply; it runs under the user's lock.
func (e *Engine) sliderResult(qq int64, f *Session, r Object) error {
	switch Str(r["status"]) {
	case "ready":
		ticket, randstr := Str(r["ticket"]), Str(r["randstr"])
		if ticket == "" || randstr == "" {
			return errors.New("CAPTCHA_SCHEMA")
		}
		// Consume the session first: a captcha ticket is single-use and never replayed.
		f.Stage, f.CaptchaUUID = "backend", ""
		action := "ntlogin_submit_slider"
		if !f.NT {
			action = "wtlogin_submit_slider"
		}
		p := selector(qq, f.PID)
		p["ticket"] = ticket
		p["randstr"] = randstr
		v, err := Call(e.API, action, p)
		if err != nil {
			return err
		}
		return e.acceptLogin(qq, Obj(v))
	case "expired":
		f.Stage, f.CaptchaUUID = "backend", ""
		return e.reply(qq, "slider_expired")
	}
	return e.reply(qq, "slider_pending")
}

// watchSlider polls the captcha session so the login continues as soon as the user finishes
// the page. Polling never holds the user's lock; the result is handled like “继续验证”.
func (e *Engine) watchSlider(qq int64, f *Session, uuid string) {
	if e.pollEvery <= 0 {
		return
	}
	every := e.pollEvery
	e.background(func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for range ticker.C {
			if e.flow(qq) != f {
				return
			}
			v, err := Call(e.API, "captcha_heartbeat", Object{"uuid": uuid})
			if err != nil {
				if uncertain(err) {
					continue
				}
				return
			}
			r := Obj(v)
			if status := Str(r["status"]); status != "ready" && status != "expired" {
				continue
			}
			for i := 0; i < 40; i++ {
				if release, ok := e.acquire(qq); ok {
					func() {
						defer release()
						e.configGate.RLock()
						defer e.configGate.RUnlock()
						if e.flow(qq) != f || f.Stage != "slider" || f.CaptchaUUID != uuid {
							return
						}
						if err := e.sliderResult(qq, f, r); err != nil {
							_ = e.replyError(qq, err)
						}
					}()
					return
				}
				time.Sleep(250 * time.Millisecond)
			}
		}
	})
}
func (e *Engine) continueLogin(qq int64) error {
	f := e.flow(qq)
	if f == nil {
		d, err := e.dir()
		if err != nil {
			return err
		}
		status := []string{e.replyText("continue_no_active")}
		if b := e.userAccount(d, qq); b != nil && b.Status == 1 {
			if err = e.initialize(qq, b.PID); err != nil {
				return err
			}
			status = append(status, e.replyText("continue_pad_online"))
		}
		if linux := e.linuxAccount(d, qq); linux != nil && linux.Status == 1 {
			status = append(status, e.replyText("continue_linux_online"))
		}
		return e.reply(qq, "continue_no_session", "账号状态", strings.Join(status, "\n"))
	}
	online, err := e.online(qq, f)
	if err != nil {
		return err
	}
	if online {
		return e.finish(qq, f)
	}
	switch f.Stage {
	case "protocol", "password":
		return e.reply(qq, "verify_pending")
	case "slider":
		return e.checkSlider(qq, f)
	case "linux_qr":
		v, err := Call(e.API, "query_login_qr", selector(qq, f.PID))
		if err != nil {
			return err
		}
		r := Obj(v)
		switch Str(r["state"]) {
		case "code_expired", "canceled", "invalid":
			f.Stage = "backend"
			return e.reply(qq, "qr_expired")
		}
		return e.acceptLogin(qq, r)
	case "security_qr":
		p := selector(qq, f.PID)
		p["guarantee_token"] = f.QRToken
		v, err := Call(e.API, "query_security_verify_qr", p)
		if err != nil {
			return err
		}
		r := Obj(v)
		if Str(r["status"]) == "waiting" || Str(r["status"]) == "scanned" {
			return e.reply(qq, "qr_pending")
		}
		return e.acceptLogin(qq, r)
	}
	return e.reply(qq, "continue_pending", "后台地址", e.backendHint())
}
func (e *Engine) cancel(qq int64) error {
	f := e.flow(qq)
	if f == nil {
		return e.reply(qq, "cancel_empty")
	}
	if f.Stage != "password" && f.Stage != "protocol" {
		d, err := e.dir()
		if err != nil {
			return err
		}
		b, err := findConfiguredBot(d, qq, f.Kind, &f.PID)
		if err != nil {
			return err
		}
		if b != nil && b.PID == f.PID && b.Status == 1 {
			e.setFlow(qq, nil)
			return e.reply(qq, "cancel_online")
		}
		if b != nil && b.PID == f.PID && b.Status == 2 {
			if _, err = Call(e.API, "offline_account", selector(qq, f.PID)); err != nil {
				return err
			}
		}
	}
	e.setFlow(qq, nil)
	return e.reply(qq, "cancel_done")
}
func (e *Engine) startLinux(qq int64) error {
	if e.flow(qq) != nil {
		return e.reply(qq, "linux_session_busy")
	}
	d, err := e.dir()
	if err != nil {
		return err
	}
	pid, err := protocol(d, "linux", e.Config.LinuxProtocolID)
	if err != nil {
		return err
	}
	old, err := findConfiguredBot(d, qq, "linux", &pid)
	if err != nil {
		return err
	}
	if old != nil && old.Status == 1 {
		return e.reply(qq, "linux_online")
	}
	if old != nil && old.Status == 2 {
		return e.reply(qq, "linux_pending")
	}
	// An existing offline instance is logged in as configured: Mengka creates it for the
	// PC task, and update_account would wipe its login cache. A new
	// one is NT with an empty password, so login_account returns its own QR code.
	b := old
	if b == nil {
		if b, err = e.provision(qq, pid, "", true); errors.Is(err, errStateChanged) {
			return e.reply(qq, "linux_pending")
		} else if err != nil {
			return err
		}
	}
	f := e.newSession("linux", "backend", b.PID)
	f.Label = "Linux电脑"
	e.setFlow(qq, f)
	v, err := Call(e.API, "login_account", selector(qq, b.PID))
	if err != nil {
		e.endUnlessUncertain(qq, err)
		return err
	}
	r := Obj(v)
	qrURL := Str(r["url"])
	if qrURL == "" {
		qrURL = Str(r["qr_url"])
	}
	if Str(r["next"]) != "qr" || qrURL == "" {
		return e.acceptLogin(qq, r)
	}
	f.Stage = "linux_qr"
	if e.Config.QuickLogin {
		d, readErr := e.dir()
		var android *Bot
		if readErr == nil {
			android = e.userAccount(d, qq)
		}
		u, parseErr := url.Parse(qrURL)
		if android != nil && android.Status == 1 && parseErr == nil && u.Query().Get("k") != "" {
			p := selector(qq, android.PID)
			p["k"] = u.Query().Get("k")
			scan, scanErr := Call(e.API, "scan_qr", p)
			s := Obj(scan)
			accepted := Int(s["code"]) == 0 || Int(s["code"]) == 1 && Int(s["status"]) == 1
			needA1, hasNeedA1 := s["need_a1"].(bool)
			if scanErr == nil && accepted && hasNeedA1 {
				p["need_a1"] = needA1
				auth, authErr := Call(e.API, "auth_qr", p)
				a := Obj(auth)
				if authErr == nil && Int(a["code"]) == 0 && Bool(a["success"]) {
					if _, pollErr := Call(e.API, "query_login_qr", selector(qq, f.PID)); pollErr == nil {
						if online, err := e.online(qq, f); err == nil && online {
							return e.finish(qq, f)
						}
					}
				}
			}
		}
	}
	f.QRURL = qrURL
	return e.sendQR(qq, qrURL, e.replyText("linux_qr_fallback"))
}
func (e *Engine) sendQR(qq int64, raw, prompt string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || len(raw) > 2048 {
		return errors.New("INVALID_QR_URL")
	}
	png, err := qrcode.Encode(raw, qrcode.Medium, 320)
	if err != nil {
		return err
	}
	hash := sha256.Sum256(png)
	v, err := Call(e.API, "file_transfer", Object{"operation": "start_upload", "filename": "laoluo-login.png", "size": len(png), "sha256": hex.EncodeToString(hash[:])})
	if err != nil {
		return err
	}
	token := Str(Obj(v)["token"])
	if token == "" {
		return errors.New("TRANSFER_SCHEMA")
	}
	defer func() { _, _ = Call(e.API, "file_transfer", Object{"operation": "cleanup", "token": token}) }()
	if _, err = Call(e.API, "file_transfer", Object{"operation": "write", "token": token, "offset": 0, "data": base64.StdEncoding.EncodeToString(png)}); err != nil {
		return err
	}
	v, err = Call(e.API, "file_transfer", Object{"operation": "finish", "token": token})
	if err != nil {
		return err
	}
	file := Str(Obj(v)["file"])
	if !strings.HasPrefix(file, "transfer://") {
		return errors.New("TRANSFER_SCHEMA")
	}
	bot, err := e.bot()
	if err != nil {
		return err
	}
	p := selector(bot.QQ, bot.PID)
	p["user_id"] = qq
	p["file_path"] = file
	segment, err := Call(e.API, "upload_friend_image", p)
	if err != nil {
		return err
	}
	if Str(Obj(segment)["type"]) != "image" || Str(Obj(Obj(segment)["data"])["file_id"]) == "" {
		return errors.New("MEDIA_SCHEMA")
	}
	if err = e.send(qq, prompt); err != nil {
		return err
	}
	p = selector(bot.QQ, bot.PID)
	p["user_id"] = qq
	p["message"] = []any{segment}
	v, err = Call(e.API, "send_friend_msg", p)
	if err != nil {
		return err
	}
	if !Bool(Obj(v)["success"]) {
		return errors.New("SEND_NOT_CONFIRMED")
	}
	return nil
}
func (e *Engine) startSMS(qq, kind int64) error {
	f := e.flow(qq)
	if f == nil || f.Stage != "security" {
		return e.reply(qq, "sms_unavailable")
	}
	m := Obj(f.Methods["methods"])
	allowed := false
	for _, v := range Arr(m["verify_list"]) {
		if Int(v) == kind {
			allowed = true
		}
	}
	if !allowed || !f.NT && kind != 4 {
		return e.reply(qq, "sms_method_unsupported")
	}
	if !f.NT {
		// WTLogin: the framework keeps the verification state; no sign is exchanged.
		v, err := Call(e.API, "wtlogin_get_sms", selector(qq, f.PID))
		if err != nil {
			return err
		}
		r := Obj(v)
		if code := Int(r["code"]); code > 0 {
			return e.reply(qq, "sms_unconfirmed")
		}
		f.VerifyType = 4
		f.Stage = "sms_code"
		mobile := Str(r["mobile"])
		if mobile == "" {
			mobile = Str(m["mobile"])
		}
		if mobile != "" {
			return e.reply(qq, "sms_code_sent", "手机号", mobile)
		}
		return e.reply(qq, "sms_code_request")
	}
	sign := Str(m["sign"])
	if sign == "" {
		return errors.New("SMS_SIGN_MISSING")
	}
	p := selector(qq, f.PID)
	p["verify_type"] = kind
	p["sign"] = sign
	v, err := Call(e.API, "get_sms", p)
	if err != nil {
		return err
	}
	r := Obj(v)
	if Obj(r["result"])["state"] != nil {
		return e.reply(qq, "sms_unconfirmed")
	}
	f.Sign = Str(r["sign"])
	if f.Sign == "" {
		return errors.New("SMS_SIGN_MISSING")
	}
	f.VerifyType = kind
	if kind == 4 {
		f.Stage = "sms_code"
		return e.reply(qq, "sms_code_request")
	}
	f.Stage = "sms_sent"
	return e.smsInstructions(qq, r)
}
func (e *Engine) smsInstructions(qq int64, r Object) error {
	text, to := Str(r["sms"]), Str(r["send_to"])
	if text == "" || to == "" {
		return e.reply(qq, "sms_backend", "后台地址", e.backendHint())
	}
	return e.reply(qq, "sms_instructions", "短信接收号码", to, "短信内容", text)
}
func (e *Engine) checkSMS(qq int64, code string) error {
	f := e.flow(qq)
	if f == nil || f.Stage != "sms_code" && f.Stage != "sms_sent" {
		return errors.New("FLOW_MISMATCH")
	}
	if !f.NT {
		p := selector(qq, f.PID)
		p["code"] = code
		v, err := Call(e.API, "wtlogin_check_sms", p)
		if err != nil {
			return err
		}
		return e.acceptLogin(qq, Obj(v))
	}
	p := selector(qq, f.PID)
	p["verify_type"] = f.VerifyType
	p["sign"] = f.Sign
	if f.VerifyType == 4 {
		p["code"] = code
	}
	v, err := Call(e.API, "check_sms", p)
	if err != nil {
		return err
	}
	r := Obj(v)
	if Obj(r["result"])["state"] != nil {
		return e.reply(qq, "sms_failed")
	}
	return e.acceptLogin(qq, r)
}
func (e *Engine) checkSent(qq int64) error {
	f := e.flow(qq)
	if f == nil {
		return errors.New("FLOW_MISSING")
	}
	if f.Stage == "sms_sent" {
		return e.checkSMS(qq, "")
	}
	if f.Stage != "identity_sent" {
		return e.reply(qq, "sms_wrong_stage")
	}
	p := selector(qq, f.PID)
	p["mobile"] = f.Mobile
	p["area_code"] = f.Area
	v, err := Call(e.API, "confirm_identity_sms", p)
	if err != nil {
		return err
	}
	return e.acceptLogin(qq, Obj(v))
}
func (e *Engine) securityQR(qq int64) error {
	f := e.flow(qq)
	if f == nil || f.Stage != "security" {
		return errors.New("FLOW_MISMATCH")
	}
	allowed := false
	for _, v := range Arr(Obj(f.Methods["methods"])["verify_list"]) {
		if Int(v) == 10 {
			allowed = true
		}
	}
	if !allowed || !f.NT {
		return e.reply(qq, "security_qr_unsupported")
	}
	v, err := Call(e.API, "get_security_verify_qr", selector(qq, f.PID))
	if err != nil {
		return err
	}
	r := Obj(v)
	f.QRToken = Str(r["guarantee_token"])
	if f.QRToken == "" {
		return errors.New("QR_TOKEN_MISSING")
	}
	f.Stage = "security_qr"
	return e.sendQR(qq, Str(r["qr_url"]), e.replyText("security_qr_scan"))
}
