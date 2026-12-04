# owned-command

Shared ECI command-family supervisor for Linux and macOS, maintained at
`~/.omp/agent/eci/tools/owned-command` independently of application checkouts.
The installed `~/.omp/agent/eci/bin/owned-command` wrapper builds this canonical
module into an external cache and forwards arguments and status. Manual build:
`GOWORK=auto go build -o owned-command .`. The binary is invoked directly; it
acquires its own containment. Generated executables stay outside Git. The wrapper
uses workspace auto-discovery from its selected source, not the caller's GOWORK.
Each wrapper call asks Go whether the executable is current. Go compiles whatever
GOCACHE lacks: on first use, after a source or workspace change, or after the cache
is cleared, trimmed or replaced. The wrapper then prints a build notice on stderr,
and that build runs in the caller's process tree without a memory cap.

For repeated, capped or timed phases, prepare once before starting their budgets
or caps, so any build happens outside them. Linux example:

```sh
guard=$("$HOME/.omp/agent/eci/bin/owned-command" --resolve-executable) &&
"$guard" -memory-max 67108864 -deadline 3s -receipt receipt.json -- command args...
```

On macOS, omit `-memory-max` and its argument; the backend does not support it.

Resolution accepts no other arguments, performs the same native build/cache
validation, and prints one absolute immutable executable path without running it.
Build diagnostics go to stderr; paths with CR/LF cannot use this line protocol.
Direct execution inherits its own caller's environment, cwd, arguments and streams.
Resolve again to select changed source/toolchain settings; retain the selected
cache version while callers use it. Ordinary wrapper invocations still recheck
source before each execution, and a call that has to compile is a cold build: the
warm limits apply only to a current executable resolved with the GOCACHE that built it.

Linux cancellation:

```sh
owned-command -cancel-pid PID -cancel-birth BIRTH -receipt receipt.json
```

PID and BIRTH must be positive for cancellation; BIRTH is the separately recorded
`/proc/PID/stat` field 22 (Linux only; on macOS `-cancel-pid` returns 125 with a receipt).
PID zero selects launch and requires command arguments. A mismatched cancellation
identity returns 125 without signaling.

## Command launch
Command launch and Foreign PID cancellation describe the Linux backend; macOS uses the darwin-pgroup section below.

Launch requires Linux cgroup v2, pidfds, clone-bound cgroup placement, procfs in the
supervisor's PID namespace, and a reachable systemd user manager supporting
cgroup delegation. On Linux, missing facilities fail before the requested command launches;
there is no process-group or host-scan launch fallback. The macOS process-group backend is a
separate darwin build, never a Linux fallback.

The binary initializes receipts and TERM/INT/HUP notification before native
setup. It proves a childless baseline with a nonconsuming native check returning
ECHILD, validates the PID namespace, and becomes a child subreaper. It acquires a
fresh delegated user scope in the existing supervisor process through D-Bus.
The original `DBUS_SESSION_BUS_ADDRESS` is used when set; otherwise the native
`/run/user/UID/bus` socket is addressed directly. Acquisition does not discover a
bus by spawning helpers or changing the environment.

Only the command root is launched into the scope's private `command` subgroup,
using clone-bound placement and a clone-returned pidfd. Without `-memory-max` the
supervisor remains in the containing scope; with it the supervisor first moves to
a sibling `guard` subgroup. Ordinary forks, reparenting and `setsid` retain
command membership. A process migrating through another service manager,
including a nested `owned-command` or `systemd-run`, leaves inherited-family
coverage; this tool is not a sandbox.

