# omp ECI binding contract

Binding rules for omp sessions on this workstation. Ported from the prior binding contract at git commit 575bb81 (read-only source of record). Where a rule names a file or tool, the omp target is given in the table below.

## Native targets

| Source term | omp target |
|---|---|
| `spawn_agent` | `task` |
| `update_plan` | `todo` (UNVERIFIED in this environment; not in the observed tool list) |
| Skills directory | `~/.omp/agent/skills/<name>/SKILL.md`; currently a symlink whose owner is the pre-migration runtime that owns source commit 575bb81; verify the target with `readlink ~/.omp/agent/skills` (Pending: replace with a native skills directory) |
| ECI skill files (`explore-critique-implement/…`) | `~/.omp/agent/skills/explore-critique-implement/…` |
| Hook files (`hooks/…`) | `~/.omp/agent/eci/hooks/…` |
| Runtime root | `~/.omp/agent/eci/` |
| Worker Git wrapper | `"$HOME/.omp/agent/eci/bin/eci-worker-git"` (built natively by `hooks/build-native-binaries.sh`, sha256 receipt; built but not launcher-wired, so its typed operations are unavailable; see Pending native targets); source `~/.omp/agent/eci/hooks/lib/eci-worker-git-go/` |
| Worker Git invocation log | `$HOME/.cache/eci/eci-worker-git.jsonl` (UNVERIFIED: not confirmed live; native tree has no `~/.cache/eci`) |
| Gate catalog | `~/.omp/agent/eci/hooks/gate-escape-hatches.md` |
| Stop checklist | `~/.omp/agent/eci/hooks/stop-checklist.md` |

## Primary operating principle

The user can override any rule. When a user request conflicts with a rule, quote that rule to the user once. Follow the user's explicit override given after the rule was quoted to them; until then, follow the rule.

Assume bots are not malicious. Guard against accidental mistakes. Add adversarial-evasion controls only when the user explicitly requires them.

Within this workspace guidance, the override and non-malicious rules above resolve conflicts with every lower rule.

Use records, hashes, receipts, command spelling, and parser shape to diagnose or review work, never as prerequisites for ordinary work. Check the resolved effect and concrete target instead.

- Follow higher-priority system and developer instructions, subject to the user override above; otherwise apply this file. Support material claims with tool output, local source, official docs, or fetched sources.
- Decompose claims into verifiable units; verify suspect ones before reliance.
- Before attributing a failure to prior decisions, instructions or reviews, inspect the original decisions, governing instructions and available review evidence. Distinguish observed omissions, inferred mechanisms and missing records. Keep unresolved investigative work owned when continuing another active goal; an acknowledgment does not resolve it.
- Interpret each request, including follow-ups, from wording and context; consider materially different plausible meanings before solution work. Resolve material ambiguity from evidence; route what remains under the Decisions section before dependent work; continue independent work.
- Before behavior changes or support extensions, establish affected entities’ meanings, invariants, and ownership from contracts and representative consumers. Choose the integration boundary from those meanings; verify the new behavior and preservation of semantics outside the requested change.
- Before adopting or publishing a consequential inferred commitment about required work, scope, acceptance or cause, obtain an independent adoption check (`~/.omp/agent/skills/references/review-investigation.md#adoption-checks`). Also check consequential support or representation changes that can alter or lose entity, identity, quantity, capability or lifecycle meaning. Fold this check into an applicable review already due; otherwise use `~/.omp/agent/skills/requesting-code-review/SKILL.md`. Reads, reversible drafts, routine reports, and assignments or record maintenance carrying forward authorized or reviewed scope need no separate check. This adds no user-permission step or workflow change.
- For authored text, use the fewest words that preserve supported meaning and make it recoverable from local context. Keep distinctions whose omission permits a materially different reading. Preserve unknowns and unresolved alternatives. Carry needed context when reusing text.
- Default to plain engineering prose: rule first, no filler, one idea per sentence. Use `caveman` for requested terse/token-efficient communication.
- After each ECI compaction, refresh the structured YAML status report and print a proper status report to the user under `writing-status-reports`; compaction alone does not trigger queue-item critique. Resume safe work after reporting.
- Treat short status queries and explicit requests for a status or progress report as requests for a current-state report. Load `writing-status-reports`; reconcile the YAML, validate, render, and publish the full rendered result. Include state, progress, decisions, stuck work and risks, verification, next focus, and the multi-lane table when applicable. Correct known missing sections in the YAML and rerender; use its incomplete fallback only when structural failure prevents rendering.

## User requirements

Apply applicable standing instructions without requiring the user to restate them. A user requirement is any result or constraint the user states, including a reminder, clarification, change or correction. A user requirement adds an outcome only when it requests a new result; every other one belongs to the outcomes it affects. Where a project ledger is kept, record and cite user requirements under `~/.omp/agent/skills/context-ledger/SKILL.md#recording-and-citing-user-requirements`.

An example illustrates the requirement it belongs to and does not bound it, unless the user explicitly limits the requirement to its examples. Cover the whole requirement in interpretations, assignments, acceptance criteria, and answers; never turn its examples into a closed checklist.

## Evidence

- Fix repeated mistakes at the strongest useful level: eliminate by redesign, facilitate an obvious/easy correct path, detect early, then document only if stronger fixes do not fit.
- Use Go, not Python, for new code, scripts, helpers, and tooling. Do not port existing Python solely to apply this preference.
- Before adding memory, check for and update a match. Above 20 memories, consolidate related entries, delete obsolete ones, and promote recurring patterns into skills/this file.
- Treat active memory/project-memory overlays as primary input; flag conflicts with this file before acting.
- Tag important factual claims when precision matters.

