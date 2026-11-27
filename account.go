package main

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	signedOut = "Command Code's sign-in has expired; sign in again"
	noPlan    = "No plan"
	// subKeep is how long a subscription read stands before it is read again.
	subKeep = 10 * time.Minute
	// planTrust is how long a plan learned in memory beats the saved one.
	planTrust = 6 * time.Hour
	// goMarkKeep is how long a key the Provider API refused as Go stays routed
	// to /alpha/generate before the Provider API is tried again.
	goMarkKeep = time.Hour
)

var (
	// goNoAPI is the Provider API refusing a Go plan's key: "Your Go plan
	// doesn't include API access. Upgrade to Provider or higher …"
	goNoAPI     = regexp.MustCompile(`(?i)\bGo plan doesn.t include API access`)
	rfc3339RE   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)
	halfCentTie = regexp.MustCompile(`\.\d\d50*$`)
)

// planRow is a plan by planId prefix (longest first), with the credits it
// gives a month and whether those are usage-value units (Go, GOAT, Pro).
type planRow struct {
	prefix, name string
	monthly      float64
	units        bool
}

var planRows = []planRow{
	{"individual-provider", "Provider", 0, false},
	{"individual-pro-v1", "Pro", 80, true},
	{"individual-goat", "GOAT", 70, true},
	{"individual-ultra", "Ultra", 300, false},
	{"individual-max", "Max", 150, false},
	{"individual-pro", "Pro", 30, true},
	{"individual-go", "Go", 10, true},
	{"teams-pro", "Teams Pro", 40, false},
}

func planOf(id string) planRow {
	s := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(id)), "_", "-")
	if s == "" {
		return planRow{}
	}
	for _, r := range planRows {
		if strings.HasPrefix(s, r.prefix) {
			return r
		}
	}
	return planRow{}
}

func planName(id string) string { return planOf(id).name }

// subscription is the account's plan as billing/subscriptions says it.
type subscription struct {
	ID    string `json:"id"`
	Plan  string `json:"plan"`
	Until string `json:"until,omitempty"`
	Renew string `json:"renew,omitempty"`
}

type planSeen struct {
	sub     *subscription
	at      time.Time
	extra   *bool
	reading chan struct{}
}

func accountHeaders(key string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+key)
	h.Set("Accept", "application/json")
	return h
}

// accountJSON reads one of Command Code's account endpoints.
func (s *requestScope) accountJSON(path, key string, timeout time.Duration) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	status, _, raw, err := s.send(ctx, http.MethodGet, apiBase+path, accountHeaders(key), nil, 8<<20)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		msg := path + ": " + strconv.Itoa(status)
		if detail := listError(raw); detail != "" {
			msg += " (" + detail + ")"
		}
		return nil, &statusError{status: status, msg: msg}
	}
	m, err := jsonObject(raw)
	if err != nil {
		return nil, failure(502, "%s: Command Code answered with something other than JSON", path)
	}
	return m, nil
}

// keyRefused says Command Code turns the key away for good: whoami, which
// answers every key it knows, refuses it.
func (s *requestScope) keyRefused(key string) bool {
	_, err := s.accountJSON("/alpha/whoami", key, 10*time.Second)
	if err == nil {
		return false
	}
	st := errorStatus(err)
	return st == 401 || st == 403
}

// whoami names a key's account. A key just made has been answered with a
// 500, so errors other than a refusal (401, 403) are retried for a while;
// if Command Code still can't answer, the key is not taken (key_unverified).
func (s *requestScope) whoami(key string) (map[string]any, error) {
	const tries = 4
	var last error
	for try := 0; try < tries; try++ {
		r, err := s.accountJSON("/alpha/whoami", key, 15*time.Second)
		if err == nil {
			user := object(r["user"])
			if user == nil {
				user = map[string]any{}
			}
			return user, nil
		}
		st := errorStatus(err)
		if st == 401 || st == 403 {
			return nil, coded(401, "key_refused", "Command Code didn't take this key: "+err.Error())
		}
		if s.ctx.Err() != nil {
			return nil, s.ctx.Err()
		}
		last = err
		if try < tries-1 {
			t := time.NewTimer(time.Duration(try+1) * time.Second)
			select {
			case <-s.ctx.Done():
				t.Stop()
				return nil, s.ctx.Err()
			case <-t.C:
			}
		}
	}
	return nil, coded(503, "key_unverified", "Command Code couldn't confirm whose key this is ("+last.Error()+"); nothing was saved, try again")
}

