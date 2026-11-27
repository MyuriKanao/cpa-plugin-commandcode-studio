package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHost plays CPA for the plugin: an auth store (host.auth.*) and an HTTP
// client (host.http.*) whose answers come from reply, by URL path.
type fakeHost struct {
	mu         sync.Mutex
	files      map[string]map[string]any // by file name
	order      []string
	saves      int
	reply      func(path string) (int, string)
	calls      map[string]int
	stream     map[string]string
	beforeSave func()
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		files:  map[string]map[string]any{},
		calls:  map[string]int{},
		stream: map[string]string{},
		reply: func(path string) (int, string) {
			switch path {
			case "/alpha/whoami":
				return 200, `{"user":{"id":"u1","email":"kano@example.com","userName":"kano"}}`
			case "/alpha/billing/subscriptions":
				return 200, `{"data":[]}`
			}
			return 500, `{"error":"offline"}`
		},
	}
}

func (h *fakeHost) put(name string, stored map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.files[name]; !ok {
		h.order = append(h.order, name)
	}
	h.files[name] = copyMap(stored)
}

func (h *fakeHost) get(name string) map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return copyMap(h.files[name])
}

func copyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	var out map[string]any
	_ = json.Unmarshal(encodeJSON(m), &out)
	return out
}

func ok(v any) ([]byte, error) {
	return encodeJSON(map[string]any{"ok": true, "result": v}), nil
}

func (h *fakeHost) call(method string, raw []byte) ([]byte, error) {
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	h.mu.Lock()
	h.calls[method]++
	h.mu.Unlock()
	switch method {
	case "host.auth.list":
		h.mu.Lock()
		files := []any{}
		for i, name := range h.order {
			files = append(files, map[string]any{"name": name, "auth_index": fmt.Sprint(i + 1), "provider": providerID})
		}
		h.mu.Unlock()
		return ok(map[string]any{"files": files})
	case "host.auth.get":
		h.mu.Lock()
		var i int
		fmt.Sscan(str(in["auth_index"]), &i)
		if i < 1 || i > len(h.order) {
			h.mu.Unlock()
			return encodeJSON(map[string]any{"ok": false, "error": map[string]any{"message": "no such auth", "http_status": 404}}), nil
		}
		name := h.order[i-1]
		data := h.files[name]
		h.mu.Unlock()
		return ok(map[string]any{"name": name, "json": json.RawMessage(encodeJSON(data))})
	case "host.auth.save":
		if h.beforeSave != nil {
			h.beforeSave()
		}
		var data map[string]any
		b, _ := json.Marshal(in["json"])
		_ = json.Unmarshal(b, &data)
		h.put(str(in["name"]), data)
		h.mu.Lock()
		h.saves++
		h.mu.Unlock()
		return ok(map[string]any{"name": in["name"]})
	case "host.http.operation_open":
		return ok(map[string]any{"operation_id": "op"})
	case "host.http.do_stream":
		u, _ := url.Parse(str(in["url"]))
		status, body := h.reply(u.Path)
		h.mu.Lock()
		id := fmt.Sprintf("s%d", len(h.stream)+1)
		h.stream[id] = body
		h.mu.Unlock()
		return ok(map[string]any{"status_code": status, "headers": map[string][]string{"Content-Type": {"application/json"}}, "stream_id": id})
	case "host.http.stream_read":
		h.mu.Lock()
		body := h.stream[str(in["stream_id"])]
		h.stream[str(in["stream_id"])] = ""
		h.mu.Unlock()
		return ok(map[string]any{"payload": []byte(body), "done": true})
	case "host.http.cancel", "host.http.stream_close":
		return ok(map[string]any{})
	}
	return nil, errors.New("unexpected host call " + method)
}

func testScope(t *testing.T, h *fakeHost) (*pluginRuntime, *requestScope) {
	t.Helper()
	p := newRuntime()
	s := p.newScope(h.call, "cb")
	t.Cleanup(s.close)
	return p, s
}

func codeOf(err error) string {
	var se *statusError
	if errors.As(err, &se) {
		return se.code
	}
	return ""
}

const testKey = "user_abcdefghijklmnop"

