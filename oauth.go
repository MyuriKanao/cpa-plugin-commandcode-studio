package main

import (
	"crypto/rand"
	"encoding/base64"
	"regexp"
	"strings"
	"time"
)

// CPA's "OAuth login" for Command Code.
//
// Command Code has no OAuth a server can receive: Studio hands the new key to
// the CLI's loopback callback in a POST body, so a CPA on a NAS never sees it,
// and no address the browser shows ever carries it. The login is bridged:
//
//  1. auth.login.start points CPA's dialog at the plugin's login page
//     (login#state=<state>, a page without a menu entry), relative to the
//     panel so reverse proxies work.
//  2. That page is the panel's add-account dialog. It opens Studio's CLI
//     authorization as the official CLI does (a callback on 127.0.0.1 and a
//     base64url state), but on a port browsers refuse to connect to, so
//     Studio falls back to its "Copy your API key" page.
//  3. The user pastes the key into the dialog; the plugin checks it with
//     Command Code and stages the account under the login's state.
//  4. The next auth.login.poll hands the account to CPA, which saves it like
//     any other OAuth login. The page drives CPA's status poll itself, so it
//     finishes even if CPA's dialog was closed.

const (
	loginLifetime    = 15 * time.Minute
	loginAfterlife   = 5 * time.Minute
	maxLoginSessions = 64
)

