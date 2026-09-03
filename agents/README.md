# agents/

Files that drive AI-agent runs on this repo. Nothing here is shipped.

- `PLAN.md` — the spec. Authoritative scope and design.
- `PROGRESS.md` — gate evidence and decisions from agent runs; resume point.
- `ORCHESTRATOR.md` — lead-agent prompt: `claude "$(cat agents/ORCHESTRATOR.md)"`.
- `AGENT_PROMPTS.md` — worker prompts W0–W5 plus the shared §0 preamble.
- `FINISH.md` — lead-agent prompt to take the repo to v0.3.0.
- `host-to-test.md` — local, git-ignored: hosts offered for real-hardware gates.
