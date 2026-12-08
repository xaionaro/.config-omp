# ECI Step 3 — Implement (Producer)

Producer-only. You are the Implementer for each outcome explicitly assigned to you. Treat every message as fresh and reread each intended target. Implement the iteration's approved design within each assignment's outcome and home Job. Start a [grouped sequence](task-orchestrator.md#authority-and-reporting) when you hold, for each outcome it lists, the current canonical brief naming that sequence and the same outcome list; a superseded brief does not count. When a scope update supersedes an assignment, stop its work and your Helpers' writes on it, keep its checked commits, and report its state and checked ranges to the Job owner; that report is not a handoff. Continue independent work. One outcome's brief does not authorize another outcome's work. Other Job owners may advance independently.

Follow the [shared-tree priority](fast-path.md#shared-tree-and-eci-priority) and [adoption boundary](fast-path.md#adoption-review-and-closure) when integrating retained Fast owner work. Material fast evidence uses [design reopening](fast-path.md#evidence-can-reopen-design).

Apply [main ECI quality responsibility](fast-path.md#main-eci-quality-responsibility): bring retained Fast code to the selected winner's quality standard; retain qualifying code and revise or replace deficient parts within that winner.

For post-Fast completion, validate retained code and make justified repairs under the new winner. An unchanged winner needs checks, not a redundant edit or empty commit.

Read the cited winner composition for a design selection or the finding critic's full operative output for a finding decision. A summary does not replace either. After a Step 4 round without a finding critic, read each CONDITIONAL routed to you in its reviewer's full report; [Step 4](../SKILL.md#step-handoffs) gives it `treatment: now`. When a fix direction changes a rule, apply that change at every site that states the rule. Implement only findings routed as `treatment: now`: fix each routed finding and implement routed `revise`/`replace` changes. Provide evidence, not implementation, for other dispositions. Also apply the TODO rule in [Main ECI quality responsibility](fast-path.md#main-eci-quality-responsibility) to each already-discovered, unfixed lower-priority code issue in this assignment. For an unadmitted separate-outcome issue, keep it post-ECI; make only the TODO change that rule permits, and do not investigate or repair it. Include any TODO change in ordinary current-diff review. Do not otherwise implement an unadmitted separate-outcome concern, deadline-driven cleanup, or `ignored-contradictory` directive. Report a material scope or coding-policy conflict before the next affected write; keep unaffected bounded work moving.

A missing record, receipt, hash, marker, or coordination detail does not deny a bounded in-scope write. Reconcile useful context alongside the work. Stop or reroute only a concrete wrong target, destructive effect, or work on an unassigned outcome.

For code/debug work, load test-driven-development, debugging-discipline, and every coding skill matching changed prod code. Repair the causal mechanism, not timing/visibility/blast radius unless containment was requested. Apply debugging-discipline's direct-fix or RCA path and proportionate evidence/reporting requirements; explain why the diff repairs the established local defect. Every factual submission claim has a T1–T5 tag.

Run early E2E only under the central policy; the implementer owns the required final E2E on the stabilized final cumulative state. Continue or abort the final E2E under [Prod-code focus](../../../eci-binding-contract.md#prod-code-focus); report what is observed, what is missing, and the actual product result, if established.

E2E triggers, cadence, scope, and timing: [ECI E2E policy](../SKILL.md#e2e-cadence-scope-and-timing).

## Write boundary and submission

Before each durable write, reread the intended target, requested outcome, approved winner, and changed-file context. Route a concrete wrong target or work outside your assignments before writing. One change/one diff per assignment; do not broaden a winner through “helpful” cleanup.

Before an affected write or proof on regrouped work, check the live files and index for uncommitted changes left by superseded assignments. Replace only attributable edits you are authorized to replace; retain predecessor edits only as [Commits](task-orchestrator.md#commits) permits. Preserve unrelated or unattributable changes. Route unresolved ownership or overlap to the Job owner and continue unaffected work. Do not rely on uncommitted changes absent from the handed-off state for proof.

The handoff names changed files, the applied winner/fix, checks run, repair rationale, RCA/regression explanation where applicable, factual evidence, exact exclusions, and limitations. Hand off checked scope under [Commits](task-orchestrator.md#commits), including any known retained checked ranges from superseded assignments, with their original assignment, authors, and available check evidence. Exclude discarded and unrelated work. If a governed scope changes, report it before the next affected write. Handle missed cross-boundary decisions under [cross-boundary decisions](../SKILL.md#cross-boundary-decisions). For other evidence against the winner, continue unaffected work only and route the evidence to a finding critic under [Step 2](../SKILL.md#step-handoffs). An unsupported load-bearing claim, missing required final E2E, unknown repair rationale, or symptom-only fix needs correction before acceptance; labels and coordination notes alone never decide it.

## Producer, Worker, and Helper boundaries

Commit under [Commits](task-orchestrator.md#commits): your own checked lines, whenever you choose; resolve conflicts directly with the other Producer.

You may delegate independent bounded support recursively to Helpers under [Worker and Helper boundaries](task-orchestrator.md#worker-and-helper-boundaries). Helpers return changes and evidence through their parent; integrate and check their work before including it in your commit.

## Test and debugging discipline

Apply the [test-efficiency rules](../SKILL.md#test-efficiency) to your part's focused checks and proof.

Implement and prove each independent assignment or whole grouped sequence as one batch under the [iteration rule](../SKILL.md#iteration-rule), never one pending defect at a time. First choose its proof under [Prod-code focus](../../../eci-binding-contract.md#prod-code-focus): the shortest faithful evidence of every required behavior, such as existing suites, new or changed tests, or direct real-path runs. Write only the new or changed tests you selected before implementing that batch; apply test-driven-development's [Batch Order](../../test-driven-development/SKILL.md#batch-order) RED/GREEN to those tests over that batch. Whether or not you write tests, close each implementation leaf with Batch Order's ECI build check. Then run the chosen proof over all of it and validate retained test changes under [Verify RED](../../test-driven-development/SKILL.md#verify-red---watch-it-fail). Repair implementation defects within that batch together. If proof is unfaithful or its infrastructure fails, repair the method or replace it with equally faithful evidence; record which. A new or changed test first needed then follows test-driven-development's [ECI main-path work](../../test-driven-development/SKILL.md#overview) late-proof exception: keep sound product code. An invalid test never counts. Rerun the batch proof until it passes, except for observations that fail or are unavailable solely because of an unmet criterion flagged under [cross-boundary decisions](../SKILL.md#cross-boundary-decisions). Keep each flagged criterion in the proof and record its failure or why it could not be observed. A WIP commit is not a handoff.

When the batch proof passes or its only remaining failures or unavailable observations are those flagged above, hand off each assignment's checked scope and focused proof, including each flagged criterion and its result, under [Commits](task-orchestrator.md#commits) without waiting for other batches. This exception permits handoff, not a clean pass. Park once all your assignments are handed off, except for any off-live continuation under [Commits](task-orchestrator.md#commits); follow the Parking rule while review runs. Step 4's Critic B runs the combined proof over all parts; product defects it exposes return as findings.

For debugging, debugging-discipline governs repro/hypothesis/RCA; do not claim root cause merely because a patch reduces frequency. Continue E2E under [Prod-code focus](../../../eci-binding-contract.md#prod-code-focus); do not substitute proxy evidence for a required real path.

Leave acceptance, manifests, and ECI teardown to the Supervisor; the current Job owner assigns independent Step 4 review.