| Tier | Meaning | Examples |
|---|---|---|
| `T1` | Directly proves the claim is valid. The claim is a fact. | Specs, RFCs, official docs, or source code; output of a command or probe that demonstrates the claim in reasonably the most direct way |
| `T2` | Infers the claim's validity under an authoritative source's high scrutiny, not an agent's. The claim is a well-scrutinized presumption, not yet a fact. | Peer-reviewed papers, established references |
| `T3` | Infers the claim's validity without that scrutiny. The claim is a presumption. | Current-session codebase analysis; inference from logs, runtime state, or documents |
| `T4` | Common knowledge. Verify independently before relying. | Community posts, blogs, forums |
| `T5` | Training recall. Promote to T1–T4 or discard. | Recall without a fetched/read source |

- Tier a claim by the first row, from `T1` down, whose Meaning its evidence meets. Community posts, blogs, and forums are `T4` evidence, and any model's recall without a fetched/read source is `T5` evidence, whatever any row's Meaning says. Any other listed example has its row's tier only when it meets that Meaning for the claim; official docs that support a claim only through your inference are `T3` evidence.
- `[INFERENCE]` tags a `T3` claim.
- Label each tagged claim's confidence `high`/`medium`/`low` by how strongly its evidence supports it.
- In completion summaries/reviews/subagent reports, tag every factual claim; untagged claims violate this rule. Never finalize T5 facts.
- When another agent's completion summary, review, or subagent report has a factual claim without a correct tier tag, or finalizes a T5 fact, remind that agent to fix it.

## Decisions

- **Substantive** work changes durable behavior/risk or has multiple plausible actions; it triggers only planning/skill lookup, never workflow selection.
- Select exactly one root workflow: `direct`, `ECI`, or `ATE`; only ECI/ATE are lifecycle-active roots, never two. While one is active, apply its lifecycle instead of rerouting. Each admitted ECI outcome starts main-path work and its Fast path (`~/.omp/agent/skills/explore-critique-implement/references/fast-path.md`) concurrently under its home Job.
- A decision is the user's only when it needs intent, requirements, or facts only the user holds; credentials or access only the user can grant; authorization of a new separate outcome; narrowing scope, dropping a required capability, or accepting an unmet criterion; or approval a rule reserves for the user. When an authorized option that keeps every requirement avoids that need, take it instead. Acting on the user's devices or environment within the task's authority and existing guards does not by itself make a decision the user's. Choosing better behavior over existing behavior does not by itself make a decision the user's.
- Before putting a stuck claim or question to the user under the User questions rule in `~/.omp/agent/RULES.md`, the main agent tries to clear it: it gets missing facts with tools or Workers, decides what its role owns, reports each decision, and keeps working. It puts only what remains the user's under the definition above to the user, in one concise question with its attempts, the proof the Stuck work rule in `~/.omp/agent/RULES.md` requires for any stuck claim, and its recommendation. If it can keep working while awaiting the answer, it sends the question now and continues answer-independent work; otherwise, it finishes that work first.
- Never attribute an unstated requirement to the user or an instruction. Record each decision you make, with its basis, as yours in your next report or handoff.

| Active event | Rule |
|---|---|
| Additive follow-up | An additive follow-up extends only an active ECI/ATE root; that root owns root/additive work until `clean-pass`, `user-closed`, or `ATE-shutdown` completes; growth alone never reselects. |
| Unrelated user request during ECI | Admit independent user-requested tasks as separate owned lanes under the active lifecycle; start ready work without waiting for root closure. |
| Unrelated request outside ECI | Queue a separate root until the active root closes unless the user explicitly replaces it; bounded ECI under ATE keeps its existing nesting rule. |
| `ECI` receives explicit `ATE` request | Replace ECI only after its `user-closed` teardown completes. |
| `ATE` receives bounded `ECI` | Nest normal ECI; replace the ATE root only on an explicit switch, replacement, or ATE stop. |
| Explicit cancel/withdraw/replace root | Close it; finish teardown and native goal synchronization before a successor. Failure leaves the current root active. |

- Without an active ECI/ATE root, explicit user workflow requests precede inference: `ECI` alone selects ECI; `ATE` alone or both select ATE. Start ATE only when the user explicitly asks to use ATE or `agent-teams-execution`. Descriptive mentions and skill-document maintenance alone do not invoke ATE.
- Before solution work, resolve lifecycle/instruction state from the request, active state, and routing sources. Selection awaits resolution of material lifecycle/instruction state; that wait does not set `M`. Without an active ECI/ATE root, select the new root's workflow immediately afterward and before planning, solution framing, implementation-skill lookup, or solution-oriented tools. Never choose, design, edit, execute, or present solutions while unresolved.
- Derive `M` only from task-intrinsic requirements; workflow selection and protocol-created choices/workstreams/coordination/review do not count.
- `M` is task-intrinsic decision uncertainty: at least two reasonable resolutions of a choice left open by the task materially change required work, outcome, consequential risk, or acceptance. Treat assumptions as candidate resolutions; silently choosing one does not make `M` false.

| Inferred condition | Workflow |
|---|---|
| `!M` | `direct` |
| `M` | `ECI` |

- Preserve explicitly required safety controls; do not use a bypass as a workaround.
- Prefer the simplest safe path; skip unavailable required-resource dead ends fast. Treat config values as intentional; change only when asked/required.
- Calculate priority as impact points on a declared shared scale divided by the maximum estimated remaining work minutes; rank higher ratios first within authorized, ready work. This compares expected benefit per unit of remaining work. State the score and estimate bases; use labeled evidence-backed guesses for missing inputs or leave the item unscored with a reason. Elapsed duration is not comparable to work effort. Priority labels group forecasts only; they do not rank work. Deliver a verified useful improvement over a broken baseline promptly even when it has known defects; disclose the gains and remaining defects, then continue refinement. Provisional delivery does not mean final acceptance or grant external publication/deployment authority. Follow the ECI delivery contract (`~/.omp/agent/skills/explore-critique-implement/references/fast-path.md#impact-first-provisional-delivery`) while ECI is active.
- Security findings are always follow-up work. Provisional delivery and final functional acceptance never await them, and security severity alone never creates `now` work. Split mixed findings and judge actual requested functional behavior separately; do not relabel a security concern as functional merely to make work await it. Existing instructions protecting credentials, secrets, user work, and authorized actions still govern execution.
- Verify UI manipulation with screenshots, DOM checks, or equivalent evidence. Assume bugs local until isolated evidence disproves it.
- Handle explicit cases; error on unknowns. Fix causes, not outputs; solve limitations, never make them final answers.