On Linux, `-memory-max BYTES` sets an aggregate cgroup v2 workload limit. The
CLI accepts omission (uncapped), but that does not satisfy the Linux launch
policy below. Explicit zero is a usage error (exit 2, no receipt). The delegated
scope has `guard` and `command` siblings, so the guard is outside the capped
workload. Setup enables the memory controller and verifies `memory.max`,
`memory.swap.max=0`, and
`memory.oom.group=1` before launch; missing controls fail closed with status 125.
The effective limit is rounded down to a page; explicit values below one page
are usage errors (exit 2 before launch, no receipt).
It cannot be combined with `-cancel-pid`.
A limit above the kernel maximum reads back as `max` and fails closed. Capped
mode requires Linux 5.19 or later; setup checks `memory.peak` and `memory.events`
before launch. The `guard` leaf carries `user.oomd_omit=1`: a leaf is a
systemd-oomd kill candidate, and oomd honors the omission only when the leaf's
owner matches the monitored user-manager cgroup's owner. Setup fails closed if
the attribute cannot be set.

Capped Linux launches coordinate capacity under a lock on the host cgroup root.
An admission must fit the new cap and all outstanding capped growth in both
the sampled host budget and the sampled budget of each finite ancestor.
The host budget uses `MemAvailable` less protected cache not already held by
claims and the threshold of the active `earlyoom.service`, if present.
Ancestor budgets use the tighter of `memory.max` and `memory.high`, current
charges, and an estimate of reclaimable file and slab cache that excludes
protected and already-claimed cache. Host and ancestor budgets are not added
together.

Each verified cap holds a claim until its `command` cgroup disappears, even
if its guard dies. Capacity refusal starts no command and returns status 125
with receipt `Cause` set to `memory admission refused`, `CommandPID` set to 0,
and the binding budget in `Errors`. By default it does not wait.

On Linux, `-memory-reserve-no-reclaim BYTES` requires additional sampled
headroom before launch without changing the workload cap. `BYTES` must be a
positive exact byte count; it is not rounded. This option requires
`-memory-max`, cannot be used with `-cancel-pid` or a positive `-memory-wait`,
and is unsupported on macOS. The verified cap plus the reserve must fit the
sampled host budget and each finite ancestor budget. In this mode, ancestor
budgets count no reclaimable cache as extra headroom; the host still uses
`MemAvailable` with its usual deductions. This does not reserve RAM or
guarantee protection from external memory pressure.

On Linux, add `-memory-wait DURATION` to a capped launch to wait on a capacity
refusal. A positive duration opts in; zero disables waiting. The guard waits
when one or more existing claims could release enough capacity for the new cap
to fit within the host and every finite ancestor budget. A claim can still
count after its command has exited if its leaf remains. The guard removes its
tentative claim and releases the admission lock before watching claim removals.
After each wake, ordinary admission samples all budgets again. If the cap
still does not fit, the guard may wait for another removal within the original
wait budget. If no eligible releases are estimated to make the cap fit, it
refuses without waiting. Waiting neither reserves memory nor establishes FIFO
ordering.

A nested launch does not wait on a claim that contains its original cgroup:
that claim cannot finish independently of the nested launch. This exclusion
only applies to direct nesting; it cannot detect ancestry after an intervening
move to another cgroup, such as by `systemd-run`.

The single absolute wait budget starts with the first refusal that can wait.
It bounds only blocking: a wake before expiry starts another admission attempt
with a fresh setup budget, and that attempt may finish after the wait budget
expires. Expiry returns 125 with `Cause: memory admission refused`.
Interruption also prevents launch. On both backends, a negative wait or a
positive wait without `-memory-max` is invalid (125, no receipt). Do not combine
`-memory-wait` with `-cancel-pid` to queue cancellation; cancellation cannot
use a memory cap. On macOS capped launches, including opted-in waits, remain
unsupported.

For example, allow up to 30 seconds of waiting before running a capped command:

```sh
owned-command -memory-max 67108864 -memory-wait 30s -deadline 5s \
  -receipt "$receipt" -- ./command
```

Capped setup refuses a cgroup view that cannot see the host root.
An unreadable cgroup also fails capped setup with `Cause: guard error`.
Owned-command creates cgroups readable and traversable by other users so their
admissions can count the claims; it does not grant them write access.
In the host cgroup view, it creates them while holding the shared admission
lock, so a restrictive umask does not expose an unreadable intermediate
directory to another user's admission. Uncapped launches also wait for their
view's root lock during setup; a non-host view does not share the host lock.

