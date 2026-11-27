package main

import (
	"path"
	"strings"
	"time"
)

const refreshEvery = 6 * time.Hour

// storedOf is the account's saved credential: the auth file as CPA keeps
// it, else the metadata it carries.
func storedOf(req rpcRequest) map[string]any {
	if len(req.StorageJSON) > 0 {
		if m, err := jsonObject(req.StorageJSON); err == nil && len(m) > 0 {
			return m
		}
	}
	if keyOf(req.AuthMetadata) != "" {
		return req.AuthMetadata
	}
	if keyOf(req.Metadata) != "" {
		return req.Metadata
	}
	return map[string]any{}
}

func keyOf(stored map[string]any) string {
	if stored == nil {
		return ""
	}
	return firstNonEmpty(str(stored["api_key"]), str(stored["apiKey"]))
}

func isOurs(stored map[string]any) bool {
	return strings.EqualFold(strings.TrimSpace(str(stored["type"])), providerID)
}

func savedSub(stored map[string]any) *subscription {
	plan := strings.TrimSpace(str(stored["plan"]))
	if plan == "" {
		return nil
	}
	return &subscription{ID: str(stored["plan_id"]), Plan: plan, Until: str(stored["plan_until"]), Renew: str(stored["plan_renew"])}
}

func accountLabel(stored map[string]any) string {
	return firstNonEmpty(str(stored["label"]), str(stored["email"]), str(stored["user_name"]), displayName)
}

// authRecord is the account as CPA's auth registry takes it.
func authRecord(fileName, id string, stored map[string]any) map[string]any {
	attrs := map[string]string{"refresh_interval_seconds": "21600"}
	if plan := str(stored["plan"]); plan != "" {
		attrs["plan"] = plan
	}
	rec := map[string]any{
		"Provider":    providerID,
		"Label":       accountLabel(stored),
		"StorageJSON": encodeJSON(stored),
		"Metadata":    stored,
		"Disabled":    boolOf(stored["disabled"]),
		"Attributes":  attrs,
	}
	if fileName != "" {
		rec["FileName"] = fileName
	}
	if id != "" {
		rec["ID"] = id
	}
	if prefix := strings.TrimSpace(str(stored["prefix"])); prefix != "" {
		rec["Prefix"] = prefix
	}
	if proxy := strings.TrimSpace(str(stored["proxy_url"])); proxy != "" {
		rec["ProxyURL"] = proxy
	}
	return rec
}

func (p *pluginRuntime) parseAuth(req rpcRequest) (any, error) {
	stored, err := jsonObject(req.RawJSON)
	if err != nil || !isOurs(stored) {
		return map[string]any{"Handled": false}, nil
	}
	name := strings.TrimSpace(req.FileName)
	if name == "" && req.Path != "" {
		name = path.Base(strings.ReplaceAll(req.Path, "\\", "/"))
	}
	return map[string]any{"Handled": true, "Auth": authRecord(name, name, stored)}, nil
}

// refreshAuth checks the key still signs in and keeps its saved plan up to
// date; a refusal signs the account out, any other failure leaves it be.
func (p *pluginRuntime) refreshAuth(s *requestScope, req rpcRequest) (any, error) {
	stored := storedOf(req)
	key := keyOf(stored)
	if key == "" {
		return nil, coded(401, "unauthorized", "This Command Code account has no API key")
	}
	now := p.now()
	user, err := s.whoamiOnce(key)
	if err != nil {
		st := errorStatus(err)
		if st == 401 || st == 403 {
			return nil, coded(401, "unauthorized", signedOut)
		}
		return map[string]any{"Auth": authRecord("", req.AuthID, stored), "NextRefreshAfter": now.Add(30 * time.Minute).UTC().Format(time.RFC3339)}, nil
	}
	updated, _ := clone(stored).(map[string]any)
	if updated == nil {
		updated = map[string]any{}
	}
	applyUser(updated, user)
	if sub := s.subscriptionOf(key, 30*time.Second); sub != nil {
		p.rememberSub(key, sub)
		applySub(updated, sub)
	}
	updated["checked_at"] = now.UTC().Format(time.RFC3339)
	return map[string]any{"Auth": authRecord("", req.AuthID, updated), "NextRefreshAfter": now.Add(refreshEvery).UTC().Format(time.RFC3339)}, nil
}

// applyUser keeps whoami's names of the account.
func applyUser(stored, user map[string]any) {
	if user == nil {
		return
	}
	if who := firstNonEmpty(str(user["email"]), str(user["userName"])); who != "" {
		stored["email"] = who
	}
	if name := str(user["userName"]); name != "" {
		stored["user_name"] = name
	}
	if id := str(user["id"]); id != "" {
		stored["user_id"] = id
	}
}

func applySub(stored map[string]any, sub *subscription) {
	if sub == nil {
		return
	}
	stored["plan"] = sub.Plan
	stored["plan_id"] = sub.ID
	// Always write both keys, empty when the plan has none: re-adding an
	// account lays fresh fields over the old file (and CPA does the same for a
	// login), so a missing key would bring back an expired date.
	stored["plan_until"] = sub.Until
	stored["plan_renew"] = sub.Renew
}

// whoamiOnce asks whoami once; refresh runs again later anyway.
func (s *requestScope) whoamiOnce(key string) (map[string]any, error) {
	r, err := s.accountJSON("/alpha/whoami", key, 15*time.Second)
	if err != nil {
		return nil, err
	}
	return object(r["user"]), nil
}
