"use strict";

// Native OpenCode Desktop (v2.2+) GUI plugin for Karpat Agent Computer.
// Renders the live Linux desktop directly as native DOM inside OpenCode Desktop
// (NO iframe -> zero white-screen CSP/mixed-content issues, native dark styling,
// direct mouse/keyboard/Ctrl+V image & text paste, ultra-minimal chrome).
const gui = require("@opencode/plugin/gui");

const Plugin = gui.Plugin;
const Panel = gui.Panel;
const Command = gui.Command;
const TitlebarItem = gui.TitlebarItem;

const KARPAT_ICON_SVG =
  '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none">' +
  '<path d="M18.6 10.6a4.4 4.4 0 0 0-8.4-1.5A3.6 3.6 0 0 0 5.5 12.5a3.5 3.5 0 0 0 .5 6.9h12.2a3.8 3.8 0 0 0 .4-8.8Z" ' +
  'stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/>' +
  '<circle cx="12" cy="14.5" r="1.4" fill="currentColor"/>' +
  "</svg>";

function createNativeComputerView(baseURL, token, onCloseOptional) {
  const root = document.createElement("div");
  root.style.cssText =
    "display:flex;flex-direction:column;width:100%;height:100%;min-height:0;" +
    "background:#0c0d10;color:#eef0f4;position:relative;overflow:hidden;" +
    "font:12px/1.4 -apple-system,BlinkMacSystemFont,Inter,sans-serif;user-select:none;";

  function authHeaders(extra) {
    const h = Object.assign({}, extra || {});
    if (token) h["X-Karpat-Token"] = token;
    return h;
  }
  function withTok(path) {
    const u = baseURL + path;
    if (!token) return u;
    return u + (u.includes("?") ? "&" : "?") + "t=" + encodeURIComponent(token);
  }
  async function api(path, method, body) {
    const opts = { method: method || "GET", headers: authHeaders() };
    if (body !== undefined) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    }
    const r = await fetch(baseURL + path, opts);
    return r.json();
  }

  // Whisper-thin control strip (30px): no duplicate online dot, no "Desktop", no "13 MB" clutter.
  // The OpenCode tab above already shows "● Computer".
  const bar = document.createElement("div");
  bar.style.cssText =
    "height:30px;padding:0 8px;display:flex;align-items:center;justify-content:space-between;gap:8px;" +
    "background:#101216;border-bottom:1px solid rgba(255,255,255,0.06);flex-shrink:0;";

  const left = document.createElement("div");
  left.style.cssText = "display:flex;align-items:center;gap:6px;min-width:0;";
  const meta = document.createElement("span");
  meta.textContent = "";
  meta.style.cssText = "font-size:11px;color:#8e95a3;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;";
  left.appendChild(meta);

  const right = document.createElement("div");
  right.style.cssText = "display:flex;align-items:center;gap:5px;flex-shrink:0;";

  function mkBtn(html, title) {
    const b = document.createElement("button");
    b.type = "button";
    b.title = title;
    b.innerHTML = html;
    b.style.cssText =
      "display:inline-flex;align-items:center;gap:5px;height:24px;padding:0 8px;border-radius:6px;" +
      "border:1px solid rgba(255,255,255,0.08);background:rgba(255,255,255,0.04);color:#d7dbe3;" +
      "font:500 11.5px/1 -apple-system,Inter,sans-serif;cursor:pointer;transition:background .12s,border-color .12s;";
    b.onmouseenter = function () { b.style.background = "rgba(255,255,255,0.1)"; };
    b.onmouseleave = function () { b.style.background = "rgba(255,255,255,0.04)"; };
    return b;
  }

  const teachBtn = mkBtn(
    '<span style="width:6px;height:6px;border-radius:50%;background:#ef4444;display:inline-block;"></span><span>Teach</span>',
    "Record a reusable skill by demonstrating on screen"
  );
  const capBtn = mkBtn(
    '<svg width="13" height="13" viewBox="0 0 16 16" fill="none"><path d="M2.5 5.5A1.5 1.5 0 0 1 4 4h1.3l.9-1.2h3.6l.9 1.2H12a1.5 1.5 0 0 1 1.5 1.5v6A1.5 1.5 0 0 1 12 13H4a1.5 1.5 0 0 1-1.5-1.5v-6Z" stroke="currentColor" stroke-width="1.4"/><circle cx="8" cy="8.5" r="2.1" stroke="currentColor" stroke-width="1.4"/></svg>',
    "Save screenshot to Files"
  );
  const pauseBtn = mkBtn(
    '<svg width="12" height="12" viewBox="0 0 16 16" fill="none"><rect x="4" y="3" width="2.5" height="10" rx="1" fill="currentColor"/><rect x="9.5" y="3" width="2.5" height="10" rx="1" fill="currentColor"/></svg>',
    "Pause or resume agent (clicking/typing on screen always works directly)"
  );

  right.appendChild(teachBtn);
  right.appendChild(capBtn);
  right.appendChild(pauseBtn);
  if (typeof onCloseOptional === "function") {
    const closeBtn = mkBtn("×", "Hide Karpat Computer (Ctrl+Alt+K)");
    closeBtn.style.fontSize = "14px";
    closeBtn.onclick = onCloseOptional;
    right.appendChild(closeBtn);
  }
  bar.appendChild(left);
  bar.appendChild(right);

  // Full-bleed edge-to-edge live computer stage (zero inner padding/bezel fold)
  const stage = document.createElement("div");
  stage.tabIndex = 0;
  stage.style.cssText =
    "flex:1;min-height:0;display:flex;align-items:center;justify-content:center;" +
    "background:#090a0d;position:relative;outline:none;overflow:hidden;padding:0;";

  const wrap = document.createElement("div");
  wrap.style.cssText =
    "position:relative;display:flex;align-items:center;justify-content:center;" +
    "max-width:100%;max-height:100%;overflow:hidden;";

  const img = document.createElement("img");
  img.alt = "Karpat Computer";
  img.draggable = false;
  img.style.cssText =
    "display:block;max-width:100%;max-height:100%;width:auto;height:auto;" +
    "background:#0c0d10;cursor:default;user-select:none;";

  const dropOv = document.createElement("div");
  dropOv.style.cssText =
    "display:none;position:absolute;inset:6px;z-index:8;border-radius:8px;" +
    "border:1.5px dashed rgba(255,255,255,0.35);background:rgba(12,14,18,0.86);" +
    "backdrop-filter:blur(6px);align-items:center;justify-content:center;flex-direction:column;gap:4px;" +
    "color:#fff;font-weight:600;font-size:13px;";
  dropOv.innerHTML = 'Drop image to paste into computer<span style="font-size:11px;font-weight:400;color:#9aa2b1;">Click screen + Ctrl+V also pastes text or images</span>';

  const toastEl = document.createElement("div");
  toastEl.style.cssText =
    "position:absolute;bottom:14px;left:50%;transform:translateX(-50%) translateY(8px);" +
    "background:rgba(241,243,247,0.96);color:#0e1015;padding:5px 12px;border-radius:999px;" +
    "font-size:11.5px;font-weight:500;opacity:0;pointer-events:none;transition:opacity .15s,transform .15s;z-index:20;";
  let toastTimer = null;
  function showToast(msg) {
    toastEl.textContent = msg;
    toastEl.style.opacity = "1";
    toastEl.style.transform = "translateX(-50%) translateY(0)";
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () {
      toastEl.style.opacity = "0";
      toastEl.style.transform = "translateX(-50%) translateY(8px)";
    }, 2000);
  }

  wrap.appendChild(img);
  wrap.appendChild(dropOv);
  stage.appendChild(wrap);
  stage.appendChild(toastEl);
  root.appendChild(bar);
  root.appendChild(stage);

  // Fit live image edge-to-edge into the stage while preserving native 1440x900 aspect
  let vw = 1440, vh = 900, teaching = false, humanHeld = false;
  function fit() {
    const sw = Math.max(80, stage.clientWidth);
    const sh = Math.max(60, stage.clientHeight);
    img.style.maxWidth = sw + "px";
    img.style.maxHeight = sh + "px";
  }
  const ro = typeof ResizeObserver !== "undefined" ? new ResizeObserver(fit) : null;
  if (ro) ro.observe(stage);

  // Instant first paint (/frame.jpg) -> live 20fps MJPEG stream (/stream)
  let alive = true;
  let retryTimer = null;
  function connectStream() {
    if (!alive) return;
    img.onload = function () {
      meta.textContent = "";
      fit();
      if (img.src.indexOf("/frame.jpg") !== -1) {
        img.onload = function () { meta.textContent = ""; };
        img.src = withTok("/stream?r=" + Date.now());
      }
    };
    img.onerror = function () {
      meta.textContent = "Reconnecting…";
      clearTimeout(retryTimer);
      retryTimer = setTimeout(connectStream, 1800);
    };
    img.src = withTok("/frame.jpg?r=" + Date.now());
  }
  connectStream();

  // Lightweight state sync
  async function pollState() {
    if (!alive) return;
    try {
      const d = await api("/log");
      if (!d || !d.ok) return;
      if (d.vw && d.vh) { vw = d.vw; vh = d.vh; }
      meta.textContent = "";
      humanHeld = !!d.held;
      teaching = !!(d.recording && d.recording.active);
      teachBtn.innerHTML = teaching
        ? '<span style="width:6px;height:6px;border-radius:50%;background:#ef4444;display:inline-block;"></span><span>Stop &amp; save</span>'
        : '<span style="width:6px;height:6px;border-radius:50%;background:#ef4444;display:inline-block;"></span><span>Teach</span>';
      wrap.style.outline = teaching ? "2px solid rgba(239,68,68,0.75)" : "none";
      pauseBtn.style.color = humanHeld ? "#4ade80" : "#d7dbe3";
    } catch (_) {}
  }
  pollState();
  const pollInt = setInterval(pollState, 3000);

  // Ordered, merged low-latency input queue
  const inputQ = [];
  let inputBusy = false;
  function sendInput(ev) {
    const last = inputQ[inputQ.length - 1];
    if (last && last.kind === ev.kind) {
      if (ev.kind === "mousemove") { inputQ[inputQ.length - 1] = ev; return; }
      if (ev.kind === "wheel") {
        last.deltaX += ev.deltaX; last.deltaY += ev.deltaY; last.x = ev.x; last.y = ev.y;
        return;
      }
      if (ev.kind === "type" && last.text.length + ev.text.length <= 64) { last.text += ev.text; return; }
    }
    inputQ.push(ev);
    pumpInput();
  }
  async function pumpInput() {
    if (inputBusy) return;
    inputBusy = true;
    try {
      while (inputQ.length && alive) {
        const batch = inputQ.splice(0, 64);
        try {
          await fetch(baseURL + "/input", {
            method: "POST",
            headers: authHeaders({ "Content-Type": "application/json" }),
            body: JSON.stringify(batch.length === 1 ? batch[0] : batch),
          });
        } catch (_) {}
      }
    } finally {
      inputBusy = false;
    }
  }

  function toXY(e) {
    const r = img.getBoundingClientRect();
    if (!r.width || !r.height) return { x: 0, y: 0 };
    return {
      x: Math.max(0, Math.min(vw - 1, (e.clientX - r.left) * (vw / r.width))),
      y: Math.max(0, Math.min(vh - 1, (e.clientY - r.top) * (vh / r.height))),
    };
  }
  const btnName = function (b) { return b === 2 ? "right" : (b === 1 ? "middle" : "left"); };
  let lastMoveTs = 0, downActive = false, downBtn = "left", lastPt = { x: 0, y: 0 };

  function onWinMove(e) {
    if (!downActive && e.target !== img) return;
    const now = performance.now();
    if (now - lastMoveTs < 16) return;
    lastMoveTs = now;
    lastPt = toXY(e);
    sendInput({ kind: "mousemove", x: lastPt.x, y: lastPt.y });
  }
  function onWinUp(e) {
    if (!downActive) return;
    downActive = false;
    const p = toXY(e);
    sendInput({ kind: "mouseup", x: p.x, y: p.y, button: btnName(e.button) });
  }
  function onWinBlur() {
    if (!downActive) return;
    downActive = false;
    sendInput({ kind: "mouseup", x: lastPt.x, y: lastPt.y, button: downBtn });
  }
  window.addEventListener("mousemove", onWinMove);
  window.addEventListener("mouseup", onWinUp);
  window.addEventListener("blur", onWinBlur);

  img.addEventListener("mousedown", function (e) {
    e.preventDefault();
    stage.focus();
    downActive = true;
    downBtn = btnName(e.button);
    lastPt = toXY(e);
    sendInput({ kind: "mousedown", x: lastPt.x, y: lastPt.y, button: downBtn });
  });
  img.addEventListener("contextmenu", function (e) { e.preventDefault(); });
  img.addEventListener("wheel", function (e) {
    e.preventDefault();
    const p = toXY(e);
    sendInput({ kind: "wheel", x: p.x, y: p.y, deltaX: e.deltaX, deltaY: e.deltaY });
  }, { passive: false });

  // Direct keyboard + Ctrl+V (text or image paste!) when screen is focused
  async function sendImageBlob(blob) {
    const buf = await blob.arrayBuffer();
    const bytes = new Uint8Array(buf);
    let bin = "";
    for (let i = 0; i < bytes.length; i += 8192) {
      bin += String.fromCharCode.apply(null, bytes.subarray(i, i + 8192));
    }
    const mime = blob.type || "image/png";
    const ext = mime.split("/")[1] || "png";
    const res = await api("/input/paste-image", "POST", {
      filename: blob.name || ("pasted-" + Date.now() + "." + ext),
      mime: mime,
      data_b64: btoa(bin),
    });
    showToast(res && res.ok ? "Image pasted" : "Image paste failed");
  }

  stage.addEventListener("keydown", function (e) {
    if (e.key === "Shift" || e.key === "Control" || e.key === "Alt" || e.key === "Meta") return;
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "v") return; // handled by native paste event!
    e.preventDefault();
    if (e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) {
      sendInput({ kind: "type", text: e.key });
      return;
    }
    const parts = [];
    if (e.ctrlKey) parts.push("Control");
    if (e.altKey) parts.push("Alt");
    if (e.shiftKey && e.key.length > 1) parts.push("Shift");
    if (e.metaKey) parts.push("Meta");
    parts.push(e.key);
    sendInput({ kind: "key", key: parts.join("+") });
  });

  stage.addEventListener("paste", async function (e) {
    e.preventDefault();
    const cd = e.clipboardData;
    if (!cd) return;
    if (cd.items) {
      for (let i = 0; i < cd.items.length; i++) {
        if (cd.items[i].type && cd.items[i].type.startsWith("image/")) {
          const f = cd.items[i].getAsFile();
          if (f) { await sendImageBlob(f); return; }
        }
      }
    }
    const text = cd.getData("text/plain");
    if (text) {
      sendInput({ kind: "paste", text: text });
      showToast("Pasted text");
    }
  });

  stage.addEventListener("dragover", function (e) { e.preventDefault(); dropOv.style.display = "flex"; });
  stage.addEventListener("dragleave", function (e) { if (!stage.contains(e.relatedTarget)) dropOv.style.display = "none"; });
  stage.addEventListener("drop", async function (e) {
    e.preventDefault();
    dropOv.style.display = "none";
    const f = e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0];
    if (f && f.type.startsWith("image/")) await sendImageBlob(f);
  });

  // Minimal toolbar actions
  capBtn.onclick = async function () {
    await api("/cmd", "POST", { cmd: "shot" });
    showToast("Screenshot saved to Files");
  };
  pauseBtn.onclick = async function () {
    await api("/cmd", "POST", { cmd: humanHeld ? "handback" : "takeover" });
    pollState();
    showToast(humanHeld ? "Agent resumed" : "Agent paused");
  };
  teachBtn.onclick = async function () {
    if (!teaching) {
      await api("/teach/start", "POST", {});
      pollState();
      showToast("Recording skill — act on the desktop");
    } else {
      const name = "Skill " + new Date().toLocaleTimeString();
      const res = await api("/teach/stop", "POST", { name: name, description: "Recorded from OpenCode Computer panel" });
      pollState();
      showToast(res && res.ok ? "Skill saved" : "Recording stopped");
    }
  };

  root._cleanup = function () {
    alive = false;
    clearInterval(pollInt);
    clearTimeout(retryTimer);
    clearTimeout(toastTimer);
    if (ro) ro.disconnect();
    window.removeEventListener("mousemove", onWinMove);
    window.removeEventListener("mouseup", onWinUp);
    window.removeEventListener("blur", onWinBlur);
    img.src = "";
  };
  return root;
}