// A login's state is 24 random bytes in base64url, like the official CLI's.
var loginStateRE = regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`)

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// loginSession is one sign-in. Phases: pending (waiting for a key), checking
// (a key is being verified), ready (verified, waiting for CPA's poll),
// delivered (handed to CPA), cancelled.
type loginSession struct {
	expires time.Time
	phase   string
	auth    map[string]any
	name    string
	label   string
	email   string
	plan    string
}

func (p *pluginRuntime) pruneLoginsLocked(now time.Time) {
	for state, ls := range p.logins {
		if now.After(ls.expires) {
			delete(p.logins, state)
		}
	}
}

func (p *pluginRuntime) startLogin(req rpcRequest) (any, error) {
	if pr := strings.TrimSpace(req.Provider); pr != "" && !strings.EqualFold(pr, providerID) {
		return nil, coded(400, "invalid_request", "Command Code 不能登录到 "+pr+" / Command Code cannot sign in to "+pr)
	}
	now := p.now()
	p.mu.Lock()
	res := p.resourceBase
	p.mu.Unlock()
	if res == "" {
		res = "/v0/resource/plugins/" + defaultPluginID
	}
	state := randomToken(24)
	expires := now.Add(loginLifetime)
	p.lmu.Lock()
	p.pruneLoginsLocked(now)
	if len(p.logins) >= maxLoginSessions {
		p.lmu.Unlock()
		return nil, coded(429, "rate_limited", "同时进行的 Command Code 登录太多，请先完成一个或等它过期 / Too many Command Code sign-ins are open; finish one or wait for it to expire")
	}
	p.logins[state] = &loginSession{expires: expires, phase: "pending"}
	p.lmu.Unlock()
	return map[string]any{
		"Provider":  providerID,
		"URL":       "." + res + "/login#state=" + state,
		"State":     state,
		"ExpiresAt": expires.UTC().Format(time.RFC3339),
	}, nil
}

func (p *pluginRuntime) pollLogin(req rpcRequest) map[string]any {
	state := strings.TrimSpace(req.State)
	now := p.now()
	p.lmu.Lock()
	defer p.lmu.Unlock()
	p.pruneLoginsLocked(now)
	ls := p.logins[state]
	// These messages show up in CPA's own OAuth dialog, which the plugin
	// can't localize, so they carry both languages.
	if ls == nil {
		return map[string]any{"Status": "error", "Message": "Command Code 登录已过期，请重新开始 / This Command Code sign-in has expired; start it again"}
	}
	switch ls.phase {
	case "cancelled":
		return map[string]any{"Status": "error", "Message": "已取消 Command Code 登录 / The Command Code sign-in was cancelled"}
	case "ready":
		auth := ls.auth
		ls.phase = "delivered"
		ls.auth = nil // handed over once; the key isn't kept any longer
		if later := now.Add(loginAfterlife); later.After(ls.expires) {
			ls.expires = later
		}
		return map[string]any{"Status": "success", "Auth": auth}
	}
	// pending and checking wait for the page; delivered waits while another
	// poll saves the account, and CPA then answers from its own session.
	return map[string]any{"Status": "pending"}
}

func loginState(body []byte) (map[string]any, string, error) {
	in, err := jsonObject(body)
	if err != nil || in == nil {
		return nil, "", coded(400, "invalid_request", "The request is not JSON")
	}
	state := strings.TrimSpace(str(in["state"]))
	if !loginStateRE.MatchString(state) {
		return nil, "", coded(400, "bad_login_state", "The sign-in state is not valid")
	}
	return in, state, nil
}

func loginGone() error {
	return coded(410, "login_expired", "This sign-in has expired; start it again from CPA's OAuth login")
}

// completeLogin checks the pasted key and stages the account for CPA.
func (p *pluginRuntime) completeLogin(s *requestScope, body []byte) (any, error) {
	in, state, err := loginState(body)
	if err != nil {
		return nil, err
	}
	p.lmu.Lock()
	p.pruneLoginsLocked(p.now())
	ls := p.logins[state]
	if ls == nil {
		p.lmu.Unlock()
		return nil, loginGone()
	}
	if ls.phase != "pending" {
		phase := ls.phase
		p.lmu.Unlock()
		return nil, coded(409, "login_used", "This sign-in is already "+phase)
	}
	ls.phase = "checking"
	p.lmu.Unlock()

	// The key is verified without holding the lock: it takes a few calls to
	// Command Code, and CPA keeps polling meanwhile.
	name, stored, verr := p.verifyAccount(s, in, "oauth")
	existed := false
	if verr == nil {
		// Signing in with a key added before updates its file. CPA fills in
		// the fields the record leaves out (models, ZDR, proxy, ...) from the
		// file as it is when it saves, so they are left out here, not copied
		// now and maybe written back stale.
		var old map[string]any
		p.amu.Lock()
		old, verr = s.existingAuth(name)
		p.amu.Unlock()
		if verr == nil {
			switch {
			case old == nil:
				p.newAccountDefaults(stored)
			case keyOf(old) != keyOf(stored):
				verr = coded(409, "account_conflict", "Another key already uses this account's file name")
			default:
				existed = true
			}
		}
	}

	p.lmu.Lock()
	defer p.lmu.Unlock()
	if p.logins[state] != ls {
		return nil, loginGone()
	}
	if ls.phase != "checking" {
		return nil, coded(409, "login_used", "This sign-in was "+ls.phase+" meanwhile")
	}
	if verr != nil {
		ls.phase = "pending"
		return nil, verr
	}
	if p.now().After(ls.expires) {
		delete(p.logins, state)
		return nil, loginGone()
	}
	ls.auth = authRecord(name, name, stored)
	ls.name = name
	ls.label = str(stored["label"])
	ls.email = str(stored["email"])
	ls.plan = str(stored["plan"])
	ls.phase = "ready"
	return map[string]any{"status": "ready", "name": name, "label": ls.label, "email": ls.email, "plan": ls.plan, "existed": existed}, nil
}

// loginInfo tells the page where a sign-in stands. Once the account is
// handed to CPA it stays "delivered": only CPA's own status says whether it
// was saved.
func (p *pluginRuntime) loginInfo(body []byte) (any, error) {
	_, state, err := loginState(body)
	if err != nil {
		return nil, err
	}
	p.lmu.Lock()
	defer p.lmu.Unlock()
	p.pruneLoginsLocked(p.now())
	ls := p.logins[state]
	if ls == nil {
		return map[string]any{"status": "expired"}, nil
	}
	return map[string]any{
		"status":     ls.phase,
		"expires_at": ls.expires.UTC().Format(time.RFC3339),
		"name":       ls.name,
		"label":      ls.label,
		"email":      ls.email,
		"plan":       ls.plan,
	}, nil
}

func (p *pluginRuntime) cancelLogin(body []byte) (any, error) {
	_, state, err := loginState(body)
	if err != nil {
		return nil, err
	}
	p.lmu.Lock()
	defer p.lmu.Unlock()
	p.pruneLoginsLocked(p.now())
	ls := p.logins[state]
	if ls == nil {
		return map[string]any{"status": "cancelled"}, nil
	}
	if ls.phase == "delivered" {
		return nil, coded(409, "login_delivered", "This sign-in has already been handed to CPA")
	}
	// Kept until it expires, so CPA's poll reports the cancellation.
	ls.phase = "cancelled"
	ls.auth = nil
	return map[string]any{"status": "cancelled"}, nil
}
