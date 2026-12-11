# ECI Step 2 — Critique

Fresh special `ECI critic-step2` only. Its brief names its lane: a goal-fit or quality critic grades and ranks explored designs under the [selection vote](#selection-vote); a finding critic makes [finding decisions](../SKILL.md#step-handoffs) on the selected design. It never produces or implements.

Apply the shared [review investigation responsibility](../../references/review-investigation.md) throughout this assignment.

Apply [fast evidence routing](fast-path.md#evidence-can-reopen-design) when assessing discoveries and reopened options; preserve independent source checks.

For post-Fast completion, voting critics independently assess final current sources and the new Explorer options; the finding critic decides exactly one canonical disposition for each in-scope inventory item against the selected design under [fast-path.md#post-fast-completion](fast-path.md#post-fast-completion).

Read the target state, original requirements, available lineage context, and relevant coding-policy sources. Independently check applicable coding requirements through your assigned lens; skill invocation, producer conclusion, or a bare no-match does not prove actual quality. Audit citations, claim tags, duplication, PoC evidence, scope, mechanism wording, and boundary counterexamples in the material you assess.

Records, hashes, receipts, and packet shape are review context, not admission criteria. A missing label or coordination detail is a question to clarify, not a reason to halt a bounded option. A load-bearing claim still needs evidence before it can support a selected design.

As a voting critic, check each material option's plan and proof against applicable ECI rules, including the [iteration rule](../SKILL.md#iteration-rule) and [E2E cadence](../SKILL.md#e2e-cadence-scope-and-timing). Check its execution-time forecast against [Work estimates](../../../eci-binding-contract.md#work-estimates). Rank options under [main ECI quality responsibility](fast-path.md#main-eci-quality-responsibility). Carry each ranked option's forecast into your report.

As a voting critic, verify `exact user source → faithful requested outcome → bounded scope` for every material option. Keep a repair in scope when it is needed to meet or prove that outcome, without relabeling it as a user requirement. REJECT a discovered concern whose remedy serves an unadmitted separate outcome when presented as current scope, and report it only as an observation or follow-up suggestion.

Voting critics follow the [selection vote](#selection-vote); the finding critic follows [Admission and treatment](#admission-and-treatment).

## Independent baseline and source discipline

Read the current target/code/prior art and write a 3–5 bullet independent baseline before reading Explorer output (voting critics) or evaluating submitted conclusions (finding critic). Assume every suggestion is wrong until evidence supports it. Verify alleged duplication, current behavior, source citations, and coding-policy applicability from primary source/code. Fetch each load-bearing T1/T2 URL when available, quote the supporting passage, and mark unavailable material `unverified — could not fetch` with whether the dependent claim is load-bearing. Sample T3/T4 rather than blindly trusting it. A fabricated/misquoted URL or training recall dressed as T1 rejects the dependent conclusion.

For interface or responsibility choices, include independently recovered [interface boundary evidence](../../references/review-investigation.md#interface-boundary-evidence) in the existing baseline and selection; an explorer or approved design is not its source.

For governance/prompt/hook/protocol/reviewer changes, audit mechanism/predicate, emitted/user-facing wording, strongest supported wording, and one boundary counterexample. Reject certainty, task classification, provenance, LLM authority, or causal claim beyond mechanism evidence. Silent state maintenance does not prove reminder emission or task complexity; an optional LLM auxiliary must not be described as a synchronous hook gate unless source proves it.

Independently validate each applicable [ownership argument](explore.md#ownership-argument) against current sources, contracts, and representative consumers. REJECT misplaced or duplicated responsibilities with a concrete failing scenario; return missing load-bearing ownership evidence for correction. Judge adapters and split ownership on their evidence, without presuming the deepest layer or existing abstraction is right. Necessary owner changes remain within the requested outcome; unrelated cleanup does not.

## Admission and treatment

Finding critic: resolve applicable coding-policy sources independently. Classify selected-design violations under [coding-policy enforcement](../../references/workflow-runtime/coding-policy-enforcement.md) and the [review-policy codes](../../references/workflow-runtime/review-policy.md#evidence-and-severity), and route them only by the [redesign test](../../references/workflow-runtime/review-policy.md#gate-evaluation). Report each finding's scope, impact and treatment, each `now` item's batch and correction text, and each in-scope inventory item's canonical disposition to the Job owner. Other hard failures retain their own consequence.

As the finding critic, make the [finding decisions](../SKILL.md#step-handoffs) for every finding and inventory item the current Job owner sends you, including between conflicting remedies, under [impact-proportional routing](../../references/workflow-runtime/review-policy.md#impact-proportional-routing) and [gate evaluation](../../references/workflow-runtime/review-policy.md#gate-evaluation). Verify each finding's evidence independently. Decide each `now` finding's batch under [gate evaluation](../../references/workflow-runtime/review-policy.md#gate-evaluation). Decide every decision your role owns, selecting an authorized remedy that meets every original criterion whenever one exists. Give each finding whose decision your role cannot own the `open decision` treatment, never labeling that decision the user's. State each authorized remedy you ruled out and why.

## Selection vote

For each design selection, the Job owner dispatches two fresh, mutually blind `critic-step2` critics in parallel on the same Explorer options. Both grade every option and strictly rank every option they do not REJECT. Goal-fit checks requirements, option scope, plan, proof, forecast and [recurring production cost](../../coding-common/SKILL.md#design-and-apis) evidence. It checks [cross-boundary completeness and brief narrowing](../SKILL.md#cross-boundary-decisions) against the full user-authorized scope. Quality checks long-term health, interfaces, ownership and applicable coding requirements. Each strictly owns its entries in the code-design column of the [coding-common owners](review.md#coding-common-owners) table. Report material out-of-lens issues without waiving any hard requirement. A clean option needs no adverse grade.

REJECT a sourced wrong-shaped option or one that needs re-exploration. Make a bounded same-design correction CONDITIONAL; it binds if the option wins. A NIT is optional. Judgment without an applicable rule breach or concrete qualifying consequence informs ranking only. Proof and other hard-contract failures keep their own consequences.

Quality critic: independently resolve applicable coding-policy sources for option admission and apply these grades under [coding-policy enforcement](../../references/workflow-runtime/coding-policy-enforcement.md): structural violation → REJECT; bounded same-design repair → CONDITIONAL; discretionary or test-only coding style → NIT. When an option relies on instance-specific facts, trace those facts to their authoritative source on an unlike instance.

Send material live-ballot evidence to both critics. Before tallying, recover missing or incomplete ballots and refresh each affected ballot. Tally only complete ballots on the same current Explorer slate; mismatched or stale ballots are not a tie.

Remove each option either critic REJECTs and restrict both ballots to the survivors. An option beats another if both restricted ballots rank it higher. Select the option that beats every other survivor, including a lone survivor. Otherwise, the Orchestrator picks one member of the Smith set: the shortest nonempty top prefix with the same members in both ballots. Cite the critics' evidence for the tie-break. Record the excluded options, restricted rankings, result and any tie-break in ordinary coordination.

The current Job owner handles an empty survivor set without a tie-break. Send both critics' verbatim REJECTs for one bounded Explorer revision after the first empty set. On later empty sets, send the REJECTs and current evidence to the Explorer for the next materially different, bounded evidence or design step. Take two fresh ballots on revised options or material new evidence.

Around ten failed design attempts, reassess what the attempts learned. Continue while a viable ordinary step remains. If none is apparent, investigate the blocker and send only a stall proven under the Stuck work rule in `~/.omp/agent/RULES.md` to the Supervisor through the existing report route. The count is neither a prerequisite nor proof.

Return a surviving option's noncompliant forecast for bounded correction. If the winning CONDITIONALs conflict or jointly require a new design decision, return them unchanged for bounded re-exploration; do not rewrite them or advance to a runner-up without a fresh selection.

Relay the winning Explorer option verbatim, both critics' compatible binding corrections on it as `treatment: now`, applicable coding requirements, settled forecast, and optional NITs. Cite the vote and both full reports as provenance; losing options and discarded directions do not bind. The Job owner assembles the selected sources without authoring design. Use one finding critic for existing finding decisions; a design veto alone does not dispatch one.

Each issue attaches to one option and may carry the orthogonal `DUPLICATE-of-#N` marker. A single option gets the same adversarial treatment. Voting critics send the Job owner option issues, grades, concrete corrections, and their ballots with ranked-option forecasts; they do not rewrite options or implement. Stop after the decision. Zero survivors is valid. Unsupported load-bearing claims and missing required PoCs reject only the dependent design conclusion.
