> Record of the rewrite before 1.0: names such as `POC_*` and paths under `poc/` describe that layout.

# Round 3: the production-type host

Round 3 gates the cutover. The runbook's pre-flight ([`deploy/CUTOVER.md`](deploy/CUTOVER.md)) asks for it on the
production host type, and **a failure stops the cutover**. It re-runs the final pass on a host like production's, and
it measures what the development host could not settle (see the REPORT's
[Still open before the cutover](REPORT.md#verdict)):

- **S3.** Whether the fixed build loses egress requests at the production timers, and whether the 4 s node-side stall
  reproduces on a `tsc` host.
- **Chromium under runsc.** Whether its crashes on the development host came from that host's clock, which leaves the
  browser on runsc without a verdict.
- **The default CPU quota.** Whether a default above 2 cores keeps S5 and S7 under their 2x bar and lifts P4's
  download over 0.8x.
- **The final pass's results** (e2e, contract, P1–P9), on production's CPU, kernel and runsc.

`poc/bench/round3.sh` runs all of it unattended and writes the evidence to `poc/evidence/round3/<UTC timestamp>/`.

## The host

- **The production host type, not a production node.** The run builds images, starts a fork bomb and an egress flood,
  pins sessions to CPUs 0–3, and loads the CPUs for hours. It never touches the Swarm, but `make -C poc down` between
  steps removes every resource labelled `daiv.poc.kind`.
- **Clocksource `tsc`.** The preflight stops on any other unless given `--allow-non-tsc`; a run on another clocksource
  says nothing about the development host's clock.
- **runsc registered with production's runtime arguments.** The preflight records the path and arguments
  (`runsc_runtime` in `environment.txt`); compare them with production's `/etc/docker/daemon.json` before trusting the
  results.
- **At least 4 CPUs**, which S3's pinning needs.
- **Docker, `uv`, `make`, `git` and `curl`** (Go runs in a container), and a clean checkout of this repository at the
  commit to deploy (`git_head` and `dirty` are recorded).
- **Optional: a checkout of DAIV**, for the contract suite. The run leaves it unchanged and checks that it did.
- **Network**: `codeload.github.com` (the Django archive the benchmarks read), PyPI, Docker Hub, `ghcr.io` and the Go
  module proxy.
- **Ports 8888, 9001, 9002, 9101 and 9102 free on 127.0.0.1.** Today's baseline binds 8888, the POC stack the rest.

## Before the run

1. The build writes the POC's CAs and API keys to `poc/.secrets/` on first use (`make -C poc ca`); it never overwrites
   them.
2. No POC stack is up: `docker ps --filter label=daiv.poc.kind` lists nothing.
3. Note the host: CPU model, core count, kernel, and the clocksource
   (`cat /sys/devices/system/clocksource/clocksource0/current_clocksource`). The preflight records them too.

## The run

```bash
tmux new -s round3
poc/bench/round3.sh --daiv-dir /path/to/daiv
```

It takes about five hours. Each step logs to `<step>.log`; `summary.tsv` holds each step's exit status and duration,
and `round3.log` the timeline. A failed step does not stop the next. To run some steps only, repeat `--only STEP`; to
leave some out, `--skip STEP`. `--out DIR` changes the evidence directory.

### On a DigitalOcean droplet

`poc/bench/do-round3.sh` runs the same script on a throwaway droplet, from a machine with `doctl` authenticated. It
defaults to a CPU-Optimized droplet with 8 dedicated vCPUs and 16 GiB (`c-8`) on Rocky Linux 9, with Docker and this
host's runsc release and arguments; `DO_SIZE` and `DO_REGION` change it (`poc/bench/do-round3.sh sizes` lists what
the account offers, and a new account may offer dedicated CPUs only up to 4). It copies the current commit (not
uncommitted changes), and DAIV's when `DAIV_DIR` names a checkout whose HEAD is on GitHub.

```bash
poc/bench/do-round3.sh create    # also starts a timer that deletes the droplet after 12 h
DAIV_DIR=/path/to/daiv poc/bench/do-round3.sh setup
poc/bench/do-round3.sh run       # then: status, until it says finished
poc/bench/do-round3.sh destroy   # fetches the evidence, deletes the droplet, checks nothing is left
```

The droplet is billed until `destroy` (or the timer) deletes it, powered off or not. The timer runs on the machine
that created it, so it fires only while that machine is on.

## The steps and their bars

| Step          | Runs                                                                                                | Passes when                                                                 | Decides                   |
| ------------- | --------------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------- | ------------------------- |
| `build`       | The egress image, the POC images, today's baseline image                                            | It exits 0                                                                  |                           |
| `e2e-runsc`   | The whole e2e suite on runsc with the soak, then the smoke                                          | Every test passes; `log-greps.txt` is all zeros                             | S1–S9, B1–B15 under runsc |
| `e2e-runc`    | The same on runc, without the soak                                                                  | The same                                                                    | S1–S9, B1–B15 under runc  |
| `browser`     | The browser tests (`K=browser`) three times on runsc, then B14 and B15 once on runc                 | All pass with no "browser process crashed" warning in `browser-*.log`       | Chromium under runsc      |
| `quota-sweep` | S5 and S7 at the default quota, with `POC_DEFAULT_CPUS` at 2, 3 and 4                               | Both pass at a given quota: the neighbour stays under 2x                    | The default quota         |
| `s3`          | The S3 A/B, 20 rounds at the production timers, then 10 with the node's link timers at 4 s          | 0 requests lost in every round of both (the last line of each `s3-*.jsonl`) | S3; the 4 s stall         |
| `contract`    | DAIV's contract suite against the POC (only with `--daiv-dir`)                                      | 28 of 28 pass and the DAIV checkout is unchanged                            |                           |
| `bench`       | P1–P8 on runsc and on runc                                                                          | `ok=True` in `bench-<runtime>.log`; P1 judged on its re-runs                | Performance parity        |
| `p4-sweep`    | P4 on runsc with `POC_DEFAULT_CPUS` at 0 (no quota), 3 and 4                                        | P4's download at 0.8x today or better                                       | The default quota         |
| `p9`          | P9, five rounds of today against the POC, on each runtime                                           | No failed load and no browser-process crash in `p9-<runtime>.json`          | Chromium under runsc      |
| `p1`          | Only with `--only p1`: P1 alone on runsc, to re-run the file operations without the rest of `bench` | `ok=True` in `bench-runsc-p1.log`; judged on its re-runs                    | Performance parity        |

The quota decision reads `quota-sweep` and `p4-sweep` together: the highest default whose S5 and S7 stay under 2x is
the most the node can default to, and P4 says whether that default is enough for a large download. If none is, the
default stays at 2 and DAIV sends `cpus` for sessions that download.

## B14 and B15

The runbook's round 3 names two browser checks that B1–B13 do not make. They are e2e tests, run in every step that
runs the browser tests, and each prints one line of measurements (`-s`, as the `browser` step runs them):

- **B14, a cross-site page with many tabs under the browser's pids limit.** At DAIV's default browser limits (1 GiB,
  1 CPU), it opens tabs until the browser holds 60% of its memory, at least 3. Each tab has 6 frames from other sites,
  and each frame runs a worker and an animation. It passes when every frame answers at the end and the host refused
  no fork (`pids.events`): the pids limit must not bind before memory does. Its line gives the tabs, the renderers,
  the threads inside the container, and the host's pids peak against the limit.
- **B15, Chromium held by its memory limit.** A page allocates without end in a browser limited to 256 MiB. It
  passes when the page dies, the host cgroup's memory limit is the one asked for, and the host's peak reached at
  least 90% of it without passing it: the limit, not something else, stopped the page. Its line gives the peak and
  the cgroup's `oom_kill` count. Under runsc the host's OOM killer can only kill gVisor's sentry, so the whole
  browser dies, where under runc only the page's renderer does.

Both read the host cgroup of the browser container, v2 or v1.

## After the run

1. Read `summary.tsv`, then each step against its bar above. `POC containers left: 0` closes `round3.log`.
2. Commit the evidence directory as it is: node-a's log is already gzipped, and no file holds a key or a secret
   (`log-greps.txt` checks that).
3. Add a "Round 3" section to `REPORT.md`: the host, each step's outcome, and the answer to each question at the top.
   Update the verdict table and "Still open before the cutover" from it.
4. Record the quota decision, and set `POC_DEFAULT_CPUS` in `deploy/stack.yml` if it changes.
5. Tick the runbook's round 3 item only when every step passed.
