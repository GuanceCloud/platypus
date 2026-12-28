---
name: platypus-authoring
description: Author, audit, test, and harden GuanceCloud Platypus Pipeline v1 and Arbiter v2 scripts (including Wave 1 syntax and Grok NFA CPU safety) using the Platypus and pipeline-debug CLI toolchain.
---

# Platypus Authoring & Hardening Skill

Use this guide whenever writing, refactoring, reviewing, or debugging Platypus scripts (`.p`) for **Pipeline v1** (log/metric/trace ingestion) or **Arbiter v2** (detection, security, and risk scoring).

## 1. Mandatory Authoring Workflow

Never ship or finalize a Platypus script without running this 5-step verification loop via the `platypus` and `pipeline-debug` CLI commands (or local Web Playground):

```text
1. pipeline-debug builtins     -> Confirm exact builtin names & signatures for the target profile
2. platypus check /            -> Verify syntax, compilation, min_language_abi, input/output keys,
   pipeline-debug inspect         effects, SSA IR, and static Grok NFA risk
3. platypus grok-check         -> Audit every Grok pattern for NFA size (<=500 insts), start anchoring,
                                  and test both match & mismatch sample lines
4. platypus trace /            -> Execute realistic inputs, inspect structured field diff & execution trace,
   pipeline-debug run             and verify Fuel usage
5. pipeline-debug oracle-diff  -> Batch-verify Legacy AST vs Register VM parity (or old_script vs new_script diff)
```

### Local Toolchain CLI Quick Reference

**Standalone `platypus` CLI** (`GuanceCloud/platypus`):
- `platypus check [-p pipeline|arbiter] [--legacy-abi] [--fail-on-risk high] <script.p>` — Static syntax, compile, ABI, keys, effects, and Grok NFA check as JSON.
- `platypus grok-check [--custom-pattern NAME=PAT] [--sample LINE] [--fail-on-risk high] '<pattern>'` — Audit a Grok pattern via `grok.AnalyzePattern` and run sample lines.
- `platypus trace [-p pipeline|arbiter] -i input.json -t json <script.p>` — Emit structured JSON execution traces.
- `platypus disasm [-p pipeline|arbiter] [--ssa] [--legacy-abi] <script.p>` — Inspect Register VM bytecode disassembly or CFG + SSA middle-end IR.
- `platypus dap [-p pipeline|arbiter]` — Start the stdio Debug Adapter Protocol server (wired into VS Code via `type: "platypus"`).
- `platypus ui [--addr 127.0.0.1:8787] [--open]` — Launch the offline local Web Playground (diff viewer, time-travel tracer, bytecode/SSA viewer, Grok NFA diagnostics).

**Full 120-builtin `pipeline-debug` CLI** (`GuanceCloud/pipeline-go`):
- `pipeline-debug inspect [--profile pipeline|arbiter] [--fail-on-risk high] <script.p>` — Static inspection with all 120 real Pipeline/Arbiter builtins, disassembly, SSA IR, and Grok NFA audit.
- `pipeline-debug run [--profile pipeline|arbiter] [--input input.json] [--fuel 100000] <script.p>` — Sandboxed run + trace + structured field diff JSON.
- `pipeline-debug builtins [--profile pipeline|arbiter] [--filter <text>]` — Live 120-builtin documentation catalog as JSON.
- `pipeline-debug oracle-diff [--profile pipeline|arbiter] [--new-script new.p] --inputs inputs.json <script.p>` — Batch Legacy-vs-VM parity check or A/B rule regression diff.
- `pipeline-debug ui [--addr 127.0.0.1:8788]` — Opt-in local loopback Web Playground backed by all 120 real Pipeline & Arbiter builtins.

---

## 2. Pipeline v1 vs Arbiter v2 Semantic Differences

Choosing the wrong mental model causes subtle production bugs. Always confirm `profile` (`pipeline` vs `arbiter`) first:

| Behavior | Pipeline v1 (`profile: "pipeline"`) | Arbiter v2 (`profile: "arbiter"`) |
| --- | --- | --- |
| `_` identifier | Alias for `"message"` on input/field lookups | **Not** an alias; ordinary identifier |
| Undefined variable read | Falls back to `Input.Get(key)`, then `nil` | **Compile/runtime error** (`key not found`) |
| `x += 1` on undefined `x` | Silent no-op | **Error** |
| `obj.field` attribute read | Evaluates to `nil` (use `obj["field"]` for map access) | Strict error unless valid path / builtin |
| Reading inputs | Direct identifier fallback (`status`, `_`) or `get_key(...)` | Explicit builtins (`exec_context()`, `input(key)`, DQL/state builtins) |
| Emitting outputs | Mutates point in place (`add_key`, `grok`, `set_tag`, `rename`, `drop_key`) | Explicit builtins (`trigger(...)`, `emit(...)`, signal/push builtins) |
| Multi-return unpacking | Supported in Wave 1 `fn` (`q, r = divmod(17, 5)`) | Supported natively for builtins and Wave 1 `fn` |
| Legacy compatibility | Legacy AST (`pkg/engine/runtime`) supports ABI 1 only | Legacy AST (`pkg/engine/runtimev2`) supports ABI 1 only |

### Common Pipeline v1 Pitfalls

- **Map access**: Use bracket notation `data["user"]["id"]`, NOT `data.user.id` (`obj.field` evaluates to `nil` in Pipeline v1!).
- **Mutating locals vs Point**: Assigning `x = "foo"` creates a local variable; call `add_key(x)` or `add_key(x, "foo")` to persist it onto the output point!
- **Literal key names in Pipeline v1 builtins**: `add_key(k, v)`, `drop_key(k)`, and `rename(dst, src)` treat their key parameter as a literal field name (not an evaluated variable), so `add_key(k, v)` writes to field `"k"` rather than the string value of `k`. Always pass explicit field identifiers or string literals (in Arbiter v2, `emit(k, v)` evaluates `k` dynamically).
- **Point field serialization**: In `input.Point`, setting a `list` or `map` onto a point field converts it to a JSON string. Keep structured manipulation in local variables and only call `add_key(...)` once finalized.
- **`add_pattern` lexical scoping**: Custom Grok patterns are lexically block-scoped and cannot overwrite a pattern defined in the same or outer scope.

---

## 3. Wave 1 Syntax (`language_abi: 2`)

Wave 1 is 100% backwards-compatible with Legacy ABI 1 scripts. If a script does not use Wave 1 constructs, `platypus check` / `pipeline-debug inspect` reports `min_language_abi: 1`, ensuring safe rollback to legacy runtimes.

```platypus
# 1. Top-level typed user functions with default values & multi-return
#    (Forward calls and recursion are supported; functions cannot capture outer locals.)
fn classify(ms int, warn_ms int = 200) -> (str, int) {
    if ms >= warn_ms * 3 {
        return "critical", 3
    } elif ms >= warn_ms {
        return "degraded", 2
    }
    return "healthy", 1
}

# 2. Null-coalescing `??` (strictly nil/unbound only; 0, false, and "" are preserved!)
#    RHS is evaluated lazily.
retries = retry_count ?? 0
region = region_tag ?? "us-west-2"

# 3. `while` loops with `break` and `continue` (always bounded by VM Fuel)
total = 0
i = 0
while i < retries {
    i += 1
    if i == 2 {
        continue
    }
    total += i * 10
    if total > 100 {
        break
    }
}

# 4. `for k, v in` over maps, lists, or UTF-8 strings + contextual `not in`
#    Homogeneous string/int literal lists are hoisted into O(1) ConstSets by the optimizer!
ignored = ["healthz", "metrics"]
active_weight = 0
if path not in ignored {
    for k, v in {"cpu": 30, "mem": 25} {
        active_weight += v
    }
    add_key(active_weight, active_weight)
}

# 5. Read-only postfix subscript on arbitrary expressions
first = load_json(raw_json)["items"][0]
```