function createDockOverlay(baseURL, token) {
  const HOST_ID = "karpat-computer-opencode-dock";
  const old = document.getElementById(HOST_ID);
  if (old) {
    if (old._view && old._view._cleanup) old._view._cleanup();
    old.remove();
  }

  let open = false;
  let widthPx = Math.min(920, Math.max(540, Math.round(window.innerWidth * 0.54)));

  const wrap = document.createElement("div");
  wrap.id = HOST_ID;
  wrap.style.cssText =
    "display:none;position:fixed;top:38px;right:0;bottom:0;z-index:9500;" +
    "width:" + widthPx + "px;max-width:92vw;min-width:380px;" +
    "background:#0c0d10;border-left:1px solid rgba(255,255,255,0.1);" +
    "box-shadow:-18px 0 48px rgba(0,0,0,0.6);flex-direction:column;";

  const handle = document.createElement("div");
  handle.title = "Drag to resize";
  handle.style.cssText = "position:absolute;left:-4px;top:0;bottom:0;width:8px;cursor:ew-resize;z-index:10;";
  let dragging = false;
  handle.addEventListener("mousedown", function (e) {
    e.preventDefault();
    dragging = true;
    document.body.style.cursor = "ew-resize";
  });
  window.addEventListener("mousemove", function (e) {
    if (!dragging) return;
    widthPx = Math.min(Math.round(window.innerWidth * 0.92), Math.max(380, window.innerWidth - e.clientX));
    wrap.style.width = widthPx + "px";
  });
  window.addEventListener("mouseup", function () {
    if (!dragging) return;
    dragging = false;
    document.body.style.cursor = "";
  });
  wrap.appendChild(handle);

  function setOpen(next) {
    open = !!next;
    if (open && !wrap._view) {
      wrap._view = createNativeComputerView(baseURL, token, function () { setOpen(false); });
      wrap.appendChild(wrap._view);
    } else if (!open && wrap._view) {
      if (wrap._view._cleanup) wrap._view._cleanup();
      wrap._view.remove();
      wrap._view = null;
    }
    wrap.style.display = open ? "flex" : "none";
  }

  document.body.appendChild(wrap);
  return {
    isOpen: function () { return open; },
    setOpen: setOpen,
    destroy: function () { setOpen(false); wrap.remove(); },
  };
}

