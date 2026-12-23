---
name: pr-verification-workflow
description: >
  Default Master-Orchestrator + Independent Verification Gate workflow for Compute PRs.
  Use for all Tier 1 (standard features, bugfixes, UI, CLI/API) and Tier 2 (high-risk)
  changes to route models smartly, keep token usage low, eliminate author bias, verify
  tests and UI screenshots independently, and enforce a zero-leftovers Merge-Ready hand-off.
---

# PR Verification Workflow (Master-Verifies-Worker)

This skill is the default execution and verification playbook for Compute tasks. Its goal is **100% merge-ready delivery with zero leftovers** while **minimizing token consumption**.

The core separation of concerns:
- **Worker Subagent(s)** absorb messy codebase reading, edits, and local test iteration in disposable context — and **never** self-certify or open the PR.
- **Master Orchestrator** stays lean, owns hard upfront thinking, independently verifies the resulting `git diff`, runs real tests and visual screenshot checks itself, audits for leftovers, and hands the user a Merge-Ready PR.

---

## Phase 1: Think-First, Tier Classification & Model Routing

Before spawning any worker, the **Master** performs the high-leverage thinking upfront:

1. **Inspect & Diagnose First**:
   - Check `git status --short` and read only the key entry-point files (or dispatch a cheap `research` subagent to locate files/symbols and return a compact map).
   - If the task has an unclear root cause, cross-layer contract (`pkg/api` + server + CLI + `web/`), or subtle concurrency/state invariants, **reason through the exact root cause and design in the Master first**. Never outsource architectural decisions to a cheap worker.
2. **Classify Risk Tier**:
   - **Tier 0 (Trivial)**: Docs, typos, single-file mechanical fix (< ~30 LOC, no UI/API/runtime behavior change). Skip subagents; Master edits and runs Phase 3 checks + No-Leftovers Audit.
   - **Tier 1 (Standard — default)**: Features, bugfixes, UI changes, CLI/API changes, script/build fixes. Master + 1 Worker (or parallel Workers strictly for disjoint files).
   - **Tier 2 (High-Risk)**: Networking (`internal/network`, `internal/node/network`), DB migrations (`internal/store/migrations`), auth/RBAC, runtime/host cutover (`internal/runtime`, `scripts/`), or multi-subsystem refactors. Tier 1 + 1 fresh zero-context Reviewer on the final diff.
3. **Route Subagent Models Dynamically by Cognitive Load (Not Line Count)**:
   Inspect the models and capabilities exposed by your current harness/environment and pick the best fit dynamically — do not assume or hard-code specific model names:

| Subagent Role | When to Use | Capability Profile to Pick |
| :--- | :--- | :--- |
| **Explorer / Researcher** | Locate files, trace call sites, summarize existing tests/schemas | **Fastest / lightest** available model (read-only if supported) |
| **Standard Worker** | Well-specified edits where Master already designed the approach, files, and edge cases | **Balanced / cost-efficient** coding model |
| **Deep-Reasoning Worker** | Hard problem-solving during implementation: race conditions, `nftables`/networking, Firecracker/QEMU/Podman internals, complex state machines, tricky debugging | **Strongest available reasoning** model |
| **Zero-Context Reviewer (Tier 2 only)** | Independent adversarial review of final `git diff` against acceptance criteria & upgrade safety | **Strong** model (prefer a distinct model family if the harness exposes one) |

> **Token rule**: Under-powering a hard task causes 2–3 failed retry loops that burn far more tokens than using a strong model once. Conversely, never burn a heavy reasoning model on pure file discovery.

---

## Phase 2: Worker Dispatch & Compact Handoff

Give each Worker a tight, unambiguous brief:

```markdown
## Task
<1-3 sentences: exact problem and desired outcome>

## Scope & Files
- Target files/packages: <paths>
- Out of scope: <what NOT to touch>
- Read `AGENTS.md` before editing.

## Acceptance Criteria
1. <Concrete, testable behavior>
2. <Edge cases / error handling / cleanup>
3. <Tests to add or update>

## Constraints
- Run fast local tests for changed packages **and relevant sibling regression tests** (not just the new test you added), and regenerate synced artifacts if needed
  (`web/src/lib/types.generated.ts` for `pkg/api`; `internal/gui/assets/` for `web/`, preferring `make build-ui` when available).
- Do NOT commit, push, open a PR, or claim final completion — the Master runs final verification.
- Clean up any temporary files or background processes you start.

## Required Handoff Format (< 200 tokens)
- **Changed files**: <list>
- **Summary**: <2-4 concise bullets of what changed>
- **Local checks run**: <command -> PASS/FAIL>
- **Caveats / edge cases**: <anything the Master should double-check>
```

---

## Phase 3: Master Independent Verification Gate

When the Worker finishes, the **Master** independently verifies everything. Never trust a worker's self-report without checking.

### 3A. Independent Diff & Scope Review
1. Run `git status --short && git diff --stat && git diff --check`.
2. Inspect the actual `git diff` (and any new files) for:
   - Scope discipline (no unrelated edits, debug prints, commented-out code, or stray TODOs).
   - Error handling, context cancellation, resource cleanup, and input validation.
   - Synced generated artifacts:
     - `pkg/api` changed → `web/src/lib/types.generated.ts` regenerated and clean.
     - `web/` changed → `internal/gui/assets/` rebuilt and up to date.

