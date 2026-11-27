package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The plugin's page in the CPA panel: a static page (the same bytes for
// everyone, no secrets) served as a plugin resource, and the management
// routes it calls with the panel's management key, which CPA checks before
// they reach the plugin.

//go:embed assets/panel.html
var panelSource string

//go:embed assets/logo.svg
var logoSource string

// pluginLogo is the logo as a data URL: CPA shows it with the plugin, and the
// panel draws it without fetching anything.
var pluginLogo = "data:image/svg+xml;base64," +
	base64.StdEncoding.EncodeToString([]byte(regexp.MustCompile(`>\s+<`).ReplaceAllString(strings.TrimSpace(logoSource), "><")))

var panelPage, panelCSP = buildPanel(panelSource)

// buildPanel fills the page in and pins its one inline script by hash.
func buildPanel(src string) ([]byte, string) {
	// Browsers hash the script as parsed, with line ends made "\n".
	src = strings.ReplaceAll(src, "\r\n", "\n")
	script := ""
	if start := strings.Index(src, "<script>"); start >= 0 {
		if end := strings.Index(src[start:], "</script>"); end >= 0 {
			script = src[start+len("<script>") : start+end]
		}
	}
	sum := sha256.Sum256([]byte(script))
	csp := "default-src 'none'; img-src data:; style-src 'unsafe-inline'; script-src 'sha256-" +
		base64.StdEncoding.EncodeToString(sum[:]) + "'; connect-src 'self'; base-uri 'none'; form-action 'none'"
	head := src
	tail := ""
	if i := strings.Index(src, "<script>"); i >= 0 {
		head, tail = src[:i], src[i:]
	}
	head = strings.ReplaceAll(head, "{{CSP}}", csp)
	head = strings.ReplaceAll(head, "{{VERSION}}", pluginVersion)
	head = strings.ReplaceAll(head, "{{REPO}}", projectRepo)
	head = strings.ReplaceAll(head, "{{LOGO}}", pluginLogo)
	return []byte(head + tail), csp + "; frame-ancestors 'self'"
}

func (p *pluginRuntime) managementRoutes(req rpcRequest) map[string]any {
	base := strings.TrimRight(firstNonEmpty(req.BasePath, "/v0/management"), "/")
	res := strings.TrimRight(req.ResourceBasePath, "/")
	id := defaultPluginID
	if res != "" {
		if i := strings.LastIndex(res, "/"); i >= 0 && res[i+1:] != "" {
			id = res[i+1:]
		}
	} else {
		res = "/v0/resource/plugins/" + id
	}
	p.mu.Lock()
	p.pluginID, p.managementBase, p.resourceBase = id, base, res
	p.mu.Unlock()
	api := base + "/plugins/" + id
	route := func(method, name string) map[string]any {
		return map[string]any{"Method": method, "Path": api + "/" + name}
	}
	return map[string]any{
		"routes": []any{
			route(http.MethodGet, "state"),
			route(http.MethodPost, "accounts"),
			route(http.MethodPost, "account"),
			route(http.MethodGet, "usage"),
			route(http.MethodGet, "models"),
			route(http.MethodPost, "oauth-complete"),
			route(http.MethodPost, "oauth-session"),
			route(http.MethodPost, "oauth-cancel"),
		},
		// One sidebar entry: CPA shows a plugin with a single menu as one
		// item (several become a drawer) and prints its texts verbatim, hence
		// both languages. Adding an account is a dialog on that page. The
		// login page has no menu, so it stays out of the sidebar: CPA's OAuth
		// dialog opens it with a sign-in state.
		"resources": []any{
			map[string]any{"Path": res + "/panel", "Menu": displayName, "Description": "账号、套餐、额度与模型 · Accounts, plans, quota and models"},
			map[string]any{"Path": res + "/login", "Description": "CPA 的 OAuth 登录打开的添加账号窗口 · The add-account dialog CPA's OAuth login opens"},
		},
	}
}

func reply(status int, contentType string, body []byte, extra map[string]string) map[string]any {
	h := map[string][]string{
		"Content-Type":           {contentType},
		"Cache-Control":          {"no-store"},
		"X-Content-Type-Options": {"nosniff"},
	}
	for k, v := range extra {
		h[k] = []string{v}
	}
	return map[string]any{"StatusCode": status, "Headers": h, "Body": body}
}