function startDialogWatcher(ctx, baseURL, token) {
  let stopped = false;
  const activeForms = new Map(); // dlgId -> { cancel() }

  function authHeaders(extra) {
    const h = Object.assign({}, extra || {});
    if (token) h["X-Karpat-Token"] = token;
    return h;
  }

  function showToast(title, desc) {
    try {
      if (ctx && ctx.toast && typeof ctx.toast.show === "function") {
        ctx.toast.show({ variant: "success", title: title, description: desc || "" });
      }
    } catch (_) {}
  }

  function isLive(s) {
    if (!s || !s.id || !s.server || !s.server.id) return false;
    try { if (s.pending) return false; } catch (_) {}
    if (typeof s.key === "string" && s.key.indexOf("draft") !== -1) return false;
    return true;
  }

  function getActiveSessionAndClient() {
    try {
      let s = ctx.sessions && typeof ctx.sessions.current === "function" ? ctx.sessions.current() : null;
      if (!isLive(s) && ctx.sessions && typeof ctx.sessions.list === "function") {
        const list = ctx.sessions.list();
        if (Array.isArray(list)) {
          s = list.find(isLive) || null;
        }
      }
      if (!isLive(s)) return null;
      const srv = ctx.servers && typeof ctx.servers.get === "function" ? ctx.servers.get(s.server.id) : null;
      const client = srv && srv.client;
      if (!client || !client.session || !client.session.form) return null;
      return { session: s, client: client };
    } catch (_) {
      return null;
    }
  }

  function mapToOpenCodeFormFields(req) {
    const out = [];
    const passwordTitles = [];
    const fields = Array.isArray(req.fields) ? req.fields : [];

    fields.forEach(function (f) {
      const key = String(f.name || "").trim();
      if (!key) return;
      const title = String(f.label || key);
      if (f.type === "checkbox") {
        out.push({
          key: key,
          type: "boolean",
          title: title,
          default: f.default === "true" || f.default === "1",
        });
      } else if (f.type === "select" && Array.isArray(f.options) && f.options.length > 0) {
        out.push({
          key: key,
          type: "string",
          title: title,
          options: f.options.map(function (o) { return { value: String(o), label: String(o) }; }),
          default: f.default || undefined,
          required: !!f.required,
        });
      } else {
        if (f.type === "password") passwordTitles.push(title);
        out.push({
          key: key,
          type: "string",
          title: title,
          placeholder: f.placeholder || undefined,
          default: f.default || undefined,
          required: !!f.required,
        });
      }
    });

    if (Array.isArray(req.actions) && req.actions.length > 0) {
      const nonDismiss = req.actions.filter(function (a) {
        const low = String(a || "").trim().toLowerCase();
        return low && low !== "cancel" && low !== "skip" && low !== "dismiss" && low !== "close";
      });
      if (fields.length === 0) {
        out.push({
          key: "__action",
          type: "string",
          title: "Choose an option",
          options: req.actions.map(function (a) { return { value: String(a), label: String(a) }; }),
          default: String(req.actions[0]),
          required: true,
        });
      } else if (nonDismiss.length >= 2) {
        out.push({
          key: "__action",
          type: "string",
          title: "Action",
          options: nonDismiss.map(function (a) { return { value: String(a), label: String(a) }; }),
          default: String(nonDismiss[0]),
          required: true,
        });
      }
    }

    if (out.length === 0) {
      out.push({
        key: "confirm",
        type: "boolean",
        title: req.submit_label || "Confirm",
        default: true,
      });
    }
    return { fields: out, passwordTitles: passwordTitles };
  }

  function maskNativePasswordInputs(titles) {
    if (!titles || !titles.length) return function () {};
    function apply() {
      titles.forEach(function (t) {
        const inputs = document.querySelectorAll('[data-component="session-elicitation-dock"] input, [data-component="dock-prompt"] input');
        inputs.forEach(function (inp) {
          if (inp.getAttribute("aria-label") === t && inp.type !== "password") {
            inp.type = "password";
            inp.autocomplete = "off";
          }
        });
      });
    }
    apply();
    const obs = typeof MutationObserver !== "undefined" ? new MutationObserver(apply) : null;
    if (obs) obs.observe(document.body, { childList: true, subtree: true });
    const iv = setInterval(apply, 150);
    return function stopMask() {
      clearInterval(iv);
      if (obs) obs.disconnect();
    };
  }

  async function presentViaNativeOpenCodeForm(req) {
    const target = getActiveSessionAndClient();
    if (!target) return false;
    const session = target.session;
    const client = target.client;
    const mapped = mapToOpenCodeFormFields(req);
    const isVault = req.kind === "vault" || !!req.save_to_vault;
    const msg = req.description || (isVault ? "Credentials are encrypted directly into your VPS Vault (AES-256). The AI never sees your password." : undefined);

    let created;
    try {
      created = await client.session.form.create({
        sessionID: session.id,
        title: req.title || "Karpat Computer",
        metadata: {
          kind: "mcp-elicitation",
          message: msg,
        },
        fields: mapped.fields,
      });
    } catch (_) {
      return false;
    }

    const formID = created && created.id;
    if (!formID) return false;

    let done = false;
    const stopMask = maskNativePasswordInputs(mapped.passwordTitles);

    function finishLocal() {
      if (done) return;
      done = true;
      clearInterval(watchTimer);
      stopMask();
      activeForms.delete(req.id);
    }

    const watchTimer = setInterval(async function () {
      if (done || stopped) return;
      try {
        const detail = await client.session.form.get({ sessionID: session.id, formID: formID });
        const st = detail && detail.state;
        if (!st || st.status === "pending") return;

        finishLocal();
        if (st.status === "answered") {
          const rawAns = st.answer || {};
          const values = {};
          let action = "submit";
          Object.keys(rawAns).forEach(function (k) {
            if (k === "__action") {
              action = String(rawAns[k]);
              return;
            }
            const v = rawAns[k];
            values[k] = Array.isArray(v) ? v.join(", ") : String(v == null ? "" : v);
          });
          const resp = await fetch(baseURL + "/dialogs/" + encodeURIComponent(req.id) + "/resolve", {
            method: "POST",
            headers: authHeaders({ "Content-Type": "application/json" }),
            body: JSON.stringify({ action: action, values: values }),
          });
          const j = await resp.json().catch(function () { return {}; });
          if (j && j.saved_to_vault) {
            showToast("Saved encrypted to VPS Vault", req.domain || req.label || "");
          }
        } else {
          await fetch(baseURL + "/dialogs/" + encodeURIComponent(req.id) + "/cancel", {
            method: "POST",
            headers: authHeaders({ "Content-Type": "application/json" }),
            body: "{}",
          });
        }
      } catch (_) {}
    }, 250);

    activeForms.set(req.id, {
      cancel: function () {
        if (done) return;
        finishLocal();
        try {
          client.session.form.cancel({ sessionID: session.id, formID: formID });
        } catch (_) {}
      },
    });
    return true;
  }

  async function presentApprovalViaNativeForm(apr) {
    const target = getActiveSessionAndClient();
    if (!target) return false;
    const session = target.session;
    const client = target.client;
    const keyID = "apr:" + apr.id;

    let created;
    try {
      created = await client.session.form.create({
        sessionID: session.id,
        title: "Approve sensitive action — " + (apr.cmd || "action"),
        metadata: {
          kind: "mcp-elicitation",
          message: (apr.reason || "Action requires approval") + (apr.target ? "\nTarget: " + apr.target : ""),
        },
        fields: [
          {
            key: "decision",
            type: "string",
            title: "Decision",
            options: [
              { value: "approve", label: "Approve once" },
              { value: "always_allow", label: "Always allow on this site" },
              { value: "deny", label: "Deny" },
            ],
            default: "approve",
            required: true,
          },
        ],
      });
    } catch (_) {
      return false;
    }

    const formID = created && created.id;
    if (!formID) return false;
    let done = false;

    function finishLocal() {
      if (done) return;
      done = true;
      clearInterval(watchTimer);
      activeForms.delete(keyID);
    }

    const watchTimer = setInterval(async function () {
      if (done || stopped) return;
      try {
        const detail = await client.session.form.get({ sessionID: session.id, formID: formID });
        const st = detail && detail.state;
        if (!st || st.status === "pending") return;
        finishLocal();
        const decision = st.status === "answered" && st.answer && st.answer.decision
          ? String(st.answer.decision)
          : "deny";
        await fetch(baseURL + "/approvals/" + encodeURIComponent(apr.id), {
          method: "POST",
          headers: authHeaders({ "Content-Type": "application/json" }),
          body: JSON.stringify({ decision: decision }),
        });
      } catch (_) {}
    }, 250);

    activeForms.set(keyID, {
      cancel: function () {
        if (done) return;
        finishLocal();
        try { client.session.form.cancel({ sessionID: session.id, formID: formID }); } catch (_) {}
      },
    });
    return true;
  }

  async function syncPending() {
    if (stopped) return;
    try {
      const [rDlg, rPol] = await Promise.all([
        fetch(baseURL + "/dialogs", { headers: authHeaders() }),
        fetch(baseURL + "/policy", { headers: authHeaders() }),
      ]);
      const jDlg = await rDlg.json().catch(function () { return {}; });
      const jPol = await rPol.json().catch(function () { return {}; });
      const activeIDs = new Set();

      if (jDlg && jDlg.ok && Array.isArray(jDlg.dialogs)) {
        for (let i = 0; i < jDlg.dialogs.length; i++) {
          const d = jDlg.dialogs[i];
          activeIDs.add(d.id);
          if (!activeForms.has(d.id)) {
            activeForms.set(d.id, { cancel: function () {} });
            const ok = await presentViaNativeOpenCodeForm(d);
            if (!ok) activeForms.delete(d.id);
          }
        }
      }
      if (jPol && jPol.ok && Array.isArray(jPol.pending)) {
        for (let i = 0; i < jPol.pending.length; i++) {
          const a = jPol.pending[i];
          const k = "apr:" + a.id;
          activeIDs.add(k);
          if (!activeForms.has(k)) {
            activeForms.set(k, { cancel: function () {} });
            const ok = await presentApprovalViaNativeForm(a);
            if (!ok) activeForms.delete(k);
          }
        }
      }
      activeForms.forEach(function (handle, id) {
        if (!activeIDs.has(id)) {
          handle.cancel();
          activeForms.delete(id);
        }
      });
    } catch (_) {}
  }

  // Real-time SSE listener (instant native OpenCode form creation) + 2s safety poll
  let es = null;
  function connectSSE() {
    if (stopped || typeof EventSource === "undefined") return;
    try {
      const u = baseURL + "/events" + (token ? "?t=" + encodeURIComponent(token) : "");
      es = new EventSource(u);
      es.onmessage = function (ev) {
        try {
          const data = JSON.parse(ev.data);
          if (data && (data.cmd === "dialog.open" || data.cmd === "dialog.closed" || data.cmd === "approval.pending" || (typeof data.cmd === "string" && data.cmd.indexOf("approval.") === 0))) {
            syncPending();
          }
        } catch (_) {}
      };
      es.onerror = function () {
        if (es) { try { es.close(); } catch (_) {} es = null; }
        if (!stopped) setTimeout(connectSSE, 3000);
      };
    } catch (_) {}
  }

  syncPending();
  connectSSE();
  const poll = setInterval(syncPending, 2000);

  return function destroy() {
    stopped = true;
    clearInterval(poll);
    if (es) { try { es.close(); } catch (_) {} }
    activeForms.forEach(function (h) { h.cancel(); });
    activeForms.clear();
  };
}

