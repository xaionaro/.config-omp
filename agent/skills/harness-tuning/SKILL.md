---
name: harness-tuning
description: Use when writing, reviewing, shortening, tightening, deduplicating, or compressing any skill file, system prompt, subagent prompt, or AGENTS.md — including when asked to "fix" or "improve" a prompt file.
---

# Harness Tuning

**Core rule:** Apply meaning-preserving compression. Remove a word only when supported meaning stays intact and locally recoverable.

Every token costs context window in every session. Waste is cumulative. For repeated prompts, apply [Recurring production cost](../coding-common/SKILL.md#design-and-apis) to the model requests they actually incur. For advisor cost comparisons, compare tokens and dollars per actual review cycle using input, output and cache usage, charged model continuations, applicable provider/model routes and rates, and cadence. Put the comparison in design evidence.

Follow [coding-common](../coding-common/SKILL.md).

## Principles

| # | Rule | Example |
|---|------|---------|
| 1 | One idea per sentence | Split compounds. Preserve necessary connections. |
| 2 | Rule first, not reasoning | "Push only after approval" before risk explanation. |
| 3 | Preserve intent, not wording | Rewrite the user's phrasing into a sharper explicit rule. |
| 4 | Positive form | Lead with the action to take: "Use relative paths instead of absolute paths." Turn "never X", "avoid X", or "X is a violation" into the action that replaces X. |
| 5 | Tables over prose | Rows scan; paragraphs don't. |
| 6 | Lean wording | Cut: "It is important to", "Make sure to", "In order to" |
| 7 | Define once; keep references resolvable where consumed | Rule in table AND prose AND red flags? Keep table. Adding a rule: widen the existing rule on that topic in place; add a line only when none covers it. |
| 8 | Imperatives | "Tag all claims" not "All teammates should tag their claims" |
| 9 | Specific over abstract | "Reject bare `uint64`" not "Ensure strong typing" |
| 10 | Examples compress | One precise example replaces a paragraph. |
| 11 | Assume non-malicious bots | Guard accidental mistakes and ownership safety; add adversarial-evasion rules only when explicitly required. |

## Anti-Patterns

| Verbose | Concise |
|---------|---------|
| "must make sure to always verify that..." | "verifies..." |
| "It is important to note that this is non-negotiable" | (delete) |
| "In the event that a teammate fails to respond" | "Teammate unresponsive:" |
| "Each and every factual claim must be tagged" | "Tag all claims" |
| "Before marking any task as complete, they must verify against..." | "Before marking done:" |

## Triggering (frontmatter `description`)

Always-loaded. Optimize for match, not compression.

| Rule | Example |
|------|---------|
| First 6 words carry the trigger | `Use when writing or shortening...` not `This skill helps when...` |
| List verbs users actually say | `writing, reviewing, shortening, fixing` — cover synonyms |
| Enumerate file types + aliases | `skill file, SKILL.md, system prompt, AGENTS.md` |
| Name the failure the skill prevents | `...ensures every word earns its place` |

Bad → good:
- `description: helps with prompts` → `description: Use when writing, reviewing, or shortening skill files, system prompts, AGENTS.md`
- `description: for skill authoring` → `description: Use when writing or editing any SKILL.md, agent prompt, or AGENTS.md — including "fix this prompt" and "tighten this"`

## Targets

No fixed word budget. The target is marginal value per word: every rule, every example, every sentence must change reader behavior. Omit text that only restates an established reader default, including defaults restored by removing a rule. Keep such a restatement only when evidence shows readers miss the default in that context. A 3000-word skill that eliminates repeated failures earns its length; a 200-word skill with filler does not.

Test: 20%+ word reduction with same rules = better version.

## Process

1. Write content under Principles 4 and 7.
2. Each sentence: "Does removing this preserve supported meaning and local recoverability?" Yes -> delete.
3. Deduplicate. Keep most scannable version (table > list > prose).
4. 3+ parallel items -> table.
5. Repeat 2-4 until no further cut preserves all rules.

## Red Flags

| Symptom | Fix |
|---------|-----|
| Same rule in 3+ places | Keep one |
| "It is" / "There are" opener | Imperative |
| Prose restating a table | Delete prose |
| "Must should always" stacking | One verb |
| +10% words, no new rules | Revert |