func jsonReply(status int, v any) map[string]any {
	return reply(status, "application/json; charset=utf-8", encodeJSON(v), nil)
}

func errorReply(err error) map[string]any {
	status := errorStatus(err)
	if status < 400 || status > 599 {
		status = 502
	}
	code := errorCode(err, status)
	// The page reads a 401 as CPA refusing its management key; Command
	// Code refusing an account's key is told apart.
	if status == 401 || status == 403 {
		status = 422
	}
	return jsonReply(status, map[string]any{"error": err.Error(), "code": code})
}

func (p *pluginRuntime) handleManagement(s *requestScope, req rpcRequest) (any, error) {
	route, rawQuery, _ := strings.Cut(req.Path, "?")
	route = strings.TrimRight(route, "/")
	name := route[strings.LastIndex(route, "/")+1:]
	query := queryOf(req.Query)
	if len(query) == 0 && rawQuery != "" {
		if q, err := url.ParseQuery(rawQuery); err == nil {
			query = q
		}
	}
	var (
		out any
		err error
	)
	switch req.Method + " " + name {
	case "GET panel", "GET login":
		// One page: on the login path it is just the add-account dialog.
		return reply(http.StatusOK, "text/html; charset=utf-8", panelPage, map[string]string{
			"Content-Security-Policy": panelCSP,
			"Referrer-Policy":         "no-referrer",
			"Cache-Control":           "no-cache",
		}), nil
	case "GET state":
		out, err = p.panelState(s)
	case "POST accounts":
		out, err = p.addAccount(s, req.Body)
	case "POST account":
		out, err = p.updateAccount(s, req.Body)
	case "GET usage":
		out, err = p.accountUsage(s, query.Get("auth_index"))
	case "GET models":
		out, err = p.accountModels(s, query.Get("auth_index"))
	case "POST oauth-complete":
		out, err = p.completeLogin(s, req.Body)
	case "POST oauth-session":
		out, err = p.loginInfo(req.Body)
	case "POST oauth-cancel":
		out, err = p.cancelLogin(req.Body)
	default:
		return jsonReply(http.StatusNotFound, map[string]any{"error": "not found"}), nil
	}
	if err != nil {
		return errorReply(err), nil
	}
	return jsonReply(http.StatusOK, out), nil
}

// authFile is an account's file as CPA keeps it.
func (s *requestScope) authFile(index string) (string, map[string]any, error) {
	if strings.TrimSpace(index) == "" {
		return "", nil, coded(400, "missing_auth_index", "auth_index is missing")
	}
	var got struct {
		Name string          `json:"name"`
		JSON json.RawMessage `json:"json"`
	}
	if err := s.call("host.auth.get", map[string]any{"auth_index": index}, &got); err != nil {
		return "", nil, err
	}
	stored, err := jsonObject(got.JSON)
	if err != nil || stored == nil {
		return "", nil, failure(500, "The account's file is not JSON")
	}
	if !isOurs(stored) {
		return "", nil, coded(400, "not_commandcode", "That account is not a Command Code account")
	}
	return path.Base(strings.ReplaceAll(got.Name, "\\", "/")), stored, nil
}

func (s *requestScope) saveAuthFile(name string, stored map[string]any) error {
	return s.call("host.auth.save", map[string]any{"name": name, "json": json.RawMessage(encodeJSON(stored))}, nil)
}

func keyHint(key string) string {
	if len(key) <= 8 {
		return "••••"
	}
	return key[:4] + "••••" + key[len(key)-4:]
}

func timeField(v any) string {
	s := str(v)
	if s == "" || strings.HasPrefix(s, "0001-") {
		return ""
	}
	return s
}

