# Security policy

wingtip runs on your desktop and can move your mouse, type, and run gated shell commands. We treat its security surface seriously.

- **Shell gate:** only read-only allowlisted commands auto-run; destructive/privileged/unknown commands require explicit interactive confirmation and time out to *deny*. Nothing ever runs elevated.
- **Frames/voice:** never leave the machine in local modes; wingtip makes no telemetry connections of its own (the only optional network calls are: your configured model endpoint, downloads you explicitly request, and GitHub Releases for self-update — all visible in `wingtip doctor`).
- **Self-update:** verifies SHA256SUMS of every release asset before the atomic swap.
- **Secrets:** API keys live in `~/.config/wingtip/wingtip.toml` with 0600 permissions; never in shell history, never logged.

## Reporting a vulnerability

Please open a private security advisory on the repository (GitHub → Security → Advisories) or contact the maintainers via the repo's contact points. Do not open public issues for vulnerabilities. We respond within 72 hours where possible.
