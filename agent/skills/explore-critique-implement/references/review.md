# ECI Step 4 — Review

Apply the shared [review investigation responsibility](../../references/review-investigation.md) throughout this assignment.

This module is for one independent reviewer. The `current diff` consists of the checked scope in the Producers' handoffs under [Commits](task-orchestrator.md#commits), including off-live candidate inputs, and any retained regroup ranges supplied by the Job owner under [Authority and reporting](task-orchestrator.md#authority-and-reporting). Respect explicit exclusions and exclude later ambient worktree changes. This is review scope, not admission proof. Work only from the assigned original requirements, intended scope, and supplied evidence. Do not read sibling reports before submitting your own. Report findings to the current Job owner only, except for the routing exception under [violation re-read escalation](violation-re-read-escalation.md). Do not edit the reviewed target, decide a gate, or perform lifecycle actions.

Also review any cumulative retained-fast target supplied under the [adoption boundary](fast-path.md#adoption-review-and-closure). Report uncovered retained hunks or material late changes to the current Job owner, including discoveries relevant to [design reopening](fast-path.md#evidence-can-reopen-design).

Apply [main ECI quality responsibility](fast-path.md#main-eci-quality-responsibility): assess retained Fast work with the same correctness, coding-policy, and maintainability scrutiny as main-path changes; passing producer tests or an existing checkpoint does not resolve quality findings.

For post-Fast completion, independently review the final cumulative scoped state after the new exploration and design disposition, including unchanged retained code. Report missing final-state coverage; earlier reviews alone do not satisfy this assignment.

Tag every factual claim. An untagged claim or unpromoted T5 is not review evidence. For every finding, state one [classification](../../references/workflow-runtime/review-policy.md#evidence-and-severity) (`REJECT`, `CONDITIONAL`, `NIT`, or `PASS`), its impact, exact location, concrete evidence or repro/test output, and the condition that would resolve uncertainty. A behavior/interface mismatch is a hard finding, never a discretionary preference. Report witnessed breaches of applicable ECI rules in the reviewed execution, such as per-part proof gates under the [iteration rule](../SKILL.md#iteration-rule), as findings. Report missing due evidence as a proof gap; do not flag evidence not yet due. For each CONDITIONAL, also state its scope: in scope or follow-up under [impact-proportional routing](../../references/workflow-runtime/review-policy.md#impact-proportional-routing). On a round without a finding critic, [Step 4](../SKILL.md#step-handoffs) routes each CONDITIONAL by the scope you state.

The current Job owner—its Orchestrator—assigns the Job's required workflow reviews. The Supervisor retains acceptance. A reviewer may use Helpers for bounded support, but personally establishes its independent baseline, verifies evidence, supplies its required verdict, and performs its assigned required E2E run. A Helper cannot replace any of those duties or carry conclusions into another independent review.

On governed prod code, each critic applies [coding-policy enforcement](../../references/workflow-runtime/coding-policy-enforcement.md) through its own lane below, and Critic A checks every applicable rule for adherence.

## Coding-common owners

The table names the primary owner of each [coding-common](../../coding-common/SKILL.md) section. Each primary owner explicitly checks its assigned rules and reports every applicable violation it finds, even if another lane passes. Grade and route findings under the existing rules for your role. Every lane reports violations it finds outside its assignments. Each cell starts with its default owner; exceptions assign only the named rule or aspect. Assign a language refinement to the owner of the common rule or aspect it refines. For an applicable rule or aspect with no mapped counterpart, C/quality own architecture, domain models, invariants, ownership and lifecycle; B/goal-fit own behavior or requirement fidelity and proof (goal-fit also owns comparative production-cost evidence); A/quality own the remaining compliance checks. Columns are code/design, respectively.

| Section | Prod code | Code designs (Step 2) |
|---|---|---|
| [Engineering priorities](../../coding-common/SKILL.md#engineering-priorities) | C | quality |
| [Design and APIs](../../coding-common/SKILL.md#design-and-apis) | C; A: *Read before using*; B: *Honor requirements and contracts* | quality; goal-fit: *Honor requirements and contracts* and *Recurring production cost* evidence |
| [Design complexity](../../coding-common/SKILL.md#design-complexity) | C, including the migration boundary; A: migration tool absent from main code | quality |
| [Organization and names](../../coding-common/SKILL.md#organization-and-names) | A; C: semantic grouping and specific naming | quality |
| [Errors and concurrency](../../coding-common/SKILL.md#errors-and-concurrency) | B; C: fallback placement, lock scope and state split, serializable boundary values | quality |
| [Documentation and maintenance](../../coding-common/SKILL.md#documentation-and-maintenance) | A; C: discoverable rationale, replacement comments, workaround smells | quality |
| [Computational complexity](../../coding-common/SKILL.md#computational-complexity) | C | quality |
| [Semantic integrity](../../coding-common/SKILL.md#semantic-integrity) | C | quality |
| [Semantic consistency](../../coding-common/SKILL.md#semantic-consistency) | C, including rename strategy; A: mechanical rename propagation | quality |
| [Locality, lifetime, and consistency](../../coding-common/SKILL.md#locality-lifetime-and-consistency) | A; B: references past logical lifetime; C: package-level state and lifetime ownership | quality |
| [Inspiration ideas](../../coding-common/SKILL.md#inspiration-ideas): [Design and APIs](../../coding-common/SKILL.md#design-and-apis-1), [Concurrency](../../coding-common/SKILL.md#concurrency) | C | quality |

## Critic A — coding requirements

Check applicable coding skills, formatter/linter/config anchors, actual scope, exceptions, and post-write tool evidence under [coding-policy enforcement](../../references/workflow-runtime/coding-policy-enforcement.md). Report every source-backed applicable requirement violation; reserve `NIT` for discretionary preferences. Apply it to prod code only ([Prod-code focus](../../../eci-binding-contract.md#prod-code-focus)); test-only code style is at most `NIT`.

Check in-scope tests and the test runs used as proof against the [test-efficiency rules](../SKILL.md#test-efficiency), even when no test files changed. Check each proof suite’s command and elapsed time against the underlying evidence. Report test-only slowness as a proof gap only when it makes the proof untrustworthy; report other test-only speed work, including a missing speed review or record, as a follow-up. Distinguish a concrete violation from missing evidence.

## Critic B — correctness and fidelity

Check correctness, safety, concrete requirements, interfaces, accidental-harm boundaries, and root-cause/regression rationale. Check scope fidelity and least restriction against `exact user source → faithful requested outcome → bounded scope`. Distinguish a repair needed to meet or prove that outcome from an invented separate outcome; report the latter as `REJECT` without treating stale lineage as a work gate. Verify that named functions, types, and interfaces actually provide their claimed behavior. Check that cited proof is faithful and discriminating: a check that cannot fail, a proxy for a required real path, or a missing required observation is a proof gap. A prod performance regression is a correctness finding.

Apply the review duty under [cross-boundary decisions](../SKILL.md#cross-boundary-decisions).

Verify [clean system and repair](../../../eci-binding-contract.md#clean-system-and-repair): repairs reach original consumers without creating competing authority. Check relevant duplicates within authorized scope, consumer routing and behavior verification before retirement, justified copy lifecycles, and preservation of unrelated work. Report other duplicates as follow-ups.

Assume bots are non-malicious. Check that each control catches a concrete accidental broad, destructive, wrong-target, wrong-owner, or cross-scope effect, or a bypass of a user-required route, without treating unfamiliar syntax, wrappers, metadata, receipts, hashes, or shell punctuation as an error by itself. Require every enabled gate to name a bounded legitimate-work escape path; if it has none, recommend disabling it. Preserve the legitimate owner and session; do not recommend rerouting owner-scoped dependency work.

After all Step 3 assignments are handed off, run the shortest faithful combined focused proof over all parts on the cumulative handoff revision, including relevant interactions. Use the Producers' proof where faithful. Report the commands and actual output under the [test-efficiency rules](../SKILL.md#test-efficiency). Report observed product defects as findings; report unfaithful, unavailable, or incomplete proof as a proof gap, not a product REJECT or a pass. Findings follow [Step 4 finding treatment](../SKILL.md#step-handoffs).

## Critic C — long-term health

Check maintainability harm from debt, coupling, hidden dependencies, code smells, layer/module fit, naming, abstraction, architecture, and self-explaining intention. If assigned a pre-write intention check, return `reconstructed intention:` followed by 2–4 bullets and stop; it grants no write permission, and a later full-context review remains independent.

For an applicable [ownership argument](explore.md#ownership-argument), reconstruct the shared domain question from the original requirements, current contracts, and representative consumers. Independently revalidate the selected argument’s premises before checking implementation conformity. User examples and accepted designs do not alone establish a shared taxonomy. Review scope bounds the changed contribution, not the contextual reads needed to judge its contracts. For interface or responsibility changes, include independently recovered [interface boundary evidence](../../references/review-investigation.md#interface-boundary-evidence) in the architecture conclusion, including a no-finding verdict. When a shared category names a platform or implementation, test substitution: would another supported implementation of the same capability require changing the shared contract, and do its consumers need that distinction? State the domain question, concrete supported substitution (or evidence none applies), and consumer evidence in the report; report material ambiguity if that evidence does not resolve the category. Retain implementation identity where the contract requires it. Report misplaced responsibilities, duplicated policy, or ownership drift with a concrete scenario and source evidence through the existing finding format. Route material findings under the existing [Producer handoff](implement.md#write-boundary-and-submission).

## E2E

For the final independent E2E, run a fresh check on the stabilized final cumulative revision under the central policy. Use the shortest faithful real path, preserve required criteria and relevant regression coverage, and cite command and output/state/screenshot. Proxy evidence alone is insufficient. Continue or abort the run under [Prod-code focus](../../../eci-binding-contract.md#prod-code-focus); report incidents, missing observations, and observed product defects separately. Incomplete evidence alone is not a product REJECT.

E2E cadence, scope, timing, and triggers: [ECI E2E policy](../SKILL.md#e2e-cadence-scope-and-timing).