func (p *pluginRuntime) panelState(s *requestScope) (any, error) {
	var list struct {
		Files []map[string]any `json:"files"`
	}
	if err := s.call("host.auth.list", map[string]any{}, &list); err != nil {
		return nil, err
	}
	accounts := []any{}
	for _, f := range list.Files {
		if !strings.EqualFold(str(f["provider"]), providerID) && !strings.EqualFold(str(f["type"]), providerID) {
			continue
		}
		acc := map[string]any{
			"auth_index":       str(f["auth_index"]),
			"id":               str(f["id"]),
			"name":             str(f["name"]),
			"label":            str(f["label"]),
			"email":            str(f["email"]),
			"status":           str(f["status"]),
			"status_message":   str(f["status_message"]),
			"disabled":         boolOf(f["disabled"]),
			"unavailable":      boolOf(f["unavailable"]),
			"priority":         intOf(f["priority"]),
			"note":             str(f["note"]),
			"success":          intOf(f["success"]),
			"failed":           intOf(f["failed"]),
			"updated_at":       timeField(f["updated_at"]),
			"last_refresh":     timeField(f["last_refresh"]),
			"next_retry_after": timeField(f["next_retry_after"]),
		}
		if idx := str(f["auth_index"]); idx != "" {
			if _, stored, err := s.authFile(idx); err == nil {
				acc["key_hint"] = keyHint(keyOf(stored))
				acc["user_name"] = str(stored["user_name"])
				acc["plan"] = str(stored["plan"])
				acc["plan_id"] = str(stored["plan_id"])
				acc["plan_until"] = str(stored["plan_until"])
				acc["plan_renew"] = str(stored["plan_renew"])
				acc["zdr"] = boolOf(stored["zdr"])
				acc["prefix"] = str(stored["prefix"])
				acc["source"] = str(stored["source"])
				acc["created_at"] = str(stored["created_at"])
				acc["checked_at"] = str(stored["checked_at"])
				acc["model_mode"] = modelModeOf(stored)
				acc["enabled_count"] = len(stringsOf(stored["enabled_models"]))
				if acc["label"] == "" {
					acc["label"] = accountLabel(stored)
				}
				if acc["email"] == "" {
					acc["email"] = str(stored["email"])
				}
				if boolOf(stored["disabled"]) {
					acc["disabled"] = true
				}
			}
		}
		accounts = append(accounts, acc)
	}
	sort.SliceStable(accounts, func(i, j int) bool {
		return str(object(accounts[i])["name"]) < str(object(accounts[j])["name"])
	})
	return map[string]any{"version": pluginVersion, "provider": providerID, "accounts": accounts}, nil
}

var slugRE = regexp.MustCompile(`[^a-z0-9._-]+`)

// accountFileName names an account's file by its owner and key, so adding
// the same key again updates it.
func accountFileName(who, key string) string {
	slug := strings.Trim(slugRE.ReplaceAllString(strings.ToLower(who), "-"), "-.")
	if len(slug) > 40 {
		slug = slug[:40]
	}
	if slug == "" {
		slug = "account"
	}
	return providerID + "-" + slug + "-" + digest(key)[:8] + ".json"
}

var (
	keyShape = regexp.MustCompile(`^[\x21-\x7e]{8,512}$`)
	// urlShape catches the browser's address bar pasted in place of the key.
	urlShape = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*://|^(localhost|127\.0\.0\.1)[:/]|[?&]state=`)
)

func (p *pluginRuntime) addAccount(s *requestScope, body []byte) (any, error) {
	in, err := jsonObject(body)
	if err != nil || in == nil {
		return nil, coded(400, "invalid_request", "The request is not JSON")
	}
	// Command Code is asked first, without the lock: it takes a few calls.
	name, fresh, err := p.verifyAccount(s, in, "api-key")
	if err != nil {
		return nil, err
	}
	p.amu.Lock()
	defer p.amu.Unlock()
	old, err := s.existingAuth(name)
	if err != nil {
		return nil, err
	}
	stored := fresh
	if old != nil {
		if keyOf(old) != keyOf(fresh) {
			return nil, coded(409, "account_conflict", "Another key already uses this account's file name")
		}
		// Adding a key again refreshes what Command Code says about it and
		// keeps everything else set on the account.
		stored = mergeAccount(old, fresh)
	} else {
		p.newAccountDefaults(stored)
	}
	if err := s.saveAuthFile(name, stored); err != nil {
		return nil, err
	}
	return map[string]any{"name": name, "label": str(stored["label"]), "email": str(stored["email"]), "plan": str(stored["plan"]), "existed": old != nil}, nil
}

// mergeAccount lays fresh fields over a copy of the account's file.
func mergeAccount(old, fresh map[string]any) map[string]any {
	out := make(map[string]any, len(old)+len(fresh))
	for k, v := range old {
		out[k] = v
	}
	for k, v := range fresh {
		out[k] = v
	}
	return out
}

