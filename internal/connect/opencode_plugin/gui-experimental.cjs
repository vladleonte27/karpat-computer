"use strict";

// Native OpenCode Desktop (v2.2+) GUI plugin for Karpat Agent Computer.
// - Inside an active session: docks natively in OpenCode's right side panel.
// - On Home / Draft screens (or narrow layouts): slides open a sleek resizable
//   right-docked split drawer directly inside OpenCode Desktop so clicking
//   "Computer" in the titlebar ALWAYS opens the live VPS desktop immediately.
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

function buildViewerURL(opts) {
  const base = String((opts && opts.url) || "http://127.0.0.1:7700").replace(/\/+$/, "");
  const tok = String((opts && opts.token) || "").trim();
  if (tok) {
    return base + "/view?embed=1&t=" + encodeURIComponent(tok);
  }
  return base + "/view?embed=1";
}

function createComputerView(viewerURL, baseURL) {
  const root = document.createElement("div");
  root.style.cssText =
    "display:flex;flex-direction:column;width:100%;height:100%;min-height:0;background:#0b0d11;position:relative;overflow:hidden;";

  const frame = document.createElement("iframe");
  frame.src = viewerURL;
  frame.title = "Karpat Computer";
  frame.allow = "clipboard-read; clipboard-write; fullscreen";
  frame.style.cssText = "flex:1;width:100%;height:100%;border:0;display:block;background:#0b0d11;";

  const fallback = document.createElement("div");
  fallback.style.cssText =
    "display:none;position:absolute;inset:0;align-items:center;justify-content:center;flex-direction:column;gap:10px;" +
    "padding:24px;text-align:center;background:#0b0d11;color:#d1d5db;font:13px/1.5 -apple-system,Inter,sans-serif;";
  fallback.innerHTML =
    '<div style="font-weight:600;font-size:14px;color:#fff;">Karpat Computer offline</div>' +
    '<div style="color:#8b92a2;max-width:320px;">Check that your SSH tunnel or daemon is running at <code>' +
    baseURL.replace(/[<>&"]/g, "") +
    "</code>.</div>";

  const retryBtn = document.createElement("button");
  retryBtn.textContent = "Reconnect";
  retryBtn.style.cssText =
    "margin-top:4px;padding:6px 14px;border-radius:999px;border:1px solid rgba(255,255,255,0.16);" +
    "background:#1b1f27;color:#eef0f4;font-size:12px;font-weight:500;cursor:pointer;";
  retryBtn.onclick = function () {
    fallback.style.display = "none";
    frame.src = viewerURL + (viewerURL.includes("?") ? "&" : "?") + "r=" + Date.now();
  };
  fallback.appendChild(retryBtn);

  frame.onerror = function () {
    fallback.style.display = "flex";
  };

  root.appendChild(frame);
  root.appendChild(fallback);
  return root;
}

// Resizable right-docked overlay inside OpenCode Desktop (used on Home/Draft screens
// or whenever OpenCode's native session side panel isn't available yet).
function createDockOverlay(viewerURL, baseURL, onVisibilityChange) {
  const HOST_ID = "karpat-computer-opencode-dock";
  const old = document.getElementById(HOST_ID);
  if (old) old.remove();

  let open = false;
  let widthPx = Math.min(920, Math.max(540, Math.round(window.innerWidth * 0.54)));

  const wrap = document.createElement("div");
  wrap.id = HOST_ID;
  wrap.style.cssText =
    "display:none;position:fixed;top:38px;right:0;bottom:0;z-index:9500;" +
    "width:" + widthPx + "px;max-width:92vw;min-width:380px;" +
    "background:#0b0d11;border-left:1px solid rgba(255,255,255,0.12);" +
    "box-shadow:-16px 0 48px rgba(0,0,0,0.55);flex-direction:column;";

  // Drag handle on left edge
  const handle = document.createElement("div");
  handle.title = "Drag to resize Karpat Computer";
  handle.style.cssText =
    "position:absolute;left:-4px;top:0;bottom:0;width:8px;cursor:ew-resize;z-index:2;";
  let dragging = false;
  handle.addEventListener("mousedown", function (e) {
    e.preventDefault();
    dragging = true;
    wrap.style.pointerEvents = "none";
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
    wrap.style.pointerEvents = "";
    document.body.style.cursor = "";
  });

  // Compact native close button floating in the top-right corner of the drawer
  const closeBtn = document.createElement("button");
  closeBtn.textContent = "×";
  closeBtn.title = "Hide Karpat Computer (Ctrl+Alt+K)";
  closeBtn.style.cssText =
    "position:absolute;top:5px;right:72px;z-index:5;width:24px;height:24px;border-radius:6px;" +
    "border:1px solid rgba(255,255,255,0.12);background:#1b1f27;color:#eef0f4;" +
    "font:15px/1 sans-serif;cursor:pointer;display:flex;align-items:center;justify-content:center;";
  closeBtn.onclick = function () {
    setOpen(false);
  };

  let contentMounted = false;
  function setOpen(next) {
    open = !!next;
    if (open && !contentMounted) {
      contentMounted = true;
      wrap.appendChild(createComputerView(viewerURL, baseURL));
    }
    wrap.style.display = open ? "flex" : "none";
    if (typeof onVisibilityChange === "function") onVisibilityChange(open);
  }

  wrap.appendChild(handle);
  wrap.appendChild(closeBtn);
  document.body.appendChild(wrap);

  return {
    isOpen: function () { return open; },
    setOpen: setOpen,
    toggle: function () { setOpen(!open); },
    destroy: function () { wrap.remove(); },
  };
}

module.exports = Plugin.define({
  icons: {
    computer: KARPAT_ICON_SVG,
  },
  i18n: {
    en: {
      "panel.title": "Karpat Computer",
      "titlebar.label": "Computer",
      "titlebar.title": "Toggle Karpat Computer live desktop panel",
      "command.title": "Toggle Karpat Computer",
      "command.description": "Open or hide the live Karpat VPS computer right inside OpenCode",
    },
  },
  setup(ctx) {
    const opts = (ctx && ctx.options) || {};
    const baseURL = String(opts.url || "http://127.0.0.1:7700").replace(/\/+$/, "");
    const viewerURL = buildViewerURL(opts);
    const panelKey = ctx.id + ":main";
    const iconName = (ctx.icons && ctx.icons.computer) || "layout-right";

    const dockOverlay = createDockOverlay(viewerURL, baseURL);
    if (ctx.signal && typeof ctx.signal.addEventListener === "function") {
      ctx.signal.addEventListener("abort", function () {
        dockOverlay.destroy();
      });
    }

    function currentSession() {
      try {
        if (ctx.sessions && typeof ctx.sessions.current === "function") {
          const s = ctx.sessions.current();
          if (s) return s;
        }
      } catch (_) {}
      return null;
    }

    function isLiveSession(s) {
      if (!s || !s.id || !s.location) return false;
      try {
        if (s.pending) return false;
      } catch (_) {}
      // Draft tabs in OpenCode before the first message don't have a real side-panel route yet.
      if (typeof s.key === "string" && s.key.indexOf("draft") !== -1) return false;
      return true;
    }

    function togglePanel() {
      // If fallback dock overlay is currently open, close it cleanly.
      if (dockOverlay.isOpen()) {
        dockOverlay.setOpen(false);
        return;
      }

      const s = currentSession();
      if (isLiveSession(s) && ctx.layout && (typeof ctx.layout.ready !== "function" || ctx.layout.ready())) {
        try {
          const st = typeof ctx.layout.state === "function" ? ctx.layout.state(panelKey, s) : "closed";
          if (st === "visible") {
            if (typeof ctx.layout.hide === "function") {
              ctx.layout.hide(panelKey, s);
              return;
            }
            if (ctx.layout.side && typeof ctx.layout.side.toggle === "function") {
              ctx.layout.side.toggle(s);
              return;
            }
          }
          if (typeof ctx.layout.open === "function") {
            ctx.layout.open(panelKey, s, { tab: "select" });
          } else if (typeof ctx.layout.toggle === "function") {
            ctx.layout.toggle(panelKey, s);
          }
          // Verify native side panel actually opened and rendered; if not (e.g. new/draft
          // session before first message or narrow window), open our docked drawer immediately.
          setTimeout(function () {
            try {
              const nowVisible =
                typeof ctx.layout.state === "function" && ctx.layout.state(panelKey, s) === "visible";
              if (!nowVisible) {
                dockOverlay.setOpen(true);
              }
            } catch (_) {
              dockOverlay.setOpen(true);
            }
          }, 120);
          return;
        } catch (_) {}
      }

      // On Home / New Session / Draft screen (before starting a conversation):
      // immediately open the resizable right-docked Karpat Computer drawer!
      dockOverlay.setOpen(true);
    }

    const tabItem = {
      id: "main",
      get title() {
        return typeof ctx.t === "function" ? ctx.t("panel.title") : "Karpat Computer";
      },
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
        mobile: {
          title: "Computer",
          order: 35,
          kind: "menu",
          icon: iconName,
        },
        list(args) {
          if (args && Array.isArray(args.open) && args.open.includes("main")) {
            return [tabItem];
          }
          return [];
        },
        closed() {
          return { icon: iconName };
        },
        render() {
          return createComputerView(viewerURL, baseURL);
        },
      });
    }

    if (TitlebarItem && typeof ctx.add === "function") {
      ctx.add(TitlebarItem, function () {
        return {
          id: "computer",
          label: "Computer",
          title: "Toggle Karpat Computer live VPS desktop (Ctrl+Alt+K)",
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