module.exports = Plugin.define({
  icons: {
    computer: KARPAT_ICON_SVG,
  },
  i18n: {
    en: {
      "panel.title": "Computer",
      "titlebar.label": "Computer",
      "titlebar.title": "Toggle Karpat Computer live desktop (Ctrl+Alt+K)",
      "command.title": "Toggle Karpat Computer",
      "command.description": "Open or hide the live Karpat VPS computer right inside OpenCode",
    },
  },
  setup(ctx) {
    const opts = (ctx && ctx.options) || {};
    const baseURL = String(opts.url || "http://127.0.0.1:7700").replace(/\/+$/, "");
    const token = String(opts.token || "").trim();
    const panelKey = ctx.id + ":main";
    const iconName = (ctx.icons && ctx.icons.computer) || "layout-right";

    const dockOverlay = createDockOverlay(baseURL, token);
    const stopDialogs = startDialogWatcher(ctx, baseURL, token);
    if (ctx.signal && typeof ctx.signal.addEventListener === "function") {
      ctx.signal.addEventListener("abort", function () {
        stopDialogs();
        dockOverlay.destroy();
      });
    }

    function currentSession() {
      try {
        if (ctx.sessions && typeof ctx.sessions.current === "function") {
          return ctx.sessions.current() || null;
        }
      } catch (_) {}
      return null;
    }

    function isLiveSession(s) {
      if (!s || !s.id || !s.location) return false;
      try { if (s.pending) return false; } catch (_) {}
      if (typeof s.key === "string" && s.key.indexOf("draft") !== -1) return false;
      return true;
    }

    function togglePanel() {
      if (dockOverlay.isOpen()) {
        dockOverlay.setOpen(false);
        return;
      }
      const s = currentSession();
      if (isLiveSession(s) && ctx.layout && (typeof ctx.layout.ready !== "function" || ctx.layout.ready())) {
        try {
          const st = typeof ctx.layout.state === "function" ? ctx.layout.state(panelKey, s) : "closed";
          if (st === "visible") {
            if (typeof ctx.layout.hide === "function") { ctx.layout.hide(panelKey, s); return; }
            if (ctx.layout.side && typeof ctx.layout.side.toggle === "function") { ctx.layout.side.toggle(s); return; }
          }
          if (typeof ctx.layout.open === "function") {
            ctx.layout.open(panelKey, s, { tab: "select" });
          } else if (typeof ctx.layout.toggle === "function") {
            ctx.layout.toggle(panelKey, s);
          }
          setTimeout(function () {
            try {
              const vis = typeof ctx.layout.state === "function" && ctx.layout.state(panelKey, s) === "visible";
              if (!vis) dockOverlay.setOpen(true);
            } catch (_) {
              dockOverlay.setOpen(true);
            }
          }, 120);
          return;
        } catch (_) {}
      }
      dockOverlay.setOpen(true);
    }

    const tabItem = {
      id: "main",
      get title() { return "Computer"; },
      draggable: false,
      label() {
        const el = document.createElement("span");
        el.style.cssText = "display:inline-flex;align-items:center;gap:6px;white-space:nowrap;";
        const dot = document.createElement("span");
        dot.style.cssText = "width:6px;height:6px;border-radius:50%;background:#22c55e;flex-shrink:0;";
        const txt = document.createElement("span");
        txt.textContent = "Computer";
        el.appendChild(dot);
        el.appendChild(txt);
        return el;
      },
    };

    if (Panel && typeof ctx.add === "function") {
      ctx.add(Panel, {
        id: "main",
        region: "side",
        width: 760,
        mobile: { title: "Computer", order: 35, kind: "menu", icon: iconName },
        list(args) {
          if (args && Array.isArray(args.open) && args.open.includes("main")) return [tabItem];
          return [];
        },
        closed() { return { icon: iconName }; },
        render() {
          return createNativeComputerView(baseURL, token);
        },
      });
    }

    if (TitlebarItem && typeof ctx.add === "function") {
      ctx.add(TitlebarItem, function () {
        return {
          id: "computer",
          label: "Computer",
          title: "Toggle Karpat Computer live desktop (Ctrl+Alt+K)",
          icon: iconName,
          run: togglePanel,
        };
      });
    }

    if (Command && typeof ctx.add === "function") {
      ctx.add(Command, function () {
        return {
          id: "toggle",
          title: "Toggle Karpat Computer",
          description: "Open or hide the live Karpat VPS computer panel",
          group: "View",
          slash: { name: "computer" },
          bind: "ctrl+alt+k",
          editable: true,
          enabled: true,
          run: togglePanel,
        };
      });
    }
  },
});
