# Volunteering compute to Lettuce

This guide gets you from "downloaded the binary" to "completing work units" — or
helps you self-diagnose why not. You run `lettuce-volunteer`, attach to one or
more **heads** (Lettuce servers), and your machine crunches **work units** for
their **leafs** (computations). Results are validated and credit is tracked
automatically.

> **Prefer an app?** **Lettuce Compute** is the desktop version of this same program —
> a setup wizard, task and history views, replayable visualizations, and a tray icon, for
> Windows, macOS and Linux. Get it from this repository's GitHub Releases (the release
> tagged `desktop-v…`). Everything in this guide still applies underneath: the app bundles
> `lettuce-volunteer` and shares the same account and data directory, so the app and the
> terminal client are interchangeable.

> **First tool to reach for:** `lettuce-volunteer doctor`. It checks your
> identity, disk, container runtime (it actually pings the socket), and every
> attached head — and tells you exactly what's wrong and how to fix it. Run it
> whenever something isn't working.

---

## Quick start

```bash
./lettuce-volunteer init                       # generate identity + config
./lettuce-volunteer attach --server head.example.com
./lettuce-volunteer doctor                     # confirm you're ready
./lettuce-volunteer start                      # start computing
```

You can `attach` to multiple heads run by different operators; the CLI spreads
work across all of them. `--server` (on `attach` and `init`, and the address
field in the desktop app) takes the head's host name; a pasted URL such as
`https://head.example.com/` is accepted too — the scheme and path are dropped,
and a port in the address (`head.example.com:8443`) is used for both gRPC and
HTTP. An `http://` address means the head is reached without TLS. A head that
an older build stored as a URL is repaired the next time the config loads —
`start` logs one `repaired stored head address` line naming the old and new
targets and the entry is written back at the next config save — so there is
nothing to detach or re-add after an update.

## Logs — attach this when asking for help