The earlyoom floor requires the service processes to be visible in `/proc`.
A hidden service member or an unsupported earlyoom option fails capped setup
with `Cause: guard error`.

The check is advisory, not physical reservation. Kernel statistics are
batched, and a claim can change and change back between samples. Uncapped
work, guards, older launchers that do not take the lock, and work that leaves
`command` can still consume headroom. `systemd-oomd` pressure kills and other
external memory killers are independent; the earlyoom floor only covers the
standard system service. Workload charges can still cause ancestor throttling,
reclaim or OOM, and kernel accounting can temporarily exceed the limit.
HugeTLB allocations are not covered. The cap and `Memory.Peak` cover only
processes in `command`. Nested `owned-command`, `systemd-run` and other systemd
units run outside the enclosing command's cap, `Memory.Peak` and custody, as
does any other migration out of `command`. The workload runs as the same user
and can rewrite its own `command` controls; the guard then reports a guard error
instead of the limit.

On Linux, an independent custodian watches the exact guard lifetime and uses
the already-open private `command/cgroup.kill` if the guard exits without
disarming it. If both the guard and custodian are lost, the user systemd
manager stops the scope at a coarse limit measured from scope activation:
two setup budgets, the memory wait, the command deadline, two grace periods,
and one setup budget of slack. On scope stop, the manager allows two grace
periods plus that slack before forcibly killing remaining scope members, so
a live guard can settle and write its receipt. Neither mechanism covers
workloads that left its custody. Abrupt guard death does not produce a
settlement receipt. Pending uninterruptible members remain charged until the command
cgroup disappears; a KILL request does not prove settlement.

For Linux launches, pass `-memory-max BYTES`. Start with a cap of at most
512 MiB (536870912 bytes) unless the evidence below justifies a higher cap.
Before each increase, require workload-specific evidence that the current cap
is insufficient. Increase by at most 30% of the current cap per step and stop
once the cap is sufficient. To exceed 512 MiB, also establish that 512 MiB is
insufficient. If no cap has been established for the workload, start sizing
above 512 MiB from 512 MiB. Comparable evidence can justify several sizing
steps before the first launch, without running at intermediate caps. Each
step still needs evidence that the preceding effective cap is insufficient.

Use the effective cap if the requested value was rounded down. Evidence can be
a comparable measurement showing the workload cannot meet its needs at that
cap, or evidence of an allocation OOM attributable to the command cgroup's
effective limit. The receipt fields alone do not identify the limiting cgroup:
neither `max` plus `oom_kill` nor hierarchical counts establish attribution.
For example, match a kernel allocation-OOM diagnostic's limiting `oom_memcg`
(not `task_memcg`) to the receipt's command cgroup and run. Exit status or a
failure unrelated to the cap is not evidence. A comparable measurement can
establish insufficiency without a receipt or kernel diagnostic.

For resource-sensitive builds, require measured in-cgroup need ≤ cap.
Admission covers only capped growth. Run out-of-cap work such as nested units
as separate `owned-command` launches with their own `-memory-max` so admission
counts each claim. For remaining uncapped out-of-cap work, check before launch
that fresh `MemAvailable` covers the cap, estimated concurrent out-of-cap
usage, and a margin. This check cannot see other claims' outstanding growth,
so it is necessary but not sufficient. `Memory.Peak` records observed in-cgroup
usage, which can include reclaimable cache; it does not establish the minimum
cap the workload needs. If either check fails, reduce concurrency or do not run.

The command inherits cwd, arguments, environment, stdin/stdout/stderr and process
group. Early signal notification can reset formerly ignored HUP/INT to default
in the child; transparent signal disposition inheritance is not promised.
Signals before notification, after notification stops, SIGKILL/SIGSTOP, or a
native call that never returns are outside the cleanup guarantee.

Setup has a five-second monotonic scheduling budget, separate from `-deadline`.
The command runtime budget starts after successful native launch. Defaults are
three seconds of runtime and 250 milliseconds of grace. With `-cancel-pid`,
`-deadline` instead bounds the time from guard start until retirement begins
(see Foreign PID cancellation). Cancellation has no separate setup budget.
Native-call, inspection and finalization latency are additional; these are not
hard wall-clock limits.
An interruption or setup error prevents launch and returns 125 through the same
receipt finalizer. An ambiguous manager reply never authorizes launch.

