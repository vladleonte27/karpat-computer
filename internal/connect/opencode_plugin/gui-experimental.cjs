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

  // Inject smooth keyframes once for live agent cursor, double ripple, scan beam, scroll & keycap overlays.
  if (!document.getElementById("kc-agent-vis-style-v2")) {
    const st = document.createElement("style");
    st.id = "kc-agent-vis-style-v2";
    st.textContent =
      "@keyframes kcRipple{0%{transform:translate(-50%,-50%) scale(.25);opacity:.98}100%{transform:translate(-50%,-50%) scale(2.9);opacity:0}}" +
      "@keyframes kcImpact{0%{transform:translate(-50%,-50%) scale(.6);opacity:1}100%{transform:translate(-50%,-50%) scale(1.6);opacity:0}}" +
      "@keyframes kcPulseDot{0%,100%{opacity:1;transform:scale(1)}50%{opacity:.4;transform:scale(.8)}}" +
      "@keyframes kcCaret{0%,49%{opacity:1}50%,100%{opacity:0}}" +
      "@keyframes kcScanDown{0%{top:-8%;opacity:0}12%{opacity:.9}88%{opacity:.85}100%{top:102%;opacity:0}}" +
      "@keyframes kcScrollDown{0%{transform:translate(-50%,-50%) translateY(-16px);opacity:0}20%{opacity:1}80%{opacity:1}100%{transform:translate(-50%,-50%) translateY(18px);opacity:0}}" +
      "@keyframes kcScrollUp{0%{transform:translate(-50%,-50%) translateY(16px);opacity:0}20%{opacity:1}80%{opacity:1}100%{transform:translate(-50%,-50%) translateY(-18px);opacity:0}}" +
      "@keyframes kcKeyPop{0%{transform:translate(-50%,8px) scale(.9);opacity:0}18%{transform:translate(-50%,0) scale(1);opacity:1}80%{transform:translate(-50%,0) scale(1);opacity:1}100%{transform:translate(-50%,-6px) scale(.96);opacity:0}}" +
      "@keyframes kcTrailFade{0%{opacity:.9}100%{opacity:0}}";
    document.head.appendChild(st);
  }

  // Zero wasted top bar! Instead, float a sleek control pill cleanly in the dead space
  // right underneath the computer canvas (GrokBot-style), plus a subtle floating status pill above.
  const bar = document.createElement("div");
  bar.style.cssText =
    "position:absolute;bottom:14px;left:50%;transform:translateX(-50%);z-index:18;" +
    "display:inline-flex;align-items:center;gap:6px;padding:4px 6px;border-radius:999px;" +
    "background:rgba(16,19,26,0.92);border:1px solid rgba(255,255,255,0.11);" +
    "backdrop-filter:blur(10px);box-shadow:0 10px 30px rgba(0,0,0,0.55);max-width:calc(100% - 20px);";

  const topHud = document.createElement("div");
  topHud.style.cssText =
    "position:absolute;top:12px;left:50%;transform:translateX(-50%);z-index:16;" +
    "display:inline-flex;align-items:center;gap:7px;padding:4px 11px;border-radius:999px;" +
    "background:rgba(14,17,24,0.82);border:1px solid rgba(255,255,255,0.08);backdrop-filter:blur(8px);" +
    "max-width:calc(100% - 28px);pointer-events:none;transition:border-color .2s,opacity .2s;";

  const actDot = document.createElement("span");
  actDot.style.cssText =
    "width:6px;height:6px;border-radius:50%;background:#22c55e;flex-shrink:0;opacity:0.85;transition:background .2s;";
  const meta = document.createElement("span");
  meta.textContent = "Ready";
  meta.style.cssText = "font-size:11px;font-weight:500;color:#cbd5e1;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;";
  topHud.appendChild(actDot);
  topHud.appendChild(meta);

  const center = document.createElement("div");
  center.style.cssText = "display:inline-flex;align-items:center;gap:2px;";

  const divider = document.createElement("span");
  divider.style.cssText = "width:1px;height:14px;background:rgba(255,255,255,0.12);margin:0 2px;flex-shrink:0;";

  const right = document.createElement("div");
  right.style.cssText = "display:inline-flex;align-items:center;gap:2px;";

  function mkSegBtn(html, title) {
    const b = document.createElement("button");
    b.type = "button";
    b.title = title;
    b.innerHTML = html;
    b.style.cssText =
      "display:inline-flex;align-items:center;gap:5px;height:22px;padding:0 8px;border-radius:6px;" +
      "border:none;background:transparent;color:#d7dbe3;" +
      "font:500 11px/1 -apple-system,Inter,sans-serif;cursor:pointer;transition:background .12s,color .12s;white-space:nowrap;";
    b.onmouseenter = function () { b.style.background = "rgba(255,255,255,0.1)"; };
    b.onmouseleave = function () { b.style.background = "transparent"; };
    return b;
  }

  const teachBtn = mkSegBtn(
    '<span style="width:6px;height:6px;border-radius:50%;background:#ef4444;display:inline-block;"></span><span>Teach</span>',
    "Record a reusable skill by demonstrating on screen"
  );
  const capBtn = mkSegBtn(
    '<svg width="12" height="12" viewBox="0 0 16 16" fill="none"><path d="M2.5 5.5A1.5 1.5 0 0 1 4 4h1.3l.9-1.2h3.6l.9 1.2H12a1.5 1.5 0 0 1 1.5 1.5v6A1.5 1.5 0 0 1 12 13H4a1.5 1.5 0 0 1-1.5-1.5v-6Z" stroke="currentColor" stroke-width="1.4"/><circle cx="8" cy="8.5" r="2.1" stroke="currentColor" stroke-width="1.4"/></svg><span>Shot</span>',
    "Save screenshot to Files"
  );
  const pauseBtn = mkSegBtn(
    '<svg width="11" height="11" viewBox="0 0 16 16" fill="none"><rect x="4" y="3" width="2.5" height="10" rx="1" fill="currentColor"/><rect x="9.5" y="3" width="2.5" height="10" rx="1" fill="currentColor"/></svg><span>Pause</span>',
    "Pause or resume agent (clicking/typing on screen always works directly)"
  );
  center.appendChild(teachBtn);
  center.appendChild(capBtn);
  center.appendChild(pauseBtn);

  // Non-overlapping zoom controls on the right (Alt+Scroll or Alt+/-/0; regular wheel scrolls remote desktop)
  const zoomPill = document.createElement("div");
  zoomPill.style.cssText =
    "display:inline-flex;align-items:center;gap:1px;padding:2px;border-radius:8px;" +
    "background:rgba(255,255,255,0.04);border:1px solid rgba(255,255,255,0.07);";
  const zoomOutBtn = mkSegBtn("−", "Zoom out (Alt+Scroll or Alt+-)");
  zoomOutBtn.style.padding = "0 6px";
  const zoomLabelBtn = mkSegBtn("100%", "Reset zoom to Fit (Alt+0)");
  zoomLabelBtn.style.cssText += "min-width:40px;justify-content:center;font-variant-numeric:tabular-nums;color:#9aa2b1;";
  const zoomInBtn = mkSegBtn("+", "Zoom in (Alt+Scroll or Alt+=)");
  zoomInBtn.style.padding = "0 6px";
  const panModeBtn = mkSegBtn(
    '<svg width="12" height="12" viewBox="0 0 24 24" fill="none"><path d="M12 2v20M2 12h20M12 2l-3 3M12 2l3 3M12 22l-3-3M12 22l3-3M2 12l3-3M2 12l3 3M22 12l-3-3M22 12l-3 3" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/></svg><span>Pan</span>',
    "Toggle drag-to-pan mode when zoomed in (or hold Alt+Drag / Middle-Click Drag / Space+Drag)"
  );
  panModeBtn.style.display = "none";
  zoomPill.appendChild(zoomOutBtn);
  zoomPill.appendChild(zoomLabelBtn);
  zoomPill.appendChild(zoomInBtn);
  zoomPill.appendChild(panModeBtn);
  right.appendChild(zoomPill);

  if (typeof onCloseOptional === "function") {
    const closeBtn = mkSegBtn("×", "Hide Karpat Computer (Ctrl+Alt+K)");
    closeBtn.style.fontSize = "14px";
    closeBtn.onclick = onCloseOptional;
    right.appendChild(closeBtn);
  }
  bar.appendChild(center);
  bar.appendChild(divider);
  bar.appendChild(right);

  // Full-bleed live computer stage with native scrollable zoom & drag-pan (zero overlap with remote scroll!)
  const stage = document.createElement("div");
  stage.tabIndex = 0;
  stage.style.cssText =
    "flex:1;min-height:0;display:flex;align-items:center;justify-content:center;" +
    "background:#090a0d;position:relative;outline:none;overflow:hidden;padding:0;";

  const wrap = document.createElement("div");
  wrap.style.cssText =
    "position:relative;display:flex;align-items:center;justify-content:center;flex-shrink:0;";

  const img = document.createElement("img");
  img.alt = "Karpat Computer";
  img.draggable = false;
  img.style.cssText =
    "display:block;width:100%;height:100%;background:#0c0d10;cursor:default;user-select:none;";

  // Live Agent Visualization Overlay (locked 1:1 over img, scales cleanly when zoomed!)
  const visLayer = document.createElement("div");
  visLayer.style.cssText =
    "position:absolute;inset:0;pointer-events:none;overflow:hidden;z-index:5;";

  // SVG vector motion trail connecting cursor positions smoothly
  const trailSvg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  trailSvg.setAttribute("viewBox", "0 0 100 100");
  trailSvg.setAttribute("preserveAspectRatio", "none");
  trailSvg.style.cssText = "position:absolute;inset:0;width:100%;height:100%;pointer-events:none;z-index:5;";

  // Precision target highlight box with anchored live action label pill
  const targetBox = document.createElement("div");
  targetBox.style.cssText =
    "display:none;position:absolute;border-radius:7px;border:2px solid #3b82f6;" +
    "background:rgba(59,130,246,0.16);box-shadow:0 0 0 1px rgba(59,130,246,0.45),0 0 22px rgba(59,130,246,0.55),inset 0 0 12px rgba(59,130,246,0.22);" +
    "transition:left .16s cubic-bezier(.22,1,.36,1),top .16s cubic-bezier(.22,1,.36,1),width .16s ease,height .16s ease;z-index:6;";
  const boxBadge = document.createElement("div");
  boxBadge.style.cssText =
    "position:absolute;left:-2px;top:-24px;display:inline-flex;align-items:center;gap:5px;padding:2px 8px;border-radius:6px;" +
    "background:rgba(10,14,24,0.94);color:#f8fafc;border:1px solid rgba(96,165,250,0.75);" +
    "font:600 10.5px/1.3 -apple-system,Inter,sans-serif;white-space:nowrap;max-width:240px;overflow:hidden;text-overflow:ellipsis;" +
    "box-shadow:0 6px 16px rgba(0,0,0,0.55);";
  targetBox.appendChild(boxBadge);

  // High-contrast glowing Agent Cursor + dynamic label pill
  const agentCursor = document.createElement("div");
  agentCursor.style.cssText =
    "position:absolute;left:50%;top:50%;opacity:0;pointer-events:none;z-index:8;" +
    "transition:left .22s cubic-bezier(.22,1,.36,1),top .22s cubic-bezier(.22,1,.36,1),opacity .22s ease;";
  agentCursor.innerHTML =
    '<svg data-kc-svg width="24" height="24" viewBox="0 0 24 24" style="filter:drop-shadow(0 0 8px rgba(59,130,246,0.95)) drop-shadow(0 2px 5px rgba(0,0,0,0.75));display:block;transform:translate(-3px,-2px);">' +
    '<path data-kc-path d="M4 3l7.4 17.6 2.5-6.5 6.5-2.5L4 3z" fill="#3b82f6" stroke="#ffffff" stroke-width="2" stroke-linejoin="round"/></svg>' +
    '<span data-kc-tag style="position:absolute;left:18px;top:16px;background:rgba(10,14,24,0.94);color:#f1f5f9;' +
    'border:1px solid rgba(96,165,250,0.75);border-radius:999px;padding:2px 8px;font:600 10.5px/1.25 -apple-system,Inter,sans-serif;' +
    'white-space:nowrap;max-width:190px;overflow:hidden;text-overflow:ellipsis;box-shadow:0 6px 16px rgba(0,0,0,0.55);">Agent</span>';
  const cursorPath = agentCursor.querySelector("[data-kc-path]");
  const cursorSvg = agentCursor.querySelector("[data-kc-svg]");
  const cursorTag = agentCursor.querySelector("[data-kc-tag]");

  // AI Vision horizontal scan beam (sweeps top-to-bottom on observe/read)
  const scanBeam = document.createElement("div");
  scanBeam.style.cssText =
    "display:none;position:absolute;left:0;right:0;height:44px;pointer-events:none;z-index:6;" +
    "background:linear-gradient(180deg,rgba(139,92,246,0) 0%,rgba(139,92,246,0.22) 70%,rgba(96,165,250,0.75) 100%);" +
    "border-bottom:2px solid rgba(147,197,253,0.9);box-shadow:0 4px 20px rgba(96,165,250,0.55);";

  // Live floating 3-step activity feed (top-left, auto-fades cleanly when idle)
  const stepFeed = document.createElement("div");
  stepFeed.style.cssText =
    "position:absolute;top:12px;left:12px;z-index:16;display:flex;flex-direction:column;gap:4px;" +
    "max-width:260px;pointer-events:none;opacity:0;transition:opacity .25s ease;";

  visLayer.appendChild(trailSvg);
  visLayer.appendChild(scanBeam);
  visLayer.appendChild(targetBox);
  visLayer.appendChild(agentCursor);

  // Floating live agent activity HUD (sits just above the bottom floating pill, auto-fades when idle)
  const hudPill = document.createElement("div");
  hudPill.style.cssText =
    "position:absolute;left:50%;bottom:54px;transform:translateX(-50%) translateY(6px);z-index:17;max-width:calc(100% - 24px);" +
    "display:flex;align-items:center;gap:7px;padding:5px 12px;border-radius:999px;" +
    "background:rgba(12,15,22,0.9);border:1px solid rgba(96,165,250,0.38);backdrop-filter:blur(8px);" +
    "color:#eef2ff;font:500 11px/1.2 -apple-system,Inter,sans-serif;pointer-events:none;" +
    "opacity:0;transition:opacity .2s ease,transform .2s ease;" +
    "box-shadow:0 8px 24px rgba(0,0,0,0.45);";
  const hudDot = document.createElement("span");
  hudDot.style.cssText =
    "width:7px;height:7px;border-radius:50%;background:#3b82f6;flex-shrink:0;animation:kcPulseDot 1.3s ease-in-out infinite;";
  const hudText = document.createElement("span");
  hudText.style.cssText = "white-space:nowrap;overflow:hidden;text-overflow:ellipsis;";
  hudPill.appendChild(hudDot);
  hudPill.appendChild(hudText);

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

  // Floating live CAPTCHA viewer warning banner (never blocks clicking the screen; auto-clears once solved)
  const captchaBanner = document.createElement("div");
  captchaBanner.style.cssText =
    "position:absolute;top:44px;left:50%;transform:translateX(-50%);z-index:19;max-width:calc(100% - 24px);" +
    "display:none;align-items:center;gap:8px;padding:7px 12px;border-radius:10px;" +
    "background:rgba(44,28,6,0.94);border:1px solid rgba(245,158,11,0.72);backdrop-filter:blur(10px);" +
    "color:#fef3c7;font:600 11.5px/1.3 -apple-system,Inter,sans-serif;pointer-events:none;" +
    "box-shadow:0 10px 28px rgba(0,0,0,0.55);";
  const captchaDot = document.createElement("span");
  captchaDot.style.cssText =
    "width:8px;height:8px;border-radius:50%;background:#f59e0b;flex-shrink:0;animation:kcPulseDot 1.1s ease-in-out infinite;";
  const captchaText = document.createElement("span");
  captchaText.textContent = "Hey! Complete this CAPTCHA directly on the screen — click to solve it";
  const captchaClose = document.createElement("button");
  captchaClose.type = "button";
  captchaClose.textContent = "×";
  captchaClose.title = "Dismiss warning";
  captchaClose.style.cssText =
    "margin-left:4px;border:none;background:transparent;color:#fcd34d;font:700 14px/1 sans-serif;cursor:pointer;pointer-events:auto;padding:0 2px;";
  let captchaDismissed = false;
  let captchaActive = false;
  captchaClose.onclick = function () {
    captchaDismissed = true;
    captchaBanner.style.display = "none";
  };
  captchaBanner.appendChild(captchaDot);
  captchaBanner.appendChild(captchaText);
  captchaBanner.appendChild(captchaClose);

  function setCaptchaWarning(active) {
    if (!active) {
      captchaActive = false;
      captchaDismissed = false;
      captchaBanner.style.display = "none";
      if (!teaching) wrap.style.outline = "none";
      return;
    }
    captchaActive = true;
    if (!captchaDismissed) {
      captchaBanner.style.display = "inline-flex";
    }
    if (!teaching) wrap.style.outline = "2px solid rgba(245,158,11,0.85)";
  }

  wrap.appendChild(img);
  wrap.appendChild(visLayer);
  wrap.appendChild(dropOv);
  stage.appendChild(wrap);
  root.appendChild(stage);
  root.appendChild(topHud);
  root.appendChild(stepFeed);
  root.appendChild(captchaBanner);
  root.appendChild(hudPill);
  root.appendChild(bar);
  root.appendChild(toastEl);

  // Fit live image edge-to-edge into the stage while preserving native aspect + smooth real-scrollable Zoom/Pan
  let vw = 1440, vh = 900, teaching = false, humanHeld = false;
  let zoom = 1.0, panMode = false, spaceHeld = false, panning = false;
  let panStartX = 0, panStartY = 0, panScrollL = 0, panScrollT = 0;

  function applyTransform() {
    const sw = Math.max(80, stage.clientWidth);
    const sh = Math.max(60, stage.clientHeight);
    const scaleFit = Math.min(sw / Math.max(1, vw), sh / Math.max(1, vh));
    const baseW = Math.max(80, Math.floor(vw * scaleFit));
    const baseH = Math.max(60, Math.floor(vh * scaleFit));

    if (zoom <= 1.001) {
      zoom = 1.0;
      panMode = false;
      stage.style.overflow = "hidden";
      stage.style.alignItems = "center";
      stage.style.justifyContent = "center";
      wrap.style.width = baseW + "px";
      wrap.style.height = baseH + "px";
      panModeBtn.style.display = "none";
    } else {
      const zW = Math.round(baseW * zoom);
      const zH = Math.round(baseH * zoom);
      stage.style.overflow = "auto";
      stage.style.alignItems = zH > sh ? "flex-start" : "center";
      stage.style.justifyContent = zW > sw ? "flex-start" : "center";
      wrap.style.width = zW + "px";
      wrap.style.height = zH + "px";
      panModeBtn.style.display = "inline-flex";
      panModeBtn.style.background = panMode ? "rgba(59,130,246,0.28)" : "transparent";
      panModeBtn.style.color = panMode ? "#93c5fd" : "#d7dbe3";
    }
    zoomLabelBtn.textContent = Math.round(zoom * 100) + "%";
    zoomLabelBtn.style.color = zoom > 1.01 ? "#60a5fa" : "#9aa2b1";
    const canPan = zoom > 1.01 && (panMode || spaceHeld);
    img.style.cursor = panning ? "grabbing" : (canPan ? "grab" : "default");
  }

  function setZoom(nextZoom, anchorEvent) {
    const prevZoom = zoom;
    zoom = Math.max(1.0, Math.min(3.0, Math.round(nextZoom * 100) / 100));
    if (zoom === prevZoom) return;
    // Preserve visual focal point when zooming in/out
    const rx = stage.scrollWidth > 0 ? (stage.scrollLeft + stage.clientWidth / 2) / stage.scrollWidth : 0.5;
    const ry = stage.scrollHeight > 0 ? (stage.scrollTop + stage.clientHeight / 2) / stage.scrollHeight : 0.5;
    applyTransform();
    if (zoom > 1.01) {
      stage.scrollLeft = Math.max(0, Math.round(rx * stage.scrollWidth - stage.clientWidth / 2));
      stage.scrollTop = Math.max(0, Math.round(ry * stage.scrollHeight - stage.clientHeight / 2));
      if (prevZoom <= 1.01) {
        showToast("Zoomed " + Math.round(zoom * 100) + "% — drag scrollbars, click Pan, or Alt+Drag to move");
      }
    }
  }

  zoomOutBtn.onclick = function () { setZoom(zoom - 0.25); };
  zoomInBtn.onclick = function () { setZoom(zoom + 0.25); };
  zoomLabelBtn.onclick = function () { setZoom(1.0); showToast("Zoom reset (100%)"); };
  panModeBtn.onclick = function () {
    panMode = !panMode;
    applyTransform();
    showToast(panMode ? "Pan mode ON — drag screen to move" : "Click mode ON");
  };

  function fit() {
    applyTransform();
  }
  const ro = typeof ResizeObserver !== "undefined" ? new ResizeObserver(fit) : null;
  if (ro) ro.observe(stage);

  // Real-time Agent Visualization Engine driven by /events SSE (pre-action + post-action)!
  let hudTimer = null, boxTimer = null, cursorTimer = null, feedTimer = null, scanTimer = null, visES = null;
  let lastCurX = null, lastCurY = null, lastPreVisualTs = 0;
  const recentSteps = [];

  function pushStepFeed(tag, text, color, done) {
    const clean = String(text || "").replace(/\s+/g, " ").trim().slice(0, 44);
    if (!clean) return;
    if (done && recentSteps.length > 0 && !recentSteps[0].done) {
      recentSteps[0] = { tag: tag, text: clean, color: color, done: true };
    } else {
      if (recentSteps.length > 0 && !recentSteps[0].done) recentSteps[0].done = true;
      recentSteps.unshift({ tag: tag, text: clean, color: color, done: !!done });
      if (recentSteps.length > 3) recentSteps.length = 3;
    }
    stepFeed.innerHTML = "";
    recentSteps.forEach(function (st, idx) {
      const row = document.createElement("div");
      const alpha = idx === 0 ? "0.95" : (idx === 1 ? "0.68" : "0.42");
      row.style.cssText =
        "display:inline-flex;align-items:center;gap:6px;padding:3px 9px;border-radius:999px;" +
        "background:rgba(10,14,22,0.84);border:1px solid " + (idx === 0 ? st.color + "77" : "rgba(255,255,255,0.08)") + ";" +
        "backdrop-filter:blur(8px);color:#eef2ff;font:500 10.5px/1.25 -apple-system,Inter,sans-serif;" +
        "opacity:" + alpha + ";box-shadow:0 4px 12px rgba(0,0,0,0.4);max-width:250px;";
      const icon = document.createElement("span");
      icon.style.cssText = st.done
        ? "color:" + st.color + ";font-weight:700;font-size:10px;flex-shrink:0;"
        : "width:6px;height:6px;border-radius:50%;background:" + st.color + ";flex-shrink:0;animation:kcPulseDot 1.1s ease-in-out infinite;";
      if (st.done) icon.textContent = "✓";
      const lbl = document.createElement("span");
      lbl.style.cssText = "white-space:nowrap;overflow:hidden;text-overflow:ellipsis;";
      lbl.textContent = st.tag + " · " + st.text;
      row.appendChild(icon);
      row.appendChild(lbl);
      stepFeed.appendChild(row);
    });
    stepFeed.style.opacity = "1";
    clearTimeout(feedTimer);
    feedTimer = setTimeout(function () { stepFeed.style.opacity = "0"; }, 6500);
  }

  function spawnTrail(x1, y1, x2, y2, color) {
    if (x1 === null || y1 === null) return;
    if (Math.hypot(x2 - x1, y2 - y1) < 2) return;
    const line = document.createElementNS("http://www.w3.org/2000/svg", "line");
    line.setAttribute("x1", x1.toFixed(2));
    line.setAttribute("y1", y1.toFixed(2));
    line.setAttribute("x2", x2.toFixed(2));
    line.setAttribute("y2", y2.toFixed(2));
    line.setAttribute("stroke", color || "#3b82f6");
    line.setAttribute("stroke-width", "0.45");
    line.setAttribute("stroke-dasharray", "1.4 0.9");
    line.setAttribute("stroke-linecap", "round");
    line.style.animation = "kcTrailFade 780ms ease-out forwards";
    trailSvg.appendChild(line);
    setTimeout(function () { line.remove(); }, 820);
  }

  function spawnRipple(pctX, pctY, color) {
    // Double concentric expanding rings + crisp impact center flash
    [0, 120].forEach(function (delay) {
      setTimeout(function () {
        if (!alive) return;
        const r = document.createElement("div");
        r.style.cssText =
          "position:absolute;left:" + pctX + "%;top:" + pctY + "%;width:30px;height:30px;border-radius:50%;" +
          "border:2.5px solid " + (color || "#3b82f6") + ";background:" + (color || "#3b82f6") + "24;pointer-events:none;z-index:7;" +
          "box-shadow:0 0 14px " + (color || "#3b82f6") + "88;" +
          "animation:kcRipple 650ms cubic-bezier(.16,1,.3,1) forwards;";
        visLayer.appendChild(r);
        setTimeout(function () { r.remove(); }, 680);
      }, delay);
    });
    const dot = document.createElement("div");
    dot.style.cssText =
      "position:absolute;left:" + pctX + "%;top:" + pctY + "%;width:10px;height:10px;border-radius:50%;" +
      "background:#ffffff;border:2px solid " + (color || "#3b82f6") + ";pointer-events:none;z-index:7;" +
      "animation:kcImpact 360ms ease-out forwards;";
    visLayer.appendChild(dot);
    setTimeout(function () { dot.remove(); }, 390);
  }

  function spawnScrollIndicator(label) {
    const isUp = /\bup\b/i.test(label);
    const el = document.createElement("div");
    el.style.cssText =
      "position:absolute;left:50%;top:50%;z-index:8;display:inline-flex;align-items:center;gap:6px;" +
      "padding:6px 14px;border-radius:999px;background:rgba(10,14,24,0.88);border:1px solid rgba(56,189,248,0.65);" +
      "color:#e0f2fe;font:600 11.5px/1.2 -apple-system,Inter,sans-serif;pointer-events:none;" +
      "box-shadow:0 8px 24px rgba(0,0,0,0.5);animation:" + (isUp ? "kcScrollUp" : "kcScrollDown") + " 950ms cubic-bezier(.22,1,.36,1) forwards;";
    el.textContent = (isUp ? "↑ Scrolling " : "↓ Scrolling ") + label;
    visLayer.appendChild(el);
    setTimeout(function () { el.remove(); }, 980);
  }

  function spawnKeycap(combo) {
    const pretty = String(combo || "").replace(/\bEnter\b/i, "↵ Enter").replace(/\bEscape\b/i, "Esc").replace(/\bControl\b/i, "Ctrl");
    const el = document.createElement("div");
    el.style.cssText =
      "position:absolute;left:50%;bottom:84px;z-index:17;display:inline-flex;align-items:center;gap:6px;" +
      "padding:6px 14px;border-radius:8px;background:rgba(15,20,32,0.94);border:1px solid rgba(167,139,250,0.7);" +
      "border-bottom:3px solid rgba(139,92,246,0.9);color:#f5f3ff;font:600 12px/1.1 ui-monospace,SFMono-Regular,Menlo,monospace;" +
      "pointer-events:none;box-shadow:0 8px 22px rgba(0,0,0,0.55);animation:kcKeyPop 1350ms ease forwards;";
    el.textContent = "⌨ " + pretty;
    root.appendChild(el);
    setTimeout(function () { el.remove(); }, 1400);
  }

  function triggerScanBeam() {
    scanBeam.style.display = "block";
    scanBeam.style.animation = "none";
    void scanBeam.offsetWidth;
    scanBeam.style.animation = "kcScanDown 620ms cubic-bezier(.4,0,.2,1) forwards";
    clearTimeout(scanTimer);
    scanTimer = setTimeout(function () { scanBeam.style.display = "none"; }, 650);
  }

  function visualizeAgentEvent(ev) {
    if (!ev || !ev.cmd) return;
    const rawCmd = String(ev.cmd);
    if (rawCmd.indexOf("human.") === 0 || rawCmd === "dialog.open" || rawCmd === "dialog.closed") return;

    const isPreVisual = rawCmd.indexOf("visual.") === 0;
    const cmd = isPreVisual ? rawCmd.slice(7) : rawCmd;

    // Color & label by verb
    let color = "#3b82f6";
    let tag = "Agent";
    if (cmd === "click" || cmd === "dblclick" || cmd === "rclick" || cmd === "click_xy") {
      color = "#3b82f6"; tag = "Click";
    } else if (cmd === "hover") {
      color = "#06b6d4"; tag = "Hover";
    } else if (cmd === "fill" || cmd === "type" || cmd === "select") {
      color = "#22c55e"; tag = "Type";
    } else if (cmd === "vault_fill" || cmd === "vault_login") {
      color = "#f59e0b"; tag = "Vault 🔒";
    } else if (cmd === "scroll") {
      color = "#38bdf8"; tag = "Scroll";
    } else if (cmd === "press") {
      color = "#a855f7"; tag = "Key";
    } else if (cmd === "observe" || cmd === "snapshot" || cmd === "read" || cmd === "scan") {
      color = "#8b5cf6"; tag = cmd === "read" ? "Read" : "Look";
    } else if (cmd === "open" || cmd === "tab_new" || cmd === "tab_switch") {
      color = "#06b6d4"; tag = "Navigate";
    } else if (cmd === "exec" || cmd === "job.start" || cmd === "run_script") {
      color = "#10b981"; tag = "Run";
    } else if (cmd.indexOf("swarm.") === 0) {
      color = "#ec4899"; tag = "Swarm";
    }

    // Update live CAPTCHA warning banner immediately on SSE events
    if (ev.stop_class === "captcha_detected") {
      setCaptchaWarning(true);
    } else if (ev.stop_class === "" && !isPreVisual && (cmd === "observe" || cmd === "snapshot" || cmd === "open" || cmd === "click")) {
      setCaptchaWarning(false);
    }

    const summary = String(ev.text || cmd).slice(0, 88);
    // Update top status dot, floating HUD pill, and 3-step feed
    actDot.style.background = color;
    actDot.style.opacity = "1";
    hudDot.style.background = color;
    hudText.textContent = tag + " · " + summary;
    hudPill.style.borderColor = color + "77";
    hudPill.style.opacity = "1";
    hudPill.style.transform = "translateX(-50%) translateY(0)";
    clearTimeout(hudTimer);
    hudTimer = setTimeout(function () {
      hudPill.style.opacity = "0";
      hudPill.style.transform = "translateX(-50%) translateY(6px)";
      actDot.style.background = "#22c55e";
    }, 3800);

    if (cmd !== "scan") {
      pushStepFeed(tag, summary, color, !isPreVisual);
    }

    // Specialized non-box animations (scroll, keycap, vision scan beam)
    if (isPreVisual) {
      if (cmd === "scroll") spawnScrollIndicator(summary);
      if (cmd === "press") spawnKeycap(summary);
      if (cmd === "scan" || cmd === "read") triggerScanBeam();
    }

    // Precision target cursor + highlight box + ripples:
    // Prefer pre-action visual.* boxes so the cursor & ripple land ON the button BEFORE navigation!
    const isSpatialVerb = cmd === "click" || cmd === "dblclick" || cmd === "rclick" || cmd === "click_xy" || cmd === "fill" || cmd === "vault_fill" || cmd === "hover" || cmd === "select";
    if (isPreVisual && isSpatialVerb) {
      lastPreVisualTs = Date.now();
    }
    const skipStalePostBox = !isPreVisual && isSpatialVerb && (Date.now() - lastPreVisualTs < 6500);

    if (!skipStalePostBox && ev.box && typeof ev.box.x === "number" && typeof ev.box.y === "number" && vw > 0 && vh > 0) {
      const bx = Math.max(0, Math.min(vw, ev.box.x));
      const by = Math.max(0, Math.min(vh, ev.box.y));
      const bw = Math.max(16, Math.min(vw - bx, ev.box.w || 28));
      const bh = Math.max(16, Math.min(vh - by, ev.box.h || 28));
      const cxPct = ((bx + bw / 2) / vw) * 100;
      const cyPct = ((by + bh / 2) / vh) * 100;

      spawnTrail(lastCurX, lastCurY, cxPct, cyPct, color);
      lastCurX = cxPct;
      lastCurY = cyPct;

      agentCursor.style.left = cxPct.toFixed(2) + "%";
      agentCursor.style.top = cyPct.toFixed(2) + "%";
      agentCursor.style.opacity = "1";
      if (cursorPath) cursorPath.setAttribute("fill", color);
      if (cursorSvg) cursorSvg.style.filter = "drop-shadow(0 0 8px " + color + ") drop-shadow(0 2px 5px rgba(0,0,0,0.75))";
      if (cursorTag) {
        cursorTag.textContent = tag + (summary ? " · " + summary.slice(0, 26) : "");
        cursorTag.style.borderColor = color + "aa";
      }
      clearTimeout(cursorTimer);
      cursorTimer = setTimeout(function () { agentCursor.style.opacity = "0"; }, 4800);

      targetBox.style.display = "block";
      targetBox.style.left = ((bx / vw) * 100).toFixed(2) + "%";
      targetBox.style.top = ((by / vh) * 100).toFixed(2) + "%";
      targetBox.style.width = ((bw / vw) * 100).toFixed(2) + "%";
      targetBox.style.height = ((bh / vh) * 100).toFixed(2) + "%";
      targetBox.style.borderColor = color;
      targetBox.style.background = color + "24";
      targetBox.style.boxShadow = "0 0 0 1px " + color + "66, 0 0 22px " + color + "77, inset 0 0 12px " + color + "26";
      boxBadge.style.borderColor = color + "aa";
      boxBadge.style.top = by < 36 ? "calc(100% + 4px)" : "-24px";
      if (cmd === "fill" || cmd === "vault_fill") {
        boxBadge.innerHTML =
          '<span style="color:' + color + '">⌨</span><span>' + tag + " " +
          summary.replace(/</g, "&lt;") +
          '</span><span style="display:inline-block;width:2px;height:11px;background:' + color + ';animation:kcCaret .75s steps(1) infinite;"></span>';
      } else {
        boxBadge.textContent = tag + (summary ? " · " + summary.slice(0, 32) : "");
      }
      clearTimeout(boxTimer);
      boxTimer = setTimeout(function () { targetBox.style.display = "none"; }, 2400);

      if (cmd === "click" || cmd === "dblclick" || cmd === "rclick" || cmd === "click_xy" || cmd === "fill" || cmd === "vault_fill") {
        spawnRipple(cxPct, cyPct, color);
      }
    }
  }

  function connectVisSSE() {
    if (!alive || typeof EventSource === "undefined") return;
    try {
      visES = new EventSource(withTok("/events"));
      visES.onmessage = function (m) {
        try { visualizeAgentEvent(JSON.parse(m.data)); } catch (_) {}
      };
      visES.onerror = function () {
        if (visES) { try { visES.close(); } catch (_) {} visES = null; }
        if (alive) setTimeout(connectVisSSE, 3000);
      };
    } catch (_) {}
  }

  // Instant first paint (/frame.jpg) -> live 20fps MJPEG stream (/stream)
  let alive = true;
  let retryTimer = null;
  function connectStream() {
    if (!alive) return;
    img.onload = function () {
      fit();
      if (img.src.indexOf("/frame.jpg") !== -1) {
        img.onload = function () {};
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
  connectVisSSE();

  // Lightweight state sync
  async function pollState() {
    if (!alive) return;
    try {
      const d = await api("/log");
      if (!d || !d.ok) return;
      if (d.vw && d.vh) { vw = d.vw; vh = d.vh; }
      if (d.url && d.url !== "about:blank") {
        try {
          const parsed = new URL(d.url);
          const host = parsed.hostname.replace(/^www\./, "");
          if (!host || host === "127.0.0.1" || host === "localhost" || parsed.protocol === "chrome:") {
            meta.textContent = "Ready";
            meta.title = "";
          } else {
            meta.textContent = host;
            meta.title = d.url;
          }
        } catch (_) {
          meta.textContent = "Ready";
        }
      } else {
        meta.textContent = "Ready";
      }
      humanHeld = !!d.held;
      teaching = !!(d.recording && d.recording.active);
      teachBtn.innerHTML = teaching
        ? '<span style="width:6px;height:6px;border-radius:50%;background:#ef4444;display:inline-block;"></span><span>Stop</span>'
        : '<span style="width:6px;height:6px;border-radius:50%;background:#ef4444;display:inline-block;"></span><span>Teach</span>';
      setCaptchaWarning(d.stop_class === "captcha_detected");
      wrap.style.outline = teaching
        ? "2px solid rgba(239,68,68,0.75)"
        : (captchaActive ? "2px solid rgba(245,158,11,0.85)" : "none");
      pauseBtn.innerHTML = humanHeld
        ? '<svg width="11" height="11" viewBox="0 0 16 16" fill="none"><path d="M5 3.5l8 4.5-8 4.5V3.5z" fill="#4ade80"/></svg><span style="color:#4ade80">Resume</span>'
        : '<svg width="11" height="11" viewBox="0 0 16 16" fill="none"><rect x="4" y="3" width="2.5" height="10" rx="1" fill="currentColor"/><rect x="9.5" y="3" width="2.5" height="10" rx="1" fill="currentColor"/></svg><span>Pause</span>';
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
    if (panning) {
      stage.scrollLeft = panScrollL - (e.clientX - panStartX);
      stage.scrollTop = panScrollT - (e.clientY - panStartY);
      return;
    }
    if (!downActive && e.target !== img) return;
    const now = performance.now();
    if (now - lastMoveTs < 16) return;
    lastMoveTs = now;
    lastPt = toXY(e);
    sendInput({ kind: "mousemove", x: lastPt.x, y: lastPt.y });
  }
  function onWinUp(e) {
    if (panning) {
      panning = false;
      applyTransform();
      return;
    }
    if (!downActive) return;
    downActive = false;
    const p = toXY(e);
    sendInput({ kind: "mouseup", x: p.x, y: p.y, button: btnName(e.button) });
  }
  function onWinBlur() {
    panning = false;
    spaceHeld = false;
    if (!downActive) return;
    downActive = false;
    sendInput({ kind: "mouseup", x: lastPt.x, y: lastPt.y, button: downBtn });
  }
  function onWinKeyUp(e) {
    if (e.code === "Space" && spaceHeld) {
      spaceHeld = false;
      applyTransform();
    }
  }
  window.addEventListener("mousemove", onWinMove);
  window.addEventListener("mouseup", onWinUp);
  window.addEventListener("blur", onWinBlur);
  window.addEventListener("keyup", onWinKeyUp);

  img.addEventListener("mousedown", function (e) {
    e.preventDefault();
    stage.focus();
    // Non-overlapping pan when zoomed: Pan button ON, Alt+Drag, Space+Drag, or Middle-Click Drag!
    if (zoom > 1.01 && (panMode || e.altKey || spaceHeld || e.button === 1)) {
      panning = true;
      panStartX = e.clientX;
      panStartY = e.clientY;
      panScrollL = stage.scrollLeft;
      panScrollT = stage.scrollTop;
      applyTransform();
      return;
    }
    downActive = true;
    downBtn = btnName(e.button);
    lastPt = toXY(e);
    sendInput({ kind: "mousedown", x: lastPt.x, y: lastPt.y, button: downBtn });
  });
  img.addEventListener("contextmenu", function (e) { e.preventDefault(); });
  img.addEventListener("wheel", function (e) {
    // Non-overlapping zoom: Alt+Scroll zooms; Shift+Scroll pans horizontally when zoomed; normal scroll ALWAYS scrolls the remote computer!
    if (e.altKey) {
      e.preventDefault();
      const delta = e.deltaY < 0 ? 0.25 : -0.25;
      setZoom(zoom + delta, e);
      return;
    }
    if (zoom > 1.01 && panMode) {
      // In Pan mode, scroll pans the zoomed viewport natively!
      return;
    }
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
    // Non-overlapping zoom keyboard shortcuts (Alt+=, Alt+-, Alt+0)
    if (e.altKey && !e.ctrlKey && !e.metaKey) {
      if (e.key === "=" || e.key === "+") { e.preventDefault(); setZoom(zoom + 0.25); return; }
      if (e.key === "-" || e.key === "_") { e.preventDefault(); setZoom(zoom - 0.25); return; }
      if (e.key === "0") { e.preventDefault(); setZoom(1.0); showToast("Zoom reset (100%)"); return; }
    }
    // When zoomed in, hold Space to pan with left-drag without typing spaces
    if (zoom > 1.01 && e.code === "Space" && !e.ctrlKey && !e.altKey && !e.metaKey) {
      e.preventDefault();
      if (!spaceHeld) { spaceHeld = true; applyTransform(); }
      return;
    }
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
    clearTimeout(hudTimer);
    clearTimeout(boxTimer);
    clearTimeout(cursorTimer);
    if (visES) { try { visES.close(); } catch (_) {} visES = null; }
    if (ro) ro.disconnect();
    window.removeEventListener("mousemove", onWinMove);
    window.removeEventListener("mouseup", onWinUp);
    window.removeEventListener("blur", onWinBlur);
    window.removeEventListener("keyup", onWinKeyUp);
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