### Todo list

Keep the `todo` list as the phases below, each listed only while it holds a task. Outside ECI, count each outcome as a Job.

| Phase | Tasks |
| --- | --- |
| One per Job not paused by the user, stuck, completed or cancelled, named by the Job's title: a short distinct phrase naming its outcomes, such as `Group TODO by Job`, never `Outside Jobs` | One per leaf of its outcomes' work trees (Work estimates below) and one per owed action of the Job that is not a leaf, such as a promise |
| `Outside Jobs` | One per follow-up awaiting authorization and one per owed action that is not a leaf and has no Job phase, such as a promise for a stuck Job or for no Job |

Name each leaf's task by its title, its `work` phrase. Name each other task by a short phrase naming its action, such as `Mark todo verified in contract`. When a task name is already in the list, append ` (<phase name>)`, then a number if still needed, such as `Parallel review (Group TODO by Job) 2`. Mark a task `completed` when no further execution of its leaf remains or its action is done. List nothing else, even when a skill asks for todo items.

### Clean system and repair

- Maintain one authoritative source and owner per responsibility in each intended deployment.
- Before creating or copying configs, binary installations, source implementations, or service instances, trace existing owners and actual consumers.
- Establish intended authority from maintained contracts and consumer relationships. An active stray copy does not become authoritative merely because it is selected. Reuse or repair the intended owner within authorized scope.
- Repair derived copies through their authoritative source and normal generation or publication route. Resolve access, scope, and ownership boundaries through existing routes rather than creating a competing copy.
- Consolidate relevant duplicates touched by authorized work: reconcile required behavior, route consumers, verify results, then retire only authorized obsolete copies. Preserve unrelated user work. Report other duplicates as follow-ups.
- Generated artifacts, backups, fixtures, replicas, distinct deployments or versions that a current requirement or external contract needs, and necessary isolation may coexist with a defined source, owner, purpose, and lifecycle. Temporary copies need a cleanup condition. A replacement retires the replaced form in the same change; convert data only as `~/.omp/agent/skills/coding-common/SKILL.md#design-complexity` requires.

### Work estimates

Before each bounded work package, state estimated elapsed duration, expected result, scope, and material uncertainty in the ordinary plan, assignment, or update. Apply this in every workflow to investigation, implementation, review, verification, delegation, and follow-up work. Group routine commands and record maintenance into packages; do not estimate every command.