The running command waits for SIGCHLD, root pidfd readiness, cgroup population
changes, interruption or deadline. Launched supervision performs no global host
process enumeration. One interruptible observer supplies readiness notifications;
the lifecycle loop alone consumes native Wait4 results. Notifications request
checks and do not establish settlement.

Root exit, deadline, interruption or guard error establishes one retirement
instant. Graceful TERM acquires current private-subtree members through anchored
proc lifetime reads, retained pidfds and fresh subgroup membership. Numeric
`cgroup.procs` entries alone authorize no signal. TERM streams bounded directory
and member-read batches, checking the common clock before each operation, entry
and candidate. When KILL becomes due, discovery stops before further enumeration.
At retirement plus `-grace`, `cgroup.kill` targets only the private command
subgroup and its descendants.
Bulk KILL has a group event rather than invented individual delivery receipts.
At retirement plus twice `-grace`, the driver makes its bounded final settlement
attempt. TERM enumeration can miss concurrent forks; subtree KILL supplies the
common forced retirement boundary. Final survivor inspection and empty-group
removal each have a finite application-work budget, including control entries and
duplicate PID parsing. Exhaustion reports incomplete inspection or cleanup and
returns 125; a partial survivor list is explicitly incomplete. Individual native
call latency remains additional.

Successful settlement requires the root's native terminal status, private subtree
`populated=0`, a final actual ECHILD from bounded WNOHANG/WALL reaping, and checked
cleanup. Zero PID, EINTR and a batch yield are incomplete drains. Stopped or
continued status does not complete the root. Observation is armed before checking
predicates; its observer is stopped and joined before descriptors close.
After the command subtree is empty, the guard gives its custodian up to half
the setup budget to exit, independently of `-grace`.
Only owned empty subgroup directories are removed. Cleanup failure can preserve
independently proven physical `HostChildrenSettled` while still returning 125.
The enclosing scope containing the receipt writer is never stopped or killed;
systemd collects it after exit
when empty. Live descendants prevent a claim of collection or settlement.

## macOS darwin-pgroup backend

On Darwin the wrapper builds the same module and runs the `darwin-pgroup` backend
(`main_darwin.go` and `pgroup.go`). It starts the command in a new process group
(`Setpgid`, so the group ID equals the command PID). Retirement begins at the first of
command exit, the `-deadline` measured from launch, or SIGINT, SIGTERM or SIGHUP to
owned-command. Retirement sends SIGTERM and then SIGCONT to `kill(-pgid, ...)`, sends
SIGKILL one `-grace` later, and makes its final check at twice `-grace`. If the group is
not settled at the final check, SIGKILL is sent once more and settlement continues until
the group is settled or a fixed settlement cap of 2 s has passed. The cap is a constant:
it does not depend on `-deadline` or `-grace`. A run therefore ends at most twice
`-grace` plus 2 s after retirement begins, plus scheduling and native-call latency. The
group is settled only when the command has been reaped and `kill(-pgid, 0)` reports
ESRCH. The Linux cgroup backend does not extend workload retirement beyond
twice `-grace`; a populated subtree or an incomplete native drain after
custodian release returns 125.

Every receipt's `Guarantee` field states the guarantee verbatim:

> deadline and cleanup only: on deadline, interrupt (SIGINT, SIGTERM or SIGHUP to owned-command) or command exit, SIGTERM and SIGCONT, then SIGKILL after -grace, go to the command's own process group (pgid = command PID); no birth identity, so -cancel-pid returns 125 and signals nothing; no PID-reuse guard; no subreaper, so descendants that leave the group (setsid or setpgid) are not cleaned up and can outlive HostChildrenSettled=true, which means only that the command was reaped and its process group is empty