func TestSingleMenuAndHiddenLogin(t *testing.T) {
	p := newRuntime()
	out := p.managementRoutes(rpcRequest{BasePath: "/v0/management", ResourceBasePath: "/v0/resource/plugins/commandcode-studio"})
	res, _ := json.Marshal(out["resources"])
	var list []map[string]any
	_ = json.Unmarshal(res, &list)
	menus := 0
	for _, r := range list {
		if str(r["Menu"]) != "" {
			menus++
		}
	}
	if menus != 1 || len(list) != 2 {
		t.Fatalf("want one menu and a hidden login page, got %s", res)
	}
	if str(list[1]["Path"]) != "/v0/resource/plugins/commandcode-studio/login" || str(list[1]["Menu"]) != "" {
		t.Fatalf("login page must be served without a menu: %s", res)
	}
	start, err := p.startLogin(rpcRequest{Provider: providerID})
	if err != nil {
		t.Fatal(err)
	}
	m := start.(map[string]any)
	state := str(m["State"])
	if !loginStateRE.MatchString(state) || str(m["URL"]) != "./v0/resource/plugins/commandcode-studio/login#state="+state {
		t.Fatalf("bad login start: %v", m)
	}
}

func TestAddAccountRejectsURLAndUnverified(t *testing.T) {
	h := newFakeHost()
	p, s := testScope(t, h)
	_, err := p.addAccount(s, []byte(`{"api_key":"http://127.0.0.1:6000/callback/complete?state=SuKni7Jw51uR4K_HKj2t-E6Kb0I2Ja5B"}`))
	if codeOf(err) != "pasted_url" {
		t.Fatalf("want pasted_url, got %v", err)
	}
	h.reply = func(path string) (int, string) { return 503, `{}` }
	_, err = p.addAccount(s, []byte(`{"api_key":"`+testKey+`"}`))
	if codeOf(err) != "key_unverified" {
		t.Fatalf("want key_unverified, got %v", err)
	}
	h.reply = func(path string) (int, string) { return 200, `{"user":{}}` }
	_, err = p.addAccount(s, []byte(`{"api_key":"`+testKey+`"}`))
	if codeOf(err) != "key_unverified" {
		t.Fatalf("want key_unverified for an unnamed user, got %v", err)
	}
	if h.saves != 0 {
		t.Fatalf("nothing may be saved, got %d saves", h.saves)
	}
}

