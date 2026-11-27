package main

import "math"

// fetchQuota is the account's plan and usage windows for CPA's quota page.
func (p *pluginRuntime) fetchQuota(s *requestScope, req rpcRequest) (any, error) {
	stored := storedOf(req)
	key := keyOf(stored)
	if key == "" {
		return nil, coded(401, "unauthorized", "This Command Code account has no API key")
	}
	a := p.usage(s, key, savedSub(stored))
	if a.Gone {
		return nil, coded(401, "unauthorized", signedOut)
	}
	if a.Error != "" && len(a.Windows) == 0 && a.Balance == "" {
		return nil, failure(502, "Command Code's usage could not be read: "+a.Error)
	}
	return quotaOf(a), nil
}

func quotaOf(a allowance) map[string]any {
	sub := map[string]any{}
	if a.Plan != "" {
		sub["plan"] = a.Plan
		sub["tierName"] = a.Plan
	}
	if a.PlanID != "" {
		sub["tierId"] = a.PlanID
	}
	buckets := []any{}
	for _, w := range a.Windows {
		b := map[string]any{
			"window":            w.Key,
			"description":       w.Name,
			"remainingFraction": math.Max(0, math.Min(1, 1-w.Used/100)),
		}
		if w.ResetsAt != "" {
			b["resetTime"] = w.ResetsAt
		}
		buckets = append(buckets, b)
	}
	groups := []any{}
	if len(buckets) > 0 {
		groups = append(groups, map[string]any{"displayName": displayName, "buckets": buckets})
	}
	summary := []any{}
	if a.Monthly != nil {
		row := planOf(a.PlanID)
		if row.units {
			summary = append(summary, map[string]any{"key": "monthly", "label": "Monthly credits left", "value": *a.Monthly, "format": "number", "unit": "credits"})
		} else {
			summary = append(summary, map[string]any{"key": "monthly", "label": "Monthly credits left", "value": *a.Monthly, "format": "currency", "currency": "USD"})
		}
	}
	if a.Balance != "" {
		summary = append(summary, map[string]any{"key": "extra", "label": "Extra credits", "value": a.BalanceN, "format": "currency", "currency": "USD"})
	}
	return map[string]any{"subscription": sub, "groups": groups, "summary": summary}
}
