# Research synthesis: OpenAI Skydive, NVIDIA NOCA, and the design of wingtip

*wingtip Milestone 1 — research & design document. Compiled 2026-12-25.*

This document records what wingtip learned from OpenAI Skydive (primary competitor) and NVIDIA NOCA (safety patterns), and how those findings shaped the design. Sources are listed at the end.

## 1. OpenAI Skydive

### What it is

Skydive is a mode of the ChatGPT desktop app (macOS first; Windows rolling out as of Dec 18, 2026) that lets ChatGPT see your screen and operate your computer in real time, driven by typed or voice instructions. It is included with ChatGPT Pro / Business Premium tiers and consumes those plans' usage limits; the GPT-6 model family powers it (evaluated with GPT-6.1 Terra).

### The genuinely good parts (what we must match)

1. **Live feel, not screenshot ping-pong.** Skydive streams a live video feed of the entire desktop (and continuous audio when speaking) into the model — the model sees the screen change *even while its action is in flight*, and often starts working on the first step while the user is still describing the rest of the request. The perceived responsiveness is the product.
2. **Voice-first collaboration.** Voice goes straight into the model as streamed audio; the user can switch between text and voice mid-session. The agent speaks back while it works.
3. **User is always above the agent.** Skydive "always prioritizes user inputs over agent inputs": moving the physical mouse takes over instantly; escape-escape or the on-screen stop button ends the session. It never fights the user for the cursor.
4. **Visible intent & progress.** Overlays show what it is doing: text, annotations, circles drawn where you should click, cursor-speed control (slow it down to watch, or speed it up).
5. **Sensitive-action review.** It pauses for review before sending messages or permanently deleting files — a separate safety layer reviews each action and what it is about to say.
6. **Privacy posture (claimed).** No retention of screen video/audio; only transcripts, screen text summaries, and action records kept when safety checks flag concerns.

### Where it falls short / locks you in (what wingtip fixes)

1. **No Linux at all.** macOS/Windows only.
2. **Cloud-only.** Frames and audio always leave the machine; no local-model option, ever.
3. **Subscription-gated hours.** Pro tiers get 5–25 h/week of "acting or listening" allowance; regional exclusions (EEA/UK/CH at launch).
4. **No user-controlled model choice.** One vendor's models, one pace of improvement.
5. **No user extensibility.** No user skills, notes, or personality files the user owns.
6. **App gravity.** It's a feature of a closed desktop client, not a tool you can script, self-host, or fork.

### Speed claims for calibration

"Over 10× faster than ChatGPT's previous computer use"; response latency "17× (Default) / 26× (Fastest) faster"; typical task ~2 min vs ~11 min. Real-world pace is bounded by app and website response times — the agent must *wait for the world*, which is exactly why wingtip's `@W` (watch-until-change) and settle windows matter more than raw model speed.

## 2. NVIDIA NOCA (briefly — ideas only)

NOCA (Apache-2.0) is a computer-use agent and CLI for desktop/browser/terminal workflows on **isolated target machines** (Multipass VMs or SSH), with a Python agent in an OpenShell container, HTTPS controller services on the target, MCP tooling, and X11-based control. Its ideas worth borrowing — and wingtip deliberately keeps *none* of its Docker/VM/X11-only bloat:

1. **Observation-bound actions.** NOCA ties actions to what was actually observed on the target. wingtip generalizes this into the **pre-click diff check**: before executing a click, the exact target box is re-diffed against the frame the model made its decision on; if that spot changed while the model was generating, the stale click is cancelled and the model re-looks. Clicking blind is structurally impossible.
2. **Action transactions + reconciliation, not replay.** NOCA groups actions and reconciles state after interruption instead of replaying them. wingtip logs every executed action into context before replanning (barge-in, takeover, error) so nothing double-submits, and rebuilds the plan against the freshly observed screen.
3. **Exact-call approvals.** NOCA's configurable tool approvals map to wingtip's `@X` shell gate: read-only allowlisted commands auto-run; destructive/privileged/unknown commands require an explicit interactive confirmation with timeout-deny.
4. **Audit trail.** Every action is journaled with timestamps and outcomes, inspectable after the run.

Discarded on purpose: the sandbox/VM isolation model (wingtip runs *with the user, on the user's own desktop*, guarded by pre-click diffs, takeover, and the shell gate — not against an isolated lab target), the HTTPS controller services, MCP servers, and the X11-only assumption.

## 3. Synthesis: wingtip's design decisions

| Finding | wingtip decision |
| --- | --- |
| Live-feel is the product | Two independent loops; inner loop streams one action per turn with settle windows; `@W` watches screen changes and wakes on interrupt; tooltip speech keeps the user continuously informed |
| User > agent, always | Hardware takeover guard (evdev, X11 fallback) pauses the inner loop on *any physical* input; two-stage barge-in (VAD → confirmed STT) aborts streams and timers |
| Visible intent | Click-through cursor tooltip near the pointer with every model line, plus a minimal floating pill + chat; `@Q` choice cards for questions |
| Sensitive-action review | `@X` gate (allowlist / denylist / confirm), timeout-deny; nothing elevated ever runs |
| Cloud lock-in is the weakness | Three inference modes: any cloud key, any existing local server, managed `llama-server` — same protocol either way |
| Speed is bounded by the world | `@W` wait-until-change, settle-until-stable, screen-diff gating (no unchanged frame is ever re-sent) |
| Privacy | Fully local mode: frames never leave the machine; local STT/TTS; no telemetry |
| Linux desktop fragmentation | Clean `CaptureBackend` / `InputBackend` / `OverlayBackend` / `TakeoverMonitor` / `AudioBackend` interfaces, auto-detected per session (Wayland portal, wlroots screencopy, XShm/XTest), `wingtip doctor` with exact fix commands |
| Bloat is the other weakness | Pure Go single binary; no Electron; ~15–30 MB idle RSS; no tight pixel-poll loops; static GBNF keeps tokens (and KV cache) hot |

## Sources

- OpenAI — Meet Skydive: https://openai.com/index/meet-skydive
- OpenAI Help Center — Using Skydive on Mac and Windows: https://help.openai.com/en/articles/20001745-using-skydive-on-mac-and-windows
- Zapier — OpenAI Skydive: What It Is and How to Use It: https://zapier.com/blog/openai-skydive
- Reuters — What is OpenAI's Skydive: https://www.reuters.com/technology/what-is-openais-skydive-how-does-it-let-chatgpt-run-your-computer-2026-12-15
- MacStories — Skydive Redefines Computer Use: https://www.macstories.net/stories/openais-skydive-redefines-computer-use-again
- NVIDIA NOCA docs (agent overview, safety, lite mode): https://docs.nvidia.com/noca/docs/agent/overview
- NVIDIA NOCA repository: https://github.com/NVIDIA/NOCA
- xdg-desktop-portal ScreenCast / RemoteDesktop specs: https://flatpak.github.io/xdg-desktop-portal/