Everything is logged as JSON to **both** stderr and a rotating file at
`~/.lettuce/logs/volunteer.log` (under your `--data-dir`). No shell redirection
needed — if something goes wrong, attach that file. It rotates at 10 MB and
keeps 5 backups, so it's safe to leave running at `--log-level debug`. See the
[README "Logs" section](../README.md#logs) for the config keys.

On startup the daemon prints a readiness line — the runtimes it can run, free
disk vs your allowance, and how many leafs you're eligible for — and raises a
`WARN` for the common silent stalls below.

---

## "Why am I getting no work?"

Map the message in your log (or from `doctor`) to the cause and fix:

| Log message / symptom | Cause | Fix |
|---|---|---|
| `not fetching leaf: disk-gated …` (`leaf_slug=…`, `raise_to_gb=…`) | This one leaf's disk need does not fit right now — free space, the image store, or your `max_disk_gb` allowance (the reason says which) — while your other leafs keep fetching. Logged once when the leaf becomes gated; the same message is a warning in the desktop app's **Needs attention** list, naming the leaf, until the gate clears. | Whatever the reason names: free space, or raise `resource_limits.max_disk_gb` to the `raise_to_gb` value (the app's Projects tab shows the same figure per leaf). The warning clears by itself once the leaf fetches again, or if you disable the leaf. |
| `not fetching work: disk-gated …` (`reason=…data dir…`) | Free space on the data-dir volume doesn't cover what any enabled leaf declares it needs (its disk requirement + a 2 GB floor), or is below the floor entirely. The reason names the numbers. | Free space, or `--data-dir` on a roomier volume. With several leafs enabled, only the ones that fit are fetched; this WARN fires when none fit (each gated leaf also has its own line, above). |
| `not fetching work: disk-gated …` (`reason=…image store…`) | The container image-store volume (named in the reason) can't hold the fresh image pull an enabled leaf needs, even if the data dir has room. | Free space there, repoint the engine's store (Docker `data-root` / Podman `graphroot`) to a roomier disk, or enlarge the Podman-machine disk. `doctor` prints the path. |
| `not fetching work: disk-gated …` (`reason=disk budget…`) | Lettuce's own footprint (work folders + downloaded images) plus the leaf's need would exceed your `max_disk_gb` allowance, for every enabled leaf. | Free space (superseded images are reclaimed automatically), disable an unused leaf, or raise `resource_limits.max_disk_gb` — the message names the value that clears the gate. |
| `no runnable leafs: every attached leaf needs a container runtime …` | The head's leafs are container leafs and no working Docker/Podman answered. The daemon keeps checking for one every minute and starts container work as soon as one answers (it re-registers with the head by itself), so this is also what a Docker Desktop or Podman machine that is still starting looks like. | Start or set up a container runtime (below) — no restart needed — or attach a head with native leafs. |
| `connected but getting no work after repeated polls …` | The head was asked several times in a row and had nothing for this machine, and did not say why: its queue is empty right now, or filters exclude you. A head that runs a Lettuce version older than 0.14 never says why. While no head has said why it sends nothing, one warning covers all of them; once any head has, each head that has not gets its own warning, `connected but getting no work from one head …`, which names it and the leafs it was asked for. It is not raised while your buffer already holds a queued unit for every task slot, or while a head is holding this machine at its limit of tasks. A head that names its reason (next row) gets that reason's notice instead, and its own warning ends. | Usually normal — wait. The head tells you when to check back; see "How the volunteer paces its work" below. If persistent, check `doctor` and your leaf preferences. |
| `head sent no work, and said why` (`reason=…`; a notice with that reason as its code, and a line under "Why a head is sending no work" in `lettuce-volunteer status` and in `doctor`) | The head named a reason that is about this machine or your account, not an empty queue. See [When the head says why](#when-the-head-says-why) below. | Depends on the reason; most need nothing from you. |
| `no runnable leafs: every attached leaf needs a runtime this volunteer has not trusted its head to run …` | Every enabled leaf needs a runtime you declined for this head at attach time (or that this machine lacks). The volunteer does not even ask for those leafs — the head would refuse — so this is reported at once, not after polling. | If you accept running that head's code: `lettuce-volunteer heads trust <head> <runtime>` and restart. Otherwise enable a leaf you can run, or attach another head. |
| `idle detection failed: "run when idle" cannot start work …` (`idle_detection_unavailable` in the app's **Needs attention** list; `status` reads `Paused: idle_unknown`; `doctor` has an `idle time` row) | Your schedule is **run when idle** (`WHEN_IDLE`), and nothing on this machine can say how long it has been idle, so the schedule never opens. On Linux the volunteer asks the desktop session's D-Bus ScreenSaver interface, then `xprintidle`; a headless machine, a daemon started over SSH or as a service, or a desktop with neither has no idle source. On macOS it reads `ioreg`. The WARN repeats once an hour while it lasts. | On a Linux desktop, install `xprintidle` (X11) or run Lettuce inside a desktop session that provides the ScreenSaver idle time. Otherwise run always (`lettuce-volunteer schedule clear`) or during set hours (`schedule set --from 20:00 --to 06:00`), then restart the daemon. The log says `idle detection works again` once a reading succeeds. |
| `not fetching a leaf this machine cannot finish before its deadline` (`deadline_too_short_here` in the app's **Needs attention** list, per leaf; WILL FETCH `no` in `lettuce-volunteer leafs list`; "Will not fetch" on the leaf's card) | The leaf's tasks have taken so long on this machine — the middle of its last few runs, scaled to the most cores a task of it could be given here — that with a 25 % margin one would not finish within the leaf's deadline, counting the hours your schedule keeps work stopped and your CPU time limit. The volunteer stops asking for the leaf, and gives back any of its units it holds un-run, so another volunteer finishes them in time. The notice gives the figures. | What the notice suggests: more cores for the leaf's tasks where it can use them (its cores setting, or your CPU limit), a higher CPU time limit, a wider schedule — or disable the leaf here. It clears by itself once the arithmetic fits. Until a leaf has completed on this machine there is nothing to judge by, and it is fetched as usual. |
| `an enabled leaf can never start on this machine under its limits` (`leaf_cannot_start` in **Needs attention**) | The leaf needs more cores per task, or more memory per task, than your limits allow in total, so heads never send it here. | Raise the limit the notice names to the figure it gives, or disable the leaf. |
| `the CPU limit runs one task at a time on a machine that could run several` (`cpu_limit_one_task`, information) | Your CPU limit is so low that only one task runs at a time — often a limit set as if it were "cores per task" — while this machine's CPUs and your memory limit would run several. | If you want more at once, set the CPU limit to the figure the notice gives. If one at a time is what you want, set `max_running_tasks: 1` and the notice stays away. |
| `no work for leaf (empty assignments)` repeating | You're a native-only box and the leaf is container-only. | Install a container runtime, or this leaf isn't for you. |
| `no available runtime for work unit (requires CONTAINER)` then abandon | You advertised CONTAINER but it doesn't actually work. | Fix the container runtime; `doctor` will tell you why it's unusable. |
| `container engine stopped answering …` (`container_engine_unreachable` in the app's **Needs attention** list; the runtime card reads "not answering") | The Docker or Podman engine Lettuce was using has stopped answering on its socket — Docker Desktop quit, the Podman machine was stopped, or (macOS) the machine still says "running" but its API socket is dead. Lettuce paused container work at once, returned every buffered container unit to its head **un-run** (nothing is billed to you or the unit), told the heads it has no container runtime for now, and re-checks the engine every minute. WASM and native leafs keep running. | Start the engine again (`podman machine start`, or Docker Desktop). A Podman machine that reports running with a dead socket is fixed by `podman machine stop` then `podman machine start`. Container work resumes by itself within a minute of the engine answering — no restart; the log line is `container engine answering again`. |
| `podman machine is stopped by the volunteer; Lettuce will not start it by itself …` (`container_machine_stopped` in **Needs attention**; the runtime card reads "Machine stopped" and says where the stop came from) | You stopped the Podman machine — with the app's **Stop Machine** button or `podman machine stop` — and Lettuce is leaving it stopped: container work waits, buffered container units were returned to their heads un-run, WASM and native leafs keep running. | Start the machine when you want container work back: **Start Machine** in the app, `podman machine start`, or restart Lettuce. Lettuce connects within a minute; the log line is `container engine answering again`. |
| `container engine found but its runtime could not be built … container engine unreachable` at start | Detection found an engine (a Podman binary, or a socket file) but nothing answered on the socket — a rootless Podman socket that isn't started, a socket file left by a service that is not running. Lettuce does **not** advertise CONTAINER on a socket that does not answer; it re-checks every minute. | `systemctl --user enable --now podman.socket` (see below), or start the engine. |
| `docker is not available … Is the docker daemon running?` (older builds) | Rootless Podman socket isn't started. | `systemctl --user enable --now podman.socket` (see below). |
| `permission denied … /run/user/1000/podman/podman.sock` | Socket owned by a different user, or you ran under `sudo`. | Run lettuce as your **normal user**, not sudo; the socket owner must match. |

### When the head says why

A head tells the volunteer why it sent nothing when the cause is this machine or
your account. The volunteer shows that reason instead of the generic "getting no
work" warning, per head, and clears it when that head sends work again.

- `inflight_cap` is a warning in the app's **Needs attention** list only while a task
  slot sits idle because of it. `account_benched` and `infeasible_deadline` are always
  warnings there.
- `already_contributed` and `bench_cooldown` ask nothing of you, so they are never in
  **Needs attention**. Each head that gives them has one line naming every leaf it
  covers. `lettuce-volunteer status` and `doctor` show that line. In the app it appears
  on the Overview while nothing runs, and when you hover over the status bar. When
  every head says `already_contributed`, the status bar reads "Active — you've done
  everything available; waiting for new tasks".

| Reason (notice code) | What it means | What to do |
|---|---|---|
| `inflight_cap` | The head lets one machine hold only so many of its tasks at once, running and buffered together, and this machine holds that many. The message gives both figures, and how many of your slots are idle because of it. The volunteer does not ask that head again until one of its tasks finishes. | Nothing: it is the head's limit, not a setting on your computer. More work comes as tasks finish. |
| `already_contributed` | Your account already has a result on, or holds a copy of, every task the head has ready for the leafs the line names. Each task needs results from different volunteers, so those tasks wait for others. | Nothing. New tasks will reach you. The app's Projects page, or `lettuce-volunteer leafs list`, shows the other leafs you can run. |
| `bench_cooldown` | A recent copy of one of the named leafs' tasks, run by your account, did not finish, so the head offers that task to other volunteers first, for about one task deadline. | Nothing, unless it keeps happening; then `lettuce-volunteer status` shows whether a leaf keeps failing on this machine. |
| `account_benched` | The head has paused sending work to your account. The message says until when; with no end time, it lasts until the head's operator lifts it. | Wait for the stated time, or ask the head's operator. |
| `infeasible_deadline` | At the speed the head has on record for your account (measured on whichever of your machines registered with it last), one of that leaf's tasks would not finish before its deadline, so the head gives them to faster machines. | Nothing on your side. |

---

## Setting up a container runtime

Many leafs ship as OCI images and need Docker or Podman. **Native** and **WASM**
leafs never need this — they always run.

### Verify first (every OS)

Before touching lettuce, confirm your runtime works **as the same user that runs
lettuce**:

```bash
podman run --rm docker.io/library/hello-world     # or: docker run --rm hello-world
```

If that fails, fix it before going further — lettuce can't do better than your
own `run` command can.

### Linux (rootless Podman — recommended)

```bash
systemctl --user enable --now podman.socket   # start the user socket
loginctl enable-linger "$USER"                # keep it alive when logged out
```

- **Rootless is recommended — run lettuce as your normal user, not `sudo`.**
  Lettuce prefers the rootless socket at `$XDG_RUNTIME_DIR/podman/podman.sock`
  (i.e. `/run/user/<uid>/podman/podman.sock`); its owner must be the user running
  lettuce.
- **Rootful Podman also works, no symlink needed.** When no rootless socket is
  present, lettuce now probes the system socket `/run/podman/podman.sock`
  (root-owned) and uses it automatically, so a host running only rootful Podman is
  auto-detected. The process must be able to read that socket — run lettuce as
  root or as a user granted access to it.
- **Point lettuce at any socket with `CONTAINER_HOST`.** Set
  `CONTAINER_HOST=unix:///path/to/podman.sock` (or `DOCKER_HOST`) to override the
  auto-detected socket — for a non-standard location, with no symlink hack.
- `cgroups v2 not available, falling back to prlimit/affinity` is **benign** —
  resource caps are still applied; it isn't a fault.

### Windows / macOS

Install **Podman Desktop** or **Docker Desktop** and make sure the machine/VM is
started. If you have the Podman CLI, the bundled lettuce binary will create and
start a Podman machine for you on first `start`.

- **The engine does not have to be up before Lettuce is.** A daemon that finds
  no engine at start runs WASM-only and checks again every minute; when Docker
  Desktop finishes launching or a Podman machine is started (by you, by another
  program, or by the daemon's own machine setup once it can see the `podman`
  binary), the container runtime is registered and every attached head is told
  about it without a restart. The desktop app's runtime card shows "Check again
  now" while this is happening; the log line is `container runtime registered
  after start`.

- **The engine can also go away and come back.** If the engine stops answering
  while Lettuce is running (Docker Desktop quit, the machine stopped, or a
  Podman machine that still says "running" with a dead API socket — a known
  macOS state, fixed by `podman machine stop` then `start`), Lettuce pauses
  container work at once, returns every buffered container unit to its head
  un-run so nothing is billed, tells the heads it has no container runtime for
  now, and re-checks the engine every minute. The runtime card reads "not
  answering" with the engine's error and offers "Check again now"; the
  **Needs attention** list carries `container_engine_unreachable` until the
  engine answers, when container work resumes by itself. A unit that was
  already running inside a container when the engine died is lost and reported
  to its head with the engine named as the reason; it does not count against
  the leaf.

- **A machine you stop stays stopped.** Stopping the Podman machine — with the
  app's **Stop Machine** button, or `podman machine stop` in a terminal — is
  your decision: Lettuce takes container work out of service at once (buffered
  container units go back to their heads un-run; WASM and native leafs keep
  running) and does not start the machine again by itself. The runtime card
  reads "Machine stopped" and says whether the stop came from the app or from
  outside it; **Needs attention** carries `container_machine_stopped`. Start it
  again when you want container work back — **Start Machine** in the app,
  `podman machine start`, or a Lettuce restart — and Lettuce connects within a
  minute. The daemon still starts the machine for you when it starts up, as
  before. (Earlier builds started a stopped machine again within a minute,
  whoever had stopped it.)

- **A slow machine start is waited for.** `podman machine start` can take a
  minute or two on an Intel Mac, and `podman machine init` downloads the
  machine's image first. Lettuce waits up to 5 minutes for a start or stop and
  30 minutes for an init. A command still running then is interrupted so Podman
  can clean up after itself (on Windows it is ended outright), and a machine that
  came up anyway counts as started. Earlier builds gave up after 30 seconds: the
  runtime card could show "podman machine start failed … signal: killed" in red
  beside a running machine, and `podman machine list` could keep reading
  "Currently starting" for it. If you still see that after updating,
  `podman machine stop` then `podman machine start` clears it.

- **Start Machine, Stop Machine and Setup return at once.** `podman machine
  start` can take a minute or two (longer on an Intel Mac), so the app hands
  the work to the daemon and the runtime card reads "Starting..." or
  "Stopping..." until the machine settles; a start or stop that fails is
  reported on the card afterwards. (Earlier builds waited on the command inside
  one request and showed `DAEMON_UNREACHABLE` after 15 s while the machine was
  in fact starting.)

- **The machine's memory is the real ceiling for container work — and only
  for container work.** On Windows and macOS every container runs inside the
  engine's virtual machine (the Podman machine, or Docker Desktop's engine VM),
  so a container can only use what that machine has, whatever your Settings
  allow. Lettuce reads the machine's memory from the engine when it finds it and
  budgets container work at that figure less 512 MB kept back for the machine
  itself. Native and WebAssembly work does not run inside the machine, so it
  keeps your whole memory limit (`resource_limits.max_memory_mb`); all running
  work together still stays within that limit. Heads are told both figures and
  only send a container leaf that fits the machine's — before this a 16 GB Mac
  with a 2 GB Podman machine advertised 8 GB, was sent 7 GB units, and had each
  one killed at model load (`non-zero exit code 137`, now reported as `killed
  for memory` with both figures). So a Mac with a 1,024 MB limit and a Podman
  machine that holds 768 MB runs a 768 MB container unit and a 128 MB native unit
  side by side. `lettuce-volunteer doctor` prints both figures under "memory
  limit". Only when the machine keeps a container leaf you have enabled from
  running — it needs more than the machine holds but no more than your limit —
  does the log say `container engine's VM is smaller than an enabled container
  leaf needs` and the desktop app show a notice naming the leaf; the leaf also
  says so in `leafs list` and on the app's leaf card. To run it, enlarge the
  machine's memory — Podman Desktop or Docker Desktop: Settings → Resources;
  Podman CLI: `podman machine stop`, `podman machine set --memory <MB>`, `podman
  machine start` — then restart Lettuce. Raising the memory limit alone changes
  nothing. A machine Lettuce creates for you is sized at your memory limit plus
  the 512 MB reserve, so it is never the bound.

- **The machine's CPUs bound container work the same way.** Container work can
  use no more CPUs than the virtual machine has, so if your CPU limit
  (`resource_limits.max_cpu_cores`) is above the machine's CPU count, container
  tasks together work to the machine's count, while native and WebAssembly
  tasks share the rest of your limit. Heads are told both figures, the desktop
  app says so under the CPU slider, and `lettuce-volunteer doctor` prints both
  under "cpu limit". Only when the machine keeps an enabled container leaf from
  running (it needs more cores than the machine has, but no more than your
  limit) does the log say `container engine's VM has fewer CPUs than an enabled
  container leaf needs` and the desktop app show a notice naming it. To run it,
  give the machine more CPUs (Podman Desktop or Docker Desktop: Settings →
  Resources; Podman CLI: `podman machine stop`, `podman machine set --cpus
  <n>`, `podman machine start`) and restart Lettuce. A machine Lettuce creates
  for you is sized at your CPU limit, so it is never the bound.

- **macOS: Podman does not need to be on the app's PATH.** An app launched from
  Finder runs with a minimal PATH that omits `/opt/podman/bin` (the official
  installer and Podman Desktop), `/opt/homebrew/bin` and `/usr/local/bin`
  (Homebrew), so lettuce probes those locations itself, in that order, and
  drives the binary it finds by absolute path. `CONTAINER_HOST` / `DOCKER_HOST`
  (`unix:///path/to.sock`) override the socket on macOS exactly as on Linux.
- **"Docker-compatible … served by Podman".** When the only thing lettuce finds
  is the Docker socket and Podman is behind it (Podman Desktop's Docker
  compatibility switch, `podman-mac-helper`), the log, `doctor` and the desktop
  app's runtime card say so instead of calling it Docker; rootful/rootless and
  the compatibility switch only decide whether that socket exists, not whether
  containers run. On that path lettuce does not manage the Podman machine
  (start, stop and resize it from Podman Desktop or `podman machine`); to have
  it managed, `lettuce-volunteer config set container_backend podman` and
  restart.

---

## Disk and the data directory

The data dir defaults to `~/.lettuce` (override with `--data-dir <path>`). It
holds your **identity keypair** (`identity.key`/`.pub`), the per-machine **host
ids** each head issues you (see [Running one identity on several
machines](#running-one-identity-on-several-machines)), config, logs, and per-unit
work files.

- **What a fetch requires free is the leaf's own declared disk need, not your
  whole allowance.** Before fetching work for a leaf whose container image is
  not yet downloaded, the daemon checks that the leaf's declared disk
  requirement (plus a 2 GB safety floor) is free on **both** the data-dir
  volume **and** the container image-store volume (where the multi-GB image
  layers land — see ["Where container images actually
  live"](#where-container-images-actually-live-vmlxc-users-read-this) below).
  With the image already downloaded, the client still reserves space for
  the task workspace and any missing shared files. It counts verified files
  and partial transfers once toward disk usage. Before using a complete
  file, the client checks the digest.

  The daemon stays idle when no enabled leaf has enough disk space.
  It logs one warning with the numbers and an example leaf. With enough
  space for only some leaves, the daemon runs those that fit.
  `lettuce-volunteer doctor` reports free space, Lettuce's own measured usage,
  and — per leaf — whether fetching is currently gated, including the
  usage-plus-need arithmetic against your allowance. While the daemon runs,
  those per-leaf verdicts (and the usage figure feeding them) are quoted from
  the **running daemon itself** — the exact gate the fetcher enforces,
  including whether a leaf's container image is already downloaded, which
  lowers what the fetch still needs. With the daemon stopped, doctor computes
  a conservative reading instead and says so: on a container host the usage
  figure is reported as partial rather than the budget called healthy, and
  each per-leaf disk verdict is labelled as assuming a fresh image download.
  If your home volume is small, point `--data-dir` at a roomier disk; if the
  image store is small, see the remedies below.
- **`max_disk_gb` is the capacity you offer, in both directions.** It is the
  disk budget your client advertises to each head — a head only sends you a
  leaf whose declared disk requirement fits inside it, so a leaf needing 15 GB
  is never dispatched to a volunteer allowing 10 GB, no matter how much space
  is actually free. The same allowance covers work folders, cached shared
  files, partial downloads, and container images. Raising it to
  qualify for a bigger leaf is safe: it does **not** raise what must be free
  (that is always the leaf's own requirement, above). `lettuce-volunteer
  doctor` prints the allowance next to your memory and CPU limits and names any
  leaf blocked by it, and `leafs list` marks it `WILL FETCH: no` with the
  remedy underneath — including when the leaf's requirement fits your allowance
  but the daemon's own fetch gate is skipping it right now because current
  usage plus the leaf's need would exceed it. The suggested `max_disk_gb`
  value is computed from **today's usage as well as the leaf's requirement**
  (when the daemon is running), so one paste clears the gate — no
  raise-and-check-again loop. Raise it with
  `lettuce-volunteer config set resource_limits.max_disk_gb <n>` and restart the
  daemon, which is when a figure set from the command line is re-advertised. A
  limit changed in the desktop app reaches the running daemon at once: heads
  are told the new figures on the next poll, with no restart.
- **`max_gpu_vram_pct` is the same kind of trap, and sharper, because it is a
  percentage.** A head does not compare a GPU leaf's memory requirement against
  your card's size — it compares it against the *share of the card you allow*,
  which defaults to **50%**. So an 8 GB card offers 4096 MB and clears a leaf
  needing 4 GB; a 6 GB card offers 3072 MB and is never sent that leaf, even
  though the card is bigger than the requirement. `lettuce-volunteer doctor` and
  `leafs list` name any leaf blocked this way, print the requirement next to what
  your machine offers and the card it came from, and suggest the percentage that
  would clear it; where no percentage can (the card really is too small) they say
  that instead. Raise it with
  `lettuce-volunteer config set resource_limits.max_gpu_vram_pct <n>` and restart
  (or change it in the desktop app, which needs no restart). A leaf may also
  require a particular make of card, which the same commands report.
- **Per-card settings.** A top-level `gpu_overrides` entry can select a
  physical GPU by `device_id`. For NVIDIA, use `nvidia:` followed by the UUID
  from `nvidia-smi -L`, including its `GPU-` prefix. For AMD on Linux, use
  the PCI address, for example `amd:0000:03:00.0`. Set `disabled: true` to
  withhold a card, or `max_vram_pct` to set its share for new tasks.
  Older entries without `device_id` still use `index`, starting at zero.
  On Linux the NVIDIA list now always comes before the AMD list. Older
  versions could reverse the order on startup. On mixed systems, check
  these entries before running work and replace each `index` with the
  intended card's `device_id`. Save one entry per card. If a disabled card
  has an NVIDIA UUID and the probe cannot read UUIDs, Lettuce skips
  unidentified NVIDIA cards until it can tell them apart.
- **Saved GPU tasks after an upgrade.** Older clients sometimes saved a
  task without its original memory or compute capability requirements.
  Lettuce returns those tasks to the head for reassignment. Before
  returning a task, Lettuce checks whether a process or container could
  still be using the GPU. It keeps that GPU reserved until it can confirm
  the process or container has stopped. If the saved task does not
  identify the card, all new GPU tasks wait for that check.
  A restart can also leave a container without a slot if you lowered
  the slot limit, withdrew trust, or lost the task's work directory.
  Lettuce keeps the affected card reserved until the original Docker
  or Podman engine confirms the container stopped. If that engine is
  offline, start it so Lettuce can retry cleanup automatically. When
  shutdown already confirmed removal, the task can restart on another
  compatible engine.

  Some older records omit the name of the original engine. Lettuce then
  looks for a container with labels matching the task and your data
  directory. An empty list on a different engine cannot establish that
  the worker stopped.

  Stop the volunteer before attempting manual recovery of a task whose
  container has already disappeared. Make a backup copy of
  `active-tasks.json` in the data directory. Look for the affected
  container task with a `retire_gpu` entry. Search every engine this
  volunteer used for containers bearing the task's `work_unit_id`,
  including paused containers. For example, replace `ID` in
  `docker ps -a --filter label=lettuce.work-unit-id=ID` or
  `podman ps -a --filter label=lettuce.work-unit-id=ID`.
  Leave the record in place if any engine is unavailable or still lists
  the container. Only after confirming the worker is gone everywhere,
  remove just that task from the file's `tasks` array. Check that the
  file still contains all other tasks in valid JSON before restarting
  the volunteer. The head can reclaim the missing task on the next poll.
- **A GPU stays reserved until its task has stopped.** Before a GPU task
  can start, Lettuce records its card in `active-tasks.json`. For a native
  task it also records the process ID and start time once the process has
  started. If the file cannot be written within about a second, the task
  does not start, or its new process is stopped, and the unit goes back to
  the head. After a restart, every saved GPU process or container keeps its
  card until Lettuce resumes it or confirms it has exited. This includes a
  task that cannot be resumed (no free slot, a missing work directory,
  withdrawn trust, a process Lettuce cannot identify) and a running GPU
  container that no saved task names, once the engine has listed it.
  Restarting or aborting a task resumed from an earlier session stops its
  process first, and the card is reused only after the process has exited.

  Lettuce recognizes a saved process by its process ID and recorded start
  time. A process with that ID that started at another time is not the
  task's process: Lettuce never signals it, and it does not keep the card
  reserved. Tasks saved by an older client have no start time. For those,
  a process that started more than ten minutes after the file was saved
  is not the task's process either. Otherwise Lettuce compares the program
  file and, on Linux, the work directory. If they do not match, for
  example because the cached program was replaced, Lettuce leaves the
  process alone. For a GPU task it then keeps the card reserved until that
  process exits; if you end the process yourself, the card is released at
  the next cleanup pass, about once a second while Lettuce is not paused,
  without a restart. A task without a GPU instead runs again from its last
  checkpoint.
- **Moving the data dir changes your identity** unless you copy
  `identity.key`/`.pub` across — a new keypair is a new volunteer.

### Running one identity on several machines

Your keypair **is your account** — credit pools to it, so running the **same**
`identity.key`/`.pub` on every machine you own is the intended setup, not a
trick. To track your machines independently, **each head issues every machine its
own host id** when it registers, and your volunteer stores that id (one per
attached head) in its data dir. So a beefy rig and a laptop on one key each get
their **own** work budget and pace (the rig is never throttled to the laptop's
share), and each advertises its own runtimes — so a native-only box is never
handed container work just because another of your machines runs containers. You
don't manage these host ids: the head hands them out automatically, and if one is
deleted the head simply issues a fresh one the next time that machine registers.
(There's nothing to copy between machines — each registers and gets its own id;
two machines sharing one id would just look like a single machine to the head.) A
head may cap how many machines it meters separately per account (10 by default);
past that, additional machines still run and earn credit — they just share one
work budget instead of getting their own. For honest verification, your own
machines are still treated as one account for redundancy, so they won't
corroborate each other's results — that needs genuinely different contributors.
`lettuce-volunteer credit`, and the desktop app's History page, show your whole
account's results on each head by state beside your credit, so results still
waiting for a different contributor's matching result are visible too.

### Moving the data dir to another user (keep the same identity)

Your identity is just two files — `identity.key` (the private key) and
`identity.pub` — so it is independent of the username or the path. Copying them to
another account or machine keeps the **same** volunteer identity (and its accrued
credit); the username change itself does **not** break anything. The only things
that break a relocation are a private key the running user can't read, or a
partial copy. Supported steps:

1. Copy `identity.key` and `identity.pub` (and, if you want the same settings,
   `config.yaml`) into the new data dir.
2. Give the **running user** ownership: `chown $(id -un) identity.key identity.pub`.
3. Lock down the private key: `chmod 600 identity.key`.

Do **not** generate fresh files with `lettuce-volunteer init` to "fix" a key that
won't load — `init` creates a **new** identity and abandons the credit on your old
one. If the daemon or `doctor` reports the keypair is present but unreadable, it is
a permission/ownership or partial-copy problem; the error now names the exact
`chown`/`chmod` (or re-copy) fix. Copy only the identity keypair — leave each
machine to get its own head-issued host ids (see above).

### Where container images actually live (VM/LXC users, read this)

Image layers — the multi-GB part — do **not** live in the data dir; they live in
the container runtime's store:

- Classic Docker: `/var/lib/docker` (overlay2).
- **Docker 29+ fresh installs use the containerd snapshotter**, so layers live in
  `/var/lib/containerd/io.containerd.content.v1.content/blobs/`, while
  `/var/lib/docker/image` is nearly empty — `docker image ls` still lists the
  image, which misleads people hunting for it. To put images on a big/separate
  volume, mount the **actual** store path (`docker info` → "Docker Root Dir" /
  the containerd root), or switch Docker to the `overlay2` driver.
- The daemon checks free space on **this store volume** before fetching a
  container leaf whose image needs downloading — not just the data dir — sized
  by that **leaf's declared disk requirement** (never your whole `max_disk_gb`),
  so a roomy `~/.lettuce` no longer lets a too-small image store sail through
  the gate and then fail mid-pull with "no space left on device". It is **containerd-snapshotter aware**: when `docker
  info` reports `driver-type: io.containerd.snapshotter.v1`, the daemon also
  checks the containerd root (default `/var/lib/containerd`) — where the blobs and
  snapshots actually land — rather than trusting "Docker Root Dir", which on such
  hosts is the wrong filesystem. `lettuce-volunteer doctor` prints the path(s) it
  checks and their free space, and notes when the containerd snapshotter is in
  use. Lettuce can only **detect** these paths — it can't move them: relocate the
  store by repointing the engine (Docker `data-root`, the containerd `root` in
  `/etc/containerd/config.toml`, or rootless Podman `graphroot`) or, on
  Windows/macOS, enlarge the Podman-machine disk (`podman machine init
  --disk-size`).

### Virtualized hosts (Proxmox, LXC, VMs)

- Separate raw volumes for rootfs vs data vs the image store is the normal "data
  separate from OS" pattern — the disk gate checks **both** the data-dir volume
  and the image-store volume, so a small `/var` no longer slips past a roomy
  `$HOME`. Remember Docker 29 puts images under `/var/lib/containerd`; run
  `lettuce-volunteer doctor` to see the exact store path it found and its free
  space.
- **Easiest path in LXC: Docker with your user in the `docker` group.** Rootless
  Podman in LXC works but is fiddlier (user-namespace mapping, nesting, and
  socket ownership all have to line up — see the walkthrough below). Pick Docker
  unless you specifically want rootless. **Rootful Podman** is a third option:
  lettuce auto-detects its system socket (`/run/podman/podman.sock`), which
  sidesteps the rootless user-namespace plumbing entirely — run the volunteer as
  root (or a user with access to that socket).
- A full container runtime needs to be **VM-only** on some setups: in an
  unprivileged LXC guest, rootless engines must write user-namespace id-maps
  through the container → guest → host, which not every host permits. If LXC
  fights you, run the volunteer in a VM instead.

#### Rootless Podman in an unprivileged LXC guest (Proxmox)

Validated on Proxmox VE 9.1 with an Arch Linux guest by a community tester; the
shape is the same for most LXC/distro combinations. Do the basic setup first and
confirm `podman run --rm hello-world` works **before** starting the volunteer —
then add one fix at a time.

On the **Proxmox host**:

```bash
# 1. Give the host enough sub-uids/gids to map into.
#    /etc/subuid and /etc/subgid:   root:100000:200000

# 2. Create the LXC, then enable the features it needs (Options > Features):
#    keyctl=1,nesting=1

# 3. Map the guest's uid/gid range to host ids, and allow the tun device
#    (needed by the rootless network helpers). In /etc/pve/lxc/<VMID>.conf:
lxc.idmap: u 0 100000 165536
lxc.idmap: g 0 100000 165536
lxc.cgroup2.devices.allow: c 10:200 rwm
lxc.mount.entry: /dev/net dev/net none bind,create=dir
```

Inside the **LXC guest**:

```bash
# Confirm the id-map took effect (expect: 0 100000 165536):
cat /proc/self/uid_map

# Install podman, create a dedicated user, and give it sub-uids/gids
# (/etc/subuid and /etc/subgid):   <lettuce-user>:100000:65536

# Reboot, then log in AS the user (su - from root does NOT set up the session
# correctly). As the user, verify the rootless plumbing:
ls -la /run/user/$UID          # the runtime dir must exist
env | grep XDG_RUNTIME_DIR     # must be set (see fix below if empty)
podman run --rm hello-world    # must succeed before going further
```

Common fixes if a check above fails:

- **`/run/user/<uid>` missing after login:** `sudo loginctl enable-linger
  <lettuce-user>`, then reboot.
- **`newuidmap`/`newgidmap` errors mentioning `id_map`:**
  `sudo setcap cap_setuid+ep /usr/bin/newuidmap` and
  `sudo setcap cap_setgid+ep /usr/bin/newgidmap`.
- **`XDG_RUNTIME_DIR` unset / the volunteer can't reach the socket:** the
  volunteer manages Podman over its API socket, so the socket service must be
  running and `XDG_RUNTIME_DIR` must point at it. Add
  `export XDG_RUNTIME_DIR=/run/user/$UID` to your shell profile, `source` it,
  then `systemctl --user enable --now podman.socket`. (`podman run` works
  without the socket, but the volunteer does not — see
  ["Setting up a container runtime"](#setting-up-a-container-runtime).)

---

## How the volunteer paces its work

Your volunteer does **not** poll on a fixed schedule. Instead:

- **The head decides when you check back (server-directed retry delay).** Every
  work request comes back with a delay your volunteer obeys before its next
  request to that head — even when there's no work right now. A quiet head asks
  you back quickly; a busy head stretches the delay out so a large fleet creates
  far less request noise. You don't configure this; the head does, and your
  volunteer follows it.
- **It keeps a client work buffer measured in hours, not units.** Rather than
  fetching one unit at a time, the volunteer requests work in batches and holds
  roughly `work_buffer_hours` of work per task that can run at once. Once that buffer has
  filled it makes **zero** work requests until the remaining work has drained
  below about half the target, then refills back to the target in one round — so
  fetches come in well-spaced batches instead of a constant trickle of one-unit
  top-ups at the target line. Buffered work is reserved for you by the head (not
  yet started), so it is cheap to hand back if you stop, and it is only
  downloaded/prepared right before it runs.
- **GPU work is buffered per GPU, not per task slot.** A unit that needs a GPU
  runs one at a time per physical GPU, however many tasks your limits run at once.
  So on a machine with one GPU and eight task slots the buffer holds at most
  `work_buffer_hours` of GPU units (2 h by default), not eight times that, and
  requests for a GPU leaf are sized to that smaller target; CPU leafs still fill
  the full per-slot buffer beside it. Without this bound such a machine hoarded
  GPU units only one slot could ever run and handed most of them back unrun at
  the deadline.
- **On Windows and macOS, container work is buffered per unit the container
  engine's machine can run at once.** There the engine runs inside a virtual
  machine with its own memory and CPUs, and container units run only as many at
  a time as fit in it. A Mac with two task slots whose Podman machine holds one
  768 MB unit keeps about `work_buffer_hours` of container units, not twice that,
  and asks for container leafs accordingly; native and WebAssembly units still
  fill the full per-slot buffer beside them. Without this bound such a machine
  queued container units for up to twice the buffer hours, and some waited so
  long they were handed back unrun. On Linux, and wherever the engine's machine
  runs a container unit per slot, nothing changes.
- **"Tasks that can run at once" counts your leafs side by side.** It is the
  most tasks one of your enabled leafs runs on its own or, when more, the tasks
  they run together. A leaf you set to "Run at most 1" beside a container leaf
  the Podman machine runs one of at a time is two tasks, not one: the buffer
  holds work for both, and a slot left idle beside them is reported.
- **It only asks for work it could be handed.** A leaf whose runtime this
  machine does not have, or that you have not trusted its head to run
  (`lettuce-volunteer heads trust <head> <runtime>` opts in), is never requested
  — the head would refuse it anyway. If every attached leaf is excluded this
  way, the "getting no work" warning says which runtime is missing or untrusted
  instead of blaming an empty queue (see the table near the top of this guide).
- **"Full" also means usable.** If a slot is idle but nothing in the buffer can
  start beside what's already running (say every buffered unit needs more memory
  than you have left), the buffer does not count as full: the volunteer keeps
  requesting — restricted to leafs whose units could actually fill that idle
  slot — and any arriving work it can't use is handed straight back to the head
  for immediate re-dispatch instead of sitting in the buffer until its deadline.
  If a slot stays idle this way for more than about ten minutes, the volunteer
  logs a warning naming what is blocking the buffered work.
- **The buffer fills correctly even for fast leafs.** The head tells your
  volunteer roughly how long one unit of each leaf takes, so a leaf with very
  short units is requested in a single large batch (up to a safety ceiling)
  instead of a trickle of tiny requests — your buffer fills to its
  `work_buffer_hours` target and your CPUs stay busy between polls. You don't
  configure this; longer-unit leafs are simply requested fewer at a time. If the
  head's per-unit figure turns out wrong, the volunteer corrects it from the
  units that actually arrive and caps the next request at what the last round
  could really hold, so one mis-sized batch never turns into an endless
  request-and-return loop. Returned units cost the work unit nothing: the head
  records them as unused give-backs (not failures) and simply avoids re-offering
  the same unit to the same machine for a few minutes.
- **It never asks for more than it can hold.** Every limit that could refuse a
  unit bounds a request, not only the hours: the room left in the buffer's queue
  (sixteen units per task slot, and at least 256) and the room left under the
  head's per-machine cap, which the head states on every reply. A head whose cap
  this machine already holds is not asked until one of its tasks finishes. If a
  batch still brings more than the queue can take, the rest goes straight back to
  the head unrun, like any other give-back: nothing a head hands out is left
  neither buffered nor returned.
- **It learns how long each leaf's units really take on your machine.** Until a
  leaf has completed a unit here, its units are booked at the per-leaf figure
  the head publishes, if it publishes one, or else at a rough figure derived
  from the unit's own size estimate against a short single-core CPU benchmark
  run at first start — a poor yardstick for GPU work or a container using many
  cores, so those first bookings can be hours too high. A leaf that publishes
  neither figure (none of the current heads' leafs do) is held at **two units
  per task slot** until its first completion here, and a unit handed back for
  that reason says so in the log ("unit-count fallback"), not "over the hours
  target". From the first completion on, each leaf's units are booked at the
  middle value of the last five completions on this machine (kept in
  `durations.json` in the data directory, so a restart remembers it). That
  figure decides how many units fill `work_buffer_hours`, how many are asked for
  at once, and the starting point of the **remaining-time** figure shown for a
  running unit in `status` and the desktop app. The remaining-time figure also
  follows the unit's own progress reports as it runs, trusting them more the
  further along the unit is, so on a leaf that is new to your machine the first
  unit's estimate can be off; later units of the same leaf are estimated from
  what the earlier ones actually took.
- **Buffered units start first-fit, not strictly first-fetched.** A free slot
  takes the oldest buffered unit that fits in the memory you've allowed
  (`resource_limits.max_memory_mb`, and for a container unit on Windows/macOS
  also in what the container engine's machine can hold beside the other
  containers). If the oldest unit needs more memory than
  is currently free, smaller units behind it start instead of the slot sitting
  idle — the waiting unit logs a single `waiting for capacity` line, keeps its
  place in line, and only a bounded number of units may jump it before the
  volunteer holds the queue so it can run.
- **Buffered work is reserved, not heartbeated.** There are no per-task
  keep-alive messages. When you fetch a unit the head reserves it for you for a
  bounded window; while it sits in your buffer the head won't hand that same unit
  to anyone else. If you hold a unit far longer than its reservation window
  (because your buffer is deep and the unit waits a long time for a free slot),
  the head may reclaim and re-offer it — your volunteer notices and quietly drops
  the stale copy rather than running work the head no longer believes is yours,
  so there's no duplicated work.

### Deadlines, not heartbeats

Liveness is now **deadline-based**. Once one of your slots actually *starts* a
unit, a clock begins: if the result isn't submitted before the unit's deadline,
the head assumes the volunteer is gone and reassigns the unit to someone else.
There are no per-task heartbeats to keep a running unit "alive" — just start work
promptly and submit by the deadline.

Two things make this volunteer-friendly:

- **Time spent waiting in your buffer does not count against the deadline.** The
  deadline clock starts when a free slot picks the unit up and begins running it,
  not when you fetched it. A unit can sit in a deep `work_buffer_hours` buffer for
  a while and still get its full run window. It cannot wait indefinitely: a unit
  still waiting once 90 % of its deadline has passed since it was fetched (or a
  minute before its reservation window ends, if that is sooner) is handed back to
  the head unrun, so another volunteer can still finish it in time. The desktop
  app's **Queued** list counts down to that moment ("must start within …").
- **If you stop or crash, nothing is lost.** A reserved-but-never-started unit is
  re-offered once its reservation window passes; a started-but-never-finished unit
  is reassigned once its deadline passes. At worst a unit is re-dispatched, never
  permanently stranded.
- **Finishing slightly late still counts.** If a slot paused mid-unit (say on a
  scheduled pause) and you submit just after the deadline, the head still accepts
  the finished result as long as the unit hasn't already been validated by someone
  else — so you keep the credit instead of losing work you already did. A result
  that arrives after the unit is already finalized, late or not (other volunteers'
  results completed it while yours ran), is one the head no longer needs: the client
  does not resend it, and History and `lettuce-volunteer history` list the run as
  **not needed**. It earns no credit.

### Tuning the buffer

| Config key | Default | What it does |
|---|---|---|
| `work_buffer_hours` | `2.0` | How many hours of work to keep buffered per task that can run at once (per GPU for GPU-required units, which run one per GPU; on Windows and macOS, per container unit the container engine's machine can run at once for container units; and for each leaf, per task of that leaf that can run at once — its cores, its memory and your running cap for it decide that). Under a CPU time limit the hours are of running at that pace, so the buffer holds correspondingly less work. Larger = fewer, larger requests and more resilience to a head being briefly unreachable; smaller = leaner. `0` falls back to a small fixed unit count. |
| `max_running_tasks` | `0` (no cap) | An optional cap on how many work units run at once. Without one, as many run as your CPU and memory limits hold (see below), and the buffer target scales with that number. Takes effect for the next task that starts. |

> **Replaces `max_concurrent_tasks`.** Earlier releases ran one task at a time
> unless you raised `max_concurrent_tasks`. That key is retired and ignored (the
> client warns when it finds it): how many tasks run now follows from your CPU and
> memory limits. Set `max_running_tasks` if you want a cap.

```bash
./lettuce-volunteer config set work_buffer_hours 4
```

> **Replaces `work_buffer_size`.** Earlier releases sized the buffer as a unit
> count via `work_buffer_size`. That key is gone; use `work_buffer_hours`.

### CPU cores — one budget, each task given the cores its leaf needs

`resource_limits.max_cpu_cores` (the **CPU Cores** slider in the desktop app) is
the most CPU Lettuce will use on your machine, in total — the same kind of number
as the memory and disk limits beside it. Each leaf declares how many cores one of
its units can use: a minimum (the fewest it runs on; a head sends the leaf only to
machines whose limit covers it) and a maximum. When a task starts it is **given**
whole cores between the two: its minimum, plus as many of your free cores as are
left once the units waiting in the buffer that could start beside it have their
minimums set aside, up to its maximum. It keeps those cores until it finishes.

For example, with 4 cores allowed, a GREP unit (2–4 cores) and some Beyblade units
(1 core each) waiting: GREP is given 2 cores and two Beyblades 1 each. With only one
Beyblade waiting, GREP is given 3. Started alone, GREP is given all 4.

What follows from that:

- **The tasks' cores together never exceed `max_cpu_cores`**, so how many tasks run
  at once follows from your CPU and memory limits: 8 cores run up to 8 one-core
  tasks, or 4 two-core ones. `max_running_tasks` (above) is an optional extra cap.
  On Windows and macOS the container tasks together also stay within the container
  engine's machine (see above): with four cores allowed and a two-CPU machine, two
  container tasks get one core each and a native task beside them can use the
  other two.
- **Each task is held to its cores** (a container's CPU quota, a cgroup or Job
  Object cap for native work, or on Linux without cgroup delegation the CPUs it is
  pinned to), and **runs at the lowest priority**, so your own programs come first
  whenever the CPUs are contended. A task that uses no more threads than its cores
  is never slowed by its hold.
- **Each task is told its cores.** Every task is started with
  `LETTUCE_CPU_LIMIT=<cores>` and the standard thread-pool knobs
  (`OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`,
  `NUMEXPR_MAX_THREADS`, `DOCLING_NUM_THREADS`) set to the same figure, so a
  well-written leaf sizes its workers to what it was given rather than to every
  CPU it can see.
- **A task that wants more cores than it was given is flagged.** When a task's
  CPU limit keeps stopping it (it runs more threads than its cores), the client
  raises a notice naming the leaf, the cores it was given and the leaf's range, and
  logs a warning. That works for container tasks and for native tasks on Linux;
  Windows and macOS do not report it for native tasks.
- **A wide task is not kept waiting behind narrow ones.** Once a unit is waiting
  only for cores, a narrower unit behind it in the buffer may not take the cores it
  needs, so it starts as soon as enough running tasks finish.
- **Changes apply to tasks started afterwards.** A running task keeps the cores it
  was given; lowering or raising the limit changes what the next tasks get. To give
  a running task the new figure, restart it (see [Restarting a task](#restarting-a-task)).
- `lettuce-volunteer status` shows each running task's cores (the **CORES** column),
  the desktop app shows them on each running task, and `lettuce-volunteer doctor`
  lists them against your limit.

> **In earlier releases** the figure was first applied per task (every task got the
> whole number, so "2 cores" with two tasks used four), and then shared equally by
> the running tasks, so a task that could use three cores got the same share as a
> single-threaded one beside it. If you raised the core limit or
> `max_concurrent_tasks` to give a wide leaf enough cores, you can set them back to
> what you want Lettuce to use in total.

### Per leaf: the cores each task is given, and how many run at once

You can set two things for any leaf, on top of the machine-wide limit:

- **Cores per task.** Instead of being given as many of the leaf's range as are
  free, each of its tasks is given the figure you set, kept within the range the
  leaf declares and your `max_cpu_cores`: for a GREP leaf that declares 2–4 cores,
  3 means every GREP task runs on 3 cores; 6 runs at 4 and 1 at 2, because the
  leaf's minimum is what its units need and its maximum is all they can use. A leaf
  that declares one figure (1–1) has nothing to choose.
- **How many run at once.** At most that many of the leaf's tasks run together;
  other leafs fill the rest of your cores.

```bash
./lettuce-volunteer leafs cores grep 3            # each GREP task is given 3 cores
./lettuce-volunteer leafs max-running grep 1      # one GREP task at a time
./lettuce-volunteer leafs cores grep default      # back to the leaf's own range
./lettuce-volunteer leafs max-running grep none   # no cap of its own
```

With the daemon running, these commands check the slug against its catalog and
apply the change to every head that lists that leaf. Use `--server <name>` to
choose one head. Give each head a distinct local name so the daemon can
identify it when saving a change. You can also clear an old entry for a leaf
it no longer lists. Offline, the client cannot check the slug. It saves the
setting for the next start on every configured head unless you specify one.
`lettuce-volunteer leafs list` shows the saved weights, cores, and caps offline.

In the desktop app, **Cores per task** and **Run at most** sit under the leaf
on the Projects page. The running daemon tells the app how many tasks fit
within your machine's limits, including the container VM's CPU and memory
budgets. If a saved cap exceeds that number, the app, `leafs list`, and
`doctor` explain what limits it. In the live list, `*` marks a **CORES** or
**AT ONCE** figure that matches your setting.

Two things make this safe to use:

- **It counts cores, not tasks.** Tasks are booked at the cores they are given, so
  the tasks running together never use more than `max_cpu_cores`, whatever mix of
  wide and narrow leafs you run.
- **It never makes Lettuce fetch more than it can run.** The work buffer holds each
  leaf's work for the tasks of that leaf that can actually run at once — with one
  GREP task at a time and a 2-hour buffer, about 2 hours of GREP units — and asks
  a head for no more while that is held. A running-task cap that the fetcher did
  not plan for is how a client ends up requesting far more work than it can
  finish before the deadlines.

Running tasks keep the cores they started with. Restart a task to apply a
new core count immediately. A lower task cap takes effect as running tasks
finish, without restarting any of them.

### CPU time — run part of the time

`resource_limits.max_cpu_time_pct` (the **CPU time** slider in the desktop app, in
5 % steps) lowers the load Lettuce puts on your machine without changing how many
tasks run or their cores: below 100, every running task is paused and resumed in
turn, so it runs that share of the time. At 50 % tasks run 5 seconds of every 10;
at 10 %, 1 second of every 10; at 5 %, 1 second of every 20 — each part is at
least a second, because pausing and resuming a container through its engine takes
a moment. It takes effect straight away.

```bash
./lettuce-volunteer config set resource_limits.max_cpu_time_pct 50
```

- A paused task simply does not run, so the limit causes no CPU pressure inside the
  task, as a lower CPU quota would. Your machine runs cooler and quieter; each unit
  takes correspondingly longer (twice as long at 50 %).
- GPU tasks are paused too. WebAssembly tasks run inside Lettuce's own process and
  are not paused.
- The work buffer is sized for the limit: `work_buffer_hours` is wall-clock time
  at the limit's pace.
- It is not reported as Lettuce being paused. `lettuce-volunteer status`, the app's
  Overview and each running task say the limit instead ("Runs 50 % of the time
  (5 s of every 10 s): CPU time limit").
- A task you suspend yourself stays suspended: the limit resuming work does not
  resume it (nor does the end of any other automatic pause).

The command-line `config set` saves the setting for the next start of the daemon;
the app's slider applies it at once.

### Restarting a task

A task keeps the cores it was given, and the other settings it started with, until
it finishes. To have a running task pick up a changed setting, restart it:

```bash
./lettuce-volunteer status                      # the ID column names each running task
./lettuce-volunteer tasks restart 3f2a91c0      # the first characters are enough
```

In the desktop app, use **Restart with current settings** in a running task's menu
(or **Restart** in its details). The task stops and starts again from the beginning
under the settings in force now. The work it has done so far is lost unless its leaf
saves checkpoints, in which case it continues from the last one. The head still
holds the unit as yours, so its deadline keeps counting from when it first started
and its result is accepted as usual. **Abort** is different: it stops the task and
does not run it again.

### Sizing your machine

Lettuce shows what would run together on your machine under your current settings,
worked out by the same arithmetic that starts tasks, so it is what will happen rather
than an estimate:

```text
$ ./lettuce-volunteer doctor
  ...
  info  runs together GREP × 1 · 2 cores, Beyblade × 1 · 1 core — 3 of 4 cores; the next GREP task, which needs 2 cores, would wait for them (when the buffer holds work of every enabled leaf in turn)
  info  each alone    GREP 2 at once, 2 cores each; Beyblade 4 at once, 1 core each
```

Tasks of the same leaf given the same cores are counted together (`Beyblade × 60 · 1 core
each`). A leaf whose tasks alone get different cores lists each figure once with how
many tasks get it (`66 at once: 62 × 4 cores, 4 × 2 cores`).

The desktop app shows the same as **What would run together here** on the Projects page
and under the CPU settings. It is a preview, not what is running now. Its first line
says what would happen if your queue held work of every enabled leaf: how many tasks
would run at once and how many of your allowed cores they would use. On a machine with
many leafs the card starts folded to that line; **Show details** opens it, and the app
remembers your choice on each page. "Together" assumes the buffer holds work of every
enabled leaf in turn; "each alone" is what one leaf would do by itself. A task that
"would wait" is a wide one that the free cores are kept for, rather than started beside
narrower tasks.

To size your machine:

1. **Set the CPU limit to what Lettuce may use in total** — not per task. Read "runs
   together": if it runs fewer tasks than you want, raise the limit; if a leaf's tasks
   get fewer cores than you want, give that leaf a cores setting (see above).
2. **Check each leaf can start.** A leaf that needs more cores or memory per task than
   your limits allow never arrives; Lettuce says so in **Needs attention**.
3. **Mind the deadlines.** A leaf whose tasks take too long here to finish before their
   deadline is not fetched, and the notice says what would bring it back — usually more
   cores for its tasks. Settings that stretch a run (a lower CPU time limit, a narrower
   schedule) count against the deadline too.
4. **Changes apply to tasks started afterwards.** After you change a core setting,
   the app offers to restart tasks that were already running with a core count
   outside their new range. Check each task's progress, elapsed time, and deadline
   before choosing which to [restart](#restarting-a-task). A lower running task
   limit takes effect as tasks finish. You can leave those tasks running.

### Network bandwidth

`resource_limits.max_bandwidth_mbps` (the **Network Bandwidth** slider in the
desktop app) is the most network speed Lettuce uses, in megabits per second. It
applies to each direction separately: everything the client downloads, together,
stays under the figure, and everything it uploads, together, stays under it too.
`0` (the slider's **Unlimited**) is the default and means no limit.

```bash
./lettuce-volunteer config set resource_limits.max_bandwidth_mbps 20
```

- **What it covers:** the program files and WebAssembly modules a leaf runs,
  input data, visualization bundles, result uploads, checkpoints, and every
  request to a head. The time limits on downloads and uploads stretch to match,
  so a large file at a low limit is slow rather than a failure. Changed in the
  app, the figure applies straight away, including to transfers already under
  way; changed with `config set`, it applies when Lettuce next starts.
- **What it does not cover:** **container image pulls.** The container engine
  (Podman or Docker) downloads image layers itself, and neither offers a download
  speed setting, so a container leaf's first unit — or any unit whose image is
  referenced by tag rather than digest — pulls at your connection's speed. Nor
  does it cover `lettuce-volunteer update`, the desktop app's own updates, or the
  container engine's machine setup on Windows and macOS.
- `lettuce-volunteer doctor` prints the figure in force. Heads are also told it,
  for their information only.

> **In earlier releases (through v0.13.1)** the setting was only reported to
> heads; nothing limited a transfer by it.

### Thermal protection

`lettuce-volunteer` watches CPU/GPU temperature and **freezes all work when the
machine gets too hot**, resuming once it cools. The thresholds live under the
`thermal:` block in `~/.lettuce/config.yaml` and are **temperatures in °C — not
workload limits.** When the temperature reaches a pause threshold the daemon
suspends every running unit *and* stops fetching; when it falls back below the
matching resume threshold it resumes everything. The gap between the two is
hysteresis so it doesn't flap on and off — each `*_pause_threshold` must be
greater than its `*_resume_threshold`.

```yaml
thermal:
  enabled: true                # master switch for thermal protection
  cpu_pause_threshold: 85      # °C — freeze ALL work when the CPU reaches this
  cpu_resume_threshold: 75     # °C — resume once the CPU drops below this
  gpu_pause_threshold: 87      # °C — freeze ALL work when a GPU reaches this
  gpu_resume_threshold: 77     # °C — resume once every GPU drops below this
  poll_interval_seconds: 10    # how often temperatures are sampled
  max_throttle_minutes: 30     # resume and re-check after this long frozen (negative = wait indefinitely)
```

> **Which machines can read the CPU temperature.** Linux exposes it through the
> kernel (`/sys/class/thermal`, `hwmon`) and the CPU thresholds work as described.
> **macOS gives programs no CPU temperature without a helper:** install
> [`osx-cpu-temp`](https://github.com/lavoiesl/osx-cpu-temp) with `brew install
> osx-cpu-temp` (Intel Macs; Apple silicon Macs report nothing through it) and
> restart Lettuce — the client looks on `PATH` and in the Homebrew prefixes, so a
> Dock-launched app finds it too. **Windows only lets administrators read it**, and
> asking can raise a permissions prompt, so the client does not try. Where the CPU
> temperature cannot be read the CPU thresholds have **no effect**: the client says
> so at start (`thermal protection cannot read this machine's CPU temperature` in
> the log, a notice in the app, a `thermal` row in `lettuce-volunteer doctor`, and a
> caption in the app's Thermal settings), and the hardware's own thermal
> protection is unaffected. If you want the machine to back off under load rather
> than heat, use *yield to other programs* below.

> **Which machines can read the GPU temperature.** The client reads each GPU it
> detected with the card maker's tool: `nvidia-smi` for NVIDIA cards (every
> platform; it ships with the driver) and `rocm-smi` for AMD cards on Linux and
> macOS — on Windows, AMD's tool asks for administrator rights, so the client does
> not start it. On Linux, GPU sensors the kernel exposes (`amdgpu`, `gpu-thermal`
> and similar) count too. An AMD card is judged by its *edge* temperature, the
> figure comparable with NVIDIA's. Where no GPU temperature can be read — no GPU,
> an Apple GPU, an AMD card on Windows — the GPU thresholds have no effect, and
> the log, the `thermal` row in `doctor` and the app's Thermal settings (which
> then disable the GPU fields) say so.

> **GPU defaults changed.** New configurations pause at 87 °C and resume below
> 77 °C, above the temperature a busy card holds by design, so a GPU doing normal
> work is not paused. In earlier releases (through v0.13.1) the GPU thresholds had
> no effect at all, and configurations written then keep the old 80/70 °C, which
> many cards reach under sustained load. If you run GPU work, check the values —
> the GPU fields in the app's Thermal settings, or
> `lettuce-volunteer config set thermal.gpu_pause_threshold 87` and then
> `lettuce-volunteer config set thermal.gpu_resume_threshold 77` (pause first:
> each `config set` is validated on its own) — and restart Lettuce.

> **Which sensors these apply to.** The CPU thresholds are compared against CPU
> sensors only, and the GPU thresholds against GPU readings only (the card maker's
> tool, and Linux GPU sensors). Machines expose
> plenty of other temperatures — the SSD, the WiFi chip, the chipset — and those
> run hot by design, so judging them against a CPU's danger point would freeze
> your work while your CPU was perfectly cool. They are still honoured, but only
> against the danger point the component itself declares to the kernel. A sensor
> that declares none can never pause your work.

> **`max_throttle_minutes` stops a freeze lasting forever — but never on your
> CPU or GPU.** If your processor is genuinely hot, work stays suspended for as
> long as it stays hot, however long that is; that is the whole point of the
> feature and this setting does not shorten it. The ceiling applies only when
> some *other* part is holding the pause — a warm drive, a chipset — because
> suspending Lettuce cannot cool a component its own work isn't heating, so
> without a ceiling the daemon would wait for a change that never comes. After
> this long it resumes, logs loudly why, and ignores that particular sensor for a
> couple of hours before trusting it again. Set it negative to wait indefinitely
> instead.

> **These don't throttle *how much* runs.** Thermal pause is all-or-nothing
> hardware protection, not a per-leaf or concurrency dial. To cap how much work
> runs at once, use `resource_limits.*` (CPU cores, memory, GPU VRAM) and, if
> you want one, `max_running_tasks` — those govern admission; the thermal thresholds only
> decide *whether* work runs at all based on temperature.

> **Hard to observe with very short work units.** Temperatures are sampled every
> `poll_interval_seconds` (default 10s) and only sustained load crosses the pause
> point, so a few-second unit usually finishes before anything triggers. To see it
> on demand, set low thresholds — e.g. `lettuce-volunteer config set
> thermal.cpu_resume_threshold 45` and then `… config set thermal.cpu_pause_threshold
> 50` (valid range 30–105; set the **resume** threshold first — each `config set` is
> validated on its own, so lowering the pause threshold below the current resume
> threshold is rejected) — lower `thermal.poll_interval_seconds`,
> run a longer CPU-heavy leaf, and **restart the daemon** (config is read at
> startup, not hot-reloaded). Watch the log for `thermal throttle activated` /
> `thermal throttle released`.

### Yield to other programs — pause when your computer is busy

Lettuce pauses for a schedule, for heat and for you; it can also pause when
**other programs need the CPU** — the workstation you are typing on, a render, or
another volunteer client sharing the machine. The setting is **off by default**
and lives under the `yield:` block of `~/.lettuce/config.yaml` (the app's
Settings page has it as "When other programs need the CPU"):

```bash
lettuce-volunteer config set yield.enabled true
lettuce-volunteer stop && lettuce-volunteer start   # config set edits the file; the daemon reads it at start
```

Saved from the app's Settings page, a change to this block is in force at once — the
running client judges its next sample against the new thresholds, starts watching
when you turn the setting on and releases a pause it is holding when you turn it
off — so no restart and no banner. `config set` only edits the file, which the
daemon reads when it next starts.

```yaml
yield:
  enabled: false          # master switch - off by default
  cpu_pause_pct: 25       # pause when OTHER programs use this much of the CPU
  cpu_resume_pct: 15      # resume once they use less than this (must be < cpu_pause_pct)
  window_seconds: 30      # the average both thresholds are judged on
  poll_interval_seconds: 5
```

When it is on, the client samples the whole machine's CPU use every few seconds,
subtracts its own — the daemon, every native task's process tree, every running
container — and averages what is left over the window. When that "foreign" share
reaches `cpu_pause_pct`, **all** work freezes exactly as a thermal pause does (the
running units are suspended in place, fetching stops); when it falls to
`cpu_resume_pct`, everything resumes. `status` reads `Paused: busy — other programs
are using 62% of the CPU (pause above 25%, resume below 15%)`, the app's status
pill and tray say "Paused — your computer is busy", and the log has
`yield pause: other programs are using the CPU`.

> **To stay paused after an automatic pause lifts,** press **Keep paused** — the app's
> Overview and tray offer it during a busy, thermal or schedule pause — or run
> `lettuce-volunteer pause`. That is an ordinary user pause laid over the automatic
> one: the pause is then reported as yours (`user`), the machine stays paused when
> the load drops (or the machine cools, or the schedule window opens), and
> **Resume** ends it.

> **Percentages are of all cores.** On an 8-core machine one fully busy core is
> 12.5%, so the default 25% means "about two cores' worth of other work". Your own
> Lettuce tasks never count, however many cores they use.

> **Low-priority programs count.** A niced or "below normal" background job that
> is using the CPU is still using the CPU; the client does not ignore it.

> **A container engine on macOS or Windows runs inside a virtual machine.** The
> VM shows up on the host as one process. Your own containers' CPU is measured
> inside it and subtracted; the VM's own overhead is not, so it counts as "other
> programs" — usually a few percent.

> **If the client cannot measure the load it will not pause.** Lettuce's own share
> must be known before the rest can be blamed on other programs; if a container's
> statistics cannot be read, or a native task cannot be attributed, the client logs
> `yield monitor cannot measure other programs' CPU use` once, raises a notice, and
> pauses nothing until it can. `lettuce-volunteer doctor` has a `yield` row saying
> whether the setting is on and whether the load can be measured here.

### Scheduling — run only at certain times

By default the volunteer runs whenever the daemon is running (mode `ALWAYS`). If
you'd rather it compute only at certain times — for example overnight, when the
room is cool and you're not using the machine — use the `schedule` command.

```bash
# Run only overnight, every day ("dusk till dawn"): 20:00 to 06:00.
lettuce-volunteer schedule set --from 20:00 --to 06:00

# Weeknights only.
lettuce-volunteer schedule set --from 19:00 --to 07:00 --days mon-fri

# Layer a SECOND window on top (e.g. weeknights overnight, plus all day on weekends).
lettuce-volunteer schedule add --from 00:00 --to 00:00 --days sat,sun

# See the current schedule, or go back to running always.
lettuce-volunteer schedule show
lettuce-volunteer schedule clear
```

`--days` accepts single days and ranges (`mon-fri`, `sat,sun`, `mon,wed,fri`,
`mon-sun`). Windows are **whole-hour** and **may wrap past midnight**, so
`--from 20:00 --to 06:00` is one continuous overnight window. `schedule set`
**replaces** the schedule with one window; `schedule add` **appends** another, so
you can run different hours on different days (the volunteer runs whenever the
current time falls in *any* window; `--from` equal to `--to` means all 24 hours).
Pairs nicely with thermal protection above: schedule the heavy hours for when
it's coolest.

> **Restart the daemon after changing the schedule.** Like the rest of the
> config, the schedule is read at startup, not hot-reloaded:
> `lettuce-volunteer stop && lettuce-volunteer start`.

> **Fixed clock hours, not true sunset/sunrise.** "Dusk till dawn" here means the
> fixed window you give it; the volunteer does not track your location's actual
> sunset/sunrise (which drift through the year). Pick hours that cover your
> darkest/coolest stretch.

Two other modes exist in `~/.lettuce/config.yaml` under `scheduling:`. Set
`scheduling.mode` to `WHEN_IDLE` to run only after the machine has been idle for
`scheduling.idle_threshold_mins` minutes. That needs a way to read the idle time:
Windows and macOS have one built in; on Linux the volunteer asks the desktop
session (the D-Bus ScreenSaver interface), then `xprintidle` (X11), so a headless
machine or a daemon started over SSH or as a service has none. When the idle time
cannot be read, the volunteer never starts work and says so: a WARN in the log, a
notice in the app, `Paused: idle_unknown` in `status`, and a failure or warning on
the `idle time` row of `doctor`. For finer control than whole-hour
windows you can instead set a 5-field cron expression
(`lettuce-volunteer config set scheduling.cron_expression "* 20-23,0-5 * * *"` is
the cron equivalent of the overnight window above); when both a window and a cron
expression are present, the window wins.

> **Breaking release — update required.** This release moves machine **host ids**
> from client-generated to **head-issued** (see [Running one identity on several
> machines](#running-one-identity-on-several-machines)), a deliberate hard cutover
> with no backward path. **A volunteer older than this release keeps presenting a
> host id the head never issued, so an upgraded head stops handing it work** — it
> logs that its build is outdated at each retry. Run `lettuce-volunteer update`,
> then restart the daemon; the updated client re-registers and receives a fresh id
> automatically.

## Choosing what you work on

By default your volunteer shares your machine's compute time equally across
every head you've attached, and each head's time across the leafs it offers
(equally, unless the head sets different default weights for them). You can
change those shares — or opt out of specific leafs — with two
command groups. Both write to `~/.lettuce/config.yaml` and take effect on the
**next daemon start**. The desktop app's Projects page sets the same weights with
its sliders, and applies them at once.

A weight is a **share of compute time**, not of the number of tasks. The
volunteer books every unit it fetches at the time the unit is expected to take
on this machine (corrected to the time it actually took once it finishes), asks
first the head and leaf furthest below their share, and asks each for its share
of the work buffer rather than the whole buffer at once. So a leaf whose units run
for 50 minutes and one whose units run for 10 minutes, at equal weights, each get
about half your machine's time. The balance is kept over roughly the last day:
older work counts for less and less, and a restart continues it from the local
run history.

### Prioritize a head

If you're attached to several heads and want more of your machine's time on one
of them:

```bash
./lettuce-volunteer heads list                  # names, addresses, current weights
./lettuce-volunteer heads weight lbry.science 200
```

A head at weight `200` gets about twice the compute time of one at the default
`100`. Weight is a *ratio*, not a cap: a higher number just means "spend more of
my machine's time here", and a head with no work for your machine takes none
while the others share its time.

### Prioritize, enable, or disable leafs

Within a head you can do the same per leaf, and opt a leaf in or out entirely. A
leaf's weight is its share of its head's compute time; a leaf with no weight of
yours uses the head's default for it (usually `100`):

```bash
./lettuce-volunteer leafs list                  # leafs across your heads + their state
./lettuce-volunteer leafs weight beyblade-arena 200   # twice the time of a leaf at 100
./lettuce-volunteer leafs disable some-leaf     # never run this one
./lettuce-volunteer leafs enable some-leaf      # run it again
./lettuce-volunteer leafs reset                 # every leaf on, no leaf weights or cores settings
```

Add `--server <name>` to any `leafs` command to scope it to one head; omit it to
apply across all of them. Disabling every leaf of a head is allowed: the head stays
attached and is simply asked for no work until you enable one again (the desktop
app's leaf checkboxes work the same way). In the app, **Use Leaf Defaults** under a
head does what `leafs reset --server <that head>` does. Neither changes the head's
own weight.

> **Capability still wins.** Weights and these preferences only steer which work is
> fetched among what your machine can already run — they can't make you eligible
> for a leaf your machine can't handle (e.g. a GPU leaf on a GPU-less box, or a leaf
> whose units need more memory than your limit allows). Use `doctor` to see what
> you're eligible for.

## Updating

Older clients can still receive jobs without shared files. If the head
reports that your build is outdated for work requiring shared files,
update the client on each machine. Desktop users can update the app
to get the bundled client. For the standalone CLI, run the command
below and restart the daemon.

```bash
./lettuce-volunteer update     # downloads + verifies the latest release, then restart the daemon
```

If the desktop app and CLI share a data directory, update both before
switching between them. An older build can lose the file list when it
opens a saved task. The head checks that list against the assigned
program on every start and resume. It refuses the start if the files
differ. Finish buffered and running tasks before downgrading.

If you hit a problem this guide doesn't cover, run `lettuce-volunteer doctor`,
then attach `~/.lettuce/logs/volunteer.log` when you report it.
