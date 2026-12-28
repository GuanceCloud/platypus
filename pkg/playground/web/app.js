"use strict";

// Platypus Local Web Playground UI (100% offline, zero CDN, XSS-safe DOM APIs only).
(function () {
  const state = {
    presets: [],
    profile: "pipeline",
    wave1: true,
    diagnostics: [],
    traceSteps: [],
    selectedStepIdx: -1,
    activeTraceLine: -1,
    playTimer: null,
  };

  const els = {
    presetSelect: document.getElementById("preset-select"),
    presetDesc: document.getElementById("preset-desc"),
    profileBtns: document.querySelectorAll("[data-profile]"),
    abiBtns: document.querySelectorAll("[data-abi]"),
    btnCheck: document.getElementById("btn-check"),
    btnRun: document.getElementById("btn-run"),
    btnCheckInline: document.getElementById("btn-check-inline"),
    btnRunInline: document.getElementById("btn-run-inline"),
    btnFormatJson: document.getElementById("btn-format-json"),
    btnTheme: document.getElementById("btn-theme"),
    scriptEditor: document.getElementById("script-editor"),
    inputEditor: document.getElementById("input-editor"),
    gutter: document.getElementById("gutter"),
    lineHighlights: document.getElementById("line-highlights"),
    cursorPos: document.getElementById("cursor-pos"),
    metaSummary: document.getElementById("meta-summary"),
    editorStatusPill: document.getElementById("editor-status-pill"),
    inputValidBadge: document.getElementById("input-valid-badge"),
    metricStatus: document.getElementById("metric-status"),
    metricDuration: document.getElementById("metric-duration"),
    metricFuel: document.getElementById("metric-fuel"),
    metricSteps: document.getElementById("metric-steps"),
    metricAbi: document.getElementById("metric-abi"),
    tabBtns: document.querySelectorAll(".tab-btn"),
    tabPanels: {
      output: document.getElementById("panel-output"),
      trace: document.getElementById("panel-trace"),
      bytecode: document.getElementById("panel-bytecode"),
      diagnostics: document.getElementById("panel-diagnostics"),
    },
    badges: {
      output: document.getElementById("badge-output"),
      trace: document.getElementById("badge-trace"),
      bytecode: document.getElementById("badge-bytecode"),
      diagnostics: document.getElementById("badge-diagnostics"),
    },
    outputErrorBanner: document.getElementById("output-error-banner"),
    outputDiffContainer: document.getElementById("output-diff-container"),
    outputExtrasContainer: document.getElementById("output-extras-container"),
    outputJsonView: document.getElementById("output-json-view"),
    traceFirst: document.getElementById("trace-first"),
    tracePrev: document.getElementById("trace-prev"),
    tracePlay: document.getElementById("trace-play"),
    traceNext: document.getElementById("trace-next"),
    traceLast: document.getElementById("trace-last"),
    traceScrubber: document.getElementById("trace-scrubber"),
    traceSpeed: document.getElementById("trace-speed"),
    traceCounter: document.getElementById("trace-counter"),
    traceInspector: document.getElementById("trace-inspector"),
    traceTableBody: document.getElementById("trace-table-body"),
    bytecodeSummary: document.getElementById("bytecode-summary"),
    bytecodeNoOpt: document.getElementById("bytecode-noopt"),
    bytecodeOpt: document.getElementById("bytecode-opt"),
    bytecodeSSA: document.getElementById("bytecode-ssa"),
    bytecodeDiffWrap: document.getElementById("bytecode-diff-wrap"),
    bytecodeSSAWrap: document.getElementById("bytecode-ssa-wrap"),
    bcViewBtns: document.querySelectorAll("[data-bc-view]"),
    diagListContainer: document.getElementById("diag-list-container"),
    diagMetaContainer: document.getElementById("diag-meta-container"),
    diagGrokContainer: document.getElementById("diag-grok-container"),
  };

  function compareKeys(a, b) {
    return a.localeCompare(b);
  }

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) {
      node.className = className;
    }
    if (text !== undefined && text !== null) {
      node.textContent = String(text);
    }
    return node;
  }

  function formatValue(val) {
    if (val === undefined) return "undefined";
    if (val === null) return "nil";
    if (typeof val === "string") return JSON.stringify(val);
    if (typeof val === "object") {
      try {
        return JSON.stringify(val);
      } catch (_) {
        return String(val);
      }
    }
    return String(val);
  }

  function formatDuration(ns) {
    if (!ns || ns <= 0) return "<1 us";
    if (ns < 1000) return ns + " ns";
    if (ns < 1000000) return (ns / 1000).toFixed(1) + " us";
    return (ns / 1000000).toFixed(2) + " ms";
  }

  function setPill(node, text, kind) {
    node.textContent = text;
    node.className = "pill pill-" + kind;
  }

  function applyTheme(theme) {
    document.documentElement.setAttribute("data-theme", theme);
    els.btnTheme.textContent = theme === "dark" ? "Light" : "Dark";
    try {
      window.localStorage.setItem("platypus_playground_theme", theme);
    } catch (_) {
      // Ignore storage errors in restricted environments.
    }
  }

  function initTheme() {
    let saved = "dark";
    try {
      const v = window.localStorage.getItem("platypus_playground_theme");
      if (v === "light" || v === "dark") saved = v;
    } catch (_) {
      // Ignore storage errors.
    }
    applyTheme(saved);
  }

  function setProfile(profile) {
    state.profile = profile === "arbiter" ? "arbiter" : "pipeline";
    els.profileBtns.forEach(function (btn) {
      btn.classList.toggle("is-active", btn.getAttribute("data-profile") === state.profile);
    });
  }

  function setWave1(wave1) {
    state.wave1 = Boolean(wave1);
    els.abiBtns.forEach(function (btn) {
      const target = btn.getAttribute("data-abi") === "wave1";
      btn.classList.toggle("is-active", target === state.wave1);
    });
  }

  function switchTab(tabName) {
    els.tabBtns.forEach(function (btn) {
      const active = btn.getAttribute("data-tab") === tabName;
      btn.classList.toggle("is-active", active);
      btn.setAttribute("aria-selected", active ? "true" : "false");
    });
    Object.keys(els.tabPanels).forEach(function (key) {
      els.tabPanels[key].classList.toggle("is-active", key === tabName);
    });
  }

  function renderGutterAndHighlights() {
    const lines = els.scriptEditor.value.split("\n");
    const lineCount = Math.max(lines.length, 1);

    const errMap = Object.create(null);
    state.diagnostics.forEach(function (d) {
      if (d && d.line > 0) {
        if (!errMap[d.line]) errMap[d.line] = [];
        errMap[d.line].push(d.message || "error");
      }
    });

    const gFrag = document.createDocumentFragment();
    const hFrag = document.createDocumentFragment();

    for (let ln = 1; ln <= lineCount; ln++) {
      const isErr = Boolean(errMap[ln]);
      const isActive = state.activeTraceLine === ln;

      const gRow = el("div", "gutter-line");
      if (isErr) {
        gRow.classList.add("is-error");
        gRow.setAttribute("title", errMap[ln].join("\n"));
        gRow.appendChild(el("span", "gutter-dot"));
        gRow.addEventListener("click", (function (lineNum) {
          return function () { jumpToLine(lineNum, 1); };
        })(ln));
      }
      if (isActive) {
        gRow.classList.add("is-active");
      }
      gRow.appendChild(el("span", "", ln));
      gFrag.appendChild(gRow);

      const hRow = el("div", "highlight-row");
      if (isActive) {
        hRow.classList.add("is-active");
      } else if (isErr) {
        hRow.classList.add("is-error");
      }
      hFrag.appendChild(hRow);
    }

    els.gutter.replaceChildren(gFrag);
    els.lineHighlights.replaceChildren(hFrag);
    syncEditorScroll();
  }

  function syncEditorScroll() {
    els.gutter.scrollTop = els.scriptEditor.scrollTop;
    els.lineHighlights.scrollTop = els.scriptEditor.scrollTop;
  }

  function updateCursorStatus() {
    const pos = els.scriptEditor.selectionStart || 0;
    const before = els.scriptEditor.value.slice(0, pos);
    const lines = before.split("\n");
    const ln = lines.length;
    const col = lines[lines.length - 1].length + 1;
    els.cursorPos.textContent = "Ln " + ln + ", Col " + col;
  }

  function jumpToLine(lineNum, colNum) {
    if (!lineNum || lineNum < 1) return;
    const lines = els.scriptEditor.value.split("\n");
    const targetIdx = Math.min(lineNum - 1, lines.length - 1);
    let offset = 0;
    for (let i = 0; i < targetIdx; i++) {
      offset += lines[i].length + 1;
    }
    const colOffset = Math.max(0, Math.min((colNum || 1) - 1, lines[targetIdx].length));
    els.scriptEditor.focus();
    els.scriptEditor.setSelectionRange(offset + colOffset, offset + colOffset);

    const lineHeight = 22;
    const targetTop = Math.max(0, targetIdx * lineHeight - els.scriptEditor.clientHeight / 3);
    els.scriptEditor.scrollTop = targetTop;
    syncEditorScroll();
    updateCursorStatus();
  }

  function validateInputJSON() {
    const raw = els.inputEditor.value.trim();
    if (raw === "") {
      setPill(els.inputValidBadge, "Empty ({})", "neutral");
      return { ok: true, value: {} };
    }
    try {
      const parsed = JSON.parse(raw);
      if (parsed === null || typeof parsed !== "object" || Array.isArray(parsed)) {
        setPill(els.inputValidBadge, "Must be JSON object", "err");
        return { ok: false, error: "Input must be a JSON object" };
      }
      setPill(els.inputValidBadge, "Valid JSON", "ok");
      return { ok: true, value: parsed };
    } catch (err) {
      setPill(els.inputValidBadge, "Invalid JSON", "err");
      return { ok: false, error: err.message };
    }
  }

  function stopPlayback() {
    if (state.playTimer !== null) {
      clearInterval(state.playTimer);
      state.playTimer = null;
    }
    els.tracePlay.textContent = "Play";
  }

  function loadPreset(preset) {
    stopPlayback();
    setProfile(preset.profile);
    setWave1(preset.wave1);
    els.presetDesc.textContent = preset.description || "";
    els.scriptEditor.value = preset.script || "";
    els.inputEditor.value = JSON.stringify(preset.input || {}, null, 2);
    state.diagnostics = [];
    state.traceSteps = [];
    state.selectedStepIdx = -1;
    state.activeTraceLine = -1;
    validateInputJSON();
    renderGutterAndHighlights();
    updateCursorStatus();
    if (preset.expect_error) {
      void runCheck(true);
    } else {
      void runExecute();
    }
  }

  async function fetchPresets() {
    try {
      const resp = await fetch("/api/presets");
      const data = await resp.json();
      state.presets = Array.isArray(data.presets) ? data.presets : [];
      const frag = document.createDocumentFragment();
      state.presets.forEach(function (p, idx) {
        const opt = el("option", "", p.name);
        opt.value = String(idx);
        frag.appendChild(opt);
      });
      els.presetSelect.replaceChildren(frag);
      if (state.presets.length > 0) {
        loadPreset(state.presets[0]);
      }
    } catch (err) {
      setPill(els.editorStatusPill, "Failed to load presets", "err");
    }
  }

  async function runCheck(focusDiagTab) {
    stopPlayback();
    setPill(els.editorStatusPill, "Checking...", "info");
    try {
      const resp = await fetch("/api/check", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          script: els.scriptEditor.value,
          profile: state.profile,
          wave1: state.wave1,
        }),
      });
      const data = await resp.json();
      state.diagnostics = Array.isArray(data.diagnostics) ? data.diagnostics : [];
      state.activeTraceLine = -1;
      renderGutterAndHighlights();
      renderDiagnosticsAndAnalysis(data);

      const diagCount = state.diagnostics.length;
      const grokCount = Array.isArray(data.grok_analyses) ? data.grok_analyses.length : 0;
      els.badges.diagnostics.textContent = diagCount > 0 ? String(diagCount) : (grokCount > 0 ? String(grokCount) : "");

      if (data.ok) {
        setPill(els.editorStatusPill, "Check OK", "ok");
        setPill(els.metricStatus, "Check OK", "ok");
      } else {
        setPill(els.editorStatusPill, diagCount + " error(s)", "err");
        setPill(els.metricStatus, "Check Failed", "err");
        if (focusDiagTab) switchTab("diagnostics");
      }
      updateMetaFooter(data);
    } catch (err) {
      setPill(els.editorStatusPill, "Request Error", "err");
    }
  }

  async function runExecute() {
    stopPlayback();
    const inputCheck = validateInputJSON();
    if (!inputCheck.ok) {
      els.outputErrorBanner.textContent = "Input JSON error: " + inputCheck.error;
      els.outputErrorBanner.classList.remove("is-hidden");
      switchTab("output");
      return;
    }

    setPill(els.editorStatusPill, "Running...", "info");
    setPill(els.metricStatus, "Running...", "info");

    try {
      const resp = await fetch("/api/run", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          script: els.scriptEditor.value,
          input: inputCheck.value,
          profile: state.profile,
          wave1: state.wave1,
        }),
      });
      const data = await resp.json();

      state.diagnostics = Array.isArray(data.diagnostics) ? data.diagnostics : [];
      state.traceSteps = (data.trace && Array.isArray(data.trace.steps)) ? data.trace.steps : [];
      state.selectedStepIdx = state.traceSteps.length > 0 ? 0 : -1;
      state.activeTraceLine = state.selectedStepIdx >= 0 ? (state.traceSteps[0].line || -1) : -1;

      renderGutterAndHighlights();
      updateMetaFooter(data);
      renderMetrics(data);
      renderOutputAndDiff(data);
      renderTrace(data);
      renderBytecode(data.disasm, data.ssa_ir);
      renderDiagnosticsAndAnalysis(data);

      const diagCount = state.diagnostics.length;
      const grokCount = Array.isArray(data.grok_analyses) ? data.grok_analyses.length : 0;
      els.badges.diagnostics.textContent = diagCount > 0 ? String(diagCount) : (grokCount > 0 ? String(grokCount) : "");

      if (data.ok) {
        setPill(els.editorStatusPill, "OK", "ok");
      } else {
        setPill(els.editorStatusPill, "Error", "err");
        if (diagCount > 0) {
          switchTab("diagnostics");
        }
      }
    } catch (err) {
      setPill(els.editorStatusPill, "Request Error", "err");
      setPill(els.metricStatus, "Network Error", "err");
    }
  }

  function updateMetaFooter(data) {
    const minAbi = data.min_language_abi ? "ABI " + data.min_language_abi : "-";
    const effects = data.effects || "-";
    const inCount = Array.isArray(data.input_keys) ? data.input_keys.length : 0;
    const outCount = Array.isArray(data.output_keys) ? data.output_keys.length : 0;
    els.metaSummary.textContent = "Min " + minAbi + " | Effects: " + effects + " | Keys: " + inCount + " in / " + outCount + " out";
    els.metricAbi.textContent = "Min ABI: " + (data.min_language_abi || "-");
  }

  function renderMetrics(data) {
    if (data.ok) {
      setPill(els.metricStatus, "OK", "ok");
    } else {
      setPill(els.metricStatus, "Error", "err");
    }
    els.metricDuration.textContent = "Duration: " + formatDuration(data.duration_ns);
    els.metricFuel.textContent = "Fuel: " + (data.fuel_used || 0) + " / " + (data.fuel_limit || 0);
    const totalSteps = data.trace ? data.trace.total_steps : 0;
    const trunc = data.trace && data.trace.truncated ? " (truncated)" : "";
    els.metricSteps.textContent = "Steps: " + totalSteps + trunc;
  }

  function renderOutputAndDiff(data) {
    if (data.error) {
      els.outputErrorBanner.textContent = data.error;
      els.outputErrorBanner.classList.remove("is-hidden");
    } else {
      els.outputErrorBanner.textContent = "";
      els.outputErrorBanner.classList.add("is-hidden");
    }

    const diff = data.diff || {};
    const added = diff.added || {};
    const modified = diff.modified || {};
    const removed = diff.removed || {};
    const output = data.output || {};

    const rows = [];
    Object.keys(added).sort(compareKeys).forEach(function (k) {
      rows.push({ kind: "ADDED", cls: "ok", key: k, type: added[k].type, val: formatValue(added[k].value) });
    });
    Object.keys(modified).sort(compareKeys).forEach(function (k) {
      const m = modified[k];
      rows.push({
        kind: "MODIFIED",
        cls: "warn",
        key: k,
        type: m.before_type + " -> " + m.after_type,
        val: formatValue(m.before) + "  ->  " + formatValue(m.after),
      });
    });
    Object.keys(removed).sort(compareKeys).forEach(function (k) {
      rows.push({ kind: "REMOVED", cls: "err", key: k, type: removed[k].type, val: formatValue(removed[k].value) });
    });

    els.badges.output.textContent = rows.length > 0 ? String(rows.length) : "";

    const frag = document.createDocumentFragment();
    frag.appendChild(el("div", "section-heading", "Field Diff (" + rows.length + " changes)"));

    if (rows.length === 0) {
      frag.appendChild(el("div", "empty-state", "No field differences compared to input."));
    } else {
      const table = el("table", "data-table");
      const thead = el("thead");
      const trH = el("tr");
      ["Change", "Field", "Type", "Value"].forEach(function (h) {
        trH.appendChild(el("th", "", h));
      });
      thead.appendChild(trH);
      table.appendChild(thead);

      const tbody = el("tbody");
      rows.forEach(function (r) {
        const tr = el("tr");
        const tdKind = el("td");
        tdKind.appendChild(el("span", "pill pill-" + r.cls, r.kind));
        tr.appendChild(tdKind);
        tr.appendChild(el("td", "mono", r.key));
        const tdType = el("td");
        tdType.appendChild(el("span", "pill pill-neutral", r.type));
        tr.appendChild(tdType);
        tr.appendChild(el("td", "mono", r.val));
        tbody.appendChild(tr);
      });
      table.appendChild(tbody);
      frag.appendChild(table);
    }
    els.outputDiffContainer.replaceChildren(frag);

    // Extra sections: Tags, Triggers, Stdout
    const extraFrag = document.createDocumentFragment();
    if (data.tags && Object.keys(data.tags).length > 0) {
      const card = el("div", "card");
      card.appendChild(el("div", "section-heading", "Point Tags"));
      const grid = el("div", "kv-grid");
      Object.keys(data.tags).sort(compareKeys).forEach(function (k) {
        grid.appendChild(el("span", "kv-chip", k + "=" + data.tags[k]));
      });
      card.appendChild(grid);
      extraFrag.appendChild(card);
    }
    if (Array.isArray(data.triggers) && data.triggers.length > 0) {
      const card = el("div", "card");
      card.appendChild(el("div", "section-heading", "Arbiter Triggers (" + data.triggers.length + ")"));
      card.appendChild(el("pre", "code-block", JSON.stringify(data.triggers, null, 2)));
      extraFrag.appendChild(card);
    }
    if (Array.isArray(data.stdout) && data.stdout.length > 0) {
      const card = el("div", "card");
      card.appendChild(el("div", "section-heading", "Captured printf Output"));
      card.appendChild(el("pre", "code-block", data.stdout.join("\n")));
      extraFrag.appendChild(card);
    }
    els.outputExtrasContainer.replaceChildren(extraFrag);

    els.outputJsonView.textContent = JSON.stringify(output, null, 2);
  }

  function reconstructLocalsAt(stepIdx) {
    const localsByFrame = Object.create(null);
    const steps = state.traceSteps;
    for (let i = 0; i <= stepIdx && i < steps.length; i++) {
      const st = steps[i];
      const frameKey = (st.depth || 1) + ":" + (st.fn || "<main>");
      if (st.locals) {
        localsByFrame[frameKey] = Object.assign(Object.create(null), st.locals);
      } else {
        if (!localsByFrame[frameKey]) localsByFrame[frameKey] = Object.create(null);
        if (st.locals_diff) {
          Object.keys(st.locals_diff).forEach(function (k) {
            localsByFrame[frameKey][k] = st.locals_diff[k];
          });
        }
        if (Array.isArray(st.removed_locals)) {
          st.removed_locals.forEach(function (k) {
            delete localsByFrame[frameKey][k];
          });
        }
      }
      if (st.event === "return" && i < stepIdx) {
        delete localsByFrame[frameKey];
      }
    }
    if (stepIdx < 0 || stepIdx >= steps.length) return Object.create(null);
    const cur = steps[stepIdx];
    const curKey = (cur.depth || 1) + ":" + (cur.fn || "<main>");
    return localsByFrame[curKey] || Object.create(null);
  }

  function summarizeTraceStep(st) {
    if (st.error) return "ERROR: " + st.error;
    if (st.builtin) {
      const b = st.builtin;
      const args = Array.isArray(b.args) ? b.args.map(formatValue).join(", ") : "";
      const rets = Array.isArray(b.results) && b.results.length > 0 ? " -> " + b.results.map(formatValue).join(", ") : "";
      return b.name + "(" + args + ")" + rets + " [" + formatDuration(b.duration_ns) + "]";
    }
    if (Array.isArray(st.return_values) && st.return_values.length > 0) {
      return "return " + st.return_values.map(formatValue).join(", ");
    }
    if (st.locals_diff) {
      const keys = Object.keys(st.locals_diff).sort(compareKeys);
      if (keys.length > 0) {
        return keys.map(function (k) { return k + "=" + formatValue(st.locals_diff[k]); }).join(", ");
      }
    }
    return "";
  }

  function renderTrace(data) {
    const steps = state.traceSteps;
    els.badges.trace.textContent = steps.length > 0 ? String(steps.length) : "";
    els.traceScrubber.max = String(Math.max(0, steps.length - 1));
    els.traceScrubber.value = String(Math.max(0, state.selectedStepIdx));

    const tbodyFrag = document.createDocumentFragment();
    steps.forEach(function (st, idx) {
      const tr = el("tr", "trace-row");
      if (idx === state.selectedStepIdx) tr.classList.add("is-selected");
      tr.setAttribute("data-step-idx", String(idx));

      tr.appendChild(el("td", "mono-muted", st.seq));
      tr.appendChild(el("td", "mono", "L" + (st.line || 0) + ":" + (st.col || 0)));

      const tdEv = el("td");
      const evCls = st.event === "error" ? "err" : (st.event === "builtin" ? "info" : (st.event === "call" || st.event === "return" ? "warn" : "neutral"));
      tdEv.appendChild(el("span", "pill pill-" + evCls, st.event));
      tr.appendChild(tdEv);

      tr.appendChild(el("td", "mono", st.fn || "<main>"));
      tr.appendChild(el("td", "mono", summarizeTraceStep(st)));
      tr.appendChild(el("td", "mono-muted", st.fuel_remaining !== undefined && st.fuel_remaining !== null ? st.fuel_remaining : "-"));

      tr.addEventListener("click", function () {
        stopPlayback();
        selectTraceStep(idx, true);
      });
      tbodyFrag.appendChild(tr);
    });
    els.traceTableBody.replaceChildren(tbodyFrag);

    if (steps.length > 0) {
      selectTraceStep(state.selectedStepIdx >= 0 ? state.selectedStepIdx : 0, false);
    } else {
      els.traceCounter.textContent = "0 / 0";
      els.traceInspector.replaceChildren(el("div", "empty-state", "Run a valid script to record time-travel execution steps."));
    }
  }

  function selectTraceStep(idx, scrollEditor) {
    const steps = state.traceSteps;
    if (steps.length === 0) return;
    const clamped = Math.max(0, Math.min(idx, steps.length - 1));
    state.selectedStepIdx = clamped;
    const st = steps[clamped];

    els.traceScrubber.value = String(clamped);
    els.traceCounter.textContent = "Step " + (clamped + 1) + " / " + steps.length + " (L" + (st.line || 0) + ":" + (st.col || 0) + " " + (st.fn || "<main>") + ")";

    const rows = els.traceTableBody.querySelectorAll("tr");
    rows.forEach(function (row, i) {
      const selected = i === clamped;
      row.classList.toggle("is-selected", selected);
      if (selected && typeof row.scrollIntoView === "function") {
        row.scrollIntoView({ block: "nearest" });
      }
    });

    state.activeTraceLine = st.line || -1;
    renderGutterAndHighlights();
    if (scrollEditor && st.line > 0) {
      const lineHeight = 22;
      els.scriptEditor.scrollTop = Math.max(0, (st.line - 1) * lineHeight - els.scriptEditor.clientHeight / 3);
      syncEditorScroll();
    }

    // Populate Step Inspector Card
    const frag = document.createDocumentFragment();
    const head = el("div", "card-row");
    const leftMeta = el("div", "kv-grid");
    leftMeta.appendChild(el("span", "pill pill-info", st.event));
    leftMeta.appendChild(el("span", "kv-chip", "L" + (st.line || 0) + ":" + (st.col || 0)));
    leftMeta.appendChild(el("span", "kv-chip", "fn=" + (st.fn || "<main>")));
    leftMeta.appendChild(el("span", "kv-chip", "depth=" + (st.depth || 1)));
    leftMeta.appendChild(el("span", "kv-chip", "pc=" + (st.pc || 0)));
    if (st.fuel_remaining !== undefined && st.fuel_remaining !== null) {
      leftMeta.appendChild(el("span", "kv-chip", "fuel=" + st.fuel_remaining));
    }
    head.appendChild(leftMeta);
    frag.appendChild(head);

    if (st.error) {
      frag.appendChild(el("div", "banner banner-error", st.error));
    }

    if (st.builtin) {
      const b = st.builtin;
      const bCard = el("div", "card");
      bCard.appendChild(el("div", "section-heading", "Builtin Call: " + b.name + " (" + formatDuration(b.duration_ns) + ")"));
      const bGrid = el("div", "kv-grid");
      bGrid.appendChild(el("span", "kv-chip", "args: " + (Array.isArray(b.args) ? b.args.map(formatValue).join(", ") : "(raw)")));
      if (Array.isArray(b.results) && b.results.length > 0) {
        bGrid.appendChild(el("span", "kv-chip kv-chip-diff", "returns: " + b.results.map(formatValue).join(", ")));
      }
      bCard.appendChild(bGrid);
      frag.appendChild(bCard);
    }

    // Local diffs on this step
    const diffKeys = st.locals_diff ? Object.keys(st.locals_diff).sort(compareKeys) : [];
    const removedKeys = Array.isArray(st.removed_locals) ? st.removed_locals : [];
    if (diffKeys.length > 0 || removedKeys.length > 0) {
      frag.appendChild(el("div", "section-heading", "Step Local Variable Diff"));
      const diffGrid = el("div", "kv-grid");
      diffKeys.forEach(function (k) {
        diffGrid.appendChild(el("span", "kv-chip kv-chip-diff", k + " = " + formatValue(st.locals_diff[k])));
      });
      removedKeys.forEach(function (k) {
        diffGrid.appendChild(el("span", "kv-chip kv-chip-removed", k));
      });
      frag.appendChild(diffGrid);
    }

    // Reconstructed current frame locals
    const activeLocals = reconstructLocalsAt(clamped);
    const localKeys = Object.keys(activeLocals).sort(compareKeys);
    frag.appendChild(el("div", "section-heading", "Frame Locals Snapshot (" + localKeys.length + ")"));
    if (localKeys.length === 0) {
      frag.appendChild(el("div", "empty-state", "No local variables bound in this frame yet."));
    } else {
      const locGrid = el("div", "kv-grid");
      localKeys.forEach(function (k) {
        locGrid.appendChild(el("span", "kv-chip", k + " = " + formatValue(activeLocals[k])));
      });
      frag.appendChild(locGrid);
    }

    els.traceInspector.replaceChildren(frag);
  }

  function setBytecodeView(view) {
    const showSSA = view === "ssa";
    els.bcViewBtns.forEach(function (btn) {
      btn.classList.toggle("is-active", btn.getAttribute("data-bc-view") === (showSSA ? "ssa" : "diff"));
    });
    if (els.bytecodeDiffWrap) {
      els.bytecodeDiffWrap.classList.toggle("is-hidden", showSSA);
    }
    if (els.bytecodeSSAWrap) {
      els.bytecodeSSAWrap.classList.toggle("is-hidden", !showSSA);
    }
  }

  function renderBytecode(disasm, ssaIR) {
    if (!disasm || !disasm.ok) {
      els.badges.bytecode.textContent = "";
      els.bytecodeSummary.replaceChildren(el("div", "empty-state", "Compile a valid script to compare unoptimized vs optimized VM bytecode and inspect SSA IR."));
      els.bytecodeNoOpt.textContent = "";
      els.bytecodeOpt.textContent = "";
      if (els.bytecodeSSA) {
        els.bytecodeSSA.textContent = "";
      }
      return;
    }

    const saved = disasm.saved_instructions || 0;
    const pct = disasm.saved_pct || 0;
    els.badges.bytecode.textContent = saved > 0 ? "-" + saved : String(disasm.opt_instructions || 0);

    const frag = document.createDocumentFragment();
    frag.appendChild(el("span", "pill pill-neutral", "Unoptimized: " + disasm.no_opt_instructions + " insts"));
    frag.appendChild(el("span", "pill pill-info", "Optimized: " + disasm.opt_instructions + " insts"));
    if (saved > 0) {
      frag.appendChild(el("span", "pill pill-ok", "Saved: " + saved + " insts (-" + pct + "%)"));
    } else {
      frag.appendChild(el("span", "pill pill-neutral", "Delta: 0 insts"));
    }
    els.bytecodeSummary.replaceChildren(frag);

    els.bytecodeNoOpt.textContent = disasm.no_opt || "";
    els.bytecodeOpt.textContent = disasm.opt || "";
    if (els.bytecodeSSA) {
      els.bytecodeSSA.textContent = ssaIR || disasm.ssa_ir || "";
    }
  }

  function renderDiagnosticsAndAnalysis(data) {
    // 1. Diagnostics
    const diagFrag = document.createDocumentFragment();
    diagFrag.appendChild(el("div", "section-heading", "Syntax & Compiler Diagnostics"));
    const diags = Array.isArray(data.diagnostics) ? data.diagnostics : [];
    if (diags.length === 0) {
      diagFrag.appendChild(el("div", "pill pill-ok", "No syntax or compile errors"));
    } else {
      diags.forEach(function (d) {
        const loc = d.line > 0 ? ("L" + d.line + ":" + (d.col || 1) + " ") : "";
        const item = el("div", "diag-item", "[" + (d.source || "error") + "] " + loc + (d.message || ""));
        if (d.line > 0) {
          item.addEventListener("click", function () { jumpToLine(d.line, d.col || 1); });
        }
        diagFrag.appendChild(item);
      });
    }
    els.diagListContainer.replaceChildren(diagFrag);

    // 2. Static Program Metadata
    const metaFrag = document.createDocumentFragment();
    metaFrag.appendChild(el("div", "section-heading", "Static Program Analysis"));
    const metaCard = el("div", "card");
    const grid = el("div", "kv-grid");
    grid.appendChild(el("span", "kv-chip", "profile=" + (data.profile || "-")));
    grid.appendChild(el("span", "kv-chip", "language_abi=" + (data.language_abi || "-")));
    grid.appendChild(el("span", "kv-chip", "min_language_abi=" + (data.min_language_abi || "-")));
    grid.appendChild(el("span", "kv-chip", "effects=" + (data.effects || "-")));
    metaCard.appendChild(grid);

    const inKeys = Array.isArray(data.input_keys) ? data.input_keys : [];
    const outKeys = Array.isArray(data.output_keys) ? data.output_keys : [];
    metaCard.appendChild(el("div", "mono-muted", "Input Keys: " + (inKeys.length ? inKeys.join(", ") : "(none)")));
    metaCard.appendChild(el("div", "mono-muted", "Output Keys: " + (outKeys.length ? outKeys.join(", ") : "(none)")));
    metaFrag.appendChild(metaCard);
    els.diagMetaContainer.replaceChildren(metaFrag);

    // 3. Grok Static NFA Analyses
    const grokFrag = document.createDocumentFragment();
    const groks = Array.isArray(data.grok_analyses) ? data.grok_analyses : [];
    grokFrag.appendChild(el("div", "section-heading", "Grok NFA Static Audit (" + groks.length + " pattern(s))"));

    if (groks.length === 0) {
      grokFrag.appendChild(el("div", "empty-state", "No static grok() calls detected in this script."));
    } else {
      groks.forEach(function (entry) {
        const a = entry.analysis || {};
        const card = el("div", "card");
        const header = el("div", "card-row");
        header.appendChild(el("span", "mono", "L" + (entry.line || 0) + ":" + (entry.col || 0) + "  grok(" + (entry.target || "_") + ", ...)"));

        const riskCls = a.risk === "low" ? "ok" : (a.risk === "medium" ? "warn" : "err");
        header.appendChild(el("span", "pill pill-" + riskCls, "RISK: " + String(a.risk || "unknown").toUpperCase()));
        card.appendChild(header);

        card.appendChild(el("pre", "code-block", a.pattern || ""));

        if (a.compile_error) {
          card.appendChild(el("div", "banner banner-error", a.compile_error));
        } else {
          const stats = el("div", "kv-grid");
          stats.appendChild(el("span", "kv-chip", "num_inst=" + a.num_inst));
          stats.appendChild(el("span", "kv-chip", "anchored_start=" + Boolean(a.anchored_start)));
          stats.appendChild(el("span", "kv-chip", "wildcards=" + (a.wildcard_count || 0)));
          stats.appendChild(el("span", "kv-chip", "max_bitstate_bytes=" + (a.max_bitstate_input_bytes || 0)));
          stats.appendChild(el("span", "kv-chip", "expanded_bytes=" + (a.expanded_bytes || 0)));
          card.appendChild(stats);

          if (Array.isArray(a.warnings) && a.warnings.length > 0) {
            card.appendChild(el("div", "section-heading", "Warnings"));
            const ul = el("ul", "bullet-list");
            a.warnings.forEach(function (w) { ul.appendChild(el("li", "", w)); });
            card.appendChild(ul);
          }
          if (Array.isArray(a.suggestions) && a.suggestions.length > 0) {
            card.appendChild(el("div", "section-heading", "Suggestions"));
            const ul = el("ul", "bullet-list");
            a.suggestions.forEach(function (s) { ul.appendChild(el("li", "", s)); });
            card.appendChild(ul);
          }
          if (a.expanded) {
            const details = el("details");
            details.appendChild(el("summary", "mono-muted", "Show expanded regex (" + a.expanded_bytes + " bytes)"));
            details.appendChild(el("pre", "code-block", a.expanded));
            card.appendChild(details);
          }
        }
        grokFrag.appendChild(card);
      });
    }
    els.diagGrokContainer.replaceChildren(grokFrag);
  }

  // Wire UI Events
  els.presetSelect.addEventListener("change", function () {
    const idx = parseInt(els.presetSelect.value, 10);
    if (!isNaN(idx) && state.presets[idx]) {
      loadPreset(state.presets[idx]);
    }
  });

  els.profileBtns.forEach(function (btn) {
    btn.addEventListener("click", function () {
      setProfile(btn.getAttribute("data-profile"));
      void runCheck(false);
    });
  });

  els.abiBtns.forEach(function (btn) {
    btn.addEventListener("click", function () {
      setWave1(btn.getAttribute("data-abi") === "wave1");
      void runCheck(false);
    });
  });

  els.tabBtns.forEach(function (btn) {
    btn.addEventListener("click", function () {
      switchTab(btn.getAttribute("data-tab"));
    });
  });

  els.bcViewBtns.forEach(function (btn) {
    btn.addEventListener("click", function () {
      setBytecodeView(btn.getAttribute("data-bc-view"));
    });
  });

  els.btnCheck.addEventListener("click", function () { void runCheck(true); });
  els.btnCheckInline.addEventListener("click", function () { void runCheck(true); });
  els.btnRun.addEventListener("click", function () { void runExecute(); });
  els.btnRunInline.addEventListener("click", function () { void runExecute(); });

  els.btnFormatJson.addEventListener("click", function () {
    const res = validateInputJSON();
    if (res.ok) {
      els.inputEditor.value = JSON.stringify(res.value, null, 2);
    }
  });

  els.btnTheme.addEventListener("click", function () {
    const cur = document.documentElement.getAttribute("data-theme") || "dark";
    applyTheme(cur === "dark" ? "light" : "dark");
  });

  els.scriptEditor.addEventListener("input", function () {
    state.activeTraceLine = -1;
    renderGutterAndHighlights();
    updateCursorStatus();
  });
  els.scriptEditor.addEventListener("scroll", syncEditorScroll);
  els.scriptEditor.addEventListener("click", updateCursorStatus);
  els.scriptEditor.addEventListener("keyup", updateCursorStatus);

  els.scriptEditor.addEventListener("keydown", function (ev) {
    if (ev.key === "Tab") {
      ev.preventDefault();
      const start = els.scriptEditor.selectionStart;
      const end = els.scriptEditor.selectionEnd;
      const val = els.scriptEditor.value;
      els.scriptEditor.value = val.slice(0, start) + "    " + val.slice(end);
      els.scriptEditor.setSelectionRange(start + 4, start + 4);
      renderGutterAndHighlights();
      updateCursorStatus();
    }
  });

  els.inputEditor.addEventListener("input", validateInputJSON);

  // Trace transport events
  els.traceFirst.addEventListener("click", function () { stopPlayback(); selectTraceStep(0, true); });
  els.tracePrev.addEventListener("click", function () { stopPlayback(); selectTraceStep(state.selectedStepIdx - 1, true); });
  els.traceNext.addEventListener("click", function () { stopPlayback(); selectTraceStep(state.selectedStepIdx + 1, true); });
  els.traceLast.addEventListener("click", function () { stopPlayback(); selectTraceStep(state.traceSteps.length - 1, true); });
  els.traceScrubber.addEventListener("input", function () {
    stopPlayback();
    selectTraceStep(parseInt(els.traceScrubber.value, 10) || 0, true);
  });

  els.tracePlay.addEventListener("click", function () {
    if (state.traceSteps.length === 0) return;
    if (state.playTimer !== null) {
      stopPlayback();
      return;
    }
    if (state.selectedStepIdx >= state.traceSteps.length - 1) {
      selectTraceStep(0, true);
    }
    const intervalMs = parseInt(els.traceSpeed.value, 10) || 400;
    els.tracePlay.textContent = "Pause";
    state.playTimer = setInterval(function () {
      if (state.selectedStepIdx >= state.traceSteps.length - 1) {
        stopPlayback();
        return;
      }
      selectTraceStep(state.selectedStepIdx + 1, true);
    }, intervalMs);
  });

  document.addEventListener("keydown", function (ev) {
    if ((ev.metaKey || ev.ctrlKey) && ev.key === "Enter") {
      ev.preventDefault();
      void runExecute();
    } else if ((ev.metaKey || ev.ctrlKey) && ev.shiftKey && ev.key.toLowerCase() === "c") {
      ev.preventDefault();
      void runCheck(true);
    }
  });

  initTheme();
  void fetchPresets();
})();