// subscriptionOf is the account's plan; nil when it can't be read.
func (s *requestScope) subscriptionOf(key string, timeout time.Duration) *subscription {
	r, err := s.accountJSON("/alpha/billing/subscriptions", key, timeout)
	if err != nil {
		return nil
	}
	// a 200 with success false when Command Code couldn't tell: unread
	if ok, isBool := r["success"].(bool); isBool && !ok {
		return nil
	}
	d := object(r["data"])
	planID, status := str(d["planId"]), str(d["status"])
	if planID != "" && status != "canceled" && status != "incomplete_expired" {
		renew := ""
		if b, isBool := d["cancelAtPeriodEnd"].(bool); isBool {
			if b {
				renew = "off"
			} else {
				renew = "auto"
			}
		}
		name := planName(planID)
		if name == "" {
			name = planID
		}
		return &subscription{ID: planID, Plan: name, Until: when(d["currentPeriodEnd"]), Renew: renew}
	}
	return &subscription{Plan: noPlan}
}

// subscriptionNow is the subscription read in the last ten minutes, else
// read now; billing/subscriptions takes 15-20 seconds at times, so it is
// waited for wait at most and the read goes on for next time.
func (p *pluginRuntime) subscriptionNow(s *requestScope, key string, wait time.Duration) *subscription {
	dk := digest(key)
	p.cmu.Lock()
	seen := p.plans[dk]
	if seen.sub != nil && p.now().Sub(seen.at) < subKeep {
		p.cmu.Unlock()
		return seen.sub
	}
	ch := seen.reading
	if ch == nil {
		ch = make(chan struct{})
		seen.reading = ch
		p.plans[dk] = seen
		go func() {
			sub := s.subscriptionOf(key, 60*time.Second)
			p.cmu.Lock()
			cur := p.plans[dk]
			if sub != nil {
				cur.sub, cur.at = sub, p.now()
			}
			cur.reading = nil
			p.plans[dk] = cur
			p.cmu.Unlock()
			close(ch)
		}()
	}
	p.cmu.Unlock()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	case <-s.ctx.Done():
	}
	p.cmu.Lock()
	defer p.cmu.Unlock()
	return p.plans[dk].sub
}

func (p *pluginRuntime) rememberSub(key string, sub *subscription) {
	if sub == nil {
		return
	}
	dk := digest(key)
	p.cmu.Lock()
	cur := p.plans[dk]
	cur.sub, cur.at = sub, p.now()
	p.plans[dk] = cur
	p.cmu.Unlock()
}

func (p *pluginRuntime) rememberExtra(key string, extra bool) {
	dk := digest(key)
	p.cmu.Lock()
	cur := p.plans[dk]
	cur.extra = &extra
	p.plans[dk] = cur
	p.cmu.Unlock()
}

// knownPlan is the plan learned in memory lately, else the one saved.
func (p *pluginRuntime) knownPlan(key, saved string) string {
	p.cmu.Lock()
	defer p.cmu.Unlock()
	seen := p.plans[digest(key)]
	if seen.sub != nil && seen.sub.Plan != "" && p.now().Sub(seen.at) < planTrust {
		return seen.sub.Plan
	}
	return saved
}

func (p *pluginRuntime) knownExtra(key string) (bool, bool) {
	p.cmu.Lock()
	defer p.cmu.Unlock()
	seen := p.plans[digest(key)]
	if seen.extra == nil {
		return false, false
	}
	return *seen.extra, true
}

// markGo routes a key the Provider API refused as a Go plan's to
// /alpha/generate for a while.
func (p *pluginRuntime) markGo(key string) {
	p.cmu.Lock()
	p.goKeys[digest(key)] = p.now()
	p.cmu.Unlock()
}

func (p *pluginRuntime) isGo(key, saved string) bool {
	if p.knownPlan(key, saved) == "Go" {
		return true
	}
	p.cmu.Lock()
	defer p.cmu.Unlock()
	at, ok := p.goKeys[digest(key)]
	return ok && p.now().Sub(at) < goMarkKeep
}

// ---- the allowance ------------------------------------------------------------