> **Tip (Wave 1 + Legacy Raw Builtins):** Bind Wave 1 expressions (`??`, postfix `expr[idx]`) to a local variable before passing them into legacy raw builtins such as `add_key(k, val)` or `trigger(...)` (e.g., `v = data["name"] ?? "guest"; add_key(name, v)`), since Tier-2 raw builtins evaluate argument AST subtrees through the legacy expression bridge.

### When to Stay on Legacy ABI 1 (`--legacy-abi` / `--wave1=false`)

- When deploying to an older DataKit / pipeline runtime that has not enabled the Register VM (`min_language_abi == 1` required).
- Always inspect `min_language_abi` via `platypus check` or `pipeline-debug inspect` before merging if rollback compatibility is required.

---

## 4. Grok NFA & CPU Hardening Pitfalls

Platypus executes Grok patterns via Go's stdlib `regexp` (`RE2` linear-time NFA). Even without catastrophic exponential backtracking, poorly written Grok patterns can cause **10x-100x CPU slowdowns** by tripping Go's BitState engine cutoff:

1. **The 500-Instruction BitState Cutoff (`num_inst` & `max_bitstate_input_bytes`)**:
   - Go's fast BitState matcher only runs when compiled NFA `num_inst <= 500`, and only for inputs up to `262144 / num_inst` bytes (`max_bitstate_input_bytes`).
   - Once `num_inst > 500`, **every match and mismatch falls back to the slower PikeVM** regardless of input length!
   - Always check `num_inst` and `max_bitstate_input_bytes` via `platypus grok-check`, `platypus check`, or `pipeline-debug inspect`.
2. **Avoid Full IPv6 Expansion When Parsing IPv4 Logs**:
   - Broad macros such as `%{IPV6}`, `%{IPORHOST}`, `%{URI}`, `%{COMMONAPACHELOG}`, and `%{COMBINEDAPACHELOG}` expand large alternations that push `num_inst` over 500.
   - If your logs are IPv4-only (or hostnames without IPv6), prefer `%{IPV4:client_ip}` or a tight custom pattern via `add_pattern(...)`.
3. **Anchor Full-Line Patterns with `^`**:
   - Unanchored patterns scan every starting byte offset of a non-matching log line before failing.
   - Always prefix full-line log parsers with `^` (or `\A`).
   - Beware alternation precedence: `^a|b` is **NOT** anchored on branch `b`! Use `^(?:a|b)` or `^a|^b`.
   - Beware multiline flag `(?m)^`: it matches after internal newlines rather than strictly byte 0.
4. **Eliminate Stacked Wildcards**:
   - Avoid adjacent or repeated `%{DATA}`, `%{GREEDYDATA}`, `.*`, or `.+`.
   - Prefer explicit delimiters, `%{NOTSPACE:field}`, or negated character classes like `(?<path>[^ ]+)`.
5. **Prefer Typed Captures**:
   - Use `%{INT:status:int}` and `%{NUMBER:latency:float}` instead of capturing strings and calling `cast(...)` afterwards.
6. **Always Test Mismatch Inputs in `platypus grok-check`**:
   - Mismatches are often the hot-path worst case in log pipelines. Pass both matching lines AND malformed/non-matching lines via `--sample` (or `--sample-file`) and compare `duration_ns`.

---

## 5. Pre-Commit Verification Checklist

1. `platypus check` / `pipeline-debug inspect` returns `ok: true`, zero diagnostics, expected `min_language_abi`, and minimal `effects`.
2. Every Grok pattern passes `platypus grok-check` with `risk: "low"` (or documented justification), `anchored_start: true` where applicable, and verified match + mismatch samples.
3. `pipeline-debug run` / `platypus trace` passes on happy path, missing/nil fields, empty strings, boundary numbers, and malformed payloads with low `fuel_used` and clean `diff`.
4. `pipeline-debug oracle-diff` reports `mismatches: 0` across Legacy AST vs Register VM (for ABI 1 scripts) or shows only intended field diffs in `--new-script` A/B mode.
5. Inspect `platypus disasm --ssa` when optimizing hot loops to verify constant folding, `IN_CONST_SET` hoisting, SCCP type propagation, and fused loop instructions (`FOR_LOOP_INT`).