// newAccountDefaults fills in what only a new account gets: a label, its
// creation time, and ZDR off unless asked for.
func (p *pluginRuntime) newAccountDefaults(stored map[string]any) {
	if str(stored["label"]) == "" {
		if name := firstNonEmpty(str(stored["user_name"]), str(stored["email"])); name != "" {
			stored["label"] = name
		}
	}
	if _, ok := stored["zdr"]; !ok {
		stored["zdr"] = false
	}
	stored["created_at"] = firstNonEmpty(str(stored["checked_at"]), p.now().UTC().Format(time.RFC3339))
}

// verifyAccount checks a pasted key with Command Code and returns the
// account's file name and the fields to write: who the key belongs to, its
// plan, and only the options the request set. It fails unless Command Code
// names the account, so nothing unverified is saved.
func (p *pluginRuntime) verifyAccount(s *requestScope, in map[string]any, source string) (string, map[string]any, error) {
	key := strings.TrimSpace(str(in["api_key"]))
	if key == "" {
		if raw := strings.TrimSpace(str(in["auth_json"])); raw != "" {
			j, err := jsonObject([]byte(raw))
			if err != nil || j == nil {
				return "", nil, coded(400, "bad_auth_json", "auth.json is not valid JSON")
			}
			key = strings.TrimSpace(firstNonEmpty(str(j["apiKey"]), str(j["api_key"]), str(j["key"])))
			source = "auth.json"
			if key == "" {
				return "", nil, coded(400, "auth_json_no_key", "auth.json has no apiKey")
			}
		}
	}
	if key == "" {
		return "", nil, coded(400, "missing_key", "Paste a Command Code API key or the content of ~/.commandcode/auth.json")
	}
	if urlShape.MatchString(key) {
		return "", nil, coded(400, "pasted_url", "That is a URL, not an API key; copy the key Command Code Studio shows")
	}
	if !keyShape.MatchString(key) {
		return "", nil, coded(400, "bad_key_shape", "That does not look like an API key")
	}
	user, err := s.whoami(key)
	if err != nil {
		return "", nil, err
	}
	if !namesUser(user) {
		return "", nil, coded(503, "key_unverified", "Command Code didn't say whose key this is; nothing was saved, try again")
	}
	sub := s.subscriptionOf(key, 20*time.Second)
	stored := map[string]any{
		"type":       providerID,
		"api_key":    key,
		"source":     source,
		"checked_at": p.now().UTC().Format(time.RFC3339),
	}
	applyUser(stored, user)
	if v, ok := in["zdr"].(bool); ok {
		stored["zdr"] = v
	}
	if label := strings.TrimSpace(str(in["label"])); label != "" {
		stored["label"] = truncateRunes(label, 80)
	}
	if prefix := strings.Trim(strings.TrimSpace(str(in["prefix"])), "/"); prefix != "" {
		stored["prefix"] = prefix
	}
	if sub != nil {
		p.rememberSub(key, sub)
		applySub(stored, sub)
	}
	name := accountFileName(firstNonEmpty(str(stored["user_name"]), str(stored["email"]), str(stored["user_id"])), key)
	return name, stored, nil
}

// namesUser says whoami's answer identifies an account.
func namesUser(user map[string]any) bool {
	for _, k := range []string{"id", "userId", "user_id", "email", "userName", "username", "name"} {
		if str(user[k]) != "" {
			return true
		}
	}
	return false
}

// authIndexByName finds an auth file CPA lists by name; "" when there is none.
func (s *requestScope) authIndexByName(name string) (string, error) {
	var list struct {
		Files []map[string]any `json:"files"`
	}
	if err := s.call("host.auth.list", map[string]any{}, &list); err != nil {
		return "", err
	}
	for _, f := range list.Files {
		if path.Base(strings.ReplaceAll(str(f["name"]), "\\", "/")) == name {
			if idx := str(f["auth_index"]); idx != "" {
				return idx, nil
			}
			return "", failure(502, "CPA lists %s without an auth index", name)
		}
	}
	return "", nil
}

// existingAuth is the file CPA keeps under that name: nil when there is
// none, an error when it can't be read, so a failed read never passes for
// a missing file and gets overwritten.
func (s *requestScope) existingAuth(name string) (map[string]any, error) {
	index, err := s.authIndexByName(name)
	if err != nil || index == "" {
		return nil, err
	}
	_, stored, err := s.authFile(index)
	if err != nil {
		return nil, err
	}
	return stored, nil
}

