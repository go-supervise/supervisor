# BIBLIO-C — go-proc/supervisor and go-proc/respawn against svd

Written 2026-12-27 for the svd design (`SUPERVISOR.md`). It closes the
« Not opened: go-proc/supervisor, go-proc/respawn » clause of §14
(`SUPERVISOR.md`, §14 *Source*). This is prior art, **not a contract**: no
compatibility is implied, and nothing here changes a decision of the design.

**Rule followed.** Every claim cites what was opened, as `file:line@commit`.
Neither repository has a tag, so the commit is the default-branch head read on
2026-12-27:

- go-proc/supervisor at `3f2790b4483e02268d91ee127e6dd0834d662284`;
- go-proc/respawn at `cf451792b89210558158ca68cb085c44095580df`;
- svd: `SUPERVISOR.md` at `12462b76c4fc8447fd23b286d0c987fb2e21445b` (draft 18).

**Not checked:** who consumes the two go-proc modules. Their READMEs say they
were extracted from a microVM init (supervisor `README.md:16`) and a microVM
agent (respawn `README.md:18`).

**go-zpkg/zpkx** stays unopened; this file does not cover it.

---

## 1. Why compare

svd implements only P0 `Compile` today. No process is supervised yet, so no
code is duplicated **today**. The overlap is prospective: when svd reaches its
reaper (§5.1) and its restart intensity (§3.2–§3.3), the question is whether
either module can be imported instead of written. The answer below is no for
the reaper, and « at most two small pure functions » for respawn.

## 2. go-proc/supervisor

A Linux PID-1 reaper plus a restart loop over an OCI-style runtime.

1. **Reaping before the drain.** `drain` calls
   `wait4(-1, &ws, syscall.WNOHANG, &ru)` (`reaper.go:47@3f2790b`) and reaps
   any child at once. svd observes with `waitid(…, WNOWAIT)` or a pidfd, lets
   O1 and O4 drain the readiness channel and the status pipe, and only then
   reaps (R3-L2, `SUPERVISOR.md:1478`), which states: « A plain `wait4(-1)`
   would reap before the drain. » svd also forbids `P_ALL` for an epoch's main
   (`SUPERVISOR.md:1479`) and reaps orphans only when they are not a tracked
   child (`SUPERVISOR.md:1480`). `wait4(-1)` cannot express either rule.
2. **A full buffer loses the exit.** When the Events channel is full, the
   correlation record is dropped and the zombie is still reaped
   (`reaper.go:57-61@3f2790b`, comment `:40-42`). `consumeReaper` acts only on
   received events (`supervisor.go:119-147@3f2790b`), so a dropped record means
   no restart and `st.done` never closed. In svd every exit is a state input
   (MainExit, TreeEmpty); losing one would break the event table of §3.4.
3. **An unindexed pid.** The pid is learned through `rt.State` **after**
   `rt.Start` returns, then indexed only if it is positive
   (`supervisor.go:95-110@3f2790b`). There is no start/exit race: the only
   reader of the events, `consumeReaper`, starts after every initial
   `startOne` (`supervisor.go:61-73`), an early exit waits in the channel, and
   a restart's `startOne` runs inside `consumeReaper` itself (`:139`). But when
   `rt.State` fails or returns pid ≤ 0 (`:100-103`, `:108`), the pid is never
   indexed, its exit is ignored (`:122-125`), and it is lost as in item 2.
4. **Linux only, PID 1 only.** `reaper.go:1` is `//go:build linux`;
   `reaper_stub.go` is a no-op elsewhere. A grep of the repository for
   `PR_SET_CHILD_SUBREAPER`, `Setpgid`, `Pdeathsig` and `pidfd` found nothing:
   it relies on being PID 1 (`README.md:12`). svd makes itself a subreaper or a
   reaper in mode B and on FreeBSD (`SUPERVISOR.md:1481`) and runs on Linux,
   FreeBSD, Windows and macOS (`SUPERVISOR.md:1485-1490`).
5. **No restart intensity.** `shouldRestart` applies `RestartAlways` /
   `RestartOnFailure` with no limit and no delay
   (`supervisor.go:150-162@3f2790b`). `starts` and `lastStart` are recorded
   (`:106-107`); `starts` is only logged (`:112`) and `lastStart` is never
   read. Neither is used to decide. svd charges R_A and the payer's counter
   and fails or escalates on overflow (`SUPERVISOR.md:867-880`).