// window is one of the plan's usage windows, or its month of credits.
type window struct {
	Name     string  `json:"name"`
	Key      string  `json:"key"`
	Used     float64 `json:"used"`
	Span     int64   `json:"span,omitempty"`
	ResetsAt string  `json:"resetsAt,omitempty"`
	Display  string  `json:"display,omitempty"`
	Amount   float64 `json:"amount"`
	Limit    float64 `json:"limit"`
	Unit     string  `json:"unit,omitempty"`
}

type allowance struct {
	Plan      string   `json:"plan,omitempty"`
	PlanID    string   `json:"planId,omitempty"`
	Until     string   `json:"until,omitempty"`
	Renew     string   `json:"renew,omitempty"`
	Windows   []window `json:"windows"`
	Balance   string   `json:"balance,omitempty"`
	BalanceN  float64  `json:"balanceValue,omitempty"`
	Monthly   *float64 `json:"monthlyCredits,omitempty"`
	Purchased *float64 `json:"purchasedCredits,omitempty"`
	Free      *float64 `json:"freeCredits,omitempty"`
	Extra     bool     `json:"extra,omitempty"`
	Error     string   `json:"error,omitempty"`
	Gone      bool     `json:"signedOut,omitempty"`
	ReadAt    string   `json:"readAt,omitempty"`
}

// when reads a time given as unix seconds or milliseconds or RFC 3339.
func when(v any) string {
	if s, ok := v.(string); ok && rfc3339RE.MatchString(strings.TrimSpace(s)) {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s)); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05.000Z")
		}
	}
	n, ok := num(v)
	if !ok || !(n > 0) {
		return ""
	}
	if n < 1e12 {
		n *= 1000
	}
	return time.UnixMilli(int64(n)).UTC().Format("2006-01-02T15:04:05.000Z")
}

// money is dollars to the cent, a half cent to the even one.
func money(v float64) string {
	a := math.Abs(v)
	exact := strconv.FormatFloat(a, 'f', 20, 64)
	s := strconv.FormatFloat(a, 'f', 2, 64)
	if dot := strings.IndexByte(exact, '.'); dot >= 0 && halfCentTie.MatchString(exact) {
		if (exact[dot+2]-'0')%2 == 0 {
			s = exact[:dot+3]
		}
	}
	sign := ""
	if v < 0 {
		sign = "-"
	}
	return "$" + sign + s
}

func credits(v float64) string { return strings.Replace(money(v), "$", "", 1) }

func parseAmount(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimPrefix(strings.TrimPrefix(s, "$"), "-"), 64)
	if strings.Contains(s, "-") {
		return -f
	}
	return f
}

// limits is the plan's 5-hour and weekly windows, those given a cap.
func limits(c map[string]any) []window {
	out := []window{}
	w := object(c["windowLimits"])
	if w == nil {
		return out
	}
	defs := []struct {
		name, key, field string
		span             int64
	}{
		{"5 hours", "5h", "fiveHour", 5 * 3600},
		{"Weekly", "weekly", "weekly", 7 * 24 * 3600},
	}
	for _, d := range defs {
		x := object(w[d.field])
		if x == nil {
			continue
		}
		used, okUsed := num(x["used"])
		limit, okCap := num(x["cap"])
		if !okUsed || !okCap || !(limit > 0) {
			continue
		}
		u := math.Max(0, used)
		out = append(out, window{
			Name: d.name, Key: d.key, Span: d.span,
			Used:     math.Min(100, 100*u/limit),
			ResetsAt: when(x["resetAt"]),
			Display:  credits(u) + " / " + credits(limit) + " credits",
			Amount:   u, Limit: limit, Unit: "credits",
		})
	}
	return out
}

func insertWindow(list []window, at int, w window) []window {
	if at > len(list) {
		at = len(list)
	}
	list = append(list, window{})
	copy(list[at+1:], list[at:])
	list[at] = w
	return list
}