func (p *pluginRuntime) updateAccount(s *requestScope, body []byte) (any, error) {
	in, err := jsonObject(body)
	if err != nil || in == nil {
		return nil, coded(400, "invalid_request", "The request is not JSON")
	}
	p.amu.Lock()
	defer p.amu.Unlock()
	name, stored, err := s.authFile(str(in["auth_index"]))
	if err != nil {
		return nil, err
	}
	if v, ok := in["label"]; ok {
		if label := strings.TrimSpace(str(v)); label != "" {
			stored["label"] = truncateRunes(label, 80)
		} else {
			delete(stored, "label")
		}
	}
	if v, ok := in["zdr"].(bool); ok {
		stored["zdr"] = v
	}
	if v, ok := in["prefix"]; ok {
		if prefix := strings.Trim(strings.TrimSpace(str(v)), "/"); prefix != "" {
			stored["prefix"] = prefix
		} else {
			delete(stored, "prefix")
		}
	}
	if v, ok := in["model_mode"]; ok {
		mode, isText := v.(string)
		if !isText && v != nil {
			return nil, coded(400, "bad_model_mode", `model_mode must be "all" or "selected"`)
		}
		switch strings.TrimSpace(mode) {
		case "", modelModeAll:
			delete(stored, "model_mode")
		case modelModeSelected:
			stored["model_mode"] = modelModeSelected
		default:
			return nil, coded(400, "bad_model_mode", `model_mode must be "all" or "selected"`)
		}
	}
	if v, ok := in["enabled_models"]; ok {
		ids, err := cleanModelIDs(v)
		if err != nil {
			return nil, err
		}
		// Kept in "all" mode too, so switching back restores the choice.
		stored["enabled_models"] = ids
	}
	if modelModeOf(stored) == modelModeSelected && len(stringsOf(stored["enabled_models"])) == 0 {
		return nil, coded(400, "no_models_selected", "Select at least one model, or enable all of them")
	}
	if err := s.saveAuthFile(name, stored); err != nil {
		return nil, err
	}
	return map[string]any{
		"name": name, "zdr": boolOf(stored["zdr"]), "label": str(stored["label"]), "prefix": str(stored["prefix"]),
		"model_mode": modelModeOf(stored), "enabled_models": stringsOf(stored["enabled_models"]),
	}, nil
}

func (p *pluginRuntime) accountUsage(s *requestScope, index string) (any, error) {
	name, stored, err := s.authFile(index)
	if err != nil {
		return nil, err
	}
	key := keyOf(stored)
	if key == "" {
		return nil, coded(400, "no_api_key", "This account has no API key")
	}
	a := p.usage(s, key, savedSub(stored))
	// Keep the saved plan current: the executor routes Go plans by it.
	if !a.Gone && a.Plan != "" && a.Plan != str(stored["plan"]) {
		if sub := p.subscriptionNow(s, key, 0); sub != nil {
			p.refreshPlan(s, index, name, key, sub)
		}
	}
	return a, nil
}

// refreshPlan writes a newly read plan into the account's file as it is
// now, not as it was before the slow reads, so no other change is undone.
func (p *pluginRuntime) refreshPlan(s *requestScope, index, name, key string, sub *subscription) {
	p.amu.Lock()
	defer p.amu.Unlock()
	now, stored, err := s.authFile(index)
	if err != nil || now != name || keyOf(stored) != key {
		return
	}
	applySub(stored, sub)
	_ = s.saveAuthFile(name, stored)
}

// accountModels is what the models dialog shows and edits: the account's
// model list as CPA gets it before the choice, and the choice itself.
func (p *pluginRuntime) accountModels(s *requestScope, index string) (any, error) {
	_, stored, err := s.authFile(index)
	if err != nil {
		return nil, err
	}
	models, plan, err := p.planModelsFor(s, stored)
	if err != nil && len(models) == 0 {
		return nil, err
	}
	if models == nil {
		models = []ccModel{}
	}
	out := map[string]any{
		"plan":    plan,
		"go":      p.isGo(keyOf(stored), plan),
		"models":  models,
		"mode":    modelModeOf(stored),
		"enabled": stringsOf(stored["enabled_models"]),
	}
	// The live list failed and the built-in one stands in, as it does for
	// CPA's registration; the dialog says so.
	if err != nil {
		out["fallback"] = true
	}
	return out, nil
}