6. **No tree.** `Stop` sends TERM, waits `grace`, then KILL, by runtime id
   (`supervisor.go:167-196@3f2790b`). svd stops a **tree**: a cgroup, a job
   object, a FreeBSD reaper subtree, or the macOS process group
   (`SUPERVISOR.md:1485-1490`).
7. **Runtime abstraction.** `Runtime` (`types.go:78@3f2790b`) has six methods
   (Name, Create, Start, State, Kill, Delete) shaped after an OCI runtime;
   `Kill` takes a signal **name** (`types.go:89`). svd spawns through its own
   helper and status pipe (O4), not through a runtime.

**Verdict.** Not reusable by svd. Items 1–3 contradict R3-L2 and the
completeness of svd's inputs; items 4 and 6 are outside its scope. Items 2 and 3
are also defects **of go-proc/supervisor itself**, independent of svd. Its open
PRs #10 (« reap on OpenBSD by waiting for each supervised PID ») and #11
(« Stop sees restarts and skips processes that already exited ») were seen in
its tracker and not read; whether #10 removes item 3 is not known here.

## 3. go-proc/respawn

A dependency-free respawn policy for VMs: a pure `Decide` function, a
sliding-window history and a backoff.

1. **Decision.** `Decide` and `decideRespawn` handle a grace period, a
   sliding-window `History` and a Cooldown when the window is exhausted
   (`state.go:276-340@cf45179`; `History` at `:185-247`).
2. **Defaults.** `newHistory` replaces `max ≤ 0` by 5 and `window ≤ 0` by
   10 min (`state.go:192-199@cf45179`), silently and with no check against
   the attempt time. svd's Compile refuses a window too short for the bound to
   ever trip (`ErrNeverFailingLoop`, P2b, `SUPERVISOR.md:1318`).
3. **Backoff.** `computeBackoff` is `base << shift` with `shift` capped at 30
   and the result capped at 5 min (`state.go:345-366@cf45179`). svd's delay is
   min(initial · factor^(|R_A(now)|−1), max) (`SUPERVISOR.md:880`): the
   exponent is the **window count**, which decays, where respawn's is the
   attempt counter of the `VMState` (`attempts`, `state.go:419-427`), which
   never decreases while that `VMState` lives (`Watch` creates a new one,
   `reconciler.go:76,82`).
   The factor is fixed at 2 and the ceiling at 5 min.
4. **Unhealthy.** An Unhealthy signal maps to Stop, then Start
   (`state.go:327-329@cf45179`).
5. **What is charged.** `Apply` appends to the history on every Start or Stop
   action (`state.go:419-427@cf45179`), called from the reconciler before the
   action runs (`reconciler.go:199@cf45179`). There is no cause, so nothing
   distinguishes a service's own failure from one it was dragged into. svd
   charges only a service's own failure (`SUPERVISOR.md:901`), settles
   dependents dragged by DepLost uncharged (`:902`), so a restart dragging N
   dependents charges exactly once (`:904`; in respawn an Unhealthy Stop then
   Start is one charge, but there are no dependents), pays a per-principal counter R_p
   or R_inst (`:868-871`) and escalates the instance to Quiescing on the
   owner's overflow (`:873`). None of these exists in respawn.
6. **Vocabulary.** The API is about VMs: `VMActions` (`state.go:170@cf45179`),
   `Signal.VMName` (`state.go:156`), called as `StartVM`/`StopVM`
   (`reconciler.go:202-213`).

**Verdict.** respawn covers at most a subset of svd §3.3: one counter with one
window and one backoff. svd needs two counters per charge (R_A and the payer's),
a cause on every exit, and escalation, all evaluated at one `now` inside the
FSM step (`SUPERVISOR.md:869`). Importing `History` would add a mutex per
service inside a pure FSM and unchecked defaults. Reuse is not recommended;
the arithmetic is a few lines and svd's differs (item 3).

## 4. Summary

| concern | go-proc/supervisor | go-proc/respawn | svd |
|---|---|---|---|
| reap order | `wait4(-1)` reaps first | — | observe, drain, then reap (R3-L2) |
| exit lost | yes (full buffer; pid not indexed) | — | never: every exit is an input |
| OS | Linux, PID 1 | any (no process code) | Linux, FreeBSD, Windows, macOS |
| restart limit | none | count in window, Cooldown | R_A and payer, Failed or Quiescing |
| cause of a charge | — | none | own failure only; once per cascade |
| backoff | none | 2^attempts, lifetime, ≤ 5 min | factor^(window count − 1), ≤ max |
| stop scope | runtime id | VM | tree (cgroup, job, reaper subtree, pgroup) |

Neither module is a dependency of svd. Nothing in §1–§14 changes.
