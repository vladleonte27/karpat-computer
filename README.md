# karpat-computer

Your AI agent gets its own computer on a cheap VPS. You watch live in your browser and can take over anytime.

### Hand this to your AI agent

```text
Install https://github.com/vladleonte27/karpat-computer for my agent: read SKILL.md and set it up.
```

Works in **Claude Code**, **OpenCode**, **Codex**, **Cursor**, and **Gemini CLI**. Runs on **any Linux VPS under $5/mo** (2 vCPU / 4 GB RAM is plenty), or launch one in one click on **[KarpatCloud](https://karpat.cloud/vps)**.

---

## What you get

- **Live watch + instant Take Over:** Open `http://127.0.0.1:7700/view` to watch your agent click and type in real time with an animated pointer and live action log. Hit **Take Over** to pause the agent and control the browser yourself (logins, 2FA, CAPTCHAs, checkout), then hit **Hand Back**.
- **Single ~8 MB static Go binary:** Zero Python, Node, Playwright, Docker, or noVNC bloat. ~15 MB daemon RAM and **0% idle CPU** (live screencast only streams while you are watching).
- **Ref-driven browser control (10x-30x fewer tokens):** Uses Chromium's accessibility tree compacted to sequential refs (`e1`, `e2`, ...) with structured `"what changed"` diffs instead of sending full screenshots every step.
- **Steer box + automatic safety stops:** Send live notes mid-task; automatic `STOP` pauses on password fields, 2FA, CAPTCHAs, and payment pages.
- **Locked down by default:** Binds `127.0.0.1:7700` only (accessed over SSH tunnel), 256-bit Bearer token auth, and `HttpOnly; SameSite=Lax` viewer session cookies.

---

## Manual setup (3 steps)

### 1. Install on your VPS (Ubuntu 24.04 / Debian 12)

```bash
curl -fsSL https://raw.githubusercontent.com/vladleonte27/karpat-computer/main/install.sh | sudo bash
```

Read your generated token once:

```bash
sudo cat /etc/karpat-computer/token
```

### 2. Open an SSH tunnel and the live viewer

```bash
ssh -N -L 7700:127.0.0.1:7700 root@<VPS_IP>
```

Open in your browser:

```text
http://127.0.0.1:7700/view?t=<TOKEN>
```

*(Sets an `HttpOnly` cookie and immediately redirects to clean `http://127.0.0.1:7700/view`.)*

### 3. Connect your coding harness

**Claude Code:**
```bash
claude mcp add --transport http karpat-computer http://127.0.0.1:7700/mcp \
  --header "Authorization: Bearer <TOKEN>"
```

**Cursor / OpenCode / Codex / Gemini CLI (MCP HTTP config):**
```json
{
  "mcpServers": {
    "karpat-computer": {
      "url": "http://127.0.0.1:7700/mcp",
      "headers": { "Authorization": "Bearer <TOKEN>" }
    }
  }
}
```

For stdio-only harnesses, download the release binary for your OS from [Releases](https://github.com/vladleonte27/karpat-computer/releases) and use `"command": "karpat-computer", "args": ["mcp", "--url", "http://127.0.0.1:7700", "--token", "<TOKEN>"]`.

Full harness-specific setup instructions (Claude Code, OpenCode, Codex, Cursor, Gemini CLI) live in [SKILL.md](./SKILL.md).

---

## Build from source

Requires Go 1.24+. Zero external Go dependencies.

```bash
go test ./...
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o karpat-computer ./cmd/karpat-computer
```

Prebuilt binaries for Linux (`amd64`, `arm64`), macOS (`arm64`, `amd64`), and Windows (`amd64`) are published on the [Releases](https://github.com/vladleonte27/karpat-computer/releases) page.

## License

[MIT](./LICENSE)
