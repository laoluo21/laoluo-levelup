package levelup

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"
)

func ValidateConfig(c Config, allowUnset bool) error {
	if !(allowUnset && c.BotQQ == 0) && (c.BotQQ < 10000 || c.BotQQ > 999999999999) {
		return errors.New("请指定有效的机器人QQ号")
	}
	for _, id := range []*int64{c.BotProtocolID, c.PadProtocolID, c.LinuxProtocolID} {
		if id != nil && *id < 0 {
			return errors.New("协议ID必须为非负整数，0有效；自动选择使用null")
		}
	}
	if c.SessionMinutes < 1 || c.SessionMinutes > 30 {
		return errors.New("验证会话时长须在1至30分钟之间")
	}
	if c.AdminURL != "" {
		u, err := url.Parse(c.AdminURL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("后台入口须为不含密码、访问码或查询参数的HTTPS地址")
		}
	}
	switch c.NewAccountAutoLogin {
	case "", "on", "off", "inherit":
	default:
		return errors.New("新账号自动登录只能是：不修改、开启、关闭或跟随框架默认")
	}
	if len(c.LoginProtocols) > 32 {
		return errors.New("最多开放 32 个登录协议")
	}
	seen := map[int64]bool{}
	for _, lp := range c.LoginProtocols {
		if lp.ID < 0 || seen[lp.ID] {
			return errors.New("开放的登录协议ID须为不重复的非负整数")
		}
		seen[lp.ID] = true
		if lp.Mode != "nt" && lp.Mode != "wt" {
			return errors.New("登录方式只能是 NT 或 WT")
		}
		if lp.Name != strings.TrimSpace(lp.Name) || utf8.RuneCountInString(lp.Name) > 24 || strings.IndexFunc(lp.Name, unicode.IsControl) >= 0 {
			return errors.New("协议显示名称最多 24 字，且不能包含换行或首尾空格")
		}
	}
	if err := validateTaskAliases(c.TaskAliases); err != nil {
		return err
	}
	return validateReplyTemplates(c.ReplyTemplates)
}

// validateLoginProtocols checks the administrator's choices against the live catalog. A protocol
// that was already open (saved) and has since been retired by Mengka is never offered to users,
// so it must not block saving other settings; the admin page asks to replace it.
func validateLoginProtocols(c Config, d Directory, saved []LoginProtocol) error {
	known := map[int64]bool{}
	for _, lp := range saved {
		known[lp.ID] = true
	}
	for _, lp := range c.LoginProtocols {
		p, ok := d.protocolByID(lp.ID)
		if known[lp.ID] && (!ok || !p.Enabled) {
			continue
		}
		if !ok || !p.Enabled || !p.Android() {
			return fmt.Errorf("协议ID %d 不是框架中已启用的 Android 协议", lp.ID)
		}
		if lp.Mode == "nt" && !p.NTAllowed() {
			return fmt.Errorf("%s 仅支持 WT 登录", p.Label())
		}
	}
	return nil
}
func copyReplies(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
func (e *Engine) CurrentConfig() Config {
	e.configGate.RLock()
	defer e.configGate.RUnlock()
	raw, _ := json.Marshal(e.Config)
	var c Config
	_ = json.Unmarshal(raw, &c)
	return c
}
func (e *Engine) SaveConfig(path string, c Config) error {
	if err := ValidateConfig(c, true); err != nil {
		return err
	}
	e.configGate.Lock()
	defer e.configGate.Unlock()
	old := e.Config
	c.DataDir = old.DataDir
	c.WebListen = old.WebListen
	if c.TaskAliases == nil {
		c.TaskAliases = old.TaskAliases
	}
	if c.ReplyTemplates == nil {
		c.ReplyTemplates = old.ReplyTemplates
	}
	if c.LoginProtocols == nil && c.PadProtocolID == nil {
		// Older admin pages do not send login_protocols.
		c.LoginProtocols = old.LoginProtocols
	}
	for id := range c.ReplyTemplates {
		if retiredReplies[id] {
			c.ReplyTemplates = copyReplies(c.ReplyTemplates)
			delete(c.ReplyTemplates, id)
		}
	}
	// Changing who answers or which instance a session points at must wait for open sessions.
	changed := old.BotQQ != c.BotQQ || !reflect.DeepEqual(old.BotProtocolID, c.BotProtocolID) || !reflect.DeepEqual(old.LinuxProtocolID, c.LinuxProtocolID)
	if changed {
		e.Sweep()
		e.mu.Lock()
		active := len(e.flows)
		e.mu.Unlock()
		if active > 0 {
			return errors.New("仍有进行中的验证会话，请先完成或取消，再切换机器人或协议")
		}
	}
	if c.BotQQ != 0 {
		d, err := e.dir()
		if err != nil {
			return errors.New("暂时无法查询框架，请等待IPC连接恢复后保存")
		}
		// A new robot must be online. Keeping the current one never blocks other settings,
		// so templates and protocols can still be edited while the robot is offline.
		robotChanged := old.BotQQ != c.BotQQ || !reflect.DeepEqual(old.BotProtocolID, c.BotProtocolID)
		b, err := configuredRobot(d, c)
		if robotChanged && (err != nil || b == nil || b.Status != 1) {
			return errors.New("机器人必须是当前框架中已在线、唯一明确的 Android 实例；同号有多个协议时请选择机器人协议")
		}
		if err = validateLoginProtocols(c, d, old.LoginProtocols); err != nil {
			return err
		}
		if _, err = protocol(d, "linux", c.LinuxProtocolID); err != nil {
			return errors.New("请选择唯一启用的Linux协议")
		}
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err = atomicFile(path, append(raw, '\n')); err != nil {
		return errors.New("配置文件保存失败，请检查插件目录写入权限")
	}
	e.Config = c
	return nil
}