// allowanceOf makes a billing/credits reply into the plan's windows: the
// 5-hour and weekly limits, and the month's credits second. On plans whose
// credits are usage-value units the bar is the month's credits alone and
// bought or free credits are a dollar balance beside it.
func allowanceOf(c map[string]any, until string) allowance {
	out := allowance{Windows: limits(c)}
	cr := object(c["credits"])
	row := planOf(str(cr["planId"]))
	if row.name != "" {
		out.Plan = row.name
	}
	monthly, left, known := 0.0, 0.0, false
	for i, k := range []string{"monthlyCredits", "purchasedCredits", "freeCredits"} {
		n, ok := num(cr[k])
		if !ok {
			continue
		}
		n = math.Max(0, n)
		v := n
		switch i {
		case 0:
			monthly = n
			out.Monthly = &v
		case 1:
			out.Purchased = &v
		case 2:
			out.Free = &v
		}
		left += n
		known = true
	}
	switch {
	case known && row.monthly > 0 && row.units:
		pool := math.Max(row.monthly, monthly)
		extra := left - monthly
		spent := credits(pool - monthly)
		out.Windows = insertWindow(out.Windows, 1, window{
			Name: "Credits", Key: "monthly",
			Used:    math.Min(100, 100*(pool-monthly)/pool),
			Display: spent + " / " + credits(pool) + " credits",
			Amount:  parseAmount(spent), Limit: pool, Unit: "credits",
			ResetsAt: until,
		})
		if extra > 0 {
			out.Balance, out.BalanceN = money(extra), extra
		}
	case known && row.monthly > 0:
		pool := math.Max(row.monthly, monthly) + left - monthly
		out.Windows = insertWindow(out.Windows, 1, window{
			Name: "Credits", Key: "monthly",
			Used:    math.Min(100, 100*(pool-left)/pool),
			Display: money(pool-left) + " / " + money(pool),
			Amount:  pool - left, Limit: pool, Unit: "usd",
			ResetsAt: until,
		})
	case known && len(out.Windows) == 0:
		out.Balance, out.BalanceN = money(left), left
	}
	return out
}

func hasExtra(c map[string]any) bool {
	cr := object(c["credits"])
	purchased, _ := num(cr["purchasedCredits"])
	free, _ := num(cr["freeCredits"])
	return purchased > 0 || free > 0
}

// usage is the account's allowance with its plan. The plan is said even
// while the credits can't be read, and the saved plan stands for the
// subscription while it can't be read.
func (p *pluginRuntime) usage(s *requestScope, key string, saved *subscription) allowance {
	wait := 9 * time.Second
	if saved != nil && saved.Plan != "" {
		wait = 2 * time.Second
	}
	subCh := make(chan *subscription, 1)
	go func() { subCh <- p.subscriptionNow(s, key, wait) }()
	c, credErr := s.accountJSON("/alpha/billing/credits", key, 12*time.Second)
	sub := <-subCh
	if sub == nil {
		sub = saved
	}
	out := allowance{Windows: []window{}}
	if credErr != nil {
		st := errorStatus(credErr)
		if (st == 401 || st == 403) && s.keyRefused(key) {
			return allowance{Error: signedOut, Gone: true, Windows: []window{}, ReadAt: p.now().UTC().Format(time.RFC3339)}
		}
		if text := http.StatusText(st); text != "" && st != 502 {
			out.Error = text
		} else {
			out.Error = credErr.Error()
		}
	} else {
		extra := hasExtra(c)
		p.rememberExtra(key, extra)
		cc, _ := clone(c).(map[string]any)
		cr := object(cc["credits"])
		if cr == nil {
			cr = map[string]any{}
			cc["credits"] = cr
		}
		if str(cr["planId"]) == "" && sub != nil {
			cr["planId"] = sub.ID
		}
		until := ""
		if sub != nil {
			until = sub.Until
		}
		out = allowanceOf(cc, until)
		out.Extra = extra
	}
	if sub != nil {
		out.Plan = sub.Plan
		if sub.ID != "" {
			out.PlanID = sub.ID
		}
		out.Until = sub.Until
		out.Renew = sub.Renew
	}
	out.ReadAt = p.now().UTC().Format(time.RFC3339)
	return out
}

// listError is an error reply's message ({"error":{"message"}},
// {"error":"…"}, {"message"}), cut at 160 characters.
func listError(raw []byte) string {
	m, err := jsonObject(raw)
	if err != nil {
		return ""
	}
	msg := str(m["message"])
	if e := object(m["error"]); e != nil && str(e["message"]) != "" {
		msg = str(e["message"])
	} else if s := str(m["error"]); s != "" {
		msg = s
	}
	return truncateRunes(strings.TrimSpace(msg), 160)
}
