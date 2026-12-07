---
name: subagent-driven-development
description: Use when executing implementation plans with independent tasks in the current session
---

# Subagent-Driven Development

## Authorization

Use this skill only when the user explicitly requested subagents, delegation, or parallel agent work.

Execute plan by dispatching fresh subagent per task, with two-stage review after each: spec compliance review first, then code quality review.
Dispatch every subagent by spawning it; shell-wrapped omp agents are forbidden.
Every subagent prompt must quote the Stop-hook handling item of dispatching-parallel-agents's [2. Create Focused Agent Tasks](../dispatching-parallel-agents/SKILL.md#2-create-focused-agent-tasks).

**Why subagents:** see [dispatching-parallel-agents Overview](../dispatching-parallel-agents/SKILL.md#overview).

**Core principle:** Fresh subagent per task + two-stage review (spec then quality) = high quality, fast iteration

## When to Use

```dot
digraph when_to_use {
    "Have implementation plan?" [shape=diamond];
    "Tasks mostly independent?" [shape=diamond];
    "Stay in this session?" [shape=diamond];
    "subagent-driven-development" [shape=box];
    "executing-plans" [shape=box];
    "Manual execution or brainstorm first" [shape=box];

    "Have implementation plan?" -> "Tasks mostly independent?" [label="yes"];
    "Have implementation plan?" -> "Manual execution or brainstorm first" [label="no"];
    "Tasks mostly independent?" -> "Stay in this session?" [label="yes"];
    "Tasks mostly independent?" -> "Manual execution or brainstorm first" [label="no - tightly coupled"];
    "Stay in this session?" -> "subagent-driven-development" [label="yes"];
    "Stay in this session?" -> "executing-plans" [label="no - parallel session"];
}
```

**vs. Executing Plans (parallel session):**
- Same session (no context switch)
- Fresh subagent per task (no context pollution)
- Two-stage review after each task: spec compliance first, then code quality
- Faster iteration (no human-in-loop between tasks)

## The Process

```dot
digraph process {
    rankdir=TB;

    subgraph cluster_per_task {
        label="Per Task";
        "Dispatch implementer subagent (./implementer-prompt.md)" [shape=box];
        "Implementer subagent asks questions?" [shape=diamond];
        "Answer questions, provide context" [shape=box];
        "Implementer subagent does the task, confirms the build, runs static checks, commits, self-reviews" [shape=box];
        "Dispatch spec reviewer subagent (./spec-reviewer-prompt.md)" [shape=box];
        "Spec reviewer subagent confirms code matches spec?" [shape=diamond];
        "Implementer subagent fixes spec gaps" [shape=box];
        "Dispatch code quality reviewer subagent (./code-quality-reviewer-prompt.md)" [shape=box];
        "Code quality reviewer subagent approves?" [shape=diamond];
        "Implementer subagent fixes quality issues" [shape=box];
        "Mark task complete in todo" [shape=box];
    }

    "Read plan, extract all tasks with full text, note context, create todo" [shape=box];
    "More tasks remain?" [shape=diamond];
    "Dispatch final code reviewer subagent for entire implementation" [shape=box];
    "Use finishing-a-development-branch" [shape=box style=filled fillcolor=lightgreen];

    "Read plan, extract all tasks with full text, note context, create todo" -> "Dispatch implementer subagent (./implementer-prompt.md)";
    "Dispatch implementer subagent (./implementer-prompt.md)" -> "Implementer subagent asks questions?";
    "Implementer subagent asks questions?" -> "Answer questions, provide context" [label="yes"];
    "Answer questions, provide context" -> "Dispatch implementer subagent (./implementer-prompt.md)";
    "Implementer subagent asks questions?" -> "Implementer subagent does the task, confirms the build, runs static checks, commits, self-reviews" [label="no"];
    "Implementer subagent does the task, confirms the build, runs static checks, commits, self-reviews" -> "Dispatch spec reviewer subagent (./spec-reviewer-prompt.md)";
    "Dispatch spec reviewer subagent (./spec-reviewer-prompt.md)" -> "Spec reviewer subagent confirms code matches spec?";
    "Spec reviewer subagent confirms code matches spec?" -> "Implementer subagent fixes spec gaps" [label="no"];
    "Implementer subagent fixes spec gaps" -> "Dispatch spec reviewer subagent (./spec-reviewer-prompt.md)" [label="re-review"];
    "Spec reviewer subagent confirms code matches spec?" -> "Dispatch code quality reviewer subagent (./code-quality-reviewer-prompt.md)" [label="yes"];
    "Dispatch code quality reviewer subagent (./code-quality-reviewer-prompt.md)" -> "Code quality reviewer subagent approves?";
    "Code quality reviewer subagent approves?" -> "Implementer subagent fixes quality issues" [label="no"];
    "Implementer subagent fixes quality issues" -> "Dispatch code quality reviewer subagent (./code-quality-reviewer-prompt.md)" [label="re-review"];
    "Code quality reviewer subagent approves?" -> "Mark task complete in todo" [label="yes"];
    "Mark task complete in todo" -> "More tasks remain?";
    "More tasks remain?" -> "Dispatch implementer subagent (./implementer-prompt.md)" [label="yes"];
    "More tasks remain?" -> "Dispatch final code reviewer subagent for entire implementation" [label="no"];
    "Dispatch final code reviewer subagent for entire implementation" -> "Use finishing-a-development-branch";
}
```

## Model Selection

Choose the least powerful operator-approved model that can handle the role.

| Work | Model |
| --- | --- |
| Mechanical implementation: isolated functions, clear spec, 1–2 files | Fast, cheap |
| Integration or judgment: multi-file coordination, pattern matching, debugging | Standard |
| Architecture, design, or review: design judgment or broad codebase understanding | Most capable available |

## Handling Implementer Status

Implementer subagents report one of four statuses. Handle each appropriately:

**DONE:** Proceed to spec compliance review.

**DONE_WITH_CONCERNS:** The implementer completed the work but flagged doubts. Read the concerns before proceeding. If the concerns are about correctness or scope, address them before review. If they're observations (e.g., "this file is getting large"), note them and proceed to review.

**NEEDS_CONTEXT:** The implementer cannot finish without a change from you. Make the change that fits:
1. If it's a context problem, provide more context and re-dispatch with the same model
2. If the task requires more reasoning, re-dispatch with a more capable model
3. If the task is too large, break it into smaller pieces

**STUCK:** Check the report for the proof the Stuck work rule in `~/.omp/agent/RULES.md` requires. Without that proof, handle the report as NEEDS_CONTEXT: an unproven claim is work still to do. With it, including when the plan itself is wrong, report up your report route; only Main asks the user.

Act on every escalation: change the context, the model or the task size before any retry.

## Prompt Templates

- `./implementer-prompt.md` - Dispatch implementer subagent
- `./spec-reviewer-prompt.md` - Dispatch spec compliance reviewer subagent
- `./code-quality-reviewer-prompt.md` - Dispatch code quality reviewer subagent

## Example Workflow

```
You: I'm using Subagent-Driven Development to execute this plan.

[Read plan file once: docs/plans/feature-plan.md]
[Extract all 4 tasks with full text and context]
[Create todo with all tasks]

Task 1: Failing tests

[Get Task 1 text and context (already extracted)]
[Dispatch implementation subagent with full task text + context]

Implementer: "Before I begin - should the hook be installed at user or system level?"

You: "User level (~/.omp/agent/hooks/)"

Implementer: "Got it. Writing the tests now..."
[Later] Implementer:
  - Wrote tests for install-hook and the verify/repair modes
  - Build: fails only on install-hook, verifyIndex and repairIndex, which Tasks 2-3 add
  - Lint clean
  - Self-review: Found I missed a --force test, added it
  - Committed

[Dispatch spec compliance reviewer]
Spec reviewer: ✅ Spec compliant - every planned behavior has a test

[Get git SHAs, dispatch code quality reviewer]
Code reviewer: Strengths: Tests check real behavior. Issues: None. Approved.

[Mark Task 1 complete]

Task 2: Hook installation script

[Dispatch implementation subagent with full task text + context]

Implementer: [No questions, proceeds]
Implementer:
  - Implemented install-hook command, including --force
  - Build: fails only on verifyIndex and repairIndex, which Task 3 adds
  - Lint clean
  - Committed

[Spec and code quality reviewers approve]
[Mark Task 2 complete]

Task 3: Recovery modes

[Dispatch implementation subagent with full task text + context]

Implementer:
  - Added verify/repair modes
  - Build confirmed
  - Lint clean
  - Self-review: All good
  - Committed

[Dispatch spec compliance reviewer]
Spec reviewer: ❌ Issues:
  - Missing: Progress reporting (spec says "report every 100 items")
  - Extra: Added --json flag (not requested)

[Implementer fixes issues]
Implementer: Removed --json flag; wrote a progress-reporting test, then added the reporting

[Spec reviewer reviews again]
Spec reviewer: ✅ Spec compliant now

[Dispatch code quality reviewer]
Code reviewer: Strengths: Solid. Issues (P2): Magic number (100)

[Implementer fixes]
Implementer: Extracted PROGRESS_INTERVAL constant

[Code reviewer reviews again]
Code reviewer: ✅ Approved

[Mark Task 3 complete]

Task 4: Run the tests

[Dispatch implementation subagent with full task text + context]

Implementer:
  - Each new test failed without its code, in a scratch export of the pre-plan commit
  - All tests pass
  - Committed with the Test Plan

[Spec and code quality reviewers approve]
[Mark Task 4 complete]

[After all tasks]
[Dispatch final code-reviewer]
Final reviewer: All requirements met, all tests pass, ready to merge
```

## Red Flags

**Never:**
- Commit project changes outside the SSOT checkout and branch selected under the [Git policy](../../eci-binding-contract.md#git)
- Dispatch multiple implementation subagents in parallel (conflicts)
- Make subagent read plan file (provide full text instead)

**If subagent asks questions:**
- Answer clearly and completely
- Provide additional context if needed
- Don't rush them into implementation

**If reviewer finds issues:**
- Implementer (same subagent) fixes them
- Reviewer reviews again
- Repeat until approved
- Don't skip the re-review

**If subagent fails task:**
- Dispatch fix subagent with specific instructions
- Don't try to fix manually (context pollution)

## Integration

**Required workflow skills:**
- **writing-plans** - Creates the plan this skill executes
- **requesting-code-review** - Code review template for reviewer subagents
- **finishing-a-development-branch** - Complete development after all tasks

**Subagents should use:**
- **test-driven-development** - Subagents follow its [Batch Order](../test-driven-development/SKILL.md#batch-order) across the plan's tasks

**Alternative workflow:**
- **executing-plans** - Use for parallel session instead of same-session execution