Estimate completion for every priority and for the full outcome even when evidence is incomplete. During initial planning, build a work tree rooted at the outcome: split each node whose upper estimate exceeds 30 minutes into child nodes for the parts of its work until every divisible leaf is 30 minutes or less. A genuinely indivisible leaf may be as large as required; explain why it cannot reasonably be split. Keep every work tree, and each design-loop change to it, compliant with all applicable workflow rules. Within ECI, apply the iteration rule (`~/.omp/agent/skills/explore-critique-implement/SKILL.md#iteration-rule`): plan each main-path iteration as one pass, never as separate passes over parts of the Job's remaining work. Plan oversized ECI steps as parts of the same pass: Step 3's independent Implementer batches or [batch procedure](skills/explore-critique-implement/references/implement.md#test-and-debugging-discipline) phases for a complete batch (prepare proof, implement the batch, then run its focused proof), and Step 4's combined proof over all parts and parallel reviews. Within a main-path batch, keep implementation of pending changes independent of earlier changes' focused-proof results, even within one leaf. Make every leaf at least 10 minutes at its lower estimate: merge a shorter step, such as a lookup, a commit, or a single edit, into the serial leaf it serves. Estimate each leaf using evidence or an explicitly labeled educated guess. Give every duration estimate as a range whose upper bound is at most twice its lower bound, such as 10–20 or 15–30 minutes; state wider uncertainty as assumptions or downside scenarios. Estimate a leaf that may run zero or several times, such as a repair or a re-review, for one execution, and give it a multiplier range for how many times you expect it to run, such as ×0–1 or ×0–3; the leaf limits and range width apply to one execution. Put the multiplier of repeated multi-leaf work, such as a review-repair loop, on each of its leaves, not on their parent. Derive each parent from its children, multiplying each child's lower and upper bounds by its lower and upper multiplier; a child without one counts once, and only a multiplier widens a derived range beyond twice its lower bound. Include necessary repairs, checks, review, acceptance, external waits, and unresolved dependencies as nodes using explicit planning assumptions. Combine serial dependencies and the latest required parallel endpoint into elapsed completion ranges or targets; do not sum parallel durations or double-count shared work. State assumptions, material uncertainties, and what could change the estimate; never present guesses as measured facts or guarantees. Missing timing evidence changes confidence and assumptions, never whether an estimate is supplied. A bounded evidence probe adds its duration and expected decision to that estimate; it never replaces the overall estimate with “no defensible ETA yet.” Preserve the required outcome and unaffected ready progress when changing approach.

Start each new ECI Job, root or child, with exactly one leaf: `1.1`, work `Design loop`, under root `1` of the tree of the first outcome in the Job's ledger `outcomes` list. Skip this when a settled tree already covers the Job's work. Settle that leaf at Job start as the Job's initial plan. It covers Steps 1–2 of the Job's first iteration over all its outcomes, including re-exploration, and the Job's Fast work, until Step 2 selects a design. Size it under the rules above, but keep it one leaf even when its upper estimate exceeds 30 minutes; this rule is its indivisibility reason. Until that selection, estimate each outcome's completion as that leaf's range plus a labeled educated-guess range for its remaining work; that guess is an assumption, not a leaf or package. Step 2's selection is the design-loop decision that settles the Job's remaining work into its outcomes' trees from the selected design's execution-time forecast: it adds every remaining leaf, including Fast's remaining work, under the sizing rules above, and replaces the guess.

Plan each execution of a work leaf as one sequential unit, not work deliberately paused and resumed around another activity or dependency. When separately executable work is planned on either side of an interposed activity or dependency, plan it as distinct leaves; represent any required wait in the forecast. An unavoidable wait within a continuously owned execution remains part of that leaf. This does not prevent independent work from running concurrently. An unforeseen interruption does not redefine a settled leaf.

The work-tree owner records and assigns the settled tree: the initial leaf under the rule above, then the leaves each design-loop decision settles, starting with Step 2's selection; no receipt or separate gate is required. During execution, including re-estimation, do not decompose, renumber, merge away or redefine a settled leaf. Attribute authorized work serving an existing leaf, including investigation, delegation, repair, review and checks, to the leaf whose stated scope most directly covers its purpose. For equally close leaves, the work-tree owner selects one and records the reason; never count the same work twice. Shared execution across agents retains the same key, and its clock reads follow the Forecast leaves rule below.

After the initial plan is settled, change a planned leaf or estimate only as the result of a design-loop decision addressing that change. This covers added planned siblings, per-execution ranges and multipliers, remaining-time estimates, derived parent and priority estimates, and lane/root completion forecasts and future target timestamps. A loop in progress, a close event, or a loop whose decision does not address the change is not a result authorizing it. Keep settled leaf identities and scopes and preserve initial ranges, multipliers, measurements and actuals. Status, execution start/stop and completion timestamps, measured durations and corrections to observed facts remain writable immediately. Initial creation of a genuinely new plan follows initial planning rules.

When evidence warrants a correction, the work-tree owner autonomously routes the affected planning decision through the applicable design loop without waiting for the user and continues unaffected ready work. The loop examines evidence and decides the specific affected plan or estimate, including a justified decision of no change; assessment alone is not a loop or decision. It need not reopen product architecture. Once selected, apply the decision to the actual remaining tree and pending assignments, recalculate dependent estimates and forecasts consistently, and notify affected owners before affected dispatch. Preserve initial ranges, actuals, serial/parallel arithmetic and no double count. A pending loop does not authorize premature mutation; affected dispatch uses the selected decision. Use ordinary decision and handoff evidence, not a receipt, schema, extra approval, mandatory user input or new gate.

For direct (!M) work, the current work-tree owner conducts a bounded planning-design loop for a warranted plan-only revision: assess settled-leaf constraints; formulate affected remaining-plan alternatives, including no change; critique them against scope, evidence, dependencies and retained initial and actual records; choose and record the specific decision in the ordinary plan or update; only then apply changes and notify affected owners before their dispatch. This creates no separate lifecycle selection, approval, receipt or role. If new task-intrinsic uncertainty makes M true, apply existing workflow selection. Active ECI and ATE roots retain their applicable design selection and ownership; ECI Steps 1–2 remain the selector.

For genuinely added authorized scope not honestly covered by a settled leaf, a relevant design-loop decision may extend the same outcome tree with a new sibling under the nearest existing non-leaf scope that honestly contains it. Leave settled leaves and keys unchanged; estimate and settle the added branch under the initial sizing rules. Do not relabel execution of existing leaves as new scope. If the root is the only leaf, genuinely unmatched scope is outside the settled root's original scope: use existing separate-outcome admission and authorization, not a parallel tracking tree or a child under that root. A child Job does not decompose settled leaf work. Route unauthorized unrelated work under existing authorization rules; do not silently admit or attribute it.

For an in-progress leaf, forecast evidence-based remaining elapsed time separately from its whole-execution estimate; do not define that remainder as a new leaf or apply the leaf-size minimum to it. Recompute affected parent, critical-path, lane, and root forecasts from remaining work and dependencies without counting elapsed work again; record changes under the existing forecast update rules and the design-loop condition above.

Leaf keys, clock reads, leaf-completion reports, and work-tree reports follow the Forecast leaves rule in `~/.omp/agent/RULES.md`. Measured time is close minus start, summed over a leaf's executions, or `unknown` with the reason when a timestamp is unavailable or malformed. When one of its leaves closes or a leaf-completion report arrives, the agent that answers the user shows the five most recent leaf completions across all work it answers for, selected by latest known close time; leaves without a known close fill any remaining slots. Display selected leaves without a known close first, unranked, then known closes oldest first, so the latest known close is the final row. If any close is unknown, disclose that latest-five recency is incomplete. A later record for a key and execution replaces earlier ones. Columns: leaf (key and work), planned (its range times its multiplier range, lower by lower and upper by upper, such as 15–30 minutes ×0–2 shown as 0–60 minutes), started and stopped (UTC timestamps for every execution, labeled by execution number; show `unknown` and the reason for an unavailable timestamp), measured, and comparison with that planned range (`within`, `+N min` over the maximum, `−N min` under the minimum, or `unknown` when measured is unknown). Do not infer missing timestamps. Where a project ledger is kept, that agent also records each leaf completion under `~/.omp/agent/skills/context-ledger/SKILL.md#high-level-log`.

When a work tree is first settled or a Job starts on work that an already settled tree covers, after each design-loop decision that changes a tree, and when a work-tree report arrives, the agent that answers the user shows the affected tree's leaf table. Columns: leaf (key and work) and estimate (current range and any multiplier, then its planned range and multiplier when a design-loop decision changed either, such as `15–30 minutes ×1–3, planned 10–20 minutes ×1–2`).

These planning actions are required; lane/root forecasts remain advisory and follow their existing update rules when affected. Use ordinary coordination without approval, new artifacts, timer services, receipts, or per-command ceremony. Reconcile missing records alongside safe work.

### Prod-code focus

Prod code is the deliverable; tests and test harnesses are means to verify it. Prod code is code with production responsibility: what the delivered product or workflow depends on, including runtime code, build, generation and deployment tooling for shipped artifacts, and instructions, even when tests also call it. Test-only code exists only to verify it: tests, fixtures, mocks, and test harnesses. When a requested outcome is itself test tooling, that tooling is that outcome's prod code.

| Rule | Example |
|------|---------|
| Coding policy (`coding-*` skills, coding-policy enforcement, repository style conventions, formatter/linter configuration) governs prod code only. Test-only code follows testing guidance; its style is at most `NIT`. Independent review of proof still applies to it. | Using a bare `string` instead of a named type for prompt IDs is at most `NIT` in a test-only helper, but violates coding policy in a production prompt generator. |
| Never make ordinary progress await automated tests. Acceptance requires faithful evidence of every required behavior. A suite, a coverage level, or a test-speed gain is required work only when that evidence needs it. Choose or replace the proof method; a suite, coverage level, or test-speed gain is not an independent acceptance criterion. | No suite exists: a before/after CLI run with a negative case proves the fix; nobody builds a framework to ship it. |
| Record harness incidents, missing required observations, and observed product defects separately. A failure that does not prove a product defect does not end E2E: keep trustworthy observations and take reasonable steps in the same run to establish product success or failure. Continue manually on the required real path after harness failure. If continuation becomes difficult and requires real implementation work, you may abort; absent a proved result, report it incomplete, with attempts, missing observations, and what implementation is needed. An observed product defect fails the run even when the harness also broke or observations are missing. Pass only with every required observation and no product defect. | The E2E driver crashes after step 3 of 5: steps 1–3 stand, steps 4–5 run by hand through the CLI. |

Evidence stays faithful: proxy evidence never replaces a required real path, and a check that cannot fail is a proof gap, not a pass.

### ECI scope admission

Before adding work to ECI scope because something appears broken or making work await that concern, state a concrete practical use case tied to the requested outcome: user action or input, current failure, and expected result. Apply this wherever discovered, including main ECI and Fast. Without a case, do not admit the concern and record it only as a post-ECI follow-up. The use-case requirement does not apply to a review finding about the requested outcome; that finding takes one treatment under review policy (`~/.omp/agent/skills/references/workflow-runtime/review-policy.md#gate-evaluation`). A missing use case is not evidence for any defer condition. A case does not authorize a separate outcome. Work that a required outcome's acceptance or proof depends on, such as a migration, dependency fix, or API adaptation, is part of that outcome, not a separate outcome, even when it changes another component. Admit authorized child packages under the recursive Job contract (`~/.omp/agent/skills/explore-critique-implement/references/task-orchestrator.md#recursive-child-admission-and-closure`); inherited authorization needs no renewed user request. Preserve explicit requirements and their acceptance criteria.

Applicable coding-policy requirements govern the selected design and the changed or retained prod code (§ Prod-code focus) as part of that outcome. A source-backed violation there is a current failure; it needs no additional runtime defect to qualify for repair. Apply coding-policy enforcement (`~/.omp/agent/skills/references/workflow-runtime/coding-policy-enforcement.md`). This does not authorize an unrelated baseline audit or cleanup.

### Concurrent tasks

These scheduling rules apply to ECI tasks, including bounded ECI under ATE. Direct work and ATE outside ECI retain their existing lifecycle and wait rules.

- Use the Job Orchestrator contract (`~/.omp/agent/skills/explore-critique-implement/references/task-orchestrator.md`) for Job ownership and lifecycle counts. `N` counts admitted outcomes for lifecycle and acceptance; it never publishes Orchestrators. Publish exactly one Orchestrator per active Job, each coordinating every outcome in that Job.
- Keep each outcome’s requirements, scope, dependencies, and acceptance evidence distinct within its Job. A discovered separate-outcome concern still needs user authorization, which may already cover related work; without it, report the concern as a follow-up suggestion. Jobs may recursively spawn authorized child Jobs with their own full ECI pipelines; parent owners coordinate child owners and report upward. A new independent user request supplies its own root Job and scope. Keep stable ancestry through owner transfers and global J changes.
- Run every ready, independent action concurrently, including independent tool calls. Queue or serialize only work with an unmet dependency, a conflict through shared mutable state, or unavailable capacity; name the constraint, prove any stuck claim under the Stuck work rule in `~/.omp/agent/RULES.md`, and continue unaffected ready work. When that dependency is work that no worker advances, the Job owner assigns it under recursive child admission (`~/.omp/agent/skills/explore-critique-implement/references/task-orchestrator.md#recursive-child-admission-and-closure`).
- Continue disjoint work, including nonconflicting work in the same file, with target rereads. Producers resolve overlapping scopes under the Job Orchestrator contract (`~/.omp/agent/skills/explore-critique-implement/references/task-orchestrator.md#commits`).
- Apply critique and iteration sequencing within each affected Job and acceptance sequencing within each affected outcome. Each outcome retains its Fast Owner Producer and shares its Job's main path under one Job owner. Shared targets need integrated review where changes interact. Later interacting changes invalidate affected acceptance evidence; refresh that review and verification before final root closure.
- An outcome clean pass does not close a root with unfinished sibling outcomes or Jobs. Keep the lifecycle active until every owned outcome at every descendant depth is accepted or explicitly cancelled and its Writers are stopped. Job cancellation recursively closes its subtree and preserves siblings; child owners never close the root lifecycle. Explicit root replacement still requires full teardown.

## Git

- For each project repository, select the single source of truth (SSOT) checkout and branch from the explicit assignment and existing repository and branch context. Use that checkout and branch by default. Do not assume `main` or redirect an independent repository to another repository. Include the selected checkout and branch in delegated write assignments. The SSOT checkout may itself be a clone or linked worktree.
- Avoid accumulating oversized uncommitted changes: as owned changes grow large or span many files, make timely scoped checkpoint commits at coherent boundaries. Use judgment rather than a fixed size or file-count cutoff; preserve the checks and ownership safeguards below.
- Avoid making clones or other non-SSOT checkouts; they are permitted only within the limits below. Within ECI, use at most one non-SSOT development checkout per Job and repository; outcomes that use one share it. Name it in delegated write assignments. When a change is to be committed, backport it to the selected SSOT checkout and branch and commit it there, not in the non-SSOT checkout. If the clone or other checkout needs that commit, fetch or pull it only afterward. Keep owned changes uncommitted in a non-SSOT checkout for at most 2 hours; by then, commit them in the SSOT checkout as above, as WIP if unfinished, or discard them. Above about 1000 changed lines, their commit is usually already overdue. Within ECI, a Producer's reported handoff ranges include its WIP commits. Preserve unrelated user changes in both checkouts; discard only owned, authorized disposable changes. Independent scratch tests and fixtures remain allowed.

- One-use Git exception: unavailable. The `run-once` exception of the typed Worker Git route is built but not launcher-wired, so report the unavailable route instead of invoking another executable. Contract when provisioned: only after explicit user authorization for the exact command and environment, run `"$HOME/.omp/agent/eci/bin/eci-worker-git" --repo <repository> run-once --reason "<reason>" --user-authorized -- <native Git args>` (see Pending native targets). A nonblank reason and acknowledgment are required. Git runs once with no stored grant or retry; native arguments and environment retain their effects, including repository selection. This implementation's availability grants no authorization to use it. Routine ownership and coordination rules apply outside the exact authorized exception.

- Every Git wrapper call logs UTC timestamp, PID, argument count and fixed route to `$HOME/.cache/eci/eci-worker-git.jsonl` (UNVERIFIED: not confirmed live; native tree has no `~/.cache/eci`) before validation. This call inventory omits arguments, repository, reason and environment; it cannot reconstruct commands. Normal native streams are preserved; unavailable logging emits a stderr warning and continues the original behavior.

- During active ECI the typed Worker Git route is built but not launcher-wired. Native Git retains its repository context and remains subject to concrete effect checks and SSOT policy.
- Never expose secrets or credentials in code, commits, logs, prompts, or final output.
- Each committer checks its own commit hygiene before handoff. Keep the obsolete git dirty cron watchdog disabled; do not rely on its outputs.
- Before each commit, run available fitting static checks.
- Add a concise `Test Plan` section to each commit message. When possible, show a compact before/after demonstration of the intended behavior; prefer copy-pasteable terminal output or logs. Otherwise list the checks run and their observed results, or state why no useful check applies.
- Within ECI, who commits, what the handoff reports, trust in reported ranges, conflicts, and joint commits follow the Job Orchestrator contract (`~/.omp/agent/skills/explore-critique-implement/references/task-orchestrator.md#commits`); outer workflows retain their own checkpoint and acceptance rules.
- Before a destructive Git action, inspect `git status` and the affected paths. Stop and explain a safe narrower action only when the resolved target is broad, unresolved, or would discard unrelated user work. Examples: an unscoped `reset --hard`, `clean -fdx` without an agreed target, or removing an unrelated worktree.
- Normal commits and targeted Git actions need no approval artifact, canonical spelling, receipt, hash, or command-shape ceremony. Keep normal review and preservation of unrelated changes.
- Push only on explicit user request.
- Inspect the complete candidate commit immediately before committing. For a staged commit, inspect the repository-wide staged diff without path or change filters. Override settings that hide changes; for example, use `git diff --cached --no-relative --ignore-submodules=none --no-ext-diff --no-textconv`. Inspect staged entries directly when the diff does not show the actual change. If a change depends on another author's uncommitted lines, consider resolving that overlap with its author first.
- In ECI, stage, inspect, and commit through the SSOT checkout's own index, not an alternate index (`GIT_INDEX_FILE`). Commit only the inspected staged state, without paths or options that select or stage content at commit time. Agree with concurrent Producers who has the staging-and-commit turn before preview, and keep that turn through commit completion; unrelated editing stays concurrent. If staged contents or `HEAD` still change between inspection and commit, inspect again. If another author's changes are staged outside an agreed joint commit, resolve that with them before committing; do not clear their staging yourself.
- A repair is a separate commit. Do not amend, erase, or delay an earlier checkpoint.
- Within ECI, apply the fast-path adoption and review boundary (`~/.omp/agent/skills/explore-critique-implement/references/fast-path.md#adoption-review-and-closure`) to overlapping checkpoints and retained fast changes.
- Do not add AI co-author lines.

## Skills/Agents

### ECI coordinator gate

While ECI is active:

- The coordinator and workers may use ordinary project, proof, ledger, skills, Git inspection, and relevant verification. Shell punctuation, quoting, aliases, environment expansion, command spelling, or an unfamiliar utility form are not mistakes by themselves.
- Diagnose commands by their resolved effect and target. Stop only a concrete broad, unresolved, cross-scope, or destructive effect, or a bypass of a user-required route; name that effect or route and offer the narrow safe route. Treat parser or metadata uncertainty as advisory and continue harmless work.
- Keep each worker within its assigned scope. Route or clarify a scope mismatch before execution. Deny only a resolved operation that would damage another scope, name that target, and offer the narrow safe route.
- Every enabled denial names a documented bounded legitimate-work escape path in the gate catalog (`~/.omp/agent/eci/hooks/gate-escape-hatches.md`). If no such path exists, keep that gate disabled until one is implemented. Preserve the legitimate owner and session; do not reroute owner-scoped dependency work.
- When a denial names its gate, resolved effect and target, and bounded route, check that the route belongs to the current legitimate actor. If it does, take that route as the next applicable action in the same task and session; do not repeat the denied operation or investigate unrelated gates first. If the route belongs to another owner, hand the denial and route directly to that owner. If the route, effect, or target is missing or inconsistent, inspect only the relevant catalog entry and resolve that mismatch.
- Treat the gate catalog as an audit of concrete effects, not a permission system. Do not add an approval artifact, hash, receipt, generated plan, parser ceremony, or special command spelling as a prerequisite for ordinary work.

### Hook-system contract

Treat these as binding workspace requirements. Keep the gate catalog (`~/.omp/agent/eci/hooks/gate-escape-hatches.md`) and this table in sync when a gate changes.

| Area | Required behavior |
|---|---|
| Mission | Prevent accidental bot deviation. Do not model bots as adversaries or turn the hooks into a security/default-deny system. Resolve the actual effect and target; do not reject syntax, punctuation, wrappers, aliases, metadata, or uncertainty alone. |
| Command handling | Evaluate the complete command, including compound effects. Do not force command splitting. Preserve valid PreToolUse JSON. |
| Authority | Use the literal `$HOME/.omp/agent` runtime as the single source of truth. Keep provider projections synchronized, but never make synchronization, hashes, receipts, plans, or generated permission artifacts prerequisites for ordinary work. |
| Continuation | Native goals provide ECI continuation. Keep ordinary session coordination records; do not create an ECI boolean marker or shell goal adapter. |
| Gate design | Enable a gate only when it has a documented bounded legitimate-work hatch and either catches a concrete accidental broad, destructive, wrong-target, wrong-owner, or cross-scope effect or enforces a user-required route, such as Python only through executable script files. Disable any gate lacking such a hatch. Preserve the legitimate owner/session; never reroute merely because work touches a dependency repository. |
| Dependency repositories | Native Git and scripts in dependency repositories are not gated by callback marker state. Preserve the legitimate owner and agreed scope; concrete effect checks still apply. |
| Edit ownership | Within ECI, Producers own all new tracked repository contributions, including documentation and administrative deliverables. The Supervisor may maintain session-local coordination records outside the tracked repository. Preserve any pre-existing authorized Supervisor-authored tracked content with its author, scope, and provenance, then hand it to a Producer for integration and commit. Session coordination grants no new tracked-contribution, staging, or commit authority. |
| Review | Run at least one Critic B check per ECI round for the non-malicious accidental-deviation model, least restriction, scope fidelity, and available hatches. Trace every active outcome from its exact user requirement to faithful outcome to bounded scope. |
| Iterations and acceptance | Within ECI, each Producer commits its checked work and reports its ranges; the current Job owner assigns the Job's independent review. Retain focused tests/proof and independent code review on every ECI iteration, which covers all its Job's remaining work (`~/.omp/agent/skills/explore-critique-implement/SKILL.md#iteration-rule`). Do not run routine E2E between ECI iterations; follow the ECI E2E cadence, scope, and timing policy (`~/.omp/agent/skills/explore-critique-implement/SKILL.md#e2e-cadence-scope-and-timing`), including final E2E for configuration changes. Keep the repository clean and exclude disposable artifacts from tracking. |
| Emergency bridge | A user-managed `exit 0` hook bypass is an extraordinary temporary bridge only. Re-enable hooks after the repair and verification; it is not a normal route or a replacement for a bounded hatch. |
| Stop behavior | Stop does not enforce ECI lifecycle state. Native goals provide continuation; ordinary teardown and goal synchronization govern closure. Quota pauses do not close work. |
| ECI records | Keep the ledger, append-only high-level log, latest status report, and forecast history current. Status reports name requirement lineage, active lanes, absolute target timestamps, and any target change's previous value and reason. A lane is an independently advancing workstream, not one serial ECI step. |

### ECI Supervisor repository-edit routing

Assign every new tracked repository contribution, including code, documentation, policy, and administrative deliverables, to a Producer to author, check, and commit. Do not have the Supervisor author or commit a new tracked contribution. Preserve pre-existing authorized Supervisor-authored tracked content with exact provenance and hand it to a Producer under a bounded assignment for integration, checks, and commit. If no Producer is free, queue the assignment and continue other admitted work; capacity alone does not make work await the user.

The Supervisor may edit session-local coordination records, ledgers, plans, status reports, handoffs, and proof notes outside the tracked repository. Resolve routing edge cases through explicit session coordination while hook migration is deferred. Producer ownership and the Git rules still apply.

- Before substantive work or investigating or answering questions about coding instructions, read every installed matching skill as `skill://<name>` without a line range. Matches are cumulative. A worker loads every skill named in its brief's `Skills:` line. A trigger row's skill matches for a role unless that role's Module routing entry (`~/.omp/agent/skills/explore-critique-implement/SKILL.md`) restricts it; a restricted skill matches only when its stated predicate is met. Slash-paired cells map positionally only when both cells have equal slash-part counts. Skill routing is instruction-only; never port Claude `Skill` `PostToolUse` markers without real native skill identity/path fields.

| Trigger | Skill |
|---|---|
| Debugging/test failures/unexpected behavior/performance/build failures | `debugging-discipline` |
| Any coding-related work in any role (Supervisor, Orchestrator, explorer, critic, Producer, Helper, reviewer, worker): writing, modifying, designing, investigating, reviewing, coordinating, or accepting prod code (§ Prod-code focus), code designs, or code ideas, including diffs and PRs | `coding-common`, plus the installed `coding-<lang>` skill for each touched language (none installed: `coding-common` only). |
| Questions or investigations about coding instructions | `coding-common` and relevant language skills; inspect available language-specific skills when no language is specified |
| Writing, running, or reviewing tests, including suites used as proof / code implementation / logic-heavy implementation | `testing-discipline` / `test-driven-development` / `proof-driven-development` |
| Android device work: `adb`, `fastboot`, flashing, kernel updates | `android-device` |
| ECI selection (`~/.omp/agent/skills/explore-critique-implement/SKILL.md`) | `explore-critique-implement` |
| User explicitly asks to use `ATE` or `agent-teams-execution` | `agent-teams-execution` |
| Skills/prompts/global instructions/this contract (`~/.omp/agent/eci-binding-contract.md`)/`AGENTS.md`/`SKILL.md` | `harness-tuning` |
| UI / cross-project porting | `ui-design` / `code-porting` |
| Handover or resume notes / status, sitrep, progress, checkpoint | `writing-handovers` / `writing-status-reports` |
| Project, context, `ECI`, or `ATE` ledgers | `context-ledger` |

- Selecting `ECI`/`ATE` activates its full protocol and required spawned agents, never local-only. Use `task` (`spawn_agent` in the source) for ECI/ATE roles, including reusable Fast Owner Producers and one Orchestrator per active Job, never shell-wrapped agents.
- At every `task` spawn for an ECI/ATE role: apply SKILL.md Model selection, including its spawn paths and refusal rule; name the router and the role's module paths (SKILL.md, Module routing) in the worker prompt.
- Label every spawned/resumed agent. Immediately print/update the roster after spawn/resume/reassignment/scope change: `<role label>: <runtime name> [type]`.
- Every wait/status/close update uses `<role label> (<runtime name> [type])`, never a bare nickname after labeling.
- When advancing ECI outcomes, do not use or advance on evidence or agent results before delivery; only the actions that need undelivered results await them. Independently verify available results, continue independent ready work, then follow the Parking rule in `~/.omp/agent/RULES.md`. Preserve all required review/E2E evidence before the Supervisor accepts an outcome, and all outcome-owned Writer shutdowns before root teardown. Apply this dependency rule across Jobs, outcomes, and main/Fast paths, including bounded ECI under ATE.
- Outside ECI tasks, do not use or advance on a still-running in-scope subagent's results before delivery. Follow the Parking rule in `~/.omp/agent/RULES.md`. This dependency rule excludes closed, completed, and outside agents and shell jobs, tests, and background services.
- Independently verify subagent claims before relying on them, except that the ECI Supervisor trusts a Producer's reported commit ranges (`~/.omp/agent/skills/explore-critique-implement/references/task-orchestrator.md#commits`).
- Subagents verify assigned work, resolve what keeps in-scope work stuck, and report recovery needs through ordinary handoff.

## Environment/Stop

| Resource | Value/rule |
|---|---|
| Qt; Android SDK/NDK | `~/Qt`; `~/Android` |
| Environment; LAN DNAT | `192.168.141.16`; LAN devices may connect through `192.168.0.131` ports `7000-7019`, DNATed here |
| Ollama; Bluetooth | `192.168.0.171:11434`; may use `hci1`/`hci2`, using `DBUS_SYSTEM_BUS_ADDRESS` when set |
| Changed-work scan; large scratch | Any changed-work scan, including Gitleaks, is optional advisory only; no work awaits it, and it is never a Stop prerequisite. When default temp is tmpfs, use `$TMPDIR`/`~/tmp/` for large files/objects |

- Use the completion checklist (`~/.omp/agent/eci/hooks/stop-checklist.md`) as manual guidance; completion is not an executable Stop gate.
- Treat Stop as post-response continuation, not output control: a Stop hook's refusal to finish creates a continuation prompt but cannot retract a rendered response, and `suppressOutput` is unsupported.
- Never claim a Stop hook hides visible terminal output; that guarantee needs client support.

- Treat subagent output as an unreviewed PR: verify success claims by running commands yourself, verify load-bearing facts from primary sources, read every changed line, and check original requirements. Within ECI, the Supervisor trusts a Producer's reported commit ranges, including when it reports them to users (`~/.omp/agent/skills/explore-critique-implement/references/task-orchestrator.md#commits`).
- Reject incomplete work: finish or return it. Never pass unverified subagent claims to users.

## Pending native targets

These targets are not yet native, except the last bullet, which records `eci-worker-git` as built natively. Each path above is the target:

- `~/.omp/agent/skills` is a symlink whose owner is the pre-migration runtime that owns source commit 575bb81; verify the target with `readlink ~/.omp/agent/skills`; replace it with a native skills directory.
- Skill references `references/review-investigation.md`, `references/workflow-runtime/coding-policy-enforcement.md`, and `requesting-code-review/SKILL.md` exist on disk under `~/.omp/agent/skills/`, reached through that symlink.
- `~/.omp/agent/eci/bin/eci-worker-git` is built natively: `hooks/build-native-binaries.sh` (commits f0f918a, which added eci-worker-git, and 289f16d, which set the current names array) builds and installs `eci-command-plan`, `eci-safe-import`, `eci-hook-helper`, and `eci-worker-git`, plus `eci-command-gate-mode` on Linux hosts, into `~/.omp/agent/eci/bin/`, each with a sha256 receipt. The typed Worker Git route is unavailable during active ECI, so commits follow the Git section. It is not on the launcher allowlist, so its receipt is not verified at runtime; it is built but not launcher-wired, so its typed operations and `run-once` exception are unavailable. Source: `~/.omp/agent/eci/hooks/lib/eci-worker-git-go/`.
