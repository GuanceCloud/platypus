// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package playground

import "github.com/GuanceCloud/platypus/pkg/inspect"

// Preset defines a curated, self-contained runnable example in the Web Playground.
type Preset struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Profile     string         `json:"profile"`
	Wave1       bool           `json:"wave1"`
	ExpectError bool           `json:"expect_error,omitempty"`
	Script      string         `json:"script"`
	Input       map[string]any `json:"input"`
}

// DefaultPresets returns curated runnable presets spanning Pipeline v1, Wave 1,
// Arbiter v2, Grok NFA analysis, and multi-error parser diagnostics.
func DefaultPresets() []Preset {
	raw := []Preset{
		{
			ID:          "access-log-pipeline",
			Name:        "Access Log Pipeline",
			Description: "Legacy-compatible Pipeline v1 access log parsing with anchored IPv4 Grok, severity classification, tagging, and cleanup.",
			Profile:     "pipeline",
			Wave1:       false,
			Script: `# Anchored IPv4 access-log parser (low NFA cost, BitState-friendly)
if grok(_, "^%{IPV4:client_ip} %{WORD:method} %{NOTSPACE:path} %{INT:status:int} %{NUMBER:latency_ms:float}ms$") {
    if status >= 500 {
        add_key(level, "error")
    } elif status >= 400 {
        add_key(level, "warn")
    } else {
        add_key(level, "info")
    }
    if latency_ms >= 500.0 {
        add_key(slow_request, true)
    } else {
        add_key(slow_request, false)
    }
    strfmt(route_summary, "%s %s -> %d", method, path, status)
    set_tag(service, "edge-gateway")
    drop_key(debug_raw)
}
`,
			Input: map[string]any{
				"message":   "198.51.100.19 POST /api/v1/checkout 502 642.5ms",
				"host":      "edge-01",
				"debug_raw": "internal-trace-payload",
			},
		},
		{
			ID:          "wave1-fn-while-coalesce",
			Name:        "Wave 1: fn + while + ??",
			Description: "Showcases Wave 1 typed user functions with default args & multi-return, while loops, null-coalescing ??, and for k,v iteration.",
			Profile:     "pipeline",
			Wave1:       true,
			Script: `# Wave 1: typed fn, default parameter, multi-return, while, ??, for k,v
fn classify_latency(ms int, warn_ms int = 200) -> (str, int) {
    if ms >= warn_ms * 3 {
        return "critical", 3
    } elif ms >= warn_ms {
        return "degraded", 2
    }
    return "healthy", 1
}

# Null-coalescing ?? only falls back on nil/unbound (0 and false stay intact)
retries = retry_count ?? 0
region_name = region ?? "us-west-2"
tier, severity_code = classify_latency(latency_ms ?? 0, 250)

# Bounded while loop accumulating backoff budget
backoff_ms = 0
attempt = 0
while attempt < retries {
    attempt += 1
    if attempt == 2 {
        continue
    }
    backoff_ms += attempt * 50
    if backoff_ms >= 500 {
        break
    }
}

# for k, v over map + contextual 'not in'
weights = {"cpu": 30, "mem": 25, "disk": 10}
ignored = ["disk"]
active_weight = 0
for k, v in weights {
    if k not in ignored {
        active_weight += v
    }
}

add_key(region_name, region_name)
add_key(tier, tier)
add_key(severity_code, severity_code)
add_key(retries_effective, retries)
add_key(backoff_ms, backoff_ms)
add_key(active_weight, active_weight)
`,
			Input: map[string]any{
				"latency_ms":  820,
				"retry_count": 4,
				"region":      nil,
			},
		},
		{
			ID:          "arbiter-risk-scoring",
			Name:        "Arbiter Risk Scoring",
			Description: "Arbiter v2 strict-mode detection rule computing weighted service risk with Wave 1 fn + trigger() alert emission.",
			Profile:     "arbiter",
			Wave1:       true,
			Script: `# Arbiter v2 strict-mode risk scoring & security trigger
fn score_event(err_rate float, p99 int, auth_fails int) -> (int, str) {
    score = 0
    if err_rate >= 0.15 {
        score += 45
    } elif err_rate >= 0.05 {
        score += 20
    }
    if p99 >= 1000 {
        score += 30
    } elif p99 >= 400 {
        score += 15
    }
    if auth_fails >= 10 {
        score += 35
    }
    if score >= 80 {
        return score, "critical"
    } elif score >= 50 {
        return score, "high"
    } elif score >= 25 {
        return score, "medium"
    }
    return score, "low"
}

ctx = exec_context()
svc = ctx["service"] ?? "unknown"
env_name = ctx["env"] ?? "prod"
err_rate = ctx["error_rate"] ?? 0.0
p99 = ctx["latency_p99"] ?? 0
auth_fails = ctx["failed_logins"] ?? 0

risk_score, severity = score_event(err_rate, p99, auth_fails)
allowlist = ["healthcheck", "canary"]
should_alert = severity != "low" && svc not in allowlist

summary = str_fmt("%s risk=%d (%s)", svc, risk_score, severity)
emit("risk_score", risk_score)
emit("severity", severity)
emit("summary", summary)
emit("should_alert", should_alert)

if should_alert {
    trigger(
        result=risk_score,
        status=severity,
        dimension_tags={"service": svc, "env": env_name},
        related_data={"latency_p99": p99, "failed_logins": auth_fails}
    )
}
`,
			Input: map[string]any{
				"service":       "payments-api",
				"env":           "prod",
				"error_rate":    0.18,
				"latency_p99":   1320,
				"failed_logins": 14,
			},
		},
		{
			ID:          "grok-map-list",
			Name:        "Grok + Map/List Enrichment",
			Description: "Combines custom add_pattern(), Grok NFA inspection (open Diagnostics tab to inspect IP vs IPV4 NFA cost!), JSON parsing, and list/map iteration.",
			Profile:     "pipeline",
			Wave1:       true,
			Script: `# Custom scoped Grok pattern + JSON payload enrichment
add_pattern("REQ_ID", "req-[a-z0-9]+")

# Notice in Diagnostics tab: %{IP} expands full IPv6 alternations (>500 NFA insts)!
if grok(_, "%{REQ_ID:req_id} src=%{IP:client_ip} payload=%{GREEDYDATA:raw_json}") {
    data = load_json(raw_json)
    if data != nil {
        items = data["items"] ?? []
        total = 0
        for idx, item in items {
            total += item["price"] ?? 0
        }
        customer_name = data["customer"] ?? "guest"
        add_key(item_count, len(items))
        add_key(order_total, total)
        add_key(customer, customer_name)
    }
    drop_key(raw_json)
}
`,
			Input: map[string]any{
				"message": `req-9f2a1c src=203.0.113.42 payload={"customer":"acme","items":[{"sku":"a1","price":120},{"sku":"b2","price":80}]}`,
			},
		},
		{
			ID:          "error-diagnostics-demo",
			Name:        "Error Diagnostics Demo",
			Description: "Intentionally malformed script demonstrating multi-error RD parser recovery with line & column markers in the editor gutter.",
			Profile:     "pipeline",
			Wave1:       false,
			ExpectError: true,
			Script: `# Intentional syntax errors to demonstrate multi-error diagnostics recovery
a = 10 +
if status == 500 {
    add_key(level, "error"
}
# Wave 1 syntax rejected when ABI is set to Legacy:
res = missing_key ?? "fallback"
`,
			Input: map[string]any{
				"status": 500,
			},
		},
	}

	out := make([]Preset, len(raw))
	for i, p := range raw {
		p.Input = inspect.DeepCopyMap(p.Input)
		out[i] = p
	}
	return out
}
