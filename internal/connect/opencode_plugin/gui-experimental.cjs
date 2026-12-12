"use strict";

// Native OpenCode Desktop (v2.2+) GUI plugin for Karpat Agent Computer.
// Embeds the live interactive VPS Linux desktop directly in an OpenCode side panel,
// adds a 1-click titlebar toggle button, and registers the /computer slash command.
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

    function currentSession() {
      return ctx.sessions && typeof ctx.sessions.current === "function" ? ctx.sessions.current() : null;
    }

    function togglePanel() {
      const s = currentSession();
      if (!s || !ctx.layout) return;
      const st = typeof ctx.layout.state === "function" ? ctx.layout.state(panelKey, s) : "";
      const sideOpen = ctx.layout.side && typeof ctx.layout.side.opened === "function" && ctx.layout.side.opened(s);
      if ((st === "active" || st === "visible") && sideOpen) {
        if (typeof ctx.layout.side.toggle === "function") ctx.layout.side.toggle(s);
        return;
      }
      if (typeof ctx.layout.open === "function") {
        ctx.layout.open(panelKey, s, { tab: "select" });
      }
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
          title: "Toggle Karpat Computer live VPS desktop",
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
          enabled: !!currentSession(),
          run: togglePanel,
        };
      });
    }
  },
});
