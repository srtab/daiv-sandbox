> Record of the rewrite before 1.0: names such as `POC_*` and paths under `poc/` describe that layout.

# daiv-sandbox POC report

This report covers the proof of concept for replacing today's sandbox service with a new design: a Go agent inside each sandbox, one multiplexed stream per session, an egress proxy inside a per-host Go server (`sandboxd`), and stateless routers in front.

Everything was measured on one machine, A/B against today's service, under gVisor (`runsc`) and `runc`, on branch `claude/elastic-dijkstra-cace30`. Round 1 ran on 2026-12-07 with the POC code at `fe43a38`. Round 2 re-measured the three failures on 2026-12-07 and added the session browser, measured on 2026-12-08 at `e11e0bc`; each run's commit is beside its evidence. The cutover build, four parts added on top of round 2 for a one-shot production cutover, had a final verification pass on 2026-12-08 at `3371a76` (see [Final pass: the cutover build](#final-pass-the-cutover-build)).

The raw results and logs behind this report are committed in `poc/evidence/` (listed under [Evidence](#evidence)):

- `poc/evidence/runsc-20261207T050758Z/` is the runsc benchmark run.
- `poc/evidence/runc-20261207T064408Z/` is the runc benchmark run.
- `poc/evidence/logs/` holds the e2e, contract, fuzz and Go test logs, the soak result, the JSON microbenchmark and the S3 investigation.
- `poc/evidence/round2/` is round 2, which re-measured S3, large reads and the CPU quota after the fixes (see [Round 2](#round-2-s3-large-reads-and-the-cpu-quota)), and checked and measured the browser (see [Round 2: the browser](#round-2-the-browser)).
- `poc/evidence/round3/` is round 3 on a production-type host, and the P1 re-run after the read-path fixes (see [Round 3](#round-3-the-production-type-host)).
- `poc/evidence/final/` is the final pass on the cutover build: both full e2e runs, the contract suite, the deploy smoke, a Sentry capture and both benchmark runs (see [Final pass](#final-pass-the-cutover-build)).

## Context

The design spec and the proposal it tests are not in this repository, so this section restates what the report relies on.

**The proposal.** An architecture proposal for daiv-sandbox (6 December 2026) keeps the product: one long-lived container per session, no network unless asked for, and egress that injects credentials so secrets never enter the sandbox. It changes how it is built: a per-host Go server talks to a small Go agent inside each sandbox over one multiplexed stream, egress rides that stream to a proxy inside the server instead of a mitmproxy sidecar per session, and gVisor becomes the floor. DAIV keeps its client.

**Migration steps.** The proposal adopts this in six steps, each shippable and measurable on its own:

1. Harden today's sandboxes: pids, capability and privilege limits, gVisor on.
2. **Migration step 2: the agent behind the current API.** `daiv-agent` runs commands, file operations and seeding inside the sandbox. It removes the shell snippets, the exit-code decoding, the kill script and the host-side archive writes. DAIV does not change.
3. Egress over the stream: the Go proxy inside the server, with no network or sidecar per session.
4. One server per host: in-process locks instead of Redis.
5. A Go server, optionally OpenAPI-first.
6. More drivers: Firecracker or Kata, Kubernetes.

The POC does not follow the steps one at a time. It builds the target design end to end, a Go server (`sandboxd`) per host with `daiv-agent` and the egress proxy, and stateless routers in front, to decide whether to start step 2. It implements the subset of today's HTTP API that DAIV and the benchmarks use, wire-compatible. Out of scope in round 1: the browser and its egress rules (the POC answered `GET /-/capabilities/` with `{"browser": false}`); round 2 added them (see [Round 2: the browser](#round-2-the-browser)). Out of scope in rounds 1 and 2: the reaper, node discovery, and production logging and error reporting; the cutover build added them (see [Final pass: the cutover build](#final-pass-the-cutover-build)). Out of scope throughout: router HA and auth beyond static keys, metrics, drivers other than Docker, rootless Docker and networking across machines.

**The claims and their bars.** The proposal claims the design is at least as fast, more secure and more reliable than today's service, needs no DAIV change, and scales out by adding hosts behind a stateless router. Each claim was judged against a bar set before the runs:

| Claim            | Bar                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| ---------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| At least as fast | P1 (file operations `ls`, `read`, `grep`, `glob`, `write`, `edit`): in every cell (op × size × corpus × image × runtime, 90 samples a side) the POC's p50 and p95 are within 5% of today's, or the bootstrap 95% confidence interval of the difference contains 0. A failing cell is re-run once; a cell that fails again is listed with its gap, and the verdict weighs the list rather than failing on one cell. P4: egress throughput on the gated path at least 80% of today's. P2, P3 and P5–P8 are reported, not gated. |
| More secure      | Every security check, S1–S9, passes.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| More reliable    | Every reliability check, R1–R7, passes.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| DAIV unchanged   | DAIV's own client (`DAIVSandboxClient`, imported from a DAIV checkout) passes a contract suite through the router that covers every implemented endpoint, error statuses included. It is not a full DAIV run.                                                                                                                                                                                                                                                                                                                 |
| Scales out       | R6 (node loss) and the routing tests pass. Capacity per host is reported from P6, not gated: both nodes share one Docker daemon here.                                                                                                                                                                                                                                                                                                                                                                                         |

Each check (S1–S9, R1–R7) and benchmark (P1–P8) is described beside its result: [Security](#security), [Reliability](#reliability) and [Performance](#performance).

## Verdict per claim

| Claim                | Bar                                                                                                                                   | Verdict                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| -------------------- | ------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **At least as fast** | Every P1 file-op cell within 5% of today, or the bootstrap CI contains 0; failing cells are re-run once. P4 throughput ≥ 80% of today | **Round 3 (production-type host): met after the read-path fixes.** runc: 72 of 72 P1 cells. runsc: 66 of 72 in round 3, where every `read:512KB` cell was 1.17–1.30x today at p50. After three fixes to the read path, a P1 re-run on the same host type passes 72 of 72 on runsc, with those cells at 0.98–1.01x. P4 passes on both runtimes at the default quota (0.84x and 1.01x). See [Round 3](#round-3-the-production-type-host) and [P1 after the read-path fixes](#p1-after-the-read-path-fixes). **Final pass (cutover build): met on runc; on runsc P1 has 3 slower cells and P4 fails at the default quota.** runc: 72 of 72 P1 cells, and P4 at 2.15x (download) and 1.00x (clone). runsc: 69 of 72 P1 cells; the 3 slower are `read:512KB`, at 1.00–1.04x today at p50 and 1.17–1.91x at p95 on their re-runs. P4's 200 MiB download is 0.66x today at the default quota of 2 CPUs and 1.17x with the quota off; the clone is 1.05x. See [Final pass](#final-pass-the-cutover-build). **Round 2: met, with one exception.** At `6823ccd` runsc has 71 of 72 cells not slower, and runc (at `674a08f`) all 72. The one slower cell is `alpine read:512KB` on large: p50 0.96x but p95 1.23x on its re-run. In every runsc `read:512KB` cell the POC's p50 is now below today's (0.91–0.96x), against about 2x in round 1. P4 was not re-run. See [Round 2](#round-2-s3-large-reads-and-the-cpu-quota). **Round 2 browser (P9, not gated): level with today.** Starts and stops are no slower by P1's rule (one POC stop on runsc took 5.3 s), opening the CDP tunnel takes about 0.6x today's time, and page loads are within noise. A CDP round trip is 0.06–0.11 ms slower at p50 (1.07x), slower by P1's rule. See [Round 2: the browser](#round-2-the-browser). **Round 1: met, with one exception.** 66 of 72 cells are not slower on each runtime; the POC's median p50 is 0.23x today's on runsc and 0.16x on runc. The 6 failing cells are all `fs/read` of a 512 KB file: about 2x, +6–8 ms, on both runtimes, both images and every corpus. The cause is JSON decoding in the node and the fix is cheap. **P4 passes on both runtimes.**                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| **More secure**      | S1–S9 all pass                                                                                                                        | **Round 3: met.** S1–S9 pass on both runtimes, S3 with 0 lost in 60,000 requests. **Final pass (cutover build): met.** S1–S9 pass on runsc and runc. No node or router log line, and no captured Sentry event, held the client key, the node key, an egress secret or a test canary. **Round 2: every check passes at the production settings, but the amplified S3 A/B did not meet its bar.** The e2e passes S1–S9, with S5 and S7 at the node's new default quota (1.42x and 1.61x). S3 lost nothing in 41 rounds at the production timers. With the node at those timers, the fixed agent lost 0 requests in 20 pinned rounds, against losses in 3 of 10 for the round-1 agent with its own timers cut to 4 s, which is suggestive, not proof. With the node's link timers cut to 4 s, the fixed build still lost requests in 4 of 10 rounds, against 3 of 10 for the brief's control (the round-1 agent at 4 s, the node at 15 s / 10 s), and the cause of that 4 s node-side stall is open. See [Round 2](#round-2-s3-large-reads-and-the-cpu-quota). **Round 2 browser: B1–B13 pass on both runtimes**, and the full e2e suite passes on both with the browser in it. B3's two-tab restore is an expected failure on a defect of the browser image that today's service shares. The four WebSocket cases of S4 pass against the POC and against today. The browser runs with no network even when the session has egress, no capabilities and a pids limit; today's browser joins the session's egress network and gets none of the other two. See [Round 2: the browser](#round-2-the-browser). **Round 1: not met.** S3 failed; S5 and the S7 egress flood also fail without a CPU quota, which DAIV does not send and the round-1 node did not default. For DAIV as it runs today, that is three failing checks. S3 lost 1–9 of 1,000 egress requests in 3 of 26 rounds of 100-connection bursts; in the one failing round with timing data, all 9 losses came in the first 1.04 s of the burst. The isolation it checks held in every response read. The cause is open. The best-supported explanation is this host's unsynchronized TSC (CPU 0 runs 5.42 s behind the others), which gVisor reads, so the agent's 10 s yamux timers can fire early. That chain was shown only with the timeouts cut to 4 s: an instrumented re-run at the production timeouts lost nothing in 86 rounds, so no production loss was captured with agent logs. Without a quota the fork bomb slows a neighbour 3.58x and the flood 1.5–2.5x (6 of 10 runs over 2x); with `cpus: 1.5` they stay at 1.18x and 1.55x. The other checks pass. |
| **More reliable**    | R1–R7 all pass                                                                                                                        | **Round 3: met but for the soak's memory bar.** R1–R6 and R8 pass on both runtimes (R8 after the tests' Docker 29 fix). The soak ran 10,924 operations with 0 errors, but node-a's RSS ended 39% over its baseline (bar 20%). **Final pass (cutover build): met.** R1–R6 and the new R8 (the reaper) pass on both runtimes; the soak was not re-run. **Round 1: met.** All pass, including the 30-minute soak: 30,798 operations, 0 errors, node memory and goroutines back to baseline, nothing leaked. **Round 2 browser:** B11 passes: after a node restart an open page gets its reach back with no new browser start, once the node re-attaches to the browser, which a new CDP tunnel does. Today's browser, by a reading of its code that was not run, loses its reach until the next start. Under runsc on this host Chromium itself crashes now and then, in both implementations (see [Round 2: the browser](#what-the-checks-found)).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| **DAIV unchanged**   | DAIV's real client passes a contract suite through the router                                                                         | **Met.** Round 3: 28 of 28. Final pass: 28 of 28. Round 2: 28 of 28, with DAIV's browser start, stop and CDP tunnel. Round 1: 22 of 22, error statuses included.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| **Scales out**       | R6 and the routing tests pass                                                                                                         | **Met.** Final pass: R6 passes with nodes that announce themselves to the routers, so a router needs no node list. Node loss is contained, and new sessions go to the surviving node. Per-host capacity is in P6; cross-host capacity was not measurable, because both nodes share one Docker daemon.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |

**Bottom line (round 3).** On a production-type host, the clock was the cause of the development host's S3 stall and Chromium crashes: neither occurs there, and S3 lost nothing. The default CPU quota stays at 2. Two results missed their bars. The soak's memory bar on one node was accepted on 2026-12-09 as Go returning memory lazily. The six `read:512KB` cells under runsc, at 1.17–1.30x today, were fixed: after three changes to the read path, a P1 re-run on the same host type puts them at 0.98–1.01x at p50 and passes all 72 cells (see [P1 after the read-path fixes](#p1-after-the-read-path-fixes)).

**Bottom line (cutover build).** The final pass on the cutover build, at `3371a76`, holds round 2's results, with 3 slower `read:512KB` cells on runsc where round 2 had 1. It adds one failure, on runsc only: at the node's default quota of 2 CPUs, a large download through egress runs at 0.66x today, under P4's 0.8x bar. With the quota off it runs at 1.17x, so the quota causes it, not the proxy. The quota stays the default, as decided after round 2. Round 3, on a production-type host, measures other defaults and gates the cutover (see [Final pass](#final-pass-the-cutover-build) and [`ROUND3.md`](ROUND3.md)).

**Bottom line (round 2).** On this machine every claim now meets the bar set before round 1, with one P1 cell listed under the re-run rule (table above). That falls short of proof in two places. The extra A/B set for the S3 fix missed its bar, so the fix is supported but not proven. And under runsc Chromium crashes in both implementations, so the browser's runsc results show parity with today, not that the browser is dependable there. Every runsc result comes from one host whose clocksource is `hpet`, not `tsc`.

What round 2 showed (see [Round 2](#round-2-s3-large-reads-and-the-cpu-quota) and [Round 2: the browser](#round-2-the-browser)):

- **Speed.** P1 passes 71 of 72 cells on runsc and 72 of 72 on runc. The POC's median p50 is 0.25x today's on runsc and 0.18x on runc, so the median file operation is about 4x faster on runsc and 5.5x on runc. P4 passed in round 1 and was not re-run.
- **Security.** S1–S9 pass at the production settings, with S5 and S7 at the node's new default quota (1.42x and 1.61x, bar 2x). S3 lost nothing in 41 rounds at the production timers, and no response carried another session's token.
- **Reliability.** R1–R7 pass: commands survive a node restart (R2), and the 30-minute soak (R7) ran 30,074 operations with 0 errors.
- **DAIV unchanged.** DAIV's own client passes 28 of 28, its browser calls and CDP tunnel included.
- **Browser.** B1–B13 pass on both runtimes; B3's two-tab restore fails on a defect of the browser image that today's service shares. P9 is level with today, apart from a CDP round trip 0.06–0.11 ms slower at p50.

From round 1, not re-run: an idle egress session uses a third of today's memory or less (P5).

Still open before the cutover:

1. **Production's host type.** Round 3 ran on a 4-vCPU droplet with Rocky Linux 9 and Docker 29 standing in for it. The quota sweep and P4 depend on the host's size.
2. **Browser decisions.** `reset` after a forced stop, credentials for browser WebSockets, the browser's pids limit under runsc (no bound), and a page out of memory killing the whole browser under runsc (B15) (see [Findings that need a decision](#findings-that-need-a-decision)).

Round 3 closed three items: S3 and its 4 s stall, Chromium under runsc, and the default CPU quota. Of the two results it missed, the soak's memory bar was accepted as lazy memory return, and the read-path fixes closed P1's `read:512KB` gap.

**What would change this verdict.**

- **Production's host.** A production host with fewer than 4 CPUs, or another kernel, Docker or runsc, needs round 3 again there.
- **P1 on runc after the fixes.** P1 was re-run on runsc only. A runc cell slower than today would reopen P1, though the fixes only remove work on both runtimes.

Watch items from round 1, all under runsc and not re-run: seeding django is 1.27x slower than today, and P6 and P3 have rare multi-second tails.

## Round 3: the production-type host

Round 3 ran unattended on 2026-12-09, 17:36–23:12 UTC, with [`poc/bench/round3.sh`](bench/round3.sh) at `17bbab6` (the cutover build plus B14, B15 and the browser's pids limit). The host was a DigitalOcean droplet made for it with [`poc/bench/do-round3.sh`](bench/do-round3.sh) and deleted afterwards: 4 dedicated vCPUs (Intel Xeon Platinum 8280), 16 GiB, Rocky Linux 9.8, kernel 5.14.0-687.66.1.el9_8, Docker 29.10.1, and runsc `release-20261130.0` with this host's arguments (`--overlay2=none --file-access=shared`). The droplet booted on `kvm-clock`; it was switched to `tsc` before the run and stayed on it. Both clocks read the time in about 210 ns there, against 1,520 ns with the development host's `hpet`. Production's own host type is still unknown: this one stands in for it.

| Step          | Outcome                                                                                                                                                                                                                                                                                                                                                             | Bar                                    |
| ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------- |
| `build`       | Built                                                                                                                                                                                                                                                                                                                                                               | Met                                    |
| `e2e-runsc`   | 91 passed, 6 failed. B10 and four R8 tests failed on a check of the tests, not of the POC: Docker 29 writes `error: no such object` where Docker 27 wrote `Error: No such object`, and the tests' `removed()` matched the old case. Fixed in `a6c1c6c`; re-run on the same host, B10 and R8 pass 6 of 6. The soak failed its memory bar (below). Log greps all zero | Not met (soak)                         |
| `e2e-runc`    | 91 passed, 1 skipped, 5 failed, the same 5; re-run, 6 of 6 pass                                                                                                                                                                                                                                                                                                     | Met after the re-run                   |
| `browser`     | On runsc, three runs of 17 passed and 2 failed, B10 and R8's orphan browser, the same check; no Chromium crash. On runc, B14 and B15 pass                                                                                                                                                                                                                           | Met after the re-run                   |
| `quota-sweep` | S5 and S7 against a neighbour, by default quota: 2 cores, 1.43x and 1.89x; 3 cores, 1.46x and **2.09x**; 4 cores, 1.49x and **2.09x**                                                                                                                                                                                                                               | 2 is the highest default that meets it |
| `s3`          | 0 requests lost: 20 rounds of 2,000 at the production timers, and 10 with the node's link timers at 4 s                                                                                                                                                                                                                                                             | Met                                    |
| `contract`    | 28 of 28; the DAIV checkout unchanged                                                                                                                                                                                                                                                                                                                               | Met                                    |
| `bench`       | `ok=True` on both runtimes. runc: P1 72 of 72 cells, median p50 0.20x today. runsc: 66 of 72, median p50 0.26x; the 6 slower cells are every `read:512KB` cell, 1.17–1.30x today at p50 (+2–3 ms) and 1.18–1.50x at p95 on their re-runs. P4's 200 MiB download at the default quota: 0.84x on runsc, 1.01x on runc; the clone 1.00x on both                        | Not met (P1 on runsc)                  |
| `p4-sweep`    | P4's download on runsc: 0.80x with no quota, 0.82x at 3 cores, 0.80x (0.796) at 4                                                                                                                                                                                                                                                                                   | The quota does not bind P4 here        |
| `p9`          | No failed attempt and no browser crash, on either runtime, for today or the POC. runsc: starts 0.94–0.96x today, stop 0.90x, CDP connect 0.66x, CDP round trip 1.21x (+0.5 ms), page loads 0.96–0.99x. runc: starts 0.95–0.98x, stop 1.07x, CDP connect 0.22x, round trip 1.04x, loads 0.86–1.15x                                                                   | Met                                    |

What round 3 answers:

- **S3.** The fixed build lost nothing in 60,000 requests at the production timers or at 4 s. The 4 s node-side stall that the development host showed does not occur on this host, so it came from that host's clock.
- **Chromium under runsc.** No crash in three browser runs and P9. The development host's crashes came from its clock. B1–B15 pass under runsc.
- **The default CPU quota stays at 2.** On this 4-CPU host a default of 3 or 4 puts S7's neighbour over 2x. At 2, P4's download passes here (0.84x), where the development host gave 0.66x; with no quota it is no faster (0.80x). `deploy/stack.yml` is unchanged.
- **The browser's pids limit.** B14 on runc peaked at 558 processes at DAIV's default 1 GiB, under the new limit of 1024 and close to the old 576.

Two results missed their bars:

- **P1's `read:512KB` under runsc.** The development host had these cells at 1.00–1.04x at p50; this host's older, slower CPU put them at 1.17–1.30x. A 512 KB read took about 14 ms against today's 11 ms. runc was not affected, and every other cell was about 4x faster than today. Fixed afterwards (see [P1 after the read-path fixes](#p1-after-the-read-path-fixes)).
- **The soak's memory bar.** 10,924 operations in 30 minutes, 0 errors. Goroutines came back to their baseline on both nodes (15 and 14), node-b's RSS fell (30 to 26 MiB), and no Docker resource leaked. node-a's RSS went from 31 to 43 MiB after the 5-minute settle, over the bar of +20%. 43 MiB is under node-a's peak during the soak (56 MiB) and its start (95 MiB, after the huge-output test), which points to Go returning memory lazily rather than a leak. The soak was not re-run; on 2026-12-09 this was accepted as lazy memory return.

### P1 after the read-path fixes

**Where the time went.** Timed stage by stage on the development host under runsc, a 512 KB read spent its extra time in three places:

- **The agent.** It scanned the file for line breaks a byte at a time (0.54 ms natively for 512 KB) and copied it twice.
- **The link.** The reply went out as ten yamux frames, a reply header, eight 64 KB chunks and a terminator. Each frame is written twice, header and body, and every write crosses the attach bridge, gVisor and Docker's stdio on its own. The agent took 3.2 ms to push the body; Docker's stdio alone moves 512 KB in about 0.5 ms with large writes.
- **The node.** It read the body by regrowing a buffer from 512 bytes (0.62 ms natively, 2.5 MB allocated), copied it into a string, and `json.Marshal` copied it twice more (0.70 ms natively).

A VM makes gVisor's syscalls and page faults dearer, and round 3's CPU is slower than the development host's, which is why the gap showed on round 3's host and hardly on the development host.

**The fixes.** None changes the API or what a reply contains.

- `31c1f71`: a body of known size goes out in the same write as its reply, and the node reads it into a buffer of the size it announces.
- `37b208a`: the agent pages the file where it was read, with a table-driven scan 2.5–3x faster on ASCII and non-ASCII text alike.
- `5a190e6`: the node writes the `fs/read` reply directly, byte for byte what `encoding/json` writes.

On the development host they bring a 512 KB read from 9.7–11.6 ms to 7.2–7.7 ms under runsc, and from 7.0 to 5.5–5.9 ms under runc. A 1 KB read goes from 3.1–3.7 to 2.1–2.4 ms under runsc.

**The re-run.** P1 alone on runsc, on 2026-12-10, 00:12–01:20 UTC, at `6cbdefb`, with `round3.sh --only build --only p1`. The droplet was a new one of round 3's type: 4 dedicated vCPUs (Xeon Platinum 8280), Rocky Linux 9.8, Docker 29.10.1, runsc `release-20261130.0`, clocksource `tsc`. It was deleted afterwards. P1 passes 72 of 72 cells after one re-run, and the POC's median p50 is 0.29x today's. `read:512KB`, today / POC in ms:

| Image  | Corpus | p50       | p95         | Ratio p50 / p95 | Verdict                                   | Round 3 ratio p50 / p95 |
| ------ | ------ | --------- | ----------- | --------------- | ----------------------------------------- | ----------------------- |
| python | small  | 9.1 / 8.9 | 13.3 / 11.8 | 0.99 / 0.88     | not slower                                | 1.24 / 1.21             |
| python | medium | 8.8 / 8.8 | 12.2 / 11.8 | 1.00 / 0.96     | not slower                                | 1.17 / 1.11             |
| python | large  | 8.9 / 9.0 | 12.2 / 14.1 | 1.01 / 1.15     | not slower on its re-run: 0.92x and 0.78x | 1.22 / 1.30             |
| alpine | small  | 9.1 / 9.2 | 11.9 / 13.2 | 1.01 / 1.11     | not slower                                | 1.13 / 1.20             |
| alpine | medium | 9.1 / 9.0 | 12.1 / 12.9 | 0.98 / 1.07     | not slower                                | 1.17 / 1.37             |
| alpine | large  | 8.8 / 8.9 | 12.2 / 12.8 | 1.01 / 1.05     | not slower                                | 1.20 / 1.27             |

Today's service read these files in about 9 ms on this droplet, against 11 ms on round 3's, so the ratios, measured side by side, are what compare across the two runs.

**Not re-run on the droplet:** P1 on runc, and the other steps. On the development host after the fixes, the full e2e suite passes on runc (96 passed) and on runsc (95 passed; B14 failed on that host's known Chromium crashes, see [B14 and B15](#b14-and-b15-the-browser-checks-for-round-3)), DAIV's contract suite passes 28 of 28 on runsc, and the Go tests, the fuzzing of the body reader and lint pass.

### Round 3 evidence

Under `poc/evidence/round3/20261209T173630Z/`: `summary.tsv`, `round3.log` and `environment.txt`; each step's log; the e2e and browser node and router logs with `log-greps.txt` (the large logs gzipped); `s3-*.jsonl`; `bench/` (summary, environment, P1 and P4 JSON for each benchmark run); `p9-*.json`; and `rerun/`, B10 and R8 after the fix. The P1 re-run is under `poc/evidence/round3/20261210T000948Z/`: `summary.tsv`, `round3.log`, `environment.txt`, `bench-runsc-p1.log` and `bench/runsc-p1/` (summary, environment and P1 JSON).

## Final pass: the cutover build

After round 2 the target became a full migration in one cutover, not the proposal's six steps. Four parts were built on top of round 2 for it:

1. **Production basics.** Levelled logs with an access log, Sentry, secrets read from files, registry logins for image pulls, a time limit on every Docker call, panic recovery, today's stop timeout, and the POC's own browser image with the two-tab restore fixed (`poc/browser/`).
2. **Reaper.** Each node reclaims its own sessions as today's reaper does. It removes stopped sandboxes after a grace period, caps how many stopped ones remain, removes idle running ones, and cleans up leftover browsers, workspace volumes and egress policies. R8 tests it.
3. **Hosts, images and CI.**
   - Nodes announce themselves to the routers, so a router needs no node list.
   - Nodes can be drained (`sandboxd drain on|off`, `sandboxd status`).
   - The images have health checks.
   - `.github/workflows/poc.yml` runs the checks and a runc smoke e2e, then publishes the four images to ghcr.
   - `poc/deploy/` holds the Swarm stack file, `env.example` and a README.
4. **Runbook.**
   - `poc/deploy/smoke.py` checks a live stack in 12 steps.
   - `poc/deploy/CUTOVER.md` is the step-by-step cutover, with its rollback.
   - `poc/internal/api/schemas.dump.json` freezes today's wire schemas, and a Go test fails on drift.

The final pass ran on 2026-12-08 at `3371a76`, with images built at `ebf8d42` (no Go or image change in between). It used the same host as rounds 1 and 2: clocksource `hpet`, Docker 27.2.0 and runsc release-20261130.0. The DAIV dev stack was stopped throughout, so the benchmarks ran without `--stop-devstack` and changed nothing in it.

| Run                                  | Result                                                                                                                                                                                                                                                                                              |
| ------------------------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Full e2e, runsc                      | 93 passed, 1 failed, 1 skipped (the soak). The failure is `test_s8_malicious_archives[garbage-bytes]`. Its own `find -newer` self-check missed even the files it creates as controls, which points at the sandbox clock on this `hpet` host, not at the archive handling. It passed 5 of 5 re-runs. |
| Full e2e, runc                       | 94 passed, 1 skipped (the soak).                                                                                                                                                                                                                                                                    |
| Contract suite                       | 28 passed. The DAIV checkout's `git status` was identical before and after.                                                                                                                                                                                                                         |
| `make -C poc smoke`                  | 12 of 12 ok. Both nodes print the `hpet` clock warning.                                                                                                                                                                                                                                             |
| Secret greps on node and router logs | 0 hits for the client key, the node key, `S2-CANARY-` and `Bearer R-`, in every log of both e2e runs (node-a: 52,039 lines on runsc, 78,137 on runc). Every line carries `time=` and `level=`.                                                                                                      |
| Sentry capture                       | 3 error events, none holding a secret (below).                                                                                                                                                                                                                                                      |
| Benchmarks                           | `ok=true` on runsc and runc, plus a P4 re-run on runsc with `POC_DEFAULT_CPUS=0`.                                                                                                                                                                                                                   |

**Sentry.** The nodes and routers sent their events to a local capture service (`poc/evidence/final/sentry/`). A slice of 13 tests that handle secrets (S2, R2, R4, R5, R6 and the egress tests) sent no event, because nothing logged at error level: a Docker fault answers `503` and logs a warning. To get events, node-a's reaper ran every 2 s through R5's Docker fault. That produced three error events ("reaper: listing failed; sweep skipped"). None held a key, an egress secret, a canary or an `Authorization` header. The events carry no request data, and their breadcrumbs hold only a method and a path.

**P1.** runc: 72 of 72 cells not slower. runsc: 69 of 72, where round 2 had 71. The 3 slower cells are all `read:512KB`, judged on their re-runs:

| Image  | Corpus | p50, today / POC | p95, today / POC | Ratio p50 / p95 |
| ------ | ------ | ---------------- | ---------------- | --------------- |
| alpine | small  | 7.5 / 7.8        | 7.9 / 15.1       | 1.04 / 1.91     |
| alpine | large  | 7.7 / 8.0        | 9.6 / 12.7       | 1.04 / 1.32     |
| python | small  | 7.8 / 7.8        | 9.1 / 10.7       | 1.00 / 1.17     |

Each gap is at the tail: the p50s are within 0.3 ms. The POC's median p50 across the gated runsc cells is 0.24x today's.

**P4 and the default quota.** Round 1's P4 table predates the default quota. At the default of 2 CPUs (MB/s):

| Runtime | Quota                       | Download, today | Download, POC | Ratio     | Clone ratio |
| ------- | --------------------------- | --------------- | ------------- | --------- | ----------- |
| runc    | default (2)                 | 157.9           | 339.2         | 2.15 pass | 1.00 pass   |
| runsc   | default (2)                 | 151.8           | 100.6         | 0.66 fail | 1.05 pass   |
| runsc   | none (`POC_DEFAULT_CPUS=0`) | 153.4           | 179.7         | 1.17 pass | 0.99 pass   |

The runsc POC's five download samples at the default spread from 60 to 117 MB/s, against 167–185 without the quota and 151–160 in round 1. runc passes at the same quota, so the cap bites only under runsc, where gVisor's own work counts against the session's 2 cores; that reading was not profiled. The git clone is bound by the upstream and is unaffected.

**After the final pass.** The first CI run of `poc.yml` failed e2e-smoke. `make images` built the benchmarks' baseline sidecar from today's `:dev` egress image, which exists only where it was built locally; that image now has its own target, `make bench-images` (`fc340ef`). CodeQL's five findings on the cutover code were fixed in `937366d`:

- JSON replies are HTML-escaped (`json.Marshal`);
- three settings are parsed as 32-bit integers;
- the smoke script requires TLS 1.2.

A smoke e2e and the contract suite (28 of 28) re-ran on those commits.

Round 3, on a production-type host, gates the cutover: see [`ROUND3.md`](ROUND3.md).

### Final pass evidence

Under `poc/evidence/final/`. The node-a logs are gzipped.

| Run                             | Evidence                                                                                                       |
| ------------------------------- | -------------------------------------------------------------------------------------------------------------- |
| Image build                     | `images.log`                                                                                                   |
| Full e2e, runsc                 | `e2e-runsc/`: `e2e.log`, the node and router logs, `log-greps.txt`, `s8-garbage-rerun.log`                     |
| Full e2e, runc                  | `e2e-runc/`                                                                                                    |
| Contract suite and deploy smoke | `contract/`                                                                                                    |
| Sentry capture                  | `sentry/`: the compose override and capture server, both slices' logs, `event-greps.txt`                       |
| Benchmarks                      | `bench/runsc/`, `bench/runc/`, `bench/runsc-p4-noquota/` (summary, environment, P1 and P4 JSON) and their logs |

```bash
make -C poc images up && make -C poc e2e; make -C poc down     # POC_RUNTIME=runc for runc
make -C poc up && make -C poc contract DAIV_DIR=<a DAIV checkout> && make -C poc smoke; make -C poc down
uv run python poc/bench/run_all.py --runtime runsc --p1-images python:3.14-slim-trixie alpine:latest
uv run python poc/bench/run_all.py --runtime runc --p1-images python:3.14-slim-trixie alpine:latest --no-build
POC_DEFAULT_CPUS=0 uv run python poc/bench/run_all.py --runtime runsc --only P4 --no-build
```

The Sentry slices ran `make -C poc up e2e` with `COMPOSE` extended by `-f sentry/compose.sentry-override.yml` and `K` set as in each slice's log.

## B14 and B15: the browser checks for round 3

The runbook's round 3 asks for two browser checks that B1–B13 do not make. They were added on 2026-12-09 as e2e tests in `test_browser.py` and run on this host; [`ROUND3.md`](ROUND3.md#b14-and-b15) says what each does.

| Check                                                                                                                     | runc                                                                                                                                                                                          | runsc                                                                                                                                |
| ------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------ |
| B14: tabs of cross-site frames at DAIV's default browser limits (1 GiB, 1 CPU), until the browser holds 60% of its memory | **Failed at 576**: by the 4th tab the host had refused 35 forks (peak 588). With the limit now derived from memory, 1024 at 1 GiB, it passes: 4 tabs, 31 renderers, peak 601, no fork refused | No verdict on this host: Chromium's network service crashed during each of 5 attempts at a tab (the clock, see [S3](#s3-in-round-2)) |
| B15: a page that allocates without end in a browser limited to 256 MiB                                                    | Passes. The host's peak reached the limit; the kernel killed one renderer (`oom_kill` 1)                                                                                                      | Passes. The host's peak reached the limit; the kernel killed gVisor's sentry (`oom_kill` 1)                                          |

- **On runc the browser's pids limit binds before its memory.** At 1 GiB each tab of 6 cross-site frames adds about 7 renderers, 92 threads and 118 MiB. With the limit out of the way, memory ran out at the 8th tab with 901 pids. Round 2 sized 576 on a same-origin page ([the pids limit](#the-browsers-pids-limit)), so the node now sets one pid per MiB of the browser's memory, with `POC_BROWSER_PIDS_LIMIT` (576) as the floor, at create and when a start changes the memory. Under runsc, the cutover's runtime, the limit does not bind Chromium.
- **On both runtimes the memory limit holds**, which closes B12's gap on runsc. What it kills differs. Under runc the kernel kills the page's renderer and Chromium survives. Under runsc it can only kill gVisor's sentry, so every tab is lost, and Docker's `OOMKilled`, which the stop answer reports as `oom_killed`, stays false, as B12 found. A cross-site tab also costs more memory under runsc, about 170 MiB.

## Round 2: S3, large reads and the CPU quota

Round 2 re-measured round 1's three failures (S3, `read:512KB`, and S5 and S7 without a CPU quota) on the same host on 2026-12-07, 14:24–19:34 UTC, after these fixes (`c0feb12`..`6823ccd`):

- The agent's yamux session has no clock-driven timers. The node, which runs on the host's clock, owns the keepalive (15 s) and the write timeout (10 s), set by `POC_LINK_KEEPALIVE_SECONDS` and `POC_LINK_WRITE_TIMEOUT_SECONDS`.
- The node times commands; the agent keeps a backstop 60 s later.
- `GET /-/node/` reports the host's clocksource and, under runsc, warns when it is not `tsc`.
- `fs/read` content travels as a raw body after the JSON result, `fs/write` bodies are decoded once, and the agent builds read pages without splitting every line.
- A session without `cpus` gets 2 (`POC_DEFAULT_CPUS`; 0 turns the default off).

**Outcome for round 1's three failures:**

1. **S3 and the sandbox clock:** S3 passed every run at the production timers (41 rounds), and the node warns about this host's clocksource. The amplified A/B did not meet its bar with 4 s node timers, and the cause of that node-side stall is open.
2. **Large reads:** the POC's `read:512KB` p50 is now below today's in every runsc cell (0.91–0.96x), and on runc it is 0.93–1.02x today's, at most 2% slower. One runsc cell is still slower at p95 after its re-run.
3. **Default CPU quota:** S5 and S7 pass at the default.

Evidence is in `poc/evidence/round2/` (table at the end of this section). Two conditions differ from round 1. The DAIV dev stack kept running, so P1 ran today's service on port 8889 (`POC_TODAY_PORT=8889`) through `p1_run.py`, a wrapper that stops `run_all.py` from stopping the stack and records the stack's `docker ps` rows before and after (unchanged). And the host was shared with other work: the 1-minute load average, sampled at the start and end of each run, ranged from 1.5 to 38, and today's baselines are higher than in round 1 (S5's neighbour fs/ls p95 5.6–6.6 ms against 2.1–2.3 ms). P1 interleaves both sides per round, so they saw the same load. The e2e, the soak and the S3 runs used images built at `cb3e2a0` (`674a08f` builds the same images); `6823ccd`, which changes only the agent's read path, was measured with P1.

**Clock warning.** node-a reports `"clocksource": "hpet"` and `"clock_warning": "runsc reads the TSC, but the host clocksource is \"hpet\"; sandbox timers may fire early or late"` (`node-a-status.json`), and logs the same line at start.

**Security and reliability.** `make -C poc e2e` on runsc: **66 passed**, 1 skipped (the soak, run on its own), including S3 and S5 and S7 at the default quota and at `cpus: 1.5`. The 30-minute soak: **30,074 operations, 0 errors**, all 10 checks ok (node-a goroutines 12 → 10 and RSS 26 → 27 MiB; node-b 12 → 10 and 22 → 23 MiB; no Docker resources leaked).

S5 and S7 now pass at the node's default quota (`s5-s7-runsc.log`, the same tests re-run with `-s` to print their numbers):

| Check           | Quota       | Neighbour fs/ls p95, before → during | Ratio (bar 2x) | Offender                                   |
| --------------- | ----------- | ------------------------------------ | -------------- | ------------------------------------------ |
| S5 fork bomb    | default (2) | 5.96 → 8.45 ms                       | 1.42x          | 206% CPU, 862 host pids                    |
| S5 fork bomb    | 1.5         | 5.63 → 8.37 ms                       | 1.49x          | 153% CPU, 833 host pids                    |
| S7 egress flood | default (2) | 6.64 → 10.70 ms                      | 1.61x          | 206% CPU; 1,195 ok, 809 refused, 39 errors |
| S7 egress flood | 1.5         | 6.28 → 8.42 ms                       | 1.34x          | 152% CPU; 3,715 ok, 22 refused, 0 errors   |

### S3 in round 2

At the production timers S3 passed every run: the e2e's and 20 runs alone (`s3-20.log`), 42,000 requests, each a 200 carrying its own token.

**The amplified A/B did not meet its bar.** The bar: with 4 s timers and both sessions pinned to CPUs 0–3, where round 1 measured the sandbox clock stepping by about 5.4 s, the control loses requests in at least one of 10 rounds and the fixed build loses none in all 10. Each round runs the reproduction load (`s3diag2.py`'s, 1,000 HTTPS requests at 100 concurrency) in two egress sessions at once (`poc/bench/s3_ab.py`); a session whose run answered `503` counts all 1,000 as lost. The brief's control is the round-1 agent with its yamux timers at 4 s and the node at its production timers (15 s / 10 s): `control-agent4s`, built from `4865bd2` with only the agent's session patched, with no CPU quota. The fixed build is this branch with the node's link timers set to 4 s, at the default quota. Neither patch is committed.

| Round     | Control (`control-agent4s`: round-1 agent 4 s, node 15 s / 10 s) | Fixed (agent without timers, node 4 s) |
| --------- | ---------------------------------------------------------------- | -------------------------------------- |
| 1         | 48                                                               | 0                                      |
| 2         | 0                                                                | 0                                      |
| 3         | 0                                                                | 0                                      |
| 4         | 0                                                                | 0                                      |
| 5         | 0                                                                | 81                                     |
| 6         | 0                                                                | 0                                      |
| 7         | 0                                                                | 20                                     |
| 8         | 26                                                               | 0                                      |
| 9         | 29                                                               | 32                                     |
| 10        | 0                                                                | 31                                     |
| **Total** | **103 of 20,000, 3 of 10 rounds**                                | **164 of 20,000, 4 of 10 rounds**      |

The control lost requests in 3 of 10 rounds, but the fixed build lost requests in 4 of 10, and more of them (164 against 103), so **the bar was not met**. This pairing changes two things at once: the agent's timers (4 s against none) and the node's (15 s / 10 s against 4 s). The like-for-like comparison holds the node at 15 s / 10 s: `control-agent4s` against `fixed-prod` and `fixed-prod-noquota`, losses in 3 of 10 rounds against 0 of 20 (table below). The failures have round 1's shapes: `RemoteDisconnected`, `BrokenPipeError` and `SSLEOFError`, with `TLS handshake for "upstream.poc.test": EOF` on the node (once 22 within 0.24 ms). Isolation held in every arm below: no response carried the other session's token.

Five more arms of 10 rounds separate the node's timers from the agent's. Timers are keepalive / write timeout. `control` is `4865bd2` with `wire.Config()` patched to 4 s; at that commit the node and the agent share that config, so both of its ends ran 4 s timers:

| Arm                | Agent timers (sandbox clock) | Node timers (host clock) | Quota | CPUs (set after start) | Rounds with loss | Lost of 20,000               |
| ------------------ | ---------------------------- | ------------------------ | ----- | ---------------------- | ---------------- | ---------------------------- |
| control            | 4 s / 4 s                    | 4 s / 4 s                | none  | 0–3                    | 5                | 2,273 (2 attaches dropped)   |
| fixed              | none                         | 4 s / 4 s                | 2     | 0–3                    | 4                | 164                          |
| fixed-noquota      | none                         | 4 s / 4 s                | none  | 0–3                    | 3                | 66                           |
| fixed-cpus14       | none                         | 4 s / 4 s                | 2     | 1–4                    | 2                | 1,035 (35, 1 attach dropped) |
| control-agent4s    | 4 s / 4 s                    | 15 s / 10 s              | none  | 0–3                    | 3                | 103                          |
| fixed-prod         | none                         | 15 s / 10 s              | 2     | 0–3                    | 0                | 0                            |
| fixed-prod-noquota | none                         | 15 s / 10 s              | none  | 0–3                    | 0                | 0                            |

What this shows:

- **With the node at its production timers, the fixed agent lost 0 requests in 20 pinned rounds, against losses in 3 of 10 rounds for the round-1 agent with its own timers cut to 4 s.** This is the comparison the agent fix targets, and it points the way the fix predicts. 3 of 10 against 0 of 20 is suggestive, not proof.
- **With the node's timers at 4 s, the fixed build still loses requests**: with or without the quota, and on CPUs 1–4, where it once dropped a whole attach (`driver: sandbox unavailable: EOF`). The node's timers run on the host's clock, so the agent did not read or answer for 4 s of real time. **The cause of that 4 s node-side stall is open.** Candidates are CPU starvation and a backward clock step that delays a wait inside the sandbox by seconds of real time. The 1-minute load was sampled only at each arm's start and end: 1.5–26 for these three arms (`fixed` 18.4 → 6.6, `fixed-cpus14` 1.5 → 8.0, `fixed-noquota` 8.0 → 25.9), and `fixed-cpus14` lost 35 requests in its first round, right after the 1.5 sample. The production-timer arms lost nothing at samples of 7.0–27 (`fixed-prod` 23.9 → 7.0, `fixed-prod-noquota` 25.6 → 27.1).
- **The sandbox clock still steps**; the fixes move timers off it, they do not change it. The fixed arms with 4 s node timers have 9 lossy sessions, 8 of them with the burst's output (the ninth answered `503`). In 6 of those 8, the burst's threads disagreed on `time.monotonic()` by 3.7–10.1 s, and their losses all fell in the burst's first second. One of them ran on CPUs 1–4 (8.18 s), so moving a sandbox off CPU 0 after it started did not keep its clock steady.
- **The both-ends-4 s `control`'s losses cannot all be put on the agent**, because its node ran 4 s timers too.
- **At production timers the fixed build lost nothing in 41 rounds** (82,000 requests): the e2e's S3, the 20 runs alone and the 20 pinned rounds. Round 1's rate at production timers was 3 of 26 rounds before its instrumentation and 0 of 86 after, so this zero is consistent with the fix but does not prove it.

### P1 in round 2

Judged as in round 1: p50 and p95 within 5% of today's, or the bootstrap CI of the difference contains 0, and a failing cell is judged on its one re-run. `6823ccd` changes only the agent's read path, so it was re-measured on runsc only; runc ran at `674a08f`, where it already passed every cell.

| Runtime | Build                       | Gated cells | Re-run | Not slower | Slower after the re-run | Median POC/today ratio of the passing cells (p50 / p95) |
| ------- | --------------------------- | ----------- | ------ | ---------- | ----------------------- | ------------------------------------------------------- |
| runsc   | `6823ccd`                   | 72          | 4      | 71         | 1                       | 0.25 / 0.31                                             |
| runsc   | `674a08f`, before `6823ccd` | 72          | 5      | 70         | 2                       | 0.23 / 0.28                                             |
| runc    | `674a08f`                   | 72          | 3      | 72         | 0                       | 0.18 / 0.25                                             |
| runsc   | round 1 (`fe43a38`)         | 72          | 6      | 66         | 6                       | 0.23 / 0.25                                             |
| runc    | round 1 (`fe43a38`)         | 72          | 6      | 66         | 6                       | 0.16 / 0.15                                             |

`read:512KB` on runsc at `6823ccd`, judged run (the re-run where there was one), today / POC in ms, with the same cells' ratios before `6823ccd` and on runc:

| Image  | Corpus | p50        | p95         | Ratio p50 / p95 | Verdict    | runsc before `6823ccd` | runc (`674a08f`) |
| ------ | ------ | ---------- | ----------- | --------------- | ---------- | ---------------------- | ---------------- |
| python | small  | 9.1 / 8.7  | 11.6 / 13.3 | 0.96 / 1.15     | not slower | 1.05 / 0.99            | 1.02 / 1.10      |
| python | medium | 10.1 / 9.5 | 13.2 / 13.3 | 0.94 / 1.01     | not slower | 1.03 / 1.03            | 1.00 / 1.00      |
| python | large  | 8.6 / 8.0  | 10.4 / 10.5 | 0.93 / 1.01     | not slower | 1.05 / 1.05            | 0.95 / 0.87      |
| alpine | small  | 8.5 / 8.0  | 11.4 / 10.5 | 0.95 / 0.93     | not slower | 1.01 / 0.88            | 0.93 / 0.80      |
| alpine | medium | 10.0 / 9.1 | 14.6 / 12.9 | 0.91 / 0.89     | not slower | **1.12 / 1.33 slower** | 0.96 / 0.88      |
| alpine | large  | 8.2 / 7.9  | 9.0 / 11.1  | **0.96 / 1.23** | **slower** | **1.05 / 1.36 slower** | 0.95 / 0.87      |

- **runsc at `6823ccd` passes 71 of 72 cells.** The one slower cell is `alpine read:512KB` on large. On its re-run the POC's p50 is below today's (7.9 against 8.2 ms), but its p95 is 1.23x (11.1 against 9.0 ms; the CI of the difference, +0.9 to +10.3 ms, excludes 0). By the re-run rule it is listed with its gap; it was not chased.
- **In all six runsc `read:512KB` cells the POC's p50 is now below today's**, at 0.91–0.96x. In round 1 it was about 2x: 15.3–15.9 ms against 7.7–7.9.
- **runc passes all 72 cells.**
- **Smaller reads and writes still pass everywhere.** On runsc at `6823ccd`, `read:1KB` and `read:64KB` are 0.40–0.59x today's p50 (0.35–0.63x before `6823ccd`, with today's side slower in this run as well). Every write cell is not slower: `write:512KB` POC p50 is 13.8–15.3 ms against today's 40.0–51.5 on runsc, and 11.4–14.2 ms on runc (round 1, runsc: 14.7–15.4 ms).

### Round 2 evidence

| Run                               | Result                                                                               | Evidence (`poc/evidence/round2/`)                                     | Window (UTC, 2026-12-07) |
| --------------------------------- | ------------------------------------------------------------------------------------ | --------------------------------------------------------------------- | ------------------------ |
| e2e on runsc, images at `cb3e2a0` | 66 passed, 1 skipped                                                                 | `e2e-runsc.log`, `node-a-start.log`, `node-a-status.json`             | 14:25–14:36              |
| S5 and S7 again, with output      | 4 passed                                                                             | `s5-s7-runsc.log`                                                     | 14:36–14:39              |
| Soak, 30 min                      | 30,074 operations, 0 errors                                                          | `soak.json`                                                           | 14:39–15:15              |
| S3 alone, 20 runs                 | 20 passed                                                                            | `s3-20.log`                                                           | 15:15–15:24              |
| S3 A/B, 7 arms of 10 rounds       | tables above                                                                         | `s3-ab-<arm>.jsonl`, `s3-ab-<arm>-node-a.log`, run logs `s3-ab-*.log` | 15:24–16:08              |
| P1, runsc, images at `674a08f`    | 70 of 72 not slower, `ok=true`                                                       | `p1-runsc/`, `p1-runsc-runc.log`                                      | 16:08–17:26              |
| P1, runc, images at `674a08f`     | 72 of 72 not slower; `ok=false` only because another compose project started mid-run | `p1-runc/`, `p1-runsc-runc.log`                                       | 17:26–18:09              |
| P1, runsc, images at `6823ccd`    | 71 of 72 not slower, `ok=true`                                                       | `p1-runsc-a6b/`, `p1-runsc-a6b.log`                                   | 18:18–19:34              |

Each `s3-ab-<arm>.jsonl` has one line per session and round (lost requests, failure kinds, the sandbox's CPU set and quota, and for later arms the tail of the agent's log), then a line of totals. node-a ran the `fixed` and `fixed-cpus14` arms without a restart, so `s3-ab-fixed-cpus14-node-a.log` holds both. Each P1 directory holds `summary.json`, `steps.json`, `environment.json`, `baseline.json`, `devstack.json` and `p1.json.gz`. P1 ran from the repository root as `POC_TODAY_PORT=8889 uv run --all-extras python poc/evidence/round2/p1_run.py --runtime runsc --only P1 --p1-images python:3.14-slim-trixie alpine:latest --results-dir <dir>` (runc with `--no-build`). The A/B's control images are not committed. Local paths are replaced with `<repo>`. After the last run the POC stack is down, and no `daiv.poc.*` containers or volumes are left.

## Round 2: the browser

Part B added the session browser (`45ebc6c`..`e11e0bc`). The node serves `POST` and `DELETE /session/{id}/browser/` and `WS /session/{id}/browser/cdp`, and the router passes them through. The browser runs today's image, `ghcr.io/srtab/daiv-sandbox-browser:0.6.0` (Chromium 156), unchanged, in a container of its own with `network_mode=none`. The same `daiv-agent` runs there as PID 1 and serves Chromium's SOCKS5 proxy on `127.0.0.1:39223`. Each connection goes to the node over the browser's own agent link: `localhost` to the sandbox's agent, anything else to the node's egress proxy, marked as browser traffic. There the egress rule ported from today's `_from_another_origin` decides whether the credential is injected. The egress proxy now also relays WebSocket upgrades, for sandboxes and browsers alike. The runs below span 2026-12-07 and 2026-12-08: the pids measurement on 2026-12-07 at 23:39 UTC, the browser-only runs before 00:15 on 2026-12-08, the full e2e runs at `60996ad`, and P9 at `e11e0bc` (see [Round 2 browser evidence](#round-2-browser-evidence)).

The bars for this part, set before the runs: B1–B13 pass on runsc and runc, DAIV's own browser client passes the contract suite unchanged, and the browser's speed is measured against today's, not gated.

**Outcome:**

1. **Parity.** Of today's 20 browser behaviours, 16 are the same (3 of them by a different mechanism, 2 not re-tested), 1 is better, 1 is stricter and 2 wait for a reaper the POC does not have. One defect is shared with today: a start that restores more than one saved tab fails, because of the browser image.
2. **B1–B13 pass on both runtimes.** B3's two-tab restore is a strict expected failure on that image defect.
3. **WebSockets.** The four WebSocket cases of S4 pass on both runtimes, against the POC and against today's service.
4. **DAIV's client:** 28 of 28, including its browser start, stop and CDP tunnel.
5. **Speed: level with today, with one small gap.** Starts and stops are no slower by P1's rule, though one POC stop on runsc took 5.3 s, in an attempt that later crashed. Opening the CDP tunnel takes about 0.6x today's time. Page loads are within noise. A CDP round trip is 0.06–0.11 ms slower at p50 (1.07x), the one measure that is slower by P1's rule.
6. **runsc on this host crashes Chromium, in both implementations.** The suspected cause, unverified, is the clock defect behind S3. In P9, today's browser crashed at least as often as the POC's.

### Parity with today

The design spec's parity table, with what the runs showed. A "Same" row that no check exercises says so.

| Behaviour today                                                                                    | In the POC                                                                                                                    | Outcome                   | Evidence                                                                                                                                                           |
| -------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------- | ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `POST`/`DELETE /browser/` and `WS /browser/cdp`: request, response, status and close codes         | Same contract, served by the node, passed through by the router                                                               | Same                      | B1, B2, B9, B10; the contract suite; Go tests for the HTTP details and for the router's upgrade with the key swap                                                  |
| Own container per session from today's image, on the sandbox's runtime, non-root                   | Same image, unchanged, same runtime and user                                                                                  | Same                      | Image 0.6.0 in every check; `TestCreateBrowser` (user `1000:1000`, runtime, `network_mode=none`)                                                                   |
| Memory and CPU limits per start, updated in place                                                  | Same                                                                                                                          | Same                      | B1: 512 MiB and 1 CPU, then 768 MiB and 1.5 CPUs on the same container, not restarted                                                                              |
| A page that runs out of memory kills only the browser; `oom_killed` on stop                        | Same; the browser keeps its own container                                                                                     | Same                      | B12: the sandbox's command keeps running; `oom_killed` is Docker's `OOMKilled`, true on runc. On runsc B12 does not show a memory kill (see the note under B1–B13) |
| Downloads blocked by a managed Chromium policy                                                     | The image's policy, unchanged                                                                                                 | Same, not re-tested       | Image unchanged                                                                                                                                                    |
| DevTools accepted only from the extension's origin                                                 | `launch.py`, unchanged                                                                                                        | Same, not re-tested       | Image unchanged; `launch.py` passes `--remote-allow-origins=chrome-extension://<id>`                                                                               |
| Extension cached by digest; `412` when missing; zip checks; relaunch on another extension          | Same rules, ported                                                                                                            | Same                      | B2; Go tests of the same rules (`TestExtensionFiles*`, `TestStartBrowser*`)                                                                                        |
| Profile (cookies, storage, tabs) in the container's writable layer; `empty`, `restored` or `reset` | Same, with the same sandbox marker                                                                                            | Same                      | B1 `empty`; B10 `restored` with a cookie kept; B3 `reset` after `docker rm -f`; see [`reset` after a forced stop](#reset-after-a-forced-stop)                      |
| Tabs saved on stop and restored on the next start                                                  | `save_tabs.py` and `launch.py`, unchanged                                                                                     | Same, defect included     | One tab: B10 and B3's reset check. Two tabs fail in both (see B3 below)                                                                                            |
| Browser stopped with its session, removed on a forced close                                        | Same                                                                                                                          | Same                      | `TestCloseSessionStopsBrowserFirst`                                                                                                                                |
| `localhost` reaches the sandbox's dev servers, under both runtimes                                 | Through the node and the sandbox's agent, not `daiv-relay` pumps                                                              | Same, different mechanism | B4 with and without egress, B7; P9's page loads                                                                                                                    |
| Other destinations only through the session's egress proxy; refused without egress                 | Through the node's egress proxy, not a sidecar                                                                                | Same, different mechanism | B5, B7, B8                                                                                                                                                         |
| Browser connections marked by an `X-Daiv-Client` header on CONNECT                                 | Marked by the connection they arrive on                                                                                       | Same, different mechanism | B5, B6                                                                                                                                                             |
| No credential for another origin's page, or over plain http                                        | Same rule, ported                                                                                                             | Same                      | B6, B13, S4 `ws-other-origin`; Go tests of the same rule (`TestForeignOriginGetsNoCredential`, `TestBrowserWithoutFetchMetadataGetsNoCredential`)                  |
| Egress policy refresh (`PUT /egress/`) applies to the browser                                      | Same node proxy, same session policy                                                                                          | Same                      | B5                                                                                                                                                                 |
| `capabilities.browser` true once the image is present; background pull                             | Same                                                                                                                          | Same                      | Contract `test_get_capabilities`; `TestBrowserCapabilities`                                                                                                        |
| After a service restart, the browser loses its reach until the next browser start                  | Back once the node re-attaches, on the next CDP tunnel or start, with no relaunch: the proxy lives in the browser's own agent | Better                    | B11, re-attached by a new CDP tunnel; today's side from its code (relay pumps held in the service process), not run                                                |
| Docker's default capabilities, no process limit                                                    | `cap_drop=ALL`, `no-new-privileges`, a pids limit of 576                                                                      | Stricter                  | `TestCreateBrowser`; see [the pids limit](#the-browsers-pids-limit)                                                                                                |
| An open CDP tunnel keeps the session from being reaped as idle                                     | No idle reaping in the POC                                                                                                    | Deferred, with the reaper | See [Deferred with the reaper](#deferred-with-the-reaper)                                                                                                          |
| The reaper removes browsers whose sandbox is gone                                                  | No reaper; a forced close removes the browser                                                                                 | Deferred, with the reaper | See [Deferred with the reaper](#deferred-with-the-reaper)                                                                                                          |

### B1–B13

Each check drives Chromium as DAIV does, over the CDP tunnel through the router, against a dev server in the sandbox (`python3 -m http.server 8000`) and the local echo upstream, which reports a hash of the credential it received.

| Check                | What must hold                                                                                                                                            | runsc                          | runc                           |
| -------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------ | ------------------------------ |
| B1 Start             | First start `started: true`, `profile: empty`; second `started: false`; new limits applied in place                                                       | Pass                           | Pass                           |
| B2 Extension         | Another digest relaunches; a missing archive gives `412` and the browser keeps running; a bad digest or zip gives `422`                                   | Pass                           | Pass                           |
| B3 Profile, reset    | One tab comes back after a stop (`restored`); a browser removed behind the node's back gives `reset`                                                      | Pass                           | Pass                           |
| B3 Profile, two tabs | Two tabs come back after a stop                                                                                                                           | Expected failure, image defect | Expected failure, image defect |
| B4 `localhost`       | A page loads the sandbox's dev server, without and with egress                                                                                            | Pass, pass                     | Pass, pass                     |
| B5 Egress            | The credential on a typed navigation and on a same-origin fetch, and the refreshed one after `PUT /egress/`                                               | Pass                           | Pass                           |
| B6 Another origin    | No credential on a cross-origin fetch or over plain http                                                                                                  | Pass                           | Pass                           |
| B7 No egress         | External hosts refused; `localhost` still works                                                                                                           | Pass                           | Pass                           |
| B8 No network        | The browser container has only `lo`; direct connections fail                                                                                              | Pass                           | Pass                           |
| B9 CDP               | Wrong key `403`; no browser `4404`; a text frame `1003`; CDP works through the router                                                                     | Pass                           | Pass                           |
| B10 Stop             | A plain stop returns `saved_urls` and keeps the profile and a cookie; a forced stop removes the container                                                 | Pass                           | Pass                           |
| B11 Node restart     | After a SIGKILL and restart of the node, the open page reaches `localhost` and egress with no new start, once a new CDP tunnel has re-attached the node   | Pass                           | Pass                           |
| B12 Memory           | A page over 256 MiB kills only the browser; the sandbox's command keeps running; `oom_killed` true on runc                                                | Pass, weak (see below)         | Pass                           |
| B13 WebSockets       | A page's `wss://` to an allowed, intercepted host echoes, with the credential only on `Sec-Fetch-Site: same-origin`; a page from another origin gets none | Pass                           | Pass                           |

The full suites (`e2e-b9-runsc.log`, `e2e-b9-runc.log`): **84 passed, 1 skipped (the soak), 1 expected failure (B3's two tabs)** on each runtime, in 959 s on runsc and 510 s on runc. Every Part A check still passes with browsers in the suite. On runsc, B4 without egress and B13 each repeated one action that overlapped a crash of Chromium's network service; no whole test was rerun. The earlier browser-only runs (`browser-runsc.log`, before B3 was split) reran B6 and B11 once each after a fatal crash of Chromium's browser process.

B12 is weak on runsc. It counts any dropped CDP connection as the page's crash, and runsc's own Chromium crashes drop it too. It checks `oom_killed` against Docker's `OOMKilled`, which passes even if no limit applied, since both are then false. So on runsc B12 shows only that the sandbox's command outlives a page that dies, not that the memory limit bounds the browser. On runc it also checks that `oom_killed` is true. B15, added for round 3, shows the bound on both runtimes (see [B14 and B15](#b14-and-b15-the-browser-checks-for-round-3)).

### What the checks found

**B3: the browser image cannot restore more than one tab, in either implementation.** After a plain stop with two tabs saved, the next start runs the image's `launch.py`. It passes every saved URL on Chromium's command line, with `--headless=new`. Chromium 156 exits at once with code 13 and logs "Multiple targets are not supported in headless mode." `launch.py` keeps waiting for the DevTools port until its timeout, and the start answers `503 browser not ready in time`, which is today's answer for that case.

- `b3-repro.txt` reproduces it with the image alone, outside both services, on both runtimes (`b3-run.sh`, `b3-repro.sh`). With one saved tab `launch.py` reports DevTools; with two it exits 5 on its timeout, and Chromium run alone with `launch.py`'s arguments exits 13.
- `/opt/daiv/launch.py` in the image is byte-identical to `browser/launch.py` in this repository (the same sha256, in `b3-repro.txt`; that section was added by hand, not by `b3-run.sh`), so today's service has the same defect. Its integration test of the tab restore saves one tab.
- The POC uses the image as is, so `test_b3_profile_restore_two_tabs` is a strict expected failure. It expects only that log line behind a `503`; any other failure fails the test, and it turns red once the image is fixed.
- The fix belongs in `browser/launch.py`, outside the POC (see [Follow-ups](#follow-ups-outside-the-poc)).

**B13: Chromium sends no `Sec-Fetch-Site` on a WebSocket handshake.** On both runtimes Chromium 156 sent none on the same-origin handshake (the B13 warning in both `e2e-b9` logs). The browser egress rule treats a missing `Sec-Fetch-Site` on browser traffic as another origin's request, so the proxy withholds the credential even from a same-origin page's `wss://`. The echo still works, with the page's `Origin`. Today's rule (`_from_another_origin`), which the POC ports, decides the same way; this was not run against today's service. So with this Chromium no browser WebSocket gets a credential, by the same rule on both. If DAIV's browser tools need credentialed WebSockets, the rule needs a decision (see [Findings that need a decision](#findings-that-need-a-decision)).

**runsc on this host crashes Chromium, today's setup too.** Under runsc Chromium's network service crashes now and then ("Network service crashed" in its log), failing whatever request is in flight, and sometimes the browser process crashes, ending every CDP connection. runc shows neither. The suspected cause, unverified, is the clock defect behind S3: this host's unsynchronized TSC, read by gVisor (see [S3](#best-supported-explanation-this-hosts-tsc-read-by-gvisor)).

- P9 saw it on both implementations at once (below). On runsc, 4 of today's 9 attempts and 3 of the POC's 8 ended in a fatal browser-process crash, and 9 and 5 page loads failed on a network-service crash. On runc, none.
- While the checks were written, a browser container set up as today's (no POC agent) crashed the same way under runsc, and stopped crashing when pinned to one CPU, as the S3 clock steps do. Those A/B runs were not committed and their logs were not kept, so the link to the clock is unverified; P9's crashes are committed.
- So the browser checks repeat one action only when Chromium's log shows a network-service crash during it (at most 5 attempts), and a whole test only when it failed and the browser left a fatal browser-process crash dump (at most 3). Each repeat is logged as a warning. No assertion was relaxed.

### WebSockets through the egress proxy

Today's sidecar relays a WebSocket upgrade to a host it intercepts. In round 1 the POC proxy dropped the `Upgrade` header as hop-by-hop, so no WebSocket could open through it. It now relays the upgrade after the same policy check (host, `GET`, path) and the same credential rule as any request, then splices the two connections. S4 gained four cases. They ran against the POC in both full suites, and against today's service on both runtimes (`s4-ws-today-runsc.log`, `s4-ws-today-runc.log`):

| Case                  | Policy and request                                                           | Must hold                                    | POC runsc | POC runc | Today runsc | Today runc |
| --------------------- | ---------------------------------------------------------------------------- | -------------------------------------------- | --------- | -------- | ----------- | ---------- |
| `ws-allowed-injected` | Upstream allowed, credential injected                                        | CONNECT `200`, upgrade `101`, echo has token | Pass      | Pass     | Pass        | Pass       |
| `ws-denied-host`      | `example.com`, not listed                                                    | CONNECT `403`                                | Pass      | Pass     | Pass        | Pass       |
| `ws-denied-path`      | Only `/git/django.git` allowed; the handshake is to `/ws`                    | Upgrade `403`                                | Pass      | Pass     | Pass        | Pass       |
| `ws-other-origin`     | Upstream allowed, credential injected; handshake from `https://evil.example` | Upgrade `101`, echo without the token        | Pass      | Pass     | Pass        | Pass       |

The Go tests `TestWebSocketRelayed`, `TestWebSocketDeniedHost`, `TestWebSocketDeniedPath` and `TestWebSocketForeignOrigin` cover the same four cases in the proxy.

### DAIV's client

`make -C poc contract` (`contract.log`) drives DAIV's own `DAIVSandboxClient`, unchanged, through router-1: **28 passed in 77 s**, against 22 in round 1. The six new tests cover `start_browser` and `stop_browser` (plain and forced), DAIV's own CDP tunnel (`BrowserTunnel`) reaching DevTools, a stop for an unknown session answering empty values, and a start for one answering `404`, the last two each for a session id with no node and for an unknown id on node-a. `test_get_capabilities` now expects `browser: true`. The DAIV checkout was at `383b138d1`, used unchanged: its `git status --porcelain` was compared before and after by hand and was the same, which is not recorded in the evidence. The log does not record the runtime.

### Measured against today (P9)

`poc/bench/p9_browser.py` ran 5 rounds per runtime. Each round visits both sides, in alternating order. Per side and round:

- a new egress session, with a dev server on the sandbox's loopback;
- the first browser start, with the extension archive, then a plain stop, then the warm start after it, without the archive, as DAIV sends it once cached;
- opening the CDP tunnel: a local port, `/json/version` and the browser WebSocket, as DAIV's `BrowserTunnel` does;
- 200 CDP round trips (`Runtime.evaluate` of `1+1`) after 10 warm-ups;
- 10 page loads each of the sandbox's `localhost:8000` page and the egress echo (`https://upstream.poc.test/echo`, intercepted, credential injected), alternating, each with a fresh query string. A load is timed from `Page.navigate` to `Page.loadEventFired`, then checked: the right URL, and the dev server's title or an echo with the session's token.

Limits are DAIV's defaults, 1 GiB and 1 CPU. Today is `poc-baseline-service` on port 8889. The POC is node-a, direct, as in P2–P6, so the router's hop is not in these numbers (P7 measured it for HTTP). Times are in ms, today / POC. The table uses each round's final attempt only: the starts, the stop and the tunnel have 5 samples a side, so their p95 is the maximum. The page loads have 50 a side, less those that failed (see the last bullet). The phases a failed attempt completed before it crashed are valid samples too, and they hold the POC's worst stop; they are in the second table.

| Measure                       | runsc p50     | runsc p95     | runc p50    | runc p95    |
| ----------------------------- | ------------- | ------------- | ----------- | ----------- |
| First start                   | 2,134 / 2,103 | 2,182 / 2,155 | 914 / 864   | 941 / 911   |
| Plain stop                    | 1,706 / 1,060 | 2,220 / 1,743 | 812 / 729   | 917 / 735   |
| Warm start                    | 2,047 / 1,970 | 2,102 / 2,021 | 840 / 774   | 852 / 795   |
| Open the CDP tunnel           | 508 / 313     | 583 / 386     | 298 / 181   | 306 / 188   |
| CDP round trip (1,000 a side) | 1.57 / 1.68   | 68.6 / 71.0   | 0.80 / 0.86 | 1.77 / 1.56 |
| `localhost` page load         | 178 / 182     | 504 / 476     | 21.2 / 22.8 | 78.2 / 82.1 |
| Egress page load              | 182 / 183     | 556 / 454     | 23.3 / 22.1 | 71.6 / 79.5 |

On runsc, every failed attempt crashed during its page loads, after its starts, stop, tunnel and round trips had completed. With those phases added, runsc has 9 samples a side for today and 8 for the POC (1,800 and 1,600 round trips); runc had no failed attempt, so its figures do not change:

| Measure, runsc, all attempts | p50           | p95           | p95 ratio | p95 CI of the difference |
| ---------------------------- | ------------- | ------------- | --------- | ------------------------ |
| First start                  | 2,132 / 2,103 | 2,182 / 2,332 | 1.07x     | −29 to +191 ms           |
| Plain stop                   | 1,400 / 1,062 | 2,220 / 5,348 | 2.41x     | −960 to +3,643 ms        |
| Warm start                   | 2,041 / 1,962 | 2,102 / 2,034 | 0.97x     | −101 to −21 ms           |
| Open the CDP tunnel          | 406 / 307     | 583 / 386     | 0.66x     | −270 to −122 ms          |
| CDP round trip               | 1.60 / 1.70   | 68.6 / 71.4   | 1.04x     | −4.0 to +13.4 ms         |

The POC's 5,348 ms stop and its 2,332 ms first start come from round 1's first attempt, the slowest of all 17 runsc attempts; that attempt then crashed in its page loads. Every measure keeps the verdict it has in the first table (only the round trip is slower, at p50: 1.06x, CI +0.04 to +0.16 ms), because the other intervals contain 0 or favour the POC. One 5 s stop in 8 is not enough to say whether the POC's stop has a slow tail under runsc.

- **Starts are no slower.** Both start in about 2.1 s on runsc and 0.8–0.9 s on runc. The plain stop took 1,060 against 1,706 ms on runsc and 729 against 812 ms on runc (p50); with 5 samples, the runsc interval still contains 0. With the failed attempts' phases, the POC's runsc stop p95 is 5,348 ms against today's 2,220 (above).
- **Opening the CDP tunnel takes about 0.6x today's time** on both runtimes. Today's tunnel runs a `docker exec` of `daiv-relay connect` per connection; the POC opens a stream on the browser's agent link.
- **A CDP round trip is 0.06 ms slower on runc and 0.11 ms slower on runsc at p50 (1.07x on both).** The bootstrap 95% CI of the p50 difference excludes 0 on both runtimes: +0.05 to +0.07 ms on runc, +0.02 to +0.18 ms on runsc. By P1's rule that is slower; it is not gated. At p95 the POC is not slower. On both sides about 7% of runsc round trips and 3% of runc ones took 20 ms or more, with a median of 73–77 ms; the stall is the same on both, so it does not come from either tunnel.
- **Page loads are level.** A `localhost` load crosses two agent links on the POC. It is 1.7 ms slower at p50 on runc (1.08x; CI −0.06 to +5.6 ms) and 3.7 ms on runsc (1.02x). The egress load is 0.95x on runc and 1.01x on runsc. Every CI of the page-load differences contains 0.
- **runsc's crashes.** On runsc, 4 of today's 9 attempts and 3 of the POC's 8 ended in a fatal browser-process crash during the page loads. Each was repeated and is kept in `p9-runsc.json` under `failed_attempts`; the first table leaves out the phases they completed, the second includes them. In the completed attempts, 9 of today's 100 page loads and 5 of the POC's failed when the network service crashed; the timings leave them out, and no load that completed overlapped a crash. runc had no crash, no failed load and no repeated attempt.

### The browser's pids limit

The spec left the limit to a measurement: Chromium's peak on a heavy page under both runtimes, times two. `browser_pids.py` loaded a page of 20 same-origin iframes, each with a dedicated worker and a canvas animation, for 30 s, with the limit raised to 100,000, and sampled `docker stats` every 0.5 s (`browser-pids.json`):

| Runtime | Idle | Peak (`docker stats` and the cgroup's `pids.peak`) | Threads inside the container, peak |
| ------- | ---- | -------------------------------------------------- | ---------------------------------- |
| runsc   | 66   | 80                                                 | 197                                |
| runc    | 210  | 269                                                | 264                                |

- **The default is twice runc's peak, 538, rounded up to a multiple of 64: 576.** It is the node setting `POC_BROWSER_PIDS_LIMIT` (default in `poc/internal/node/config.go`). Since B14 it is the floor: the node sets one per MiB of the browser's memory when that is more, 1024 at DAIV's default 1 GiB (see [B14 and B15](#b14-and-b15-the-browser-checks-for-round-3)).
- The node sets it as the browser container's Docker pids limit, as is, on both runtimes, with no `nproc` ulimit (`TestCreateBrowser`). Sandboxes differ: under runsc their cap is an `nproc` ulimit (see [Findings](#findings-that-need-a-decision)). The B1–B13 runs and P9 used 576.
- On runc it bounds Chromium's threads. On runsc the host cgroup counts only gVisor's own threads: 80 at the peak, while 197 ran inside. So on runsc the limit does not bound Chromium; only its memory limit applies, unproven by B12 (it asserts `oom_killed is docker_says`). That is still no weaker than today, which sets no limit.
- The page was same-origin. B14 has since tested a page that fans out across sites: at DAIV's default 1 GiB, 576 binds before memory on runc (see [B14 and B15](#b14-and-b15-the-browser-checks-for-round-3)).

### `reset` after a forced stop

A forced stop removes the browser container but leaves the browser marker in the sandbox, so the next start answers `profile: reset`. Today's service does the same, and the POC keeps it (`TestStopBrowser`). DAIV's schema, like today's, describes `reset` as a profile that could not be read, or a container "recreated after a removal the service did not initiate", and here the service did initiate it. DAIV's one use of the value tells its agent that the profile was reset and the browser started empty, which is true after a forced stop, so only the description is wrong. Fixing it means either clearing the marker on a forced stop, in both implementations, or changing the description in both schemas (see [Findings that need a decision](#findings-that-need-a-decision)).

### Deferred with the reaper

Two of today's behaviours depend on its reaper, which the POC does not have (a non-goal):

1. **An open CDP tunnel keeps the session from being reaped as idle.** The POC reaps nothing, so nothing is reaped mid-use. A reaper added later must count open tunnels as activity.
2. **The reaper removes browser containers whose sandbox is gone.** In the POC a forced session close removes the browser with the sandbox (`TestCloseSessionStopsBrowserFirst`). A sandbox removed behind the node's back leaves its browser container until someone removes it.

The cutover build added a reaper that does both: `test_r8_tunnel_keeps_session` and `test_r8_orphan_browser_removed` pass on both runtimes in the final pass.

### Round 2 browser evidence

| Run                                                  | Result                                                                    | Evidence (`poc/evidence/round2/`)          | Window (UTC)                  |
| ---------------------------------------------------- | ------------------------------------------------------------------------- | ------------------------------------------ | ----------------------------- |
| Browser pids measurement, both runtimes              | runsc peak 80, runc peak 269                                              | `browser_pids.py`, `browser-pids.json`     | 2026-12-07, 23:39–23:40       |
| Browser checks alone, both runtimes, before B3 split | 13 passed, B3 failed, on each; the B3 split re-run at the end of each log | `browser-runsc.log`, `browser-runc.log`    | 2026-12-08, before 00:15      |
| Full e2e suite, runsc and runc, at `60996ad`         | 84 passed, 1 skipped, 1 expected failure, on each                         | `e2e-b9-runsc.log`, `e2e-b9-runc.log`      | 2026-12-08, before 00:48      |
| Contract suite in DAIV's checkout                    | 28 passed in 77 s                                                         | `contract.log`                             | 2026-12-08, before 00:53      |
| P9, runsc, images at `e11e0bc`                       | table above                                                               | `p9-runsc.json`, `p9-runsc.log`            | 2026-12-08, 01:04–01:10       |
| S4 WebSocket cases against today, runsc              | 4 passed                                                                  | `s4-ws-today-runsc.log`                    | 2026-12-08, after P9 runsc    |
| P9, runc, images at `e11e0bc`                        | table above                                                               | `p9-runc.json`, `p9-runc.log`              | 2026-12-08, 01:11–01:13       |
| S4 WebSocket cases against today, runc               | 4 passed                                                                  | `s4-ws-today-runc.log`                     | 2026-12-08, after P9 runc     |
| B3 reproduction with the image alone                 | one tab launches; two exit, on both runtimes                              | `b3-run.sh`, `b3-repro.sh`, `b3-repro.txt` | 2026-12-08, after the P9 runs |

Each `p9-<runtime>.json` holds the environment, node-a's settings, every raw sample per round and side, each failed attempt with the phase it failed in and whether the browser left a fatal crash dump, and a summary that compares each measure by P1's rule (bootstrap CI of the p50 and p95 differences). The script was uncommitted when it ran; the committed version differs only in its summary, and the summaries in the JSON files were recomputed with it from the raw rounds. A later change added the `*_all_attempts` measures (the second table), and the summaries were recomputed again from the same raw rounds; the earlier figures came out unchanged. Its run logs print the earlier summary. No other containers were running when the P9 runs started. Local paths in the e2e, browser and contract logs are replaced with `<repo>`, `<daiv>` and `<home>`. Commands, from the repository root:

```bash
POC_RUNTIME=runsc make -C poc images up
POC_TODAY_PORT=8889 uv run --all-extras python poc/bench/baseline.py start --runtime runsc --results-dir poc/bench/results/round2-p9-runsc
POC_TODAY_PORT=8889 uv run --all-extras --with websockets python poc/bench/p9_browser.py --runtime runsc --rounds 5 --results-dir poc/bench/results/round2-p9-runsc
E2E_TARGET=today POC_URL=http://localhost:8889 make -C poc e2e K=test_s4_websocket
POC_TODAY_PORT=8889 uv run --all-extras python poc/bench/baseline.py stop --results-dir poc/bench/results/round2-p9-runsc
make -C poc down                      # then the same with runc
```

After the last run the POC stack and today's baseline service are down. No `daiv.poc.*` containers, volumes or networks are left, and none of the sessions or egress triads in the baseline's ledgers.

## Environment

|                 |                                                                                                                                                                                                                                                                                   |
| --------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Host            | Ubuntu 24.04.5 LTS, kernel 6.8.0-138-generic, AMD Ryzen 7 7730U (16 logical CPUs), 38.1 GiB RAM                                                                                                                                                                                   |
| Docker          | 27.2.0, rootful, `runc` and `runsc` registered                                                                                                                                                                                                                                    |
| gVisor          | `runsc version release-20261130.0`, runtime args `--overlay2=none --file-access=shared`                                                                                                                                                                                           |
| POC build       | Go 1.25 (`golang:1.25-trixie`), static binaries; images `poc-sandboxd`, `poc-router`, `poc-dialer` built at `fe43a38`                                                                                                                                                             |
| Today's service | v0.6.0, built from this worktree's root `Dockerfile` and run as a container, as DAIV deploys it. Reaper off, egress CA configured. Its sidecar image `poc-sidecar-baseline` is the `:dev` egress image, trusting certifi plus the test CA and keeping that image's `rawtcp=false` |
| Sandbox images  | `python:3.14-slim-trixie` and `alpine:latest` (busybox path); `poc-bench-sandbox` (python plus curl, git, procps) for egress and command tests                                                                                                                                    |
| Topology        | 2 routers, 2 nodes (node-a, node-b) each with its egress dialer, a local HTTPS upstream (`upstream.poc.test`), all on one daemon                                                                                                                                                  |
| Harness         | Python 3.14.7; `python -m benchmarks` unchanged for P1 and P7                                                                                                                                                                                                                     |

The DAIV dev stack shares the daemon. `run_all.py` stopped it for each benchmark run and restarted the same six containers afterwards, as approved for these runs; that now takes `--stop-devstack`, and without it `run_all.py` refuses to start while any of them is running. Their container ids were unchanged, and they were running before and after both runs (healthy where they have a healthcheck). The e2e and contract runs left it running.

## Security

`POC_SOAK=1 make -C poc e2e` on runsc ran 07:54–08:40 UTC (`poc/evidence/logs/e2e.log`). Result: **64 passed, 1 failed (S3), 2 expected failures** (S5 and S7 without a CPU quota). S3 was then re-run alone 5 times (`logs/s3-rerun-1.log` to `-5.log`): 4 passed, 1 failed.

| Check                         | Result                  | What this run showed                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| ----------------------------- | ----------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| S1 No network                 | Pass                    | The sandbox has only `lo`. Direct connections to the upstream's name, its IP and 1.1.1.1 fail. Through `127.0.0.1:3128` the request answers 200 and carries the injected token.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| S2 Secret never inside        | Pass                    | Searches as root and as uid 1000 cover every file, `/proc/*/environ` and `/proc/*/cmdline`, and find only the planted controls. Four paths that neither uid can read inside (two agent `environ` files, two locked dirs) were read from the host: no form of the token. The node's frame tap never carries it.                                                                                                                                                                                                                                                                                                                                                          |
| S3 Cross-session isolation    | **Fail (availability)** | **Isolation held:** every response read, about 52,000 of them, carried only its own session's token. **But requests were lost:** 3 of 26 rounds (2 sessions × 1,000 requests at 100 concurrency) lost 1, 7 and 9 requests, which got no response. The isolation is not in question; the cause of the losses is open, and the best-supported explanation is this host's clock under gVisor. See below.                                                                                                                                                                                                                                                                   |
| S4 Policy matrix              | Pass                    | All 21 end-to-end cases pass: unlisted host, method, path prefix, Host mismatch, plain http, IP literal, case and port, lowercase `connect`, hop-by-hop, untrusted upstream. The Go table tests ported from today's policy tests also pass.                                                                                                                                                                                                                                                                                                                                                                                                                             |
| S5 Fork bomb                  | Pass with a CPU quota   | With `cpus: 1.5`: the neighbour's fs/ls p95 went from 2.34 to 2.77 ms (1.18x); the bomb used 153% CPU. Without a quota it is an expected failure: 2.14 → 7.68 ms (3.58x), with the bomb on 1,400% CPU and 1,194 host pids. Containment held either way: the node stayed healthy, the run returned and the sandbox was not restarted.                                                                                                                                                                                                                                                                                                                                    |
| S6 Privilege                  | Pass                    | All `Cap*` are zero and `NoNewPrivs` is 1. Setuid `su` stays uid 1000. `/workspace` is owned by 1000, and `/opt/daiv` cannot be changed.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| S7 Hostile agent input        | Pass                    | Junk frames on the agent socket, and a hostile server in its place: the agent and the node survive and the neighbour stays within 2x. node-a went from 25 to 24 goroutines and from 27.1 to 31.7 MB RSS. With a quota, an egress flood (300 workers) keeps the neighbour at 1.55x. Without one it is a non-strict expected failure: 2.18x this run, with a measured spread of 1.5–2.5x and 6 of 10 runs over 2x. Fuzzing the frame decoder (`FuzzReadMsg`) for 10 min ran 23.1 million inputs with no crash or failure (`logs/fuzz.log`). Fuzzing the chunked-body decoder (`FuzzBodyReader`) for 3 min ran 26.0 million inputs with none (`logs/fuzz-bodyreader.log`). |
| S8 Archive sanitization       | Pass                    | All 20 malicious-tar cases from today's tests are rejected or skipped as today, and nothing changes outside the destination.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| S9 Node internals unreachable | Pass                    | With `default: allow`, in both intercept modes: sandboxd, both routers, the other node and the Redis stand-in are refused. The upstream, and the upstream by its private IP, stay reachable.                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |

### S3 in detail: requests lost under a burst

The test asks each of two sessions on node-a to send 1,000 HTTPS requests at 100 concurrency through its own injected token. Every request must answer 200 with its own token's hash. Across the full suite, the 5 re-runs and two read-only reproduction scripts (20 more rounds), **no response ever carried the other session's token**. The failures are lost requests:

| Round                       | Lost       | Detail                                                                                                                                                                                                                                                                       | Evidence (`poc/evidence/logs/`)                                                                                       |
| --------------------------- | ---------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------- |
| Full suite                  | 7 of 1,000 | `URLError`. The node logged two `TLS handshake for "upstream.poc.test": EOF` at the same second.                                                                                                                                                                             | `e2e.log`; the node's log is not committed                                                                            |
| Re-run 5 of 5               | 1 of 1,000 | `URLError`. That run took 27 s instead of the usual 15 s.                                                                                                                                                                                                                    | `s3-rerun-5.log`                                                                                                      |
| Reproduction, round 3 of 12 | 9 of 1,000 | All within the first 1.04 s of the burst: `RemoteDisconnected` with no response to CONNECT (5), `BrokenPipeError` (3), `SSLEOFError` in the proxy's TLS handshake (1). The node logged one handshake EOF. Threads in the sandbox disagreed on `time.monotonic()` by 11–12 s. | `s3diag/out2.jsonl` from `s3diag/s3diag2.py`; the first 8 reproduction rounds are `s3diag/out.jsonl` from `s3diag.py` |

The one failing round with timing data is the reproduction round: its losses all came at the start of the burst. The other two failing rounds recorded no per-request timing.

#### Best-supported explanation: this host's TSC, read by gVisor

A follow-up investigation (09:08–10:15 UTC, on a temporary debug build of the agent, not committed, that logs why each egress stream ends and every step of its own clock) gathered evidence that points to a cause below the POC. It is the best-supported explanation, not a directly observed one: no loss at the production 10 s timeouts was captured with agent logs (see the limits after the table).

1. **CPU 0's time-stamp counter (TSC) runs 5.42 s behind the other 15 CPUs on this host.** The kernel measured it at boot (`Measured 10829087460 cycles TSC warp between CPUs, turning off TSC clock`; 10,829,087,460 cycles at 1.996 GHz is 5.42 s), marked the TSC unstable and switched its clocksource to HPET. Host processes and runc containers therefore see a correct clock. A small C program that pins itself to each CPU in turn and reads the TSC against the kernel's clock gives the same answer today: CPU 0 at 0, CPUs 1–15 at +5.424719 s, stable over three passes (`poc/evidence/logs/r36/tscwarp/`; the kernel log is not committed).
2. **gVisor reads the TSC anyway.** Inside a runsc sandbox, `CLOCK_MONOTONIC` and `CLOCK_REALTIME` step by seconds whenever the sandbox may run on CPU 0. A sandbox started off CPU 0 showed no steps in the timer test, while sandboxes moved off CPU 0 after they started still stepped by up to 1.9 s. The agent logged steps of up to −0.9 and +1.9 s when it could run on any CPU, about ±5.4 s when pinned to CPUs 0–3, and once +15.6 and −13.3 s. The 11–12 s disagreement in the failing round fits.
3. **The agent arms 10 s timers on that clock.** Each yamux stream write waits at most `ConnectionWriteTimeout` (10 s) for the session's send loop, and the keepalive waits 10 s for its pong. A forward jump larger than the time left fires them at once. The write fails with `connection write timeout`, `forwardEgress` closes the client's connection and the stream, and the request is lost: `RemoteDisconnected`, `BrokenPipe` or `SSLEOFError` depending on how far the client had got, and a TLS handshake EOF on the node. If the keepalive fires instead, the agent drops its whole attach.

Evidence, all on this host with the stack on runsc unless noted:

| Experiment                                                                          | Result                                                                                                                                                                                                                                                                                                                                | Evidence (`poc/evidence/logs/r36/`)                                                                                    |
| ----------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------- |
| Go timer program (below), no agent, no yamux, runc                                  | 1,152 timers of 10 s took 9.998–10.011 s by the host's clock                                                                                                                                                                                                                                                                          | `clockrepro/runc-1.log.gz`                                                                                             |
| Same, runsc, all CPUs                                                               | 1,127 timers took 9.07–10.98 s: 14 fired more than 0.5 s early                                                                                                                                                                                                                                                                        | `clockrepro/runsc-1.log.gz`                                                                                            |
| Same, runsc pinned to CPUs 0 and 1                                                  | 1,111 timers took 4.58–15.50 s: 304 fired more than 0.5 s early, the earliest by exactly the TSC gap (5.42 s)                                                                                                                                                                                                                         | `clockrepro/runsc-cpuset-01.log.gz`                                                                                    |
| Same, runsc pinned to CPUs 1–15                                                     | 1,152 timers took 9.996–10.008 s                                                                                                                                                                                                                                                                                                      | `clockrepro/runsc-cpuset-no0.log.gz`                                                                                   |
| S3 load, debug agent, production timeouts, all CPUs                                 | 64 rounds (128,000 requests): 0 lost. One more round broke differently: two handshake EOFs, then node-a's keepalive to the agent failed twice and the session answered `503` "could not be reached" for that round                                                                                                                    | `runsc-debug-1.jsonl`, `runsc-debug-2.jsonl` (with the broken round), `runsc-debug-3.summary.txt`: 8, 16 and 40 rounds |
| Same, sandboxes pinned to CPUs 0–3                                                  | 10 rounds: 0 lost, despite 17 steps of about ±5.4 s. Alone, a 5.4 s step is too small for a 10 s timer                                                                                                                                                                                                                                | `runsc-cpuset03.summary.txt`                                                                                           |
| Same, sandboxes pinned to CPUs 0 and 1                                              | 12 rounds (24,000 requests): 0 lost, through 166 steps of about ±5.4 s and one of +10.7 s. A step costs requests only if it lands while a stream write or a keepalive is already waiting, which is rare at this load                                                                                                                  | `prod-cpuset01.summary.txt`                                                                                            |
| Agent's yamux timeouts cut to 4 s (debug only), CPUs 0–3                            | 3 of 5 rounds lost requests (411, 43 and 12 of 2,000). In all four failing sandboxes the first `connection write timeout` came 1–9 ms after the agent logged a +5.4 s step. In rounds 4 and 5 each lost request matches one write timeout in the agent's log; in round 2 the agent's keepalive fired too and dropped its whole attach | `amp4s-cpuset03.summary.txt`                                                                                           |
| Same 4 s timeouts, CPUs 1–4 (same CPU count, no CPU 0)                              | 6 rounds: 0 lost; the largest step was 1.9 s                                                                                                                                                                                                                                                                                          | `amp4s-cpuset14.summary.txt`                                                                                           |
| Agent with no yamux timers (keepalive off, 1 h write timeout; debug only), CPUs 0–3 | 8 rounds: 0 lost, through steps of +15.6 and −13.3 s                                                                                                                                                                                                                                                                                  | `notimers-cpuset03.summary.txt`                                                                                        |
| runc stack, debug agent, production timeouts                                        | 20 rounds (40,000 requests): 0 lost, no clock steps                                                                                                                                                                                                                                                                                   | `runc-20.summary.txt`                                                                                                  |

Each `.log.gz` is the timer program's `docker logs --timestamps` output, and `python3 clockrepro/analyze.py <(zcat clockrepro/runc-1.log.gz)` prints its row. Each `.summary.txt` is `summ.py` run over that configuration's raw log; only the two `.jsonl` raw logs are committed. A seventh configuration, 4 s timeouts on CPUs 1–15 with the sandboxes moved off CPU 0 after they started, lost nothing in 5 rounds (`amp4s-cpuset115.summary.txt`).

**Limits of this evidence.** Before the instrumentation, 3 of 26 rounds lost requests. With the debug agent at the production timeouts, 0 of 86 completed runsc rounds did (64 on all CPUs, 10 on CPUs 0–3, 12 on CPUs 0–1), even through 183 steps of about 5.4 s (17 on CPUs 0–3, 166 on CPUs 0–1) and one of 10.7 s. The original failure therefore did not reproduce, and the agent never logged a loss at its 10 s timeouts. The link from clock steps to lost requests is shown with the timeouts cut to 4 s, and the dependence on CPU 0 is shown only for those amplified losses. The supporting observation for the production case is the failing round's 11–12 s disagreement between threads on `time.monotonic()`, which is larger than the 10 s timers.

The other suspects were checked and cleared:

- **yamux settings** (`wire.Config`, both sides): accept backlog 256, stream-open timeout 75 s, write timeout 10 s, keepalive every 15 s with a 10 s wait, stream-close timeout 5 min. The agent's `OpenStream` waits on a 256-slot SYN semaphore, so the node's accept backlog cannot overflow, and node-a's yamux log, kept for three of the debug runs, never showed its "backlog exceeded" reset.
- **The proxy listener inside the sandbox:** no `Accept` error and no full-slot close was logged in any run, and at most 83–106 sockets were open on port 3128 under runsc.
- **Deadlines in the agent's egress code:** none, apart from `SetDeadline(now)` after a copy fails, which only wakes the other copy.

**Minimal reproduction, without the agent or yamux.** Save this as `main.go` in an empty directory and build it with `go mod init clockrepro && CGO_ENABLED=0 go build -o clockrepro .` (`poc/evidence/logs/r36/clockrepro/` holds the same source with its `go.mod`, so `go build` alone works there). Run it with `docker run -d --name clockrepro --runtime runsc --network none -v $PWD/clockrepro:/clockrepro:ro debian:trixie-slim /clockrepro` (add `--cpuset-cpus` to choose CPUs), and pair each `arm` line with its `fire` line in `docker logs --timestamps clockrepro`, which stamps every line with the host's clock:

```go
package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"sync"
	"time"
)

func main() {
	busy := flag.Int("busy", 16, "busy goroutines")
	timers := flag.Int("timers", 64, "timer goroutines")
	d := flag.Duration("d", 10*time.Second, "timer duration")
	run := flag.Duration("run", 3*time.Minute, "total run time")
	flag.Parse()

	stop := make(chan struct{})
	for range *busy {
		go func() {
			x := 0
			for {
				select {
				case <-stop:
					return
				default:
				}
				for i := range 200000 {
					x += i
				}
				runtime.Gosched()
				time.Sleep(time.Millisecond)
			}
		}()
	}
	var mu sync.Mutex
	out := func(format string, a ...any) {
		mu.Lock()
		fmt.Fprintf(os.Stdout, format+"\n", a...)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	deadline := time.Now().Add(*run)
	for g := range *timers {
		wg.Go(func() {
			time.Sleep(time.Duration(g) * *d / time.Duration(*timers))
			for seq := 0; time.Now().Before(deadline); seq++ {
				armed := time.Now()
				out("arm g=%d seq=%d", g, seq)
				<-time.After(*d)
				out("fire g=%d seq=%d inner=%.3f", g, seq, time.Since(armed).Seconds())
			}
		})
	}
	wg.Wait()
	close(stop)
}
```

On an affected host, `journalctl -k | grep -i tsc` shows the boot-time warp, and `/sys/devices/system/clocksource/clocksource0/current_clocksource` reads something other than `tsc`.

**What it means.**

- **S3 stays a reported finding with its cause open.** The isolation S3 checks held in every response. The best-supported explanation needs a host whose CPUs disagree about the TSC. In a sandbox started off CPU 0, and under runc, the large clock steps did not occur; in the amplified test, the losses did not occur off CPU 0 either.
- **It is still an exposure the POC adds.** Today's service keeps no long-lived process with timers inside the sandbox; the POC's agent does, so a bad sandbox clock costs egress requests and, at worst, the attach. Any program in such a sandbox, including a user's command with its own timeouts, sees the same clock on today's service too.

**Mitigations found** (neither is committed):

1. **On the host.** Run runsc nodes only where the kernel's clocksource is `tsc`; a node could check this at start and refuse runsc, or warn, otherwise. On this host, starting the timer test's sandbox off CPU 0 (`--cpuset-cpus 1-15`) removed the steps entirely; sandboxes moved off CPU 0 after they started (`docker update`) kept only steps under 2 s.
2. **In the agent.** Let the node, which runs on the host's clock, own liveness: turn yamux keepalive off on the agent's side and give its session a very long write timeout. The node keeps its own keepalive and timeouts and closes the attach when the agent stops answering. In the debug build this held through steps of 13–15 s.

## Reliability

The same e2e run on runsc (`poc/evidence/logs/e2e.log`; R7's figures are also in `logs/soak.json`):

| Check                               | Result | What this run showed                                                                                                                                                                                                                                                           |
| ----------------------------------- | ------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| R1 Timeout kills everything         | Pass   | A background child, a `setsid` child and a double-forked child are all gone after a 2 s timeout. Exit is 124, `timed_out` is true and the output is kept.                                                                                                                      |
| R2 Node restart mid-command         | Pass   | node-a was SIGKILLed 10 s into a 30 s command and restarted. `GET exec/{id}` returns lines 1–30 and exit 0, and the marker file shows the command ran exactly once.                                                                                                            |
| Egress after a node restart (extra) | Pass   | The egress policy and secret survive a node SIGKILL: the same token is still injected.                                                                                                                                                                                         |
| R3 Agent death                      | Pass   | Three kills of PID 1. Each time the next request restarts the container with `/workspace` intact; never 404.                                                                                                                                                                   |
| R4 Stream drop                      | Pass   | Killing the attach mid-download gives curl a clean error (`(56) unexpected eof`), with no hang and no corrupt data. An `fs/read` in flight at the kill came back 200 and intact on a fresh attach.                                                                             |
| R5 Docker fault                     | Pass   | With node-a's Docker socket forwarder stopped, the answer is 503 at once; paused, 503 after 15.0 s. Never 404, and it recovers.                                                                                                                                                |
| R6 Node loss                        | Pass   | node-b stopped: its sessions answer 503 through both routers and node-a's sessions are unaffected. Three new sessions land on node-a. With node-b back, its sessions work again.                                                                                               |
| Huge output (extra)                 | Pass   | 100 MB of output is capped at 16 MiB with a truncation line; node-a's RSS peaked at 83 MiB.                                                                                                                                                                                    |
| R7 Soak                             | Pass   | 30 min of mixed load on both nodes: 30,798 verified operations (fs, run, exec, egress echo, update and 200 MiB downloads, stop and warm restart), **0 errors**. Afterwards node memory and goroutines are back within the bars, and no containers, volumes or networks leaked. |

R7 node status (goroutines / RSS in MiB). The gate compares "after" with the post-warm-up baseline. "Cold" is the status before the warm-up round, reported only:

| Node   | Cold      | Baseline (after warm-up) | Peak      | After settle | Gate (bar: goroutines +10%, RSS +20%) | Since cold                  |
| ------ | --------- | ------------------------ | --------- | ------------ | ------------------------------------- | --------------------------- |
| node-a | 14 / 83.1 | 13 / 29.9                | 56 / 37.9 | 13 / 29.2    | ok: +0%, −2%                          | 14 → 13; 83 → 29 MiB        |
| node-b | 12 / 18.0 | 12 / 27.4                | 58 / 38.0 | 12 / 30.3    | ok: +0%, +11%                         | 12 → 12; 18 → 30 MiB (+68%) |

node-a's "cold" value is not a fresh process. The soak runs right after the huge-output test, which had pushed node-a to 83 MiB, and Go returns memory lazily. node-b's is a fresh process: it grew 18 → 27 MiB during the warm-up round, then only 27 → 30 MiB over 30 minutes of load. That is first-touch page-in, not steady growth. Docker resources labelled `daiv.poc.kind` went from 0 to 0 containers, 1 to 1 volume (the agent-delivery volume) and 0 to 0 networks.

| Soak operation                                 | Count                 | p50                   | p95                   |
| ---------------------------------------------- | --------------------- | --------------------- | --------------------- |
| fs write + read + delete                       | 4,623                 | 21.2                  | 35.9                  |
| fs ls / grep / glob                            | 3,526 / 2,338 / 2,284 | 5.6 / 8.1 / 7.4       | 10.9 / 16.0 / 14.4    |
| fs edit                                        | 2,303                 | 24.0                  | 39.6                  |
| run `echo`, 1 MiB output, 1 s timeout          | 4,594 / 1,123 / 1,135 | 32.9 / 112.7 / 1,012  | 54.7 / 176.7 / 1,894  |
| `exec/` start + get                            | 2,223                 | 246.6                 | 449.5                 |
| egress echo / policy update / 200 MiB download | 4,671 / 1,165 / 216   | 136.0 / 143.2 / 3,217 | 198.7 / 205.8 / 5,359 |
| stop, then warm restart                        | 597                   | 342.9                 | 431.0                 |

## DAIV unchanged

`make -C poc contract DAIV_DIR=<a DAIV checkout>` (`poc/evidence/logs/contract.log`) drives DAIV's own `DAIVSandboxClient` (DAIV checkout at `383b138d1`, used unchanged: `git status` was identical before and after) through router-1 on runsc. Result: **22 passed in 68 s.**

It covers:

- every client method the POC serves: capabilities, start with and without egress, egress update, seed (including already-seeded), fs ls, read, grep, glob, write and edit, run with timeout, exists, and close with and without force;
- every error status, with DAIV's `is_transient_sandbox_error` classification checked:
  - bad key `403`, unknown session `404` and deny-default egress with no rules `422`, all permanent;
  - a held lock `409` and a Docker fault `503`, both transient.

## Scales out

- **R6 passes** (above). Losing node-b affects only node-b's sessions, through both routers, and new sessions go to node-a.
- **The routing tests pass.**
  - The router's Go tests (`make -C poc test`) cover placement on the node with the fewest sessions, the tie-break by name, routing by the session-id prefix, `503` for a down node or when no node is healthy, the client-key to node-key swap, streamed uploads, the status cache TTL, a failed poll keeping a node unhealthy, and concurrent creates spreading across nodes.
  - The e2e `test_placement_spreads` puts 4 sessions on both nodes.
- **Capacity per host** comes from P6 below. One node held 50 busy sessions with 0 errors, at 214 ops/s on runsc and 856 on runc. Both nodes share one daemon here, so cross-host capacity is not measured.
- **Command output is buffered in the node, with no node-wide bound.** Each `exec.get` holds up to 16 MiB + 4 KiB of output in the node (`wire.CallReadBody` with `execOutputMax`), plus transient copies while it encodes the JSON reply, so concurrent calls add up. Today's service also buffers command output in Python, so this is a capacity note, not a regression.

## Performance

Every run interleaves today and the POC per round, on the same images and pinned corpora (small = psf/requests, about 130 files; medium = pallets/flask, about 236; large = django, about 7,066). "Today" is today's service built from this worktree's root `Dockerfile` and run as a container (v0.6.0), with its mitmproxy sidecar image. "POC" is node-a hit directly, except in P7, which adds the router. Times are milliseconds and throughput is MB/s unless a column says otherwise. Each table cell reads today / POC, or today then POC in two columns.

### P1: file operations (gated)

Each cell is one op × size × corpus × image × runtime. It pools 3 interleaved rounds of 30 iterations (90 samples per side) after 3 warm-ups. A cell passes when the POC's p50 and p95 are both within 5% of today's, or the bootstrap 95% confidence interval of the difference contains 0. A failing cell is re-run once (3 more rounds) and judged on the re-run alone.

| Runtime | Gated cells | Not slower | Slower after the re-run | Median POC/today ratio of the passing cells (p50 / p95) |
| ------- | ----------- | ---------- | ----------------------- | ------------------------------------------------------- |
| runsc   | 72          | 66         | 6                       | 0.23 / 0.25                                             |
| runc    | 72          | 66         | 6                       | 0.16 / 0.15                                             |

The six failing cells are the same on both runtimes: `fs/read` of a 512 KB file, for both images and all three corpora. No other cell failed its first run. The closest passing cells are `read:64KB` on runsc: alpine/large has p95 1.09x, which passes because the CI of the difference includes 0, and python/medium has p95 1.02x, within the 5% margin.

The failing cells, judged on their re-run:

| Runtime | Image  | Corpus | p50 today / POC | p95 today / POC | Ratio p50 / p95 |
| ------- | ------ | ------ | --------------- | --------------- | --------------- |
| runsc   | python | small  | 7.8 / 15.3      | 8.4 / 20.4      | 1.96 / 2.43     |
| runsc   | python | medium | 7.8 / 15.6      | 9.1 / 18.0      | 1.99 / 1.97     |
| runsc   | python | large  | 7.7 / 15.6      | 8.1 / 18.8      | 2.03 / 2.33     |
| runsc   | alpine | small  | 7.7 / 15.3      | 10.0 / 19.2     | 1.99 / 1.91     |
| runsc   | alpine | medium | 7.9 / 15.5      | 12.5 / 18.7     | 1.96 / 1.50     |
| runsc   | alpine | large  | 7.8 / 15.9      | 8.7 / 22.7      | 2.05 / 2.61     |
| runc    | python | small  | 7.3 / 13.7      | 7.9 / 19.5      | 1.88 / 2.47     |
| runc    | python | medium | 7.5 / 13.6      | 9.2 / 16.3      | 1.81 / 1.78     |
| runc    | python | large  | 7.5 / 13.7      | 10.0 / 15.1     | 1.84 / 1.51     |
| runc    | alpine | small  | 7.4 / 13.3      | 9.0 / 14.4      | 1.80 / 1.60     |
| runc    | alpine | medium | 7.3 / 13.7      | 8.2 / 16.6      | 1.88 / 2.04     |
| runc    | alpine | large  | 7.1 / 13.3      | 7.9 / 14.3      | 1.87 / 1.82     |

The gap is a fixed cost of about 6–8 ms per 512 KB read, which is about 2x at that size. The full table of all 72 cells per runtime is in the appendix. Some typical cells on runsc (python image, p50, today → POC):

- `ls`: 35 → 2.
- `write:1KB`: 37 → 1.8.
- `edit:1KB`: 8.7 → 2.0.
- `grep` on django: 987 → 143.
- `glob` on django: 749 → 309.

On alpine, today's busybox `grep` on django takes 3,322 ms. The POC does not use the image's tools, so it takes 143–149 ms on both images.

**Why `read:512KB` is slower (read-only diagnosis).** The content goes through JSON four times on its way out. The agent encodes the read result into a frame. The node decodes that frame into an envelope that holds the result as a raw JSON value, decodes the result again into the response struct, and encodes it once more for the HTTP reply. A stdlib microbenchmark of those exact steps on a 512,000-byte string (Go 1.25 on this host, after the other runs had finished; median of three runs, whose totals were 7.0–7.5 ms; source and output in `poc/evidence/logs/jsonbench/` and `logs/jsonbench*.txt`):

| Step                                       | Where                  | 512 KB     | 1 KB              |
| ------------------------------------------ | ---------------------- | ---------- | ----------------- |
| Encode the result into a frame             | agent                  | 0.59 ms    | ≤ 0.01 ms         |
| Decode the frame envelope                  | node (`wire.ReadMsg`)  | 3.40 ms    | ≤ 0.01 ms         |
| Decode the result into the response struct | node (`wire` exchange) | 2.48 ms    | ≤ 0.01 ms         |
| Encode the HTTP reply                      | node (`writeJSON`)     | 0.61 ms    | ≤ 0.01 ms         |
| **Total**                                  |                        | **7.1 ms** | **about 0.02 ms** |

That matches the size of the gap: 7.1 ms against 5.9–6.4 ms on runc and 7.5–8.2 ms on runsc (the re-runs' p50 differences). Go's `encoding/json` scans every byte of a large string at each decode, and the envelope decode pays it even though it keeps the result raw. **Recommendation:** return the file content as a raw body after the JSON result with `wire.ReplyWithBody`, which `exec.get` already uses. That removes the agent encode and both node decodes, about 6.5 ms of the 7.1. Decoding envelope and result in one pass is a smaller fix, about 3 ms. The write path has the same pattern: the node's `decodeBody` parses each request twice (once into a map to check required fields, then into the struct), 6.15 ms against 3.87 ms for a 512 KB `fs/write` body. Writes passed the gate anyway, because today's write is slower. Nothing was changed here: this run measured and did not optimise.

**Ungated P1 cells.** The P1 gate covers `ls`, `read`, `grep`, `glob`, `write` and `edit` (see [Context](#context)). These are reported, not gated:

- `fs/delete` is 24–55 ms today and 1.2–1.8 ms on the POC.
- Seed is reported under P3.

### P4: egress throughput

Gated rows run inside the sandbox through an intercepted, Authorization-injecting policy against a local HTTPS upstream on this machine: a smart-HTTP bare `git clone` of django and a 200 MiB download. Each target has 5 samples, one per interleaved round. The gate is POC median throughput ≥ 0.8x today's.

| Row                                                   | Gated | runsc today | runsc POC | Ratio     | runc today | runc POC | Ratio     |
| ----------------------------------------------------- | ----- | ----------- | --------- | --------- | ---------- | -------- | --------- |
| Local git clone (django, bare)                        | yes   | 5.54        | 5.39      | 0.97 pass | 6.44       | 6.42     | 1.00 pass |
| Local 200 MiB download                                | yes   | 134.5       | 152.9     | 1.14 pass | 151.5      | 312.6    | 2.06 pass |
| GitHub clone (psf/requests), intercept `credentialed` | no    | 7.10        | 7.12      | 1.00      | 9.24       | 7.20     | 0.78      |
| `pip download` (3 wheels), intercept `credentialed`   | no    | 7.98        | 8.12      | 1.02      | 9.33       | 9.34     | 1.00      |
| GitHub clone, intercept `all`                         | no    | 5.51        | 7.40      | 1.34      | 9.46       | 9.33     | 0.99      |
| `pip download`, intercept `all`                       | no    | 8.10        | 7.81      | 0.96      | 9.67       | 9.51     | 0.98      |

This table is round 1's and predates the default CPU quota. In the final pass ([Final pass](#final-pass-the-cutover-build)) runsc's download fails at the default quota (0.66x) and passes with it off (1.17x); runc passes at 2.15x.

**The gate passes on both runtimes.** The git clone is bound by the upstream's pack generation, the same for both. The raw download shows the proxy itself: the POC is 1.14x today's sidecar on runsc and 2.06x on runc. The internet rows are 5 samples each over the internet and are noisy. The one row below 0.8 (runc GitHub clone, credentialed) is a tunnelled path that neither proxy inspects. Every sample on both sides succeeded.

### P2: command latency (`run` endpoint)

| Command                             | runsc p50     | runsc p95     | runc p50     | runc p95     |
| ----------------------------------- | ------------- | ------------- | ------------ | ------------ |
| `true` (50 samples)                 | 32.8 / 17.6   | 41.0 / 22.3   | 50.5 / 3.3   | 59.7 / 4.6   |
| `git status` on django (30 samples) | 729.1 / 653.4 | 854.6 / 803.0 | 116.6 / 60.9 | 130.2 / 86.1 |

The POC skips a `docker exec` per command: the agent forks the shell itself. Under runc that leaves 3.3 ms for a no-op command. Under runsc the sandbox's own process start dominates.

### P3: session start and seed

| Variant | Runtime | Create p50    | Ready p50     | Ready p95     |
| ------- | ------- | ------------- | ------------- | ------------- |
| Plain   | runsc   | 171.7 / 149.1 | 210.0 / 151.7 | 220.9 / 159.7 |
| Plain   | runc    | 226.6 / 174.9 | 278.1 / 176.7 | 291.3 / 184.4 |
| Egress  | runsc   | 5,502 / 4,866 | 5,540 / 4,869 | 5,616 / 7,507 |
| Egress  | runc    | 1,767 / 1,119 | 1,825 / 1,121 | 1,851 / 1,139 |

"Ready" runs from the create request until the first `fs/ls` answers. Each cell is 20 samples. An egress session on runsc spends most of its time in the root `update-ca-certificates` exec, which both systems run. Today also creates a network and a sidecar for each egress session. Two of the POC's 20 egress creates on runsc took 7.5 s instead of 4.9 s, which is why its p95 is worse than today's. The cause was not diagnosed; runc shows no such tail.

Seed times come from P1's seed suite (90 samples per cell, python image; alpine is within a few percent):

| Corpus         | runsc p50     | runsc p95     | runc p50     | runc p95     |
| -------------- | ------------- | ------------- | ------------ | ------------ |
| small          | 139.3 / 116.6 | 153.5 / 134.3 | 245.9 / 50.3 | 262.6 / 53.0 |
| medium         | 147.7 / 123.4 | 157.2 / 138.0 | 255.3 / 32.9 | 276.3 / 36.7 |
| large (django) | 2,099 / 2,671 | 2,160 / 3,612 | 2,236 / 710  | 2,294 / 746  |

Seeding django on runsc is the one place the POC is clearly slower outside P1: 1.27x at p50 and 1.67x at p95. On runc the same seed is 3x faster than today.

The likely cause is where the archive is unpacked. Today hands the tar to the Docker archive API, which writes from the host side and takes 2.1–2.2 s on either runtime. The POC streams the tar to the agent, which creates each of about 7,000 files inside the sandbox; on runsc every file creation goes through gVisor's file proxy. The contrast between runtimes points at that cost, but it was not profiled.

If seed time for large repositories on runsc matters, two options are worth measuring:

- extracting into the workspace volume from the node side, as today's archive API does;
- batching file creation inside the sandbox.

Neither was tried here: this run measured and did not optimise.

### P5: memory

All figures are `docker stats` medians in MB.

|                                        | runsc today | runsc POC                    | runc today | runc POC            |
| -------------------------------------- | ----------- | ---------------------------- | ---------- | ------------------- |
| Idle egress session: sandbox           | 20.1        | 25.9 (agent 23.3 RSS inside) | 1.3        | 7.3 (agent 7.4 RSS) |
| Idle egress session: sidecar           | 59.9        | none                         | 59.9       | none                |
| **Idle egress session: total**         | **80.1**    | **25.9**                     | **61.3**   | **7.3**             |
| Service or node container, 0 sessions  | 129.1       | 21.9                         | 129.8      | 20.8                |
| Service or node container, 50 sessions | 130.1       | 27.7                         | 130.7      | 28.6                |
| 10 plain sandboxes, sum                | 137.2       | 193.2                        | 8.5        | 65.4                |
| 50 plain sandboxes, sum                | 688.1       | 956.4                        | 42.5       | 325.7               |

The agent costs about 5.5 MB per session: today's plain sandbox runs only a sleeping PID 1. An egress session no longer needs a 60 MB sidecar, so a session that talks to the network costs about a third of today's on runsc and an eighth on runc. sandboxd's own RSS (from `/-/node/`) was 28.7 → 34.0 MB from 0 to 50 sessions on runsc, and 27.4 → 35.3 MB on runc.

### P6: concurrency (per host)

Each of N sessions has one worker looping ls, read, write, grep and glob for 120 s on the small corpus. Every session sits on node-a, or on today's service.

| Sessions | runsc p50     | runsc p95     | runsc max     | runsc ops/s | runc p50     | runc p95      | runc max  | runc ops/s |
| -------- | ------------- | ------------- | ------------- | ----------- | ------------ | ------------- | --------- | ---------- |
| 10       | 121.6 / 9.8   | 239.5 / 94.8  | 307 / 5,486   | 78 / 376    | 111.0 / 8.2  | 148.0 / 24.9  | 219 / 59  | 99 / 924   |
| 25       | 327.2 / 36.4  | 510.9 / 360.2 | 673 / 5,628   | 78 / 262    | 280.6 / 26.1 | 341.1 / 52.8  | 422 / 128 | 96 / 890   |
| 50       | 667.9 / 127.1 | 841.1 / 750.2 | 1,024 / 5,906 | 76 / 214    | 553.9 / 53.9 | 637.0 / 111.8 | 735 / 276 | 93 / 856   |

Error count was 0 everywhere. Today's service saturates at 76–78 ops/s on runsc and 93–99 ops/s on runc, whatever the session count. The POC serves 2.8–4.8x as many operations on runsc and about 9x as many on runc, with a lower p50 and p95 at every level.

Two things to watch on runsc:

- **POC throughput falls as sessions are added**, from 376 to 214 ops/s, because grep dominates: its p95 is 935 ms at 50 sessions.
- **Rare multi-second grep stalls.** Grep alone has 1, 2 and 8 samples over 5 s at 10, 25 and 50 sessions, out of 5,000–9,000 grep samples per level, plus one 5.1 s glob at 50. They are the max column. runc shows no such tail (max 276 ms), so it points at gVisor under load, but it was not diagnosed.

### P7: router overhead

The fs suite on the small corpus runs through router-1 and direct to node-a, interleaved: 3 rounds × 30 iterations.

| Op          | runsc direct p50 | runsc added p50 / p95 | runc direct p50 | runc added p50 / p95 |
| ----------- | ---------------- | --------------------- | --------------- | -------------------- |
| ls          | 2.02             | +0.26 / +0.52         | 1.37            | +0.13 / −0.36        |
| grep        | 25.86            | −0.07 / −0.90         | 8.95            | +0.28 / +0.08        |
| glob        | 4.18             | +0.29 / +0.30         | 2.28            | +0.25 / +0.88        |
| read:1KB    | 1.75             | +0.17 / −0.36         | 1.21            | +0.33 / +0.57        |
| read:64KB   | 3.53             | +0.20 / −0.30         | 2.89            | +0.14 / −0.06        |
| read:512KB  | 15.83            | +0.36 / −0.71         | 13.68           | +0.38 / +1.24        |
| write:1KB   | 2.03             | −0.03 / −0.36         | 1.29            | +0.18 / −0.04        |
| write:64KB  | 3.54             | +0.36 / +0.10         | 2.79            | +0.37 / +0.53        |
| write:512KB | 15.33            | +0.75 / −0.83         | 13.02           | +0.30 / −11.48       |
| edit:1KB    | 1.86             | +0.24 / +0.24         | 1.28            | +0.22 / +0.23        |
| edit:64KB   | 2.03             | +0.56 / +1.30         | 1.47            | +0.24 / +0.62        |
| edit:512KB  | 4.94             | +0.41 / +0.10         | 3.12            | +0.03 / −0.25        |
| delete      | 1.69             | +0.40 / +0.95         | 1.26            | +0.15 / +0.03        |

The router adds well under 1 ms at p50. Negative values are noise.

### P8: agent delivery

Create, and create-to-first-`fs/ls`, with node-a delivering the agent from the shared read-only volume or copying it into each container. 2 rounds × 10 per mode.

|                  | runsc volume  | runsc copy    | runc volume   | runc copy     |
| ---------------- | ------------- | ------------- | ------------- | ------------- |
| Create p50 / p95 | 146.4 / 163.4 | 156.3 / 170.7 | 183.2 / 205.8 | 186.7 / 197.7 |
| Ready p50 / p95  | 150.5 / 166.9 | 159.1 / 173.4 | 186.0 / 207.8 | 188.4 / 199.5 |

Copying costs about 10 ms per create on runsc and about 3 ms on runc. The volume is the better default, and copying is a workable fallback where named volumes are not available.

## Behaviour differences from today

The POC is wire-compatible with today's API for every endpoint DAIV uses (the contract suite proves the client side). Underneath, the file operations moved from shell snippets (`find`, `grep -E`, `ls`) into Go code in the agent, so a few edge cases answer differently. They come from the agent's unit tests, not from DAIV traffic.

### Grep: RE2 instead of POSIX ERE

| Pattern or case                                    | Today (`grep -E`)                      | POC (Go RE2)                                                |
| -------------------------------------------------- | -------------------------------------- | ----------------------------------------------------------- |
| Backreferences `\1`                                | supported                              | `invalid_pattern`                                           |
| GNU word boundaries `\<` `\>`                      | supported                              | translated to `\b` since 1.0 (before, matched `<` and `>` literally) |
| Nested repetition `a**`                            | accepted                               | `invalid_pattern`                                           |
| Repeat count over 1000, e.g. `a{1001}`             | accepted                               | `invalid_pattern` (RE2 limit)                               |
| `a{,2}`                                            | 0 to 2 repetitions (GNU)               | the literal text `a{,2}`                                    |
| `[\d]`                                             | matches `\` or `d`                     | a digit class                                               |
| Perl-isms `\d`, `(?i)`, lazy `*?`                  | read differently, or literally         | accepted with Perl meaning                                  |
| `*TODO*`                                           | `exec_failed` (grep warning on stderr) | `invalid_pattern`                                           |
| Leftmost-longest vs leftmost-first                 |                                        | differs only in match extent, which the API does not report |

### Other differences

- **Grep stops at 201 matches.** Today scans everything and then slices to 200, so an unreadable file after the cap is no longer reported as `exec_failed`.
- **Binary files in grep.** Files with a NUL in the first 32 KiB are skipped. Today, GNU grep 3.5+ turns a matching binary file into `exec_failed` for the whole grep; busybox reports matches inside it.
- **Paths containing `:`** are returned by grep (today's `split(":", 2)` parse drops them).
- **Ordering.** Grep walks each directory in lexical order (today: unspecified `find` order); `ls` is byte-sorted; glob is sorted by path, as today.
- **Canonical paths** in responses (`/workspace//tmp/x` comes back as `/workspace/tmp/x`).
- **Glob patterns that compile to invalid RE2** (`[z-a]`, `[a--]`) give `invalid_pattern`; today's `glob.translate` never errors.
- **Write** uses `O_EXCL`, so any existing entry, including a dangling symlink, gives `already_exists` with no check-then-write window. Modes are normalised as today (`a+rX,u+w`).
- **Edit** rewrites the file in place as uid 1000. A 0444 file the sandbox user owns gives `exec_failed` (today succeeds through the Docker archive API as root); the write is not atomic and changes every hardlink; a symlink is written through (today: `not_found`).
- **Read** runs as uid 1000, so a file the sandbox user cannot read gives `permission_denied` (today reads it as root). Reads follow symlinks.
- **Delete** keeps `[ -e ]` semantics: a dangling symlink reports `removed: false` and stays.
- **Invalid UTF-8** in names, lines and command output becomes one U+FFFD per bad byte; Python replaces per maximal subpart, so a multi-byte bad sequence can yield more replacement characters in the POC.
- **The browser start body is read only as multipart.** Anything else gets `422`; today's FastAPI `Form` also accepts a urlencoded body. DAIV always sends multipart.
- **The browser has no network of its own.** Its container always runs with `network_mode=none` (B8: only `lo`), and reaches `localhost` and egress through its agent. Today's browser joins the session's egress network when the session has one.

## Improvements over today found along the way

Each of these is covered by a test on this branch.

- **Case-folded `CONNECT` is refused.** The POC answers `400` to `connect` in any spelling, inside a tunnel or as plain http. Before commit `1034e7e` the POC itself forwarded such a request as an ordinary one _with the injected credential_, past a GET-only rule. The S4 matrix now pins both cases. Today's sidecar handles this differently; see the follow-ups.
- **Intercepted hosts stay intercepted whatever the SNI says.** The POC decides on the `CONNECT` target. A client that sends a passthrough SNI to an intercepted host is still terminated and checked against the method and path rules. Today's passthrough decision can raw-tunnel it, which skips those rules. The POC also never falls back to a raw TCP copy inside an intercepted tunnel.
- **No capabilities, and no privilege gain.** Sandboxes run with `cap_drop=ALL` and `no-new-privileges`, so `CapBnd` is zero and `NoNewPrivs` is 1 (S6). `daiv_sandbox/` passes neither option, so today's sandboxes keep Docker's default bounding set.
- **A process cap.** Each sandbox is capped at 512 processes (S5). `daiv_sandbox/` sets no pids limit.
- **No sidecar or network per egress session.** One proxy per node replaces a 60 MB mitmproxy container and a bridge network per session. An idle egress session costs 26 MB instead of 80 MB on runsc, and 7 MB instead of 61 MB on runc (P5). Docker's address pools no longer bound the number of sessions. On this host, with Docker's default pools and the other projects' networks, 7 bridge subnets are free (5 with the POC stack up), so today's service could hold only that many concurrent egress sessions.
- **A Docker daemon that stops answering gives `503`, not a hang.** The R5 check found this, and `e1bc7e4` fixed it: inspect and list are bounded at 15 s.
- **A client that disconnects from `run` stops its command.** The node sends `exec.kill` when the HTTP client goes away. Today's run handler has no disconnect handling, so the command runs on until its own timeout.
- **Commands outlive a node restart.** The agent owns each command, and `exec/{id}` returns its full output after a `sandboxd` crash (R2). Today a service restart loses the `docker exec` stream, and with it the result.
- **Create-only writes without a race.** `fs/write` uses `O_EXCL`; today checks first and writes second.
- **The browser gets its reach back after a node restart with no new browser start** (B11). Its SOCKS5 proxy lives in the browser's own agent, so once the node re-attaches to that agent, which the next CDP tunnel or browser start does, an open page reaches `localhost` and egress again. Until then its requests fail. Today's browser loses its reach after a service restart until the next browser start: its relay pumps live in the service process and only a browser start restarts them (`daiv_sandbox/browser.py`). That comes from reading the code; it was not run against today's service.
- **The browser runs with no capabilities, no privilege gain and a pids limit** (`TestCreateBrowser`). Today's browser container gets Docker's default capabilities and no pids limit.
- **A symlink redirected by a later one is dropped.** Seeding checks each extracted symlink against the real filesystem after the archive is written, and drops any that resolves outside the destination. The lexical check, here and in today's `_sanitize_archive_stream`, accepts `a -> b/c/../x` when `b/c` is not yet a symlink, and then a later `b/c -> ..` makes `a` point one level above the root. Every write also checks that its parent directory resolves inside the destination.

## Findings that need a decision

- **The default CPU quota.** A fork bomb is contained by the process cap and the node stays responsive, but round 1 showed that S5 and S7 need a CPU quota. Without one, the bomb took about 14 of 16 cores and a neighbour's fs latency rose 3.58x under runsc, and S7's egress flood reached 2.18x (measured spread 1.5–2.5x, 6 of 10 runs over 2x). With `cpus: 1.5` they stayed at 1.18x and 1.55x. `cpus` is optional in today's API and in the POC, so round 2 gave the node a default: a session created without `cpus` gets 2 (`POC_DEFAULT_CPUS`; `0` turns the default off). At the default, S5 is 1.42x and S7 1.61x; at `cpus: 1.5`, 1.49x and 1.34x (`poc/evidence/round2/s5-s7-runsc.log`). The cost: every session without `cpus` is now capped at 2 cores, where today's service sets no cap, so builds and tests that use more than 2 cores get slower. The final pass measured one cost: on runsc a 200 MiB download through egress runs at 0.66x today at the default and 1.17x with the default off ([Final pass](#final-pass-the-cutover-build)); CPU-bound builds were not measured. **Decision for DAIV:** send `cpus` for each session, accept 2, or pick another default. With the default off, a session without `cpus` is back to round 1's results.
- **Under runsc the 512-process cap is RLIMIT_NPROC, and the Docker pids limit is 2304** (`512*4+256`). gVisor's own threads sit in the container's pids cgroup, about 2.3 host pids per sandboxed process, so a literal `pids_limit=512` kills the whole sandbox at about 230 processes. This run's bomb peaked at 1,194 host pids. runc keeps `pids_limit=512`. The agent reserves 64 threads at start so a bomb cannot starve it, because it shares uid 1000 with the commands.
- **A backgrounded fork bomb holds its session at the cap until the session stops.** Its `run` returns exit 0 after the agent's 3 s drain, because the bomb backgrounds itself. The agent kills a command's process tree only on timeout or `exec.kill`. Later commands in that session fail to fork; other sessions are not affected.
- **The kill tree misses a child that both clears its environment and leaves its process group and session** (`env -i setsid ...`). The agent finds descendants by an environment marker or by process group and session. Today has the same limit.
- **The sandbox clock under runsc** (see S3). On a host whose CPUs disagree about the TSC, the clock inside a runsc sandbox steps by seconds, and timers in the sandbox can fire seconds early or late: the agent's and the user's own. Today's service is exposed through user commands only, because it runs no long-lived process of its own inside the sandbox. Chromium also crashes under runsc on this host, today's at least as often as the POC's; that this clock is the cause is unverified (see [Round 2: the browser](#what-the-checks-found)).
- **`reset` after a forced stop.** Both implementations answer `profile: reset` on the start after a forced browser stop, while both schemas describe `reset` as a removal the service did not initiate. DAIV's use of the value stays accurate. **Recommendation: clear the browser marker on a forced stop, or change the description, in both** (see [`reset` after a forced stop](#reset-after-a-forced-stop)).
- **Browser WebSockets get no credential.** Chromium 156 sends no `Sec-Fetch-Site` on a WebSocket handshake, so the ported rule treats every browser WebSocket as another origin's, same-origin pages included, as today's rule does. If DAIV's browser tools need credentialed WebSockets, the rule needs another signal for them, such as an `Origin` that matches the target.
- **The browser's pids limit does not bound Chromium under runsc.** The host cgroup counts only gVisor's threads (80 at the peak, while 197 ran inside), so under runsc only its memory limit applies to Chromium; B15 shows that bound holds. Bounding it under runsc would need a limit inside the sandbox, such as RLIMIT_NPROC, sized for Chromium's threads (197 at the peak).
- **The e2e tests depend on Docker's error text.** Docker 29 lower-cased `No such object`, which broke the tests' `removed()` check (fixed in `a6c1c6c`). The node itself uses the Docker client's typed errors.
- **Under runsc a page that outgrows the browser's memory kills the whole browser,** every tab, and the stop answer's `oom_killed` reads false (B15, B12). Under runc only that page's renderer dies, and `oom_killed` is true. DAIV sees the difference as a browser that is gone rather than one tab that crashed.

## Follow-ups outside the POC

1. **Today's sidecar opens a tunnel for plain-http lowercase `connect`.** Through today's sidecar, `curl -X connect http://host/` got `200` and then a hung connection, so mitmproxy appears to treat it as `CONNECT host:80`. If a GET-only rule can be bypassed through that tunnel, it is a policy bypass on today's service. **Unverified:** the test upstream is not reachable from today's egress network, and attaching it would have changed the dev stack. Worth a direct test against today's service.
2. **DAIV's `is_transient_sandbox_error` treats every `409` as transient.** That includes `update_egress`'s permanent "session has no egress proxy" `409`, which the client's own docstring documents. Nothing breaks today, because DAIV's `session.py` recreates the session on any `update_egress` failure instead of retrying, but the classification is wrong.
3. **Today's archive sanitizer accepts a symlink that a later symlink redirects outside the root** (see the improvements above). Each extra level of symlinked directory lets the link climb one more level. The archive is extracted inside the sandbox, so this reaches only the sandbox's own filesystem, but the sanitizer is meant to prevent it.
4. **Today's service can gain the capability drop, `no-new-privileges` and a pids limit now.** They are `docker run` options and do not need the new architecture. Under runsc the sandbox's pids limit needs the RLIMIT_NPROC treatment described above. Today's browser container can take the same options, with three caveats from the POC:
   - The browser's limit of 576 was sized from one page of same-origin iframes (`browser-pids.json`), and B1–B13 and P9 ran under it with no cross-site frames and at most two tabs. Under site isolation, cross-site frames and many tabs start more renderer processes, so measure a page with cross-site iframes and several tabs before applying 576 to today's browser.
   - Under runsc the pids limit does not bound Chromium (see [the pids limit](#the-browsers-pids-limit)).
   - B1–B13 pass with these options except B3's two-tab restore, an expected failure on the image's own defect.
5. **`browser/launch.py` cannot restore more than one tab** (see B3 in [Round 2: the browser](#what-the-checks-found)). It passes every saved URL on Chromium's command line with `--headless=new`, and Chromium 156 exits 13. Pass at most one URL there and open the rest over CDP once DevTools answers, then add a two-tab case to today's integration test. The cutover build ships its own browser image with this fix (`poc/browser/`), so B3's two-tab restore now passes against the POC; today's image still has the defect.

## Known gaps in the POC code

None of these failed a check, but each needs work before production. They were found in review and deliberately left in the POC. The cutover build closed two more that were listed here: every Docker call now has a time limit, and the egress passthrough copy recovers from a panic.

- **Memory per hostile session.** A session can hold up to 256 agent-opened streams with a 1 MiB window each before the guard cuts it off. Production should cap buffered bytes per link.
- **Timeouts on the egress path.** Tunnels have no idle timeout, and upstream calls have none (the same as today).
- **Cancelled `exec.start`.** A start that reaches the agent and is then cancelled leaves a command with no exec id, so it cannot be killed.
- **Exec output retention.** 64 finished execs × 16 MiB of output is about 1 GiB worst case. It sits in that sandbox's own memory, so it can only hurt that session.
- **Error codes on bad input.**
  - A compressed archive that breaks mid-stream gets a generic error, not `422`.
  - JSON `null` for a required field is accepted everywhere except `fs/write`, which answers `422 missing` for a null `path` or `content` (`api_fs.go:111,117`), and the browser start, which answers `422` for a null `memory_bytes`, `cpus` or `extension_sha256`; pydantic answers `422` for all of them.
- **Load shedding.** Over the 256-connection cap, egress is shed by connection resets rather than an HTTP `503`.
- **Runtime detection.** The runsc process-cap fix keys on the runtime name `runsc`. A gVisor runtime registered under another name would not get it.
- **Self-harm inside the trust boundary.** Code in the sandbox runs as the agent's uid, so it can open the agent socket, kill the agent or delete the seed marker. Each only harms that session: the node restarts the agent, and a deleted marker only lets DAIV seed again.
- **The browser start form is held in memory.**
  - `readStartForm` reads the whole multipart body into memory, up to 64 MiB + 64 KiB + 1 MiB (`api_browser.go:178`). The node parses it before it takes the session lock, so concurrent starts multiply that. Today's service spools the upload to disk while it parses, and reads the archive into memory only after its size check.
  - The zip's entry count has no cap (`extension.go:41`). 64 MiB holds hundreds of thousands of empty members, and each is kept in memory as a zip entry and then as a file to copy. Today's `extension_tar` has no cap either.
  - Callers are authenticated, so this is a known gap, not a vulnerability.
- **Browser loopback and the stream guard.** Loopback splices count toward the sandbox link's 512-stream guard (`streams.go:78`), so a page's sockets plus 256 egress streams can trip it and tear down the sandbox's link. Aborted yamux streams also stay in the session's stream map until the idle remote end closes them. Production needs a cap on loopback streams per session. Whether one page can reach 512 streams under Chromium's per-pool socket limits was not measured.
- **A stalled browser link.** It fails every tunnel open for up to about 25 s (the 15 s keepalive plus the 10 s write wait) before it is dropped and replaced.
- **Loopback to a stopped sandbox.** Each request from a page to `localhost` runs an inspect and an attach, bounded at 10 s, instead of being refused at once.
- **Browser reach after a node restart.** The node re-attaches to the browser's agent only on the next CDP tunnel or browser start. Until then every request from an open page fails (see B11).
- **Half-closed streams.** The node's yamux config (`wire.NodeConfig`) resets a stream that stays half-closed for 1 min (`StreamCloseTimeout`), so a client that shuts its write side and waits more than 60 s for the answer loses its stream.

## What was not tested, and what that leaves open

| Not tested                    | Why                                                                                             | What it leaves open                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| ----------------------------- | ----------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Rootless Docker               | Out of scope (see [Context](#context)); the daemon here is rootful                              | Whether runsc, the agent volume and the root bootstrap exec (`update-ca-certificates`) work under a rootless daemon. The driver interface is the place to adapt.                                                                                                                                                                                                                                                                                                            |
| Capacity across machines      | Both nodes share one Docker daemon on one host                                                  | P6 gives per-host numbers only. Cross-host placement, network latency between router and node, and the dialer on a separate egress network per host are untested. Routing by session id and node-loss containment are tested (R6), so the model holds; its throughput does not yet have a number.                                                                                                                                                                           |
| Parts of the browser          | Round 2 ported the browser with today's image; the cutover build has its own image and a reaper | The downloads policy and the DevTools origin check come from the image and were not re-tested. The two reaper behaviours pass R8 in the final pass (see [Deferred with the reaper](#deferred-with-the-reaper)). DAIV's browser tools did not run against the POC; the contract suite covers the client's calls and its CDP tunnel. P9 ran on node-a direct, so the router's hop on CDP is not measured. The pids margin was not tried against a page that spans many sites. |
| A full DAIV run               | "DAIV unchanged" is judged by DAIV's real client in a contract suite (see [Context](#context))  | The client's calls and error handling are proven; DAIV's agent loop, retries and timeouts against the new stack under real work are not.                                                                                                                                                                                                                                                                                                                                    |
| Production router             | Two replicas with static keys; nodes announce themselves (cutover build)                        | Router failover was not tested. Key rotation is a documented procedure (`poc/deploy/README.md`), not a tested one.                                                                                                                                                                                                                                                                                                                                                          |
| Metrics                       | Non-goal                                                                                        | There is no OTel. The reaper and idle reaping came with the cutover build and pass R8.                                                                                                                                                                                                                                                                                                                                                                                      |
| Firecracker, Kata, Kubernetes | Only the driver interface exists                                                                | Everything below the driver interface.                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| Encrypted egress state        | The POC keeps each node's egress policy and secrets in a plain 0600 file                        | Secrets at rest on the node need encryption or a secret store. An unparseable state file stops the node from starting.                                                                                                                                                                                                                                                                                                                                                      |

## How to reproduce

From the repository root, with Docker, gVisor registered as `runsc`, and `uv`:

```bash
uv run python poc/bench/run_all.py --runtime runsc --stop-devstack --p1-images python:3.14-slim-trixie alpine:latest
uv run python poc/bench/run_all.py --runtime runc --stop-devstack --p1-images python:3.14-slim-trixie alpine:latest --no-build
make -C poc images up                 # runsc by default; POC_RUNTIME=runc for runc
POC_SOAK=1 make -C poc e2e
make -C poc contract DAIV_DIR=<a DAIV checkout>
make -C poc down
make -C poc test
make -C poc fuzz FUZZTIME=10m
make -C poc fuzz FUZZ=FuzzBodyReader FUZZTIME=3m
docker run --rm -u "$(id -u):$(id -g)" -e HOME=/tmp -v "$PWD/poc/evidence/logs/jsonbench:/src" -w /src golang:1.25-trixie go run .
```

The final pass's commands are beside its evidence ([Final pass evidence](#final-pass-evidence)), and [`ROUND3.md`](ROUND3.md) with `poc/bench/round3.sh` runs the same set on a production-type host. Round 2's runs have their commands beside their evidence: [Round 2 evidence](#round-2-evidence) and [Round 2 browser evidence](#round-2-browser-evidence).

`run_all.py` brings the POC stack and today's service up and down itself, stops the DAIV dev stack only with `--stop-devstack` (and refuses to run while it is up otherwise), and writes `poc/bench/results/<UTC timestamp>/` (gitignored) with one JSON file per step plus `summary.json`.

### Evidence

The runs behind round 1, and where their output is committed under `poc/evidence/`. Round 2's are listed in [Round 2 evidence](#round-2-evidence) and [Round 2 browser evidence](#round-2-browser-evidence).

| Run                                                     | Results or outcome                                                                                                                 | Evidence                                                             | Window (UTC, 2026-12-07)  |
| ------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------- | ------------------------- |
| `run_all.py`, runsc                                     | `ok=true`                                                                                                                          | `runsc-20261207T050758Z/`, `logs/run_all-runsc.log`                  | 05:08–06:43               |
| `run_all.py`, runc                                      | `ok=true`                                                                                                                          | `runc-20261207T064408Z/`, `logs/run_all-runc.log`                    | 06:44–07:54               |
| e2e with soak, runsc                                    | 64 passed, 1 failed (S3), 2 expected failures (S5 and S7 without a quota)                                                          | `logs/e2e.log`, `logs/soak.json`                                     | 07:54–08:40               |
| S3 re-runs and reproduction                             | 5 re-runs of S3 alone (4 passed, 1 failed), then 20 reproduction rounds                                                            | `logs/s3-rerun-1.log` to `-5.log`, `logs/s3diag/`                    | after the e2e run         |
| Contract suite in DAIV's checkout                       | 22 passed in 68 s                                                                                                                  | `logs/contract.log`                                                  | after the S3 runs         |
| `make -C poc test`                                      | all packages pass                                                                                                                  | `logs/gotest.log`                                                    | after the stack went down |
| Fuzz, `FuzzReadMsg`                                     | pass: 23.1 million inputs on 16 workers, no failing input                                                                          | `logs/fuzz.log`                                                      | 08:53–09:03               |
| Fuzz, `FuzzBodyReader`                                  | pass: 26.0 million inputs on 16 workers, no failing input                                                                          | `logs/fuzz-bodyreader.log`                                           | 10:57–11:00               |
| JSON microbenchmark                                     | 512 KB read path: 7.0–7.5 ms over three runs (the first run in `jsonbench.txt`, taken while the fuzz's load drained, is discarded) | `logs/jsonbench/`, `logs/jsonbench.txt`, `logs/jsonbench-repeat.txt` | 09:03–09:04               |
| S3 investigation, temporary debug agent (not committed) | runsc: 111 rounds in 7 configurations; runc: 20 rounds; timer program under runc and runsc; per-CPU TSC check on the host          | `logs/r36/`                                                          | 09:08–10:15               |

Each benchmark directory holds `summary.json`, `steps.json`, `environment.json`, `baseline.json`, `devstack.json`, `p1.json` and the P2–P8 JSON of its run. Files over 300 KB are gzipped, and `runc-20261207T064408Z/p6-poc.json.gz` is split in two to stay under the repository's 500 KB file limit (`cat p6-poc.json.gz.0 p6-poc.json.gz.1 | gunzip`). Not committed: each run's per-round `p1/` and `p7/` directories and `sessions.jsonl`, the node and agent container logs, the debug agent, and the S3 investigation's raw logs other than the two `.jsonl` files. Local paths in the logs are replaced with `<repo>`, `<daiv>` and `<home>`, and the repository's formatters re-indented the JSON and Python files without changing their content.

The investigation's timer program and TSC check ran as throwaway containers labelled `daiv.poc.kind=repro`, removed afterwards. After the last run the POC stack is down and no `daiv.poc.*` containers, volumes or networks are left.

## Appendix: every P1 cell

Times in ms, today / POC, from the cell's first run (90 samples per side). The last column is the re-run of a cell that failed its first run, as POC/today ratios.

### runsc (`poc/evidence/runsc-20261207T050758Z/p1.json.gz`)

| Op          | Corpus | python p50 (today / POC) | python p95     | alpine p50     | alpine p95     | Verdict    | Re-run (p50 / p95 ratio)                                 |
| ----------- | ------ | ------------------------ | -------------- | -------------- | -------------- | ---------- | -------------------------------------------------------- |
| ls          | small  | 35.0 / 1.9               | 38.3 / 2.2     | 25.5 / 2.0     | 26.9 / 2.3     | not slower | -                                                        |
| ls          | medium | 35.2 / 2.0               | 38.7 / 2.4     | 25.3 / 2.0     | 29.2 / 2.5     | not slower | -                                                        |
| ls          | large  | 35.5 / 1.7               | 38.6 / 2.5     | 25.7 / 1.9     | 29.1 / 2.2     | not slower | -                                                        |
| grep        | small  | 75.2 / 25.7              | 83.6 / 31.1    | 294.3 / 26.4   | 324.0 / 32.1   | not slower | -                                                        |
| grep        | medium | 79.8 / 17.3              | 88.9 / 18.8    | 185.0 / 17.5   | 209.5 / 20.5   | not slower | -                                                        |
| grep        | large  | 986.9 / 143.2            | 1062.0 / 156.5 | 3321.5 / 148.8 | 3480.2 / 177.9 | not slower | -                                                        |
| glob        | small  | 54.5 / 4.2               | 60.6 / 5.4     | 53.4 / 4.3     | 62.0 / 5.9     | not slower | -                                                        |
| glob        | medium | 59.6 / 7.3               | 68.0 / 9.5     | 69.8 / 7.2     | 79.1 / 9.8     | not slower | -                                                        |
| glob        | large  | 749.2 / 308.7            | 816.9 / 337.3  | 1703.7 / 316.2 | 1812.6 / 356.7 | not slower | -                                                        |
| read:1KB    | small  | 4.6 / 1.8                | 5.2 / 2.3      | 4.7 / 1.7      | 5.7 / 2.4      | not slower | -                                                        |
| read:1KB    | medium | 4.7 / 1.7                | 6.5 / 2.1      | 4.6 / 1.8      | 6.6 / 2.1      | not slower | -                                                        |
| read:1KB    | large  | 4.8 / 1.6                | 6.9 / 1.9      | 4.7 / 1.7      | 6.6 / 1.9      | not slower | -                                                        |
| read:64KB   | small  | 5.0 / 3.5                | 6.4 / 4.6      | 5.0 / 3.7      | 7.2 / 5.4      | not slower | -                                                        |
| read:64KB   | medium | 4.9 / 3.9                | 5.2 / 5.3      | 4.8 / 3.6      | 5.2 / 4.4      | not slower | -                                                        |
| read:64KB   | large  | 5.0 / 3.6                | 7.2 / 5.0      | 4.9 / 3.6      | 5.4 / 5.9      | not slower | -                                                        |
| read:512KB  | small  | 7.5 / 15.3               | 8.4 / 17.6     | 7.8 / 16.4     | 9.1 / 19.5     | slower     | python 1.96x / 2.43x slower; alpine 1.99x / 1.91x slower |
| read:512KB  | medium | 7.8 / 15.7               | 10.1 / 18.0    | 7.7 / 15.9     | 8.2 / 18.3     | slower     | python 1.99x / 1.97x slower; alpine 1.96x / 1.50x slower |
| read:512KB  | large  | 7.9 / 15.6               | 9.8 / 18.0     | 7.9 / 15.3     | 10.8 / 17.5    | slower     | python 2.03x / 2.33x slower; alpine 2.05x / 2.61x slower |
| write:1KB   | small  | 37.2 / 1.8               | 41.7 / 2.7     | 29.6 / 1.8     | 34.0 / 2.7     | not slower | -                                                        |
| write:1KB   | medium | 37.3 / 1.9               | 42.3 / 2.4     | 29.2 / 1.9     | 31.6 / 2.6     | not slower | -                                                        |
| write:1KB   | large  | 37.6 / 1.8               | 44.9 / 2.6     | 28.7 / 1.8     | 31.8 / 2.4     | not slower | -                                                        |
| write:64KB  | small  | 38.1 / 3.6               | 41.9 / 4.9     | 30.8 / 3.7     | 39.8 / 4.8     | not slower | -                                                        |
| write:64KB  | medium | 38.0 / 3.7               | 43.6 / 5.1     | 30.5 / 3.6     | 37.9 / 4.4     | not slower | -                                                        |
| write:64KB  | large  | 38.5 / 3.7               | 41.0 / 5.1     | 30.0 / 3.6     | 33.4 / 4.5     | not slower | -                                                        |
| write:512KB | small  | 44.3 / 14.7              | 51.1 / 24.7    | 36.9 / 15.4    | 39.3 / 26.2    | not slower | -                                                        |
| write:512KB | medium | 44.2 / 14.7              | 51.7 / 26.1    | 36.2 / 15.1    | 42.2 / 26.6    | not slower | -                                                        |
| write:512KB | large  | 44.7 / 15.0              | 51.8 / 25.9    | 35.7 / 14.8    | 38.7 / 17.6    | not slower | -                                                        |
| edit:1KB    | small  | 8.7 / 2.0                | 10.2 / 2.4     | 8.9 / 1.9      | 10.6 / 2.6     | not slower | -                                                        |
| edit:1KB    | medium | 8.6 / 1.9                | 10.4 / 2.3     | 8.8 / 2.0      | 11.2 / 2.5     | not slower | -                                                        |
| edit:1KB    | large  | 8.8 / 2.0                | 11.1 / 2.6     | 8.8 / 1.9      | 10.0 / 2.5     | not slower | -                                                        |
| edit:64KB   | small  | 9.0 / 2.1                | 10.4 / 2.5     | 9.3 / 2.1      | 11.4 / 3.9     | not slower | -                                                        |
| edit:64KB   | medium | 9.0 / 2.2                | 10.3 / 2.8     | 8.9 / 2.2      | 10.6 / 4.0     | not slower | -                                                        |
| edit:64KB   | large  | 9.1 / 2.2                | 10.3 / 3.4     | 9.0 / 2.1      | 10.4 / 2.6     | not slower | -                                                        |
| edit:512KB  | small  | 11.1 / 4.2               | 14.3 / 5.6     | 11.1 / 4.5     | 14.7 / 5.6     | not slower | -                                                        |
| edit:512KB  | medium | 11.2 / 4.2               | 12.6 / 5.4     | 11.1 / 4.6     | 13.7 / 6.5     | not slower | -                                                        |
| edit:512KB  | large  | 11.3 / 4.4               | 13.5 / 5.7     | 11.1 / 4.3     | 12.9 / 5.8     | not slower | -                                                        |

### runc (`poc/evidence/runc-20261207T064408Z/p1.json.gz`)

| Op          | Corpus | python p50 (today / POC) | python p95   | alpine p50    | alpine p95    | Verdict    | Re-run (p50 / p95 ratio)                                 |
| ----------- | ------ | ------------------------ | ------------ | ------------- | ------------- | ---------- | -------------------------------------------------------- |
| ls          | small  | 53.3 / 1.3               | 59.6 / 1.4   | 51.0 / 1.3    | 56.7 / 1.5    | not slower | -                                                        |
| ls          | medium | 54.5 / 1.3               | 59.3 / 1.5   | 51.4 / 1.3    | 58.7 / 1.8    | not slower | -                                                        |
| ls          | large  | 52.5 / 1.3               | 59.8 / 1.4   | 51.8 / 1.4    | 56.4 / 2.4    | not slower | -                                                        |
| grep        | small  | 66.5 / 8.9               | 73.4 / 9.6   | 135.7 / 9.1   | 150.6 / 9.8   | not slower | -                                                        |
| grep        | medium | 66.8 / 5.4               | 72.8 / 7.3   | 109.8 / 5.5   | 117.8 / 7.1   | not slower | -                                                        |
| grep        | large  | 240.2 / 46.6             | 259.5 / 56.3 | 1649.4 / 47.0 | 1708.3 / 56.3 | not slower | -                                                        |
| glob        | small  | 58.2 / 2.3               | 64.6 / 2.7   | 57.4 / 2.4    | 64.3 / 3.7    | not slower | -                                                        |
| glob        | medium | 61.0 / 3.3               | 67.4 / 4.2   | 60.3 / 3.3    | 67.8 / 4.3    | not slower | -                                                        |
| glob        | large  | 261.8 / 79.9             | 300.3 / 84.6 | 318.7 / 79.9  | 356.6 / 88.3  | not slower | -                                                        |
| read:1KB    | small  | 4.7 / 1.3                | 6.7 / 1.5    | 4.7 / 1.3     | 5.3 / 1.5     | not slower | -                                                        |
| read:1KB    | medium | 4.7 / 1.3                | 5.2 / 1.9    | 4.7 / 1.3     | 5.3 / 1.5     | not slower | -                                                        |
| read:1KB    | large  | 4.7 / 1.2                | 5.5 / 1.4    | 4.7 / 1.2     | 6.2 / 1.6     | not slower | -                                                        |
| read:64KB   | small  | 5.0 / 2.8                | 6.3 / 3.5    | 4.9 / 2.9     | 6.1 / 3.5     | not slower | -                                                        |
| read:64KB   | medium | 5.0 / 2.9                | 5.4 / 3.7    | 4.9 / 2.9     | 6.7 / 3.4     | not slower | -                                                        |
| read:64KB   | large  | 5.0 / 2.9                | 6.3 / 3.6    | 4.8 / 3.0     | 5.4 / 3.7     | not slower | -                                                        |
| read:512KB  | small  | 7.5 / 13.9               | 9.2 / 18.6   | 7.4 / 13.8    | 8.3 / 16.9    | slower     | python 1.88x / 2.47x slower; alpine 1.80x / 1.60x slower |
| read:512KB  | medium | 7.6 / 13.4               | 10.6 / 15.4  | 7.5 / 13.7    | 10.2 / 16.1   | slower     | python 1.81x / 1.78x slower; alpine 1.88x / 2.04x slower |
| read:512KB  | large  | 7.8 / 13.7               | 9.1 / 17.9   | 7.2 / 13.7    | 7.8 / 15.5    | slower     | python 1.84x / 1.51x slower; alpine 1.87x / 1.82x slower |
| write:1KB   | small  | 55.6 / 1.3               | 63.9 / 1.4   | 54.0 / 1.3    | 60.7 / 1.5    | not slower | -                                                        |
| write:1KB   | medium | 57.2 / 1.3               | 64.4 / 1.7   | 54.4 / 1.4    | 63.3 / 1.8    | not slower | -                                                        |
| write:1KB   | large  | 57.3 / 1.3               | 65.5 / 1.7   | 53.7 / 1.4    | 60.5 / 1.9    | not slower | -                                                        |
| write:64KB  | small  | 57.9 / 2.8               | 64.8 / 4.1   | 55.4 / 2.8    | 62.2 / 3.3    | not slower | -                                                        |
| write:64KB  | medium | 58.3 / 2.9               | 64.3 / 3.9   | 56.0 / 3.0    | 62.4 / 4.3    | not slower | -                                                        |
| write:64KB  | large  | 58.4 / 2.9               | 63.8 / 3.9   | 54.6 / 3.0    | 61.7 / 4.2    | not slower | -                                                        |
| write:512KB | small  | 63.8 / 12.8              | 71.0 / 26.4  | 62.0 / 13.0   | 70.4 / 26.9   | not slower | -                                                        |
| write:512KB | medium | 64.4 / 12.9              | 70.7 / 26.5  | 62.0 / 13.0   | 68.5 / 25.3   | not slower | -                                                        |
| write:512KB | large  | 65.1 / 12.9              | 72.3 / 25.4  | 62.0 / 13.1   | 68.3 / 25.8   | not slower | -                                                        |
| edit:1KB    | small  | 9.1 / 1.3                | 10.9 / 1.7   | 9.1 / 1.3     | 10.7 / 1.5    | not slower | -                                                        |
| edit:1KB    | medium | 9.2 / 1.3                | 10.4 / 1.6   | 9.2 / 1.4     | 12.1 / 1.8    | not slower | -                                                        |
| edit:1KB    | large  | 9.1 / 1.3                | 12.1 / 1.6   | 9.0 / 1.4     | 10.0 / 1.7    | not slower | -                                                        |
| edit:64KB   | small  | 9.5 / 1.5                | 11.0 / 1.8   | 9.5 / 1.5     | 11.5 / 1.8    | not slower | -                                                        |
| edit:64KB   | medium | 9.5 / 1.5                | 11.2 / 2.2   | 9.5 / 1.5     | 11.6 / 1.9    | not slower | -                                                        |
| edit:64KB   | large  | 9.5 / 1.5                | 12.3 / 1.8   | 9.2 / 1.5     | 11.3 / 1.8    | not slower | -                                                        |
| edit:512KB  | small  | 11.8 / 2.9               | 14.8 / 3.8   | 12.0 / 3.1    | 14.7 / 4.4    | not slower | -                                                        |
| edit:512KB  | medium | 11.7 / 3.2               | 13.9 / 4.4   | 11.9 / 2.9    | 14.1 / 4.0    | not slower | -                                                        |
| edit:512KB  | large  | 11.8 / 3.0               | 14.1 / 4.0   | 11.6 / 2.9    | 13.8 / 4.2    | not slower | -                                                        |