func TestReAddKeepsAccountSettings(t *testing.T) {
	h := newFakeHost()
	p, s := testScope(t, h)
	out, err := p.addAccount(s, []byte(`{"api_key":"`+testKey+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	name := str(out.(map[string]any)["name"])
	first := h.get(name)
	if first["zdr"] != false || str(first["label"]) != "kano" || str(first["created_at"]) == "" {
		t.Fatalf("new account defaults missing: %v", first)
	}
	edited := copyMap(first)
	edited["zdr"] = true
	edited["label"] = "work"
	edited["proxy_url"] = "socks5://proxy:1080"
	edited["disabled"] = true
	edited["model_mode"] = "selected"
	edited["enabled_models"] = []any{"claude-sonnet-4-5"}
	edited["created_at"] = "2026-01-01T00:00:00Z"
	h.put(name, edited)

	if _, err := p.addAccount(s, []byte(`{"api_key":"`+testKey+`"}`)); err != nil {
		t.Fatal(err)
	}
	got := h.get(name)
	for k, want := range map[string]any{"zdr": true, "label": "work", "proxy_url": "socks5://proxy:1080", "disabled": true, "model_mode": "selected", "created_at": "2026-01-01T00:00:00Z"} {
		if got[k] != want {
			t.Errorf("%s: got %v, want %v", k, got[k], want)
		}
	}
	if ids := stringsOf(got["enabled_models"]); len(ids) != 1 || ids[0] != "claude-sonnet-4-5" {
		t.Errorf("enabled_models lost: %v", got["enabled_models"])
	}
}

func TestReAddAbortsWhenFileCantBeRead(t *testing.T) {
	h := newFakeHost()
	p, s := testScope(t, h)
	out, err := p.addAccount(s, []byte(`{"api_key":"`+testKey+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	name := str(out.(map[string]any)["name"])
	broken := func(method string, raw []byte) ([]byte, error) {
		if method == "host.auth.get" {
			return encodeJSON(map[string]any{"ok": false, "error": map[string]any{"message": "busy", "http_status": 503}}), nil
		}
		return h.call(method, raw)
	}
	s2 := p.newScope(broken, "cb2")
	defer s2.close()
	saves := h.saves
	if _, err := p.addAccount(s2, []byte(`{"api_key":"`+testKey+`"}`)); err == nil {
		t.Fatal("a failed read must not be taken for a missing file")
	}
	if h.saves != saves {
		t.Fatalf("file %s was overwritten after a failed read", name)
	}
}

func TestModelChoiceSavedAndRegistered(t *testing.T) {
	h := newFakeHost()
	p, s := testScope(t, h)
	out, err := p.addAccount(s, []byte(`{"api_key":"`+testKey+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	name := str(out.(map[string]any)["name"])

	all := registered(t, p, s, h.get(name))
	if len(all) < 2 {
		t.Fatalf("default list too short to test: %v", all)
	}
	// An empty choice is refused and nothing is written.
	saves := h.saves
	_, err = p.updateAccount(s, []byte(`{"auth_index":"1","model_mode":"selected","enabled_models":[]}`))
	if codeOf(err) != "no_models_selected" || h.saves != saves {
		t.Fatalf("want no_models_selected without a save, got %v (%d saves)", err, h.saves-saves)
	}
	for _, bad := range []string{`{"auth_index":"1","model_mode":1}`, `{"auth_index":"1","model_mode":"some"}`, `{"auth_index":"1","enabled_models":[1]}`, `{"auth_index":"1","enabled_models":"x"}`} {
		if _, err := p.updateAccount(s, []byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}

	pick := all[0]
	body := fmt.Sprintf(`{"auth_index":"1","model_mode":"selected","enabled_models":[%q,%q]}`, pick, pick)
	if _, err := p.updateAccount(s, []byte(body)); err != nil {
		t.Fatal(err)
	}
	got := registered(t, p, s, h.get(name))
	if len(got) != 1 || got[0] != pick {
		t.Fatalf("only %s should be registered, got %v", pick, got)
	}
	if !modelEnabled(h.get(name), pick) || modelEnabled(h.get(name), all[1]) || !modelEnabled(h.get(name), pick+"(high)") {
		t.Fatal("executor check disagrees with the choice")
	}

	// Back to all: everything again, and the pick is remembered.
	if _, err := p.updateAccount(s, []byte(`{"auth_index":"1","model_mode":"all"}`)); err != nil {
		t.Fatal(err)
	}
	if got := registered(t, p, s, h.get(name)); len(got) != len(all) {
		t.Fatalf("all mode should register %d models, got %d", len(all), len(got))
	}
	if ids := stringsOf(h.get(name)["enabled_models"]); len(ids) != 1 {
		t.Fatalf("the pick should be kept for later: %v", ids)
	}
}

func registered(t *testing.T, p *pluginRuntime, s *requestScope, stored map[string]any) []string {
	t.Helper()
	out, err := p.modelsForAuth(s, rpcRequest{StorageJSON: encodeJSON(stored)})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range out.(map[string]any)["Models"].([]map[string]any) {
		ids = append(ids, str(m["ID"]))
	}
	return ids
}

// Concurrent edits are serialized: each one re-reads the file, so neither
// undoes the other.
func TestConcurrentEditsKeepEachOther(t *testing.T) {
	h := newFakeHost()
	p, s := testScope(t, h)
	out, err := p.addAccount(s, []byte(`{"api_key":"`+testKey+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	name := str(out.(map[string]any)["name"])
	h.beforeSave = func() { time.Sleep(20 * time.Millisecond) }
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := p.updateAccount(s, []byte(`{"auth_index":"1","zdr":true}`)); err != nil {
			t.Error(err)
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := p.updateAccount(s, []byte(`{"auth_index":"1","label":"renamed"}`)); err != nil {
			t.Error(err)
		}
	}()
	wg.Wait()
	got := h.get(name)
	if got["zdr"] != true || got["label"] != "renamed" {
		t.Fatalf("an edit was lost: %v", got)
	}
}

func TestLoginStagesOnceAndNeverFakesSuccess(t *testing.T) {
	h := newFakeHost()
	p, s := testScope(t, h)
	start, _ := p.startLogin(rpcRequest{Provider: providerID})
	state := str(start.(map[string]any)["State"])
	if r := p.pollLogin(rpcRequest{State: state}); r["Status"] != "pending" {
		t.Fatalf("want pending, got %v", r)
	}
	// A pasted address bar is refused and the sign-in stays open.
	_, err := p.completeLogin(s, []byte(`{"state":"`+state+`","api_key":"http://127.0.0.1:6000/callback/complete?state=`+state+`"}`))
	if codeOf(err) != "pasted_url" {
		t.Fatalf("want pasted_url, got %v", err)
	}
	if _, err := p.completeLogin(s, []byte(`{"state":"`+state+`","api_key":"`+testKey+`"}`)); err != nil {
		t.Fatal(err)
	}
	r := p.pollLogin(rpcRequest{State: state})
	if r["Status"] != "success" || r["Auth"] == nil {
		t.Fatalf("want the account once, got %v", r)
	}
	if again := p.pollLogin(rpcRequest{State: state}); again["Status"] != "pending" || again["Auth"] != nil {
		t.Fatalf("the account must be handed over only once, got %v", again)
	}
	if h.saves != 0 {
		t.Fatal("the plugin must leave saving a signed-in account to CPA")
	}
	info, _ := p.loginInfo([]byte(`{"state":"` + state + `"}`))
	if st := str(info.(map[string]any)["status"]); st != "delivered" {
		t.Fatalf("only CPA's status may report success, got %q", st)
	}
	if _, err := p.cancelLogin([]byte(`{"state":"` + state + `"}`)); codeOf(err) != "login_delivered" {
		t.Fatalf("a delivered sign-in can't be cancelled, got %v", err)
	}
}

func TestLoginForKnownKeyLeavesSettingsToCPA(t *testing.T) {
	h := newFakeHost()
	p, s := testScope(t, h)
	out, err := p.addAccount(s, []byte(`{"api_key":"`+testKey+`","zdr":true}`))
	if err != nil {
		t.Fatal(err)
	}
	name := str(out.(map[string]any)["name"])
	start, _ := p.startLogin(rpcRequest{Provider: providerID})
	state := str(start.(map[string]any)["State"])
	if _, err := p.completeLogin(s, []byte(`{"state":"`+state+`","api_key":"`+testKey+`"}`)); err != nil {
		t.Fatal(err)
	}
	r := p.pollLogin(rpcRequest{State: state})
	auth := r["Auth"].(map[string]any)
	meta := auth["Metadata"].(map[string]any)
	if str(auth["FileName"]) != name {
		t.Fatalf("sign-in must update the same file, got %v", auth["FileName"])
	}
	// CPA fills these in from the file when it saves; copying them here
	// could write back an old value.
	for _, k := range []string{"zdr", "label", "created_at", "model_mode", "enabled_models", "disabled"} {
		if _, ok := meta[k]; ok {
			t.Errorf("%s must be left to CPA's merge", k)
		}
	}
	if keyOf(meta) != testKey || str(meta["type"]) != providerID {
		t.Fatalf("credential missing: %v", meta)
	}
}

func TestCancelledLoginReportsToCPA(t *testing.T) {
	p := newRuntime()
	start, _ := p.startLogin(rpcRequest{Provider: providerID})
	state := str(start.(map[string]any)["State"])
	if _, err := p.cancelLogin([]byte(`{"state":"` + state + `"}`)); err != nil {
		t.Fatal(err)
	}
	r := p.pollLogin(rpcRequest{State: state})
	if r["Status"] != "error" || !strings.Contains(str(r["Message"]), "cancelled") {
		t.Fatalf("CPA should hear of the cancellation, got %v", r)
	}
	if r := p.pollLogin(rpcRequest{State: "unknownunknownunknownunknownunkn"}); r["Status"] != "error" {
		t.Fatalf("an unknown sign-in must fail, got %v", r)
	}
}