### 3B. Automated CI-Parity Checks (Run Only What Applies)
- **Go changes**:
  - `gofmt -l ./cmd ./internal ./pkg` (must output nothing)
  - `make vet`
  - `go test -race -count=1 <changed packages>` (and `make test` when cross-cutting). If `-race` fails because `CGO_ENABLED=0` or `gcc` is missing, retry with `CGO_ENABLED=1 CC=cc go test -race ...` before falling back.
- **Web (`web/`) changes**:
  - `make build-ui` (prefers Bun, falls back to npm) or `cd web && ([ -d node_modules ] || npm ci) && npm run typecheck && npm run build`
  - `make test-web`
- **Scripts / Compose changes**:
  - `shellcheck -S error scripts/*.sh`
  - `make validate-compose`
- **Tier 2 / Host-state changes**:
  - Verify dirty-state upgrade test exists and passes without touching unrelated host rules/state.

### 3C. Visual & Runtime Verification (Master-Executed)
- **UI (`web/`) changes**:
  1. Render the affected UI against the built `internal/gui/assets/` (e.g., via `vite preview` or a lightweight mock HTTP server following `web/tests/auth-gate.test.mjs` when auth/API mocks are needed).
  2. Capture screenshot(s) of the affected view(s) and key states (default, interactive/changed state, empty/error state if applicable) into a temporary path **outside the repo** (e.g. `/tmp/verify-<feature>.png` — using headless Chromium `--screenshot=...` for static/unauthenticated views or CDP `Page.captureScreenshot` for interactive flows).
  3. **Inspect every screenshot yourself** (using `read_file` on the PNG) — actively check for layout overlap, clipping, broken styling, contrast, unreadable text, or console errors.
  4. Stop any temporary server/browser process you started. Keep `/tmp/verify-*.png` outside git so it can be embedded in the Merge-Ready Report without dirtying `git status`.
  5. **Never commit screenshots to the repository.**
- **Backend / CLI / Runtime changes**:
  - Run a real behavioral/integration test or live probe where the environment allows (e.g., compiled binary invocation, HTTP handler/end-to-end test, or `./scripts/smoke-deploy.sh` on a live KVM host).
  - If an environment prerequisite is missing (e.g., no `/dev/kvm` or no running daemon), state that explicitly under **Checks NOT Run**.

### 3D. Tier 2 Zero-Context Review (Only for Tier 2)
Spawn one fresh reviewer with **zero prior conversation history**, passing only:
- The acceptance criteria
- `git diff` (plus new files)
- Prompt: *"Actively hunt for bugs, edge cases, fail-open paths, missing cleanup, or legacy host-state regressions. Output a compact table (< 250 tokens) of verified defects with file:line citations, or `PASS — no defects found`."*

### 3E. No-Leftovers Audit (Must Be 100% Clean)
Verify every item before committing:
- [ ] `git status --short` shows only intended tracked/new files (no temp scripts, logs, binaries, VM disks, or `.png` screenshots).
- [ ] `git diff --check` produces zero output.
- [ ] No leftover background processes, dev servers, test containers, or sandboxes running from verification.
- [ ] Generated artifacts (`types.generated.ts`, `internal/gui/assets/`) are freshly rebuilt if their sources changed.
- [ ] All PR template sections (`.github/pull_request_template.md`) are ready, including **Upgrade & Host-State Impact** if applicable.

---

## Phase 4: Fix Loop & Escalation (Token-Safe)

If Phase 3 finds defects:
- **Small defect (< 15 LOC, unambiguous)**: Master fixes it directly rather than paying for a full subagent round-trip.
- **Larger defect**: Send the Worker a tight `< 150`-token punchlist (exact `file:line`, failing command/screenshot symptom, expected behavior).
- **Cap at 2 fix loops**: If still failing after 2 rounds, stop looping — either take over directly with the Master's strong model or report the exact blocker to the user.
- **Delta re-verification**: Re-run only the failed check/screenshot first; once fixed, run one clean final verification pass.

---

## Phase 5: Finalize & Merge-Ready Hand-Off

- **PR delivery flow (default)**: Commit with scoped message, push branch, open PR targeting `dev` with `.github/pull_request_template.md` filled out and real evidence attached.
- **Local-only mode** (when explicitly requested): Skip commit/push/PR, leave the worktree clean and verified.

Present a concise **Merge-Ready Report** to the user:

```markdown
### Merge-Ready Report
- **PR**: <URL or "Local-only (no PR)">
- **Tier & Routing**: <Tier 0/1/2 + models/roles used>
- **What Changed**: <2-4 concise bullets>
- **Verified (Master-executed)**:
  - `<command>` — PASS
  - Visual/Runtime check — PASS (include screenshot paths or embed if UI)
- **Not Run (and why)**: <e.g., `make test-features` — no `/dev/kvm` in this environment, or "None">
- **No-Leftovers Audit**: Clean (`git status`, `git diff --check`, generated assets synced, no stray processes)
```