`Guarantee` states the subreaper gap (setsid and setpgid escapes), the missing birth
identity and PID-reuse guard, and that `-cancel-pid` returns 125. The cgroup, SIGKILL of
owned-command itself, terminal (background process group), Survivors and Events, and
XNU and launchd limits are documented only in this section:
- No subreaper and no cgroup. A descendant that calls `setsid` or `setpgid` leaves
  the group. It is neither signaled nor waited for, and it survives retirement. A
  receipt with `HostChildrenSettled` true then describes only the group.
- No birth identity and no PID-reuse guard. `-cancel-pid` with `-cancel-birth` returns
  125 and signals nothing. It writes a receipt: `Cause` is `guard error`, `CommandPID`
  is 0, `HostChildrenSettled` is false, and `Errors` holds one `cancel:` message. A
  malformed cancellation request is refused without a receipt.
- A launch with `-memory-max` of at least one page is refused with one stderr line
  and a guard-error receipt; the command does not run. Omit the flag for an uncapped
  launch. Explicit values below one page, including zero, are usage errors on both
  backends (exit 2 before launch, no receipt).
- If owned-command itself is killed with SIGKILL, nothing retires the group.
- The receipt has no `Cgroup` field, and there is no five-second setup budget on Darwin.
  `Survivors` holds the root only when it is still unreaped at the end of settlement, and
  it is empty otherwise. `Events` is present and records the steps: started, command
  reaped, group TERM, group CONT, group KILL, settlement extended, and group already empty.
- The command runs in a background process group, so this backend is for non-interactive
  command families only.
- On Linux (the `pgroupcheck` test build) a zombie stays a group member until it is
  reaped. In the XNU source, killpg skips zombies and `kill(2)` then reports EPERM, not
  ESRCH, for a group that holds only zombies; this backend records that EPERM as an error
  and returns 125. In the XNU source the kernel itself reaps a member whose parent has
  already exited, at that member's exit, so it leaves no zombie. That reading of the XNU
  source, XNU's other killpg and ESRCH behaviour, and the reaping of orphaned group
  members are unverified until the macOS run.
- Host settlement proves nothing about phone, camera, media or remote cleanup, as on Linux.

## Foreign PID cancellation

`-cancel-pid/-cancel-birth` uses a separate compatibility driver with
`Backend=external-pidfd` and observed static-family coverage. It does not infer
permission over the target's ambient cgroup. Names, process groups and cached
numeric parent IDs do not authorize signaling.

An opened `/proc/PID` directory anchors the before-stat, pidfd acquisition and
fresh after-stat to one proc lifetime. Birth ticks alone are not unique lifetime
authority. Descendant admission requires a fresh parent observation and a retained
parent descriptor whose post-read poll proves that its lifetime covered the read.
An admitted identity remains owned after detachment or reparenting. Launch-only
subreaper adoption is unavailable to this driver.

Before initial root TERM, one finite host proc snapshot is acquired parent-first
in finite batches, with no observation pause between batches. Retirement starts
when the pass completes, so `-grace` does not include discovery. `-deadline` is
measured from guard start; setup and binding use it but are not cut short by it.
During the pass, reaching it or an interruption starts retirement while TERM
stays held, and a discovery or acquisition error starts retirement and ends the
pass. `Cause` names what started retirement (`cancel requested` when the
completed pass starts it), and the root's `observed` event marks binding. Every
batch checks interruption, the deadline and the common retirement clock. If
preparation is incomplete when KILL becomes due, it ends permanently, known
handles receive the due schedule, and the result remains unsettled with status
125. Later custody emptiness cannot erase that uncertainty. Children outside the
snapshot, including any forked during or after the pass, or changing ancestry
during it are not proved covered. The pass ends by KILL, one `-grace` after
retirement starts, and retirement starts by the first check at or after
`-deadline`.

