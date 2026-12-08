# Coding-policy Enforcement

Load this for governed writes and independent judgments of prod code or code designs under [Prod-code focus](../../../eci-binding-contract.md#prod-code-focus), including retained prod contributions. It improves the changed work; it never weakens non-coding requirements or becomes permission ceremony.

## Rule

Enforce every applicable coding requirement from governing instructions, the coding skills the [coding trigger row](../../../eci-binding-contract.md#eci-supervisor-repository-edit-routing) routes, repository conventions, and formatter/linter configuration throughout design selection, implementation, review, and final acceptance. These coding requirements govern [prod code only](../../../eci-binding-contract.md#prod-code-focus); test-only code follows testing guidance. Distinguish requirements from discretionary preferences by their source wording, including stated conditions and defaults; a policy's placement in a coding skill does not make it optional. Explicit source-defined exceptions and higher-priority instructions govern actual conflicts.

Before selecting or writing governed work, resolve readily available applicable sources and relevant exclusions. Check their requirements against the actual design and contribution, including retained Fast work and relevant consumers. Missing, stale, or disputed context prompts source investigation or a concise review question; keep unaffected bounded work moving. A brief, skill invocation, review verdict, or tool output is context, never a write permit or proof of compliance.

Explain a real exception or conflict only when useful: source, applicability, resolution, and evidence. Use ordinary design/review output; create no separate rule inventory, empty record, or approval step. A technical tradeoff, convenience, deadline, authority, fatigue, sunk cost, precedent, or completed work do not waive requirements.

Independent review checks actual adherence, including requirements outside formatter/linter coverage. For a violation, identify the source requirement, concrete conflicting code or decision, and repair consequence. A missing runtime failure does not turn a violated requirement into a preference. Purely discretionary taste is NIT. Behavior, interfaces, tests, ownership, architecture, and purpose retain their own consequences.

## Consequence boundary

An unresolved applicable requirement violation in the selected design or changed or retained prod code requires repair before final acceptance, even when tests and reviews pass. In ECI it is hard, current work: route [redesign findings](review-policy.md#gate-evaluation) through Explore/Critique and every other repair through the Implementer as a patch; impact orders work and does not authorize deferral. Fast provisional delivery may precede that repair under its existing contract, with remaining violations disclosed. Preserve unrelated baseline work and source-defined exceptions. [Security follow-ups](../../../eci-binding-contract.md#decisions) override this consequence for security findings.
