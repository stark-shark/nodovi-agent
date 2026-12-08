# Nodovi agent

The agent that connects a machine's local AI models to
[Nodovi](https://nodovi.com). Then cloud apps can call them through an
OpenAI-compatible API, with no open ports.

```
cloud app ──HTTPS + API key──▶ api.nodovi.com ◀──outbound WSS── nodovi agent ──▶ llama-server (127.0.0.1)
```

- **Outbound only.** The agent dials `wss://api.nodovi.com/agent/connect`
  and holds that connection. It never listens on a port.
- **Loopback by default.** It talks to your model server on `127.0.0.1`. A
  private-network address needs `--allow-lan`.
- **The owner has the last word.** A local policy file can pause the
  machine, limit models, cap tokens or set quiet hours. The cloud can only
  tighten these, never loosen them.
- **No prompt logging.** The agent never logs prompt or completion content,
  API keys or tokens.

This repository is published from Nodovi's main codebase on every agent
release. Report issues here; pull requests are welcome and are applied
upstream by hand.

## Install

macOS and Linux:

```bash
curl -fsSL https://nodovi.com/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://nodovi.com/install.ps1 | iex
```

Both scripts download the archive for your platform from this repository's
[latest release](../../releases/latest) and check it against
`checksums.txt`. The scripts are in [`install/`](install/). You can also
download and verify by hand:

```bash
sha256sum -c checksums.txt --ignore-missing
```

## Use

```bash
nodovi up --backend http://127.0.0.1:8080   # first run prints a code to approve in your dashboard
nodovi service install                      # keep it running in the background
nodovi status
```

| Command | What it does |
|---|---|
| `nodovi up` | Connect this machine. The first run shows a code to approve; later runs reconnect. |
| `nodovi run` | Connect using `NODOVI_NODE_TOKEN` (scripted installs). |
| `nodovi status` | Show which machine this agent is linked to. |
| `nodovi logout` | Forget this machine's credentials. |
| `nodovi service install [--system]` | Run in the background (also `uninstall`, `start`, `stop`, `restart`, `status`). |

Credentials are saved to `<config dir>/nodovi/credentials.json` (mode 0600).
`<config dir>` is `~/.config` on Linux, `~/Library/Application Support` on
macOS and `%AppData%` on Windows.

## Owner policy

Optional file at `<config dir>/nodovi/policy.json` (or `--policy`). A missing
file means no extra limits.

```json
{
  "paused": false,
  "allowed_models": ["qwen2.5-7b-instruct"],
  "max_tokens_cap": 2048,
  "quiet_hours": [{ "days": ["mon", "tue", "wed", "thu", "fri"], "start": "09:00", "end": "17:00" }],
  "remote_model_control": false
}
```

The same file configures bots, agent harnesses and MCP servers. See the docs
at https://nodovi.com/docs.

## Model servers

- **Supported today:** llama.cpp's `llama-server`, including router mode,
  which serves several models and loads or unloads them on request.
- **Not yet:** Ollama, vLLM, LM Studio.

## Protocol

The agent ↔ relay protocol is in [`docs/PROTOCOL.md`](docs/PROTOCOL.md).

## Build from source

Go 1.25 or newer.

```bash
go build -o nodovi ./cmd/nodovi
go test ./...
```

## Security

See [SECURITY.md](SECURITY.md). Please don't open public issues for
vulnerabilities.

## License

[Apache License 2.0](LICENSE).