Unknown metadata, visibility, scan or poll failures do not mean exit. Anchored
ENOENT alone is insufficient. Prebinding absence requires native pidfd_open ESRCH
without an earlier mismatch/error and the native settlement predicate. Bound
completion uses retained pidfds independently of numeric-path replacements.
Current descriptors close after confirmed exit; immutable receipt history remains.
Settlement takes two fresh custody observations, each ending in an actual ECHILD,
with no custody change between them. When the first comes at or after retirement
plus twice `-grace`, that final attempt takes the second at once, without a
pause; if it is incomplete, the result is unsettled with status 125.

## Status and receipts

Ordinary settled commands preserve native exit status, including `128+signal`.
Cancellation returns 0 only for its documented observed-family settlement, with
`Cause` `cancel requested` or `already absent`; a discovery that reaches
`-deadline` returns 125 even when settlement is later proved.
Deadline, interruption, inspection, custody, cleanup and receipt errors return
125. Historical errors force 125 even if physical settlement is later proved.
A command can itself exit 125: inspect `Cause`, `CommandExit`, `Errors` and
`HostChildrenSettled` together.

`Backend` and `FamilyCoverage` distinguish inherited command-cgroup coverage from
foreign cancellation's conditional static-family coverage. `CommandStarted`
records native command launch separately from setup. `Survivors` reports known
unresolved identities; empty known custody or an absent receipt cannot prove an
unknown family empty. A zero birth value is unavailable metadata and supplies no
cancellation authority. Receipt output errors also force 125.
darwin-pgroup receipts add `Guarantee`, and their `Backend` and `FamilyCoverage` name process-group coverage.
Linux capped launch receipts add `Memory`: requested byte limit; effective byte
limit, swap limit and OOM-group setting reread from the kernel at finalization;
guard cgroup; `command` peak bytes; and all `memory.events` counters. Failure to
read final memory evidence, or a final control differing from its configured
value, returns 125.

Host settlement proves no remote Android, camera, media or profile cleanup.
Verify those resources separately. The reconstructed implementation does not
establish equivalence to the deleted original external binary.

## Checks

Build once and run the focused/native controls from this module:

```sh
guard_checks_dir=$(mktemp -d "${TMPDIR:-/tmp}/owned-command-checks.XXXXXXXX")
GOWORK=auto go build -o "$guard_checks_dir/owned-command" .
GUARD_TEST_BINARY="$guard_checks_dir/owned-command" GOWORK=auto \
  go test -count=1 -timeout 2m -v .
```

Darwin checks: the cross-builds run on any host; the tests run on macOS natively and on Linux with the build tag.

```sh
GOWORK=auto GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null .
GOWORK=auto GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go vet .
GOWORK=auto GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -o /dev/null .
GOWORK=auto GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go vet .
GOWORK=auto go test -count=1 -v -run '^TestPgroup' .                    # macOS
GOWORK=auto go test -tags pgroupcheck -count=1 -v -run '^TestPgroup' .  # Linux
```

Tests distinguish deterministic synthetic kernel schedules from native CLI
controls. Native controls prove their exercised Linux profile, not every kernel,
native PID reuse or hard latency. Keep scratch artifacts until reviewed and remove
only the owned scratch directory after its processes have exited. The executable
and parser at the old temporary path are compatibility links; consult their owner
before removing that path.

## Camera client parser

`current-client.awk` validates exactly one complete Active Camera Clients section
through Allowed user IDs and returns held=0, absent=1, unknown=2. Establish dump
command success first. It validates the entire section before returning held,
including subsequent records and remainder. Empty `[]` is absent.

Parenthesized AOSP-format records require Camera ID, Cost, PID, Score, State and
Conflicting Client Devices. Supported optional User Id/package forms include
adjacent State/User Id, omitted-package double commas and conflict trailing commas.
Signed numeric fields are validated in full. Empty conflict braces are valid;
comma-only braces and repeated empty elements are unknown, including in
nonmatching records. PID and target are canonical positive decimal text compared
exactly. A flat single Camera ID/PID record is explicit synthetic compatibility.
Duplicate/partial values, underfilled records, ambiguous fields and unbalanced or
trailing material are unknown. History and listener PIDs do not establish current
ownership. Upstream-shaped nonempty fixtures are synthetic from formatter source;
installed nonempty vendor compatibility remains unproved.
