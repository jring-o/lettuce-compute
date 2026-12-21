package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	lettucev1 "github.com/lettuce-compute/infrastructure/proto/lettuce/v1"
	"github.com/lettuce-compute/volunteer-cli/internal/config"
	"github.com/lettuce-compute/volunteer-cli/internal/management"
	"github.com/spf13/cobra"
)

func newLeafsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "leafs",
		Short: "Manage leaf preferences: which leafs run, their weights, and their cores and running-task caps on this machine",
		Args:  noStrayArgs,
		// See newHeadsCmd: a non-runnable parent never reaches its Args
		// constraint, so the help is served from RunE instead (TB-6).
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}

	cmd.AddCommand(
		newLeafsListCmd(),
		newLeafsEnableCmd(),
		newLeafsDisableCmd(),
		newLeafsWeightCmd(),
		newLeafsCoresCmd(),
		newLeafsMaxRunningCmd(),
		newLeafsResetCmd(),
	)

	return cmd
}

// --- leafs list ---

func newLeafsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List available leafs from all connected servers",
		RunE:  runLeafsList,
	}
}

// leafsAPIResponse is the shape of GET /api/v1/heads from the management API.
type leafsAPIResponse struct {
	Heads   []leafsAPIHead  `json:"heads"`
	Machine leafsAPIMachine `json:"machine"`
}

// leafsAPIMachine is what the RUNNING daemon says this machine can do. Taking it
// from the daemon rather than re-deriving it here means the table answers for the
// configuration actually loaded, and costs no second hardware probe (TB-4).
type leafsAPIMachine struct {
	Runtimes    []string `json:"runtimes"`
	HasGPU      bool     `json:"has_gpu"`
	MaxMemoryMB int      `json:"max_memory_mb"`
	// HostMaxMemoryMB / HostMaxCPUCores are the budgets of native and WASM
	// work (TB-85); MaxMemoryMB / MaxCPUCores container work's. See
	// management.MachineCapabilities.
	HostMaxMemoryMB int `json:"host_max_memory_mb"`
	// The container engine's VM memory and whether it, not the configured
	// limit, bounds MaxMemoryMB (TB-63); see management.MachineCapabilities.
	ContainerVMMemoryMB int   `json:"container_vm_memory_mb"`
	MemoryLimitedByVM   bool  `json:"memory_limited_by_vm"`
	MaxDiskMB           int64 `json:"max_disk_mb"`
	MaxCPUCores         int   `json:"max_cpu_cores"`
	HostMaxCPUCores     int   `json:"host_max_cpu_cores"`
	// The CPU twins of ContainerVMMemoryMB / MemoryLimitedByVM (TB-75).
	ContainerVMCPUs int  `json:"container_vm_cpus"`
	CPULimitedByVM  bool `json:"cpu_limited_by_vm"`
	// The GPU budgets (TB-21). MaxGPUVRAMMB is the allowed share, not the card.
	MaxGPUVRAMMB           int      `json:"max_gpu_vram_mb"`
	GPUCardVRAMMB          int      `json:"gpu_card_vram_mb"`
	GPUVRAMPct             int      `json:"gpu_vram_pct"`
	GPUVendors             []string `json:"gpu_vendors"`
	GPUComputeCapabilities []string `json:"gpu_compute_capabilities"`
	// An older daemon only provides the aggregate budgets above.
	GPUCards []*lettucev1.GpuInfo `json:"gpu_cards"`
}

type leafsAPIHead struct {
	Name string `json:"name"`
	// GRPCAddress identifies which configured server this head is, independent of
	// the display name (which the head itself supplies and can change).
	GRPCAddress string         `json:"grpc_address"`
	Weight      int            `json:"weight"`
	Leafs       []leafsAPILeaf `json:"leafs"`
	// LeafsRefreshedAt is when this head's QUEUED/VOLUNTEERS/HOSTS figures were
	// last fetched. Zero when nothing has been cached yet (TB-14).
	LeafsRefreshedAt time.Time `json:"leafs_refreshed_at"`
	// NoWork is the reason the head gave on its latest empty work reply that
	// named one; nil when there is none (or from a daemon predating it).
	NoWork *headNoWorkAPI `json:"no_work,omitempty"`
}

type leafsAPILeaf struct {
	Slug             string                 `json:"slug"`
	Name             string                 `json:"name"`
	State            string                 `json:"state"`
	QueuedWorkUnits  int                    `json:"queued_work_units"`
	ActiveVolunteers int                    `json:"active_volunteers"`
	ActiveHosts      int                    `json:"active_hosts"`
	EffectiveWeight  int                    `json:"effective_weight"`
	Enabled          bool                   `json:"enabled"`
	ExecutionSpec    *leafsAPIExecutionSpec `json:"execution_spec"`
	// ResourceRequirements is what the head requires of this MACHINE before it
	// dispatches this leaf. nil from a head too old to report it (TB-15).
	ResourceRequirements *leafsAPIResourceRequirements `json:"resource_requirements"`
	Failures             *leafsAPILeafFailures         `json:"failures"`
	// DiskGate is the RUNNING daemon's live disk-gate verdict for this leaf —
	// the arithmetic that actually decides a fetch, with inputs (measured usage,
	// image cachedness) only the daemon has. nil from a daemon predating the
	// field (TB-41).
	DiskGate *leafsAPIDiskGate `json:"disk_gate"`
	// CPU is the machine's CPU arrangement for the leaf (management.LeafCPU);
	// nil from a daemon predating it.
	CPU *leafsAPICPU `json:"cpu"`
	// Deadline is the daemon's verdict on whether the leaf's units can finish
	// before their deadline here; nil from a daemon predating it.
	Deadline *leafsAPIDeadline `json:"deadline"`
}

// leafsAPIDeadline mirrors management.LeafDeadline.
type leafsAPIDeadline struct {
	Blocked bool   `json:"blocked"`
	Reason  string `json:"reason"`
}

// leafsAPICPU mirrors management.LeafCPU: the volunteer's overrides for the
// leaf (0 = not set), the range each task is given cores from, and how many
// of its tasks run at once.
type leafsAPICPU struct {
	CoresOverride      int    `json:"cores_override"`
	MaxRunningOverride int    `json:"max_running_override"`
	TaskCoresMin       int    `json:"task_cores_min"`
	TaskCoresMax       int    `json:"task_cores_max"`
	RunsAtOnce         int    `json:"runs_at_once"`
	RunsAtOnceLimit    string `json:"runs_at_once_limit"`
}

// leafsAPIDiskGate mirrors management.LeafDiskGate: whether the daemon's
// fetcher is skipping this leaf right now and why, plus the max_disk_gb that
// would clear both the head's dispatch gate and this machine's current budget.
type leafsAPIDiskGate struct {
	Blocked   bool   `json:"blocked"`
	Reason    string `json:"reason"`
	RaiseToGB int    `json:"raise_to_gb"`
}

// leafsAPIExecutionSpec carries the fields that decide a leaf's runtime and
// whether this machine meets its requirements.
type leafsAPIExecutionSpec struct {
	Binaries    map[string]string `json:"binaries"`
	Image       string            `json:"image"`
	GPURequired bool              `json:"gpu_required"`
	GPUType     string            `json:"gpu_type"`
	MaxMemoryMB int32             `json:"max_memory_mb"`
}

// leafsAPIResourceRequirements carries the machine budgets the head's dispatch
// gate matches against. Deliberately separate from leafsAPIExecutionSpec, whose
// max_disk_mb is a different number and the wrong one to gate on (TB-15).
type leafsAPIResourceRequirements struct {
	MinDiskMB   int64 `json:"min_disk_mb"`
	MinCPUCores int32 `json:"min_cpu_cores"`
	// GPU dimensions (TB-21). MinGPUVRAMMB is matched against the machine's
	// allowed VRAM, not its card capacity.
	MinGPUVRAMMB         int32  `json:"min_gpu_vram_mb"`
	GPUType              string `json:"gpu_type"`
	GPUComputeCapability string `json:"gpu_compute_capability"`
	GPURequired          bool   `json:"gpu_required"`
}

// leafsAPILeafFailures is a leaf's local failure record (TB-10).
type leafsAPILeafFailures struct {
	ConsecutiveFailures int  `json:"consecutive_failures"`
	TotalFailures       int  `json:"total_failures"`
	Paused              bool `json:"paused"`
}

func runLeafsList(cmd *cobra.Command, args []string) error {
	if len(cfg.Servers) == 0 {
		fmt.Println("No servers configured. Run `lettuce-volunteer attach --server <host>` first.")
		return nil
	}

	// Query the running daemon's local management API for live per-head state.
	// On any failure, fall back to config-only info but name the REAL reason
	// instead of always claiming "not running" (TODO #21).
	resp, err := fetchHeadsFromAPI()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Showing config-only info (%v).\n\n", err)
		return printLeafsFromConfig()
	}

	printLeafsTable(os.Stdout, resp, cfg.Servers)
	return nil
}

// printLeafsTable renders the live leaf table.
//
// STATE is the HEAD's leaf lifecycle state and ENABLED is the volunteer's own
// preference toggle; neither says whether this machine will ever fetch the leaf.
// Before TB-4 that was the whole table, so a NATIVE leaf on a container-only
// machine displayed exactly like one that was being computed — "active ✓" — and
// a tester reasonably read it as "my machine runs this". RUNTIME and WILL FETCH
// answer the question the other columns look like they are answering, using the
// same gates the daemon applies, with the blocking reason spelled out beneath.
func printLeafsTable(out io.Writer, resp *leafsAPIResponse, servers []config.ServerConfig) {
	caps := volunteerCaps{
		maxMemoryMB:            resp.Machine.MaxMemoryMB,
		hostMaxMemoryMB:        resp.Machine.HostMaxMemoryMB,
		containerVMMemoryMB:    resp.Machine.ContainerVMMemoryMB,
		memoryLimitedByVM:      resp.Machine.MemoryLimitedByVM,
		containerUsable:        containsFold(resp.Machine.Runtimes, "container"),
		hasGPU:                 resp.Machine.HasGPU,
		maxDiskMB:              resp.Machine.MaxDiskMB,
		maxCPUCores:            resp.Machine.MaxCPUCores,
		hostMaxCPUCores:        resp.Machine.HostMaxCPUCores,
		containerVMCPUs:        resp.Machine.ContainerVMCPUs,
		cpuLimitedByVM:         resp.Machine.CPULimitedByVM,
		maxGPUVRAMMB:           resp.Machine.MaxGPUVRAMMB,
		gpuCardVRAMMB:          resp.Machine.GPUCardVRAMMB,
		gpuVRAMPct:             resp.Machine.GPUVRAMPct,
		gpuVendors:             resp.Machine.GPUVendors,
		gpuComputeCapabilities: resp.Machine.GPUComputeCapabilities,
		gpuCards:               resp.Machine.GPUCards,
	}

	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "SERVER\tSLUG\tNAME\tRUNTIME\tSTATE\tQUEUED\tVOLUNTEERS\tHOSTS\tWEIGHT\tCORES\tAT ONCE\tENABLED\tWILL FETCH\n")

	// Blocking reasons are collected and printed under the table so the rows stay
	// aligned and scannable.
	var notes []string
	// Per-head snapshot ages, same treatment: another column would repeat the
	// same value on every row of a head (TB-14).
	var ages []string
	// overridden notes that some leaf's CORES or AT ONCE is the volunteer's
	// own setting (marked *).
	overridden := false
	for _, h := range resp.Heads {
		srv, known := serverConfigFor(servers, h)
		if len(h.Leafs) > 0 {
			ages = append(ages, "  "+describeSnapshotAge(h.Name, h.LeafsRefreshedAt, time.Now()))
		}
		for _, l := range h.Leafs {
			spec := l.ExecutionSpec
			if spec == nil {
				spec = &leafsAPIExecutionSpec{}
			}
			label := l.Slug
			if label == "" {
				label = l.Name
			}
			// Machine budgets come from resource_requirements, never from the
			// execution spec's max_disk_mb — see leafMachineNeeds.
			var needs leafMachineNeeds
			if rr := l.ResourceRequirements; rr != nil {
				needs = leafMachineNeeds{
					diskMB:               rr.MinDiskMB,
					cpuCores:             int(rr.MinCPUCores),
					gpuVRAMMB:            int(rr.MinGPUVRAMMB),
					gpuType:              rr.GPUType,
					gpuComputeCapability: rr.GPUComputeCapability,
					gpuRequired:          rr.GPURequired,
				}
			}
			if spec.GPUType != "" {
				needs.gpuType = spec.GPUType
			}
			req := leafRequirementsFromSpec(label, spec.Image, spec.Binaries, int(spec.MaxMemoryMB), spec.GPURequired, needs)
			if l.DiskGate != nil {
				req.raiseDiskGBHint = l.DiskGate.RaiseToGB
			}

			enabled := "✓"
			if !l.Enabled {
				enabled = "✗"
			}

			willFetch, note := willFetchVerdict(req, caps, srv, known, l)
			if note != "" {
				notes = append(notes, fmt.Sprintf("  %s / %s: %s", h.Name, label, note))
			}

			cores, atOnce := leafCPUCells(l.CPU)
			if strings.HasSuffix(cores, "*") || strings.HasSuffix(atOnce, "*") {
				overridden = true
			}
			if note := leafCapNote(l.CPU); note != "" {
				notes = append(notes, fmt.Sprintf("  %s / %s: %s", h.Name, label, note))
			}

			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\t%s\t%s\t%s\n",
				h.Name, l.Slug, l.Name, runtimeKindOf(req), l.State,
				l.QueuedWorkUnits, l.ActiveVolunteers, l.ActiveHosts,
				l.EffectiveWeight, cores, atOnce, enabled, willFetch,
			)
		}
	}
	w.Flush()

	fmt.Fprintln(out)
	fmt.Fprintln(out, "CORES is what each of the leaf's tasks is given here; AT ONCE how many of its tasks run together, and how many tasks' worth of it Lettuce buffers.")
	if overridden {
		fmt.Fprintln(out, "* set by you: `lettuce-volunteer leafs cores <slug> default` / `leafs max-running <slug> none` returns a leaf to its own figures.")
	}

	if len(ages) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "QUEUED / VOLUNTEERS / HOSTS come from the head, as of:")
		for _, a := range ages {
			fmt.Fprintln(out, a)
		}
	}

	if len(notes) > 0 {
		fmt.Fprintln(out)
		for _, n := range notes {
			fmt.Fprintln(out, n)
		}
	}
}

// leafCPUCells renders a leaf's CORES and AT ONCE cells: the range each task
// is given cores from ("2-4", "1") and how many of its tasks run at once,
// each marked * when it is the volunteer's own setting. Dashes from a daemon
// that does not report them.
func leafCPUCells(c *leafsAPICPU) (cores, atOnce string) {
	if c == nil || c.TaskCoresMin <= 0 {
		return "—", "—"
	}
	cores = strconv.Itoa(c.TaskCoresMin)
	if c.TaskCoresMax > c.TaskCoresMin {
		cores = fmt.Sprintf("%d-%d", c.TaskCoresMin, c.TaskCoresMax)
	}
	if c.CoresOverride > 0 && c.CoresOverride == c.TaskCoresMin {
		cores += "*"
	}
	atOnce = strconv.Itoa(c.RunsAtOnce)
	if c.MaxRunningOverride > 0 && c.MaxRunningOverride == c.RunsAtOnce {
		atOnce += "*"
	}
	return cores, atOnce
}

func leafCapNote(c *leafsAPICPU) string {
	if c == nil || c.MaxRunningOverride <= c.RunsAtOnce {
		return ""
	}
	limit := c.RunsAtOnceLimit
	if limit == "" {
		limit = "machine limit"
	}
	return fmt.Sprintf("You set a cap of %d, but the %s allows only %d at once.", c.MaxRunningOverride, limit, c.RunsAtOnce)
}

// staleSnapshotAfter is when a leaf snapshot is old enough to explain itself
// rather than just date itself. There is no refresh timer to compare against —
// the daemon refreshes only when it goes looking for work — so this is a
// judgement about when a reader would be misled, set well above the 5-minute
// minimum refresh interval so ordinary fetching never trips it.
const staleSnapshotAfter = 15 * time.Minute

// describeSnapshotAge renders one head's leaf-figure vintage. The age is
// unbounded by design: the refresh lives inside the fetch path, so a machine that
// is not asking for work carries the same numbers indefinitely. Saying so turns
// two wrong readings a tester reached unaided — a one-minute refresh clock, and
// the head mis-grouping hosts — into a fact the table states itself (TB-14).
func describeSnapshotAge(head string, refreshedAt, now time.Time) string {
	if refreshedAt.IsZero() {
		return fmt.Sprintf("%s — never refreshed; the daemon has not fetched head info yet", head)
	}
	age := now.Sub(refreshedAt)
	if age < 0 {
		age = 0
	}
	line := fmt.Sprintf("%s — %s (%s ago)", head, refreshedAt.Format("15:04:05"), roundAge(age))
	if age >= staleSnapshotAfter {
		// The cause is itself the answer to the question this reader is usually
		// about to ask, so it is worth the extra clause.
		line += "; this machine has not asked that head for work since, so the figures are frozen, not wrong"
	}
	return line
}

// roundAge renders a duration the way someone reading a table wants it: whole
// seconds under a minute, whole minutes under an hour, then hours and minutes.
func roundAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		h := int(d.Hours())
		m := int(d.Minutes()) - h*60
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
}

// willFetchVerdict answers, for one leaf, whether this machine will fetch it —
// and when it will not, why. The order matters: a leaf the volunteer disabled is
// reported as their own choice rather than as a capability problem, and a leaf
// paused by the failure breaker is reported as failing rather than as ineligible,
// because those call for different actions.
func willFetchVerdict(req leafRequirements, caps volunteerCaps, srv config.ServerConfig, known bool, l leafsAPILeaf) (verdict, note string) {
	if !known {
		// The daemon reported a head this config does not list (renamed or
		// detached mid-run). Say so rather than guessing at its trust settings.
		return "?", "this head is not in your config.yaml, so per-head runtime trust could not be checked"
	}
	if !l.Enabled {
		return "no", "you disabled this leaf (`lettuce-volunteer leafs enable " + l.Slug + "`)"
	}
	if !strings.EqualFold(l.State, "ACTIVE") {
		return "no", fmt.Sprintf("the head has this leaf in state %s, so it dispatches no work", l.State)
	}
	le, _ := classifyLeaf(req, caps, srv)
	if !le.eligible {
		return "no", le.reason
	}
	// The head would dispatch this leaf — but the daemon's own fetch gate may
	// still be skipping it. Quote that verdict rather than contradicting it:
	// before TB-41 this column said "yes" while the same binary's fetcher
	// looped `skipping disk-gated leaf` on the exact leaf.
	if l.DiskGate != nil && l.DiskGate.Blocked {
		return "no", "disk-gated right now by this machine's own daemon: " + l.DiskGate.Reason
	}
	if l.Deadline != nil && l.Deadline.Blocked {
		return "no", "its units " + l.Deadline.Reason + " (see the notice in `lettuce-volunteer doctor` or the app for what would help)"
	}
	if l.Failures != nil && l.Failures.Paused {
		return "paused", fmt.Sprintf("this leaf's work reached this machine and failed %d times in a row, so requests for it are paused; it retries automatically (see `lettuce-volunteer status`)",
			l.Failures.ConsecutiveFailures)
	}
	if l.Failures != nil && l.Failures.TotalFailures > 0 {
		return "yes", fmt.Sprintf("note: %d of this leaf's units have failed on this machine (see `lettuce-volunteer status`)", l.Failures.TotalFailures)
	}
	return "yes", ""
}

// serverConfigFor matches a head from the management API to its configured
// server. It keys on the gRPC address, not the display name: the name in the API
// response is the one the HEAD supplies via GetHeadInfo, which need not equal the
// local config's name for it.
func serverConfigFor(servers []config.ServerConfig, h leafsAPIHead) (config.ServerConfig, bool) {
	for _, srv := range servers {
		if h.GRPCAddress != "" && srv.GRPCAddress == h.GRPCAddress {
			return srv, true
		}
	}
	for _, srv := range servers {
		if srv.DisplayName() == h.Name {
			return srv, true
		}
	}
	return config.ServerConfig{}, false
}

// containsFold reports whether s contains val, case-insensitively.
func containsFold(s []string, val string) bool {
	for _, v := range s {
		if strings.EqualFold(v, val) {
			return true
		}
	}
	return false
}

// fetchHeadsFromAPI queries the running daemon's local management API for live
// per-head leaf state. It reads the port AND the bearer token from daemon.json and
// authenticates the request: the management API rejects unauthenticated calls with
// 401 (which is why this command previously ALWAYS showed the config-only fallback
// even while the daemon was running — TODO #21). The request targets
// 127.0.0.1:<port> so it also satisfies the management API's Host-header allowlist.
// Errors are returned verbatim so the caller can show the real reason.
func fetchHeadsFromAPI() (*leafsAPIResponse, error) {
	info, err := management.ReadDaemonInfo(cfg.DataDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w (no daemon.json)", errDaemonAbsent)
	}
	if err != nil {
		return nil, fmt.Errorf("reading daemon.json: %w", err)
	}

	url := fmt.Sprintf("http://127.0.0.1:%d/api/v1/heads", info.Port)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		// A stale daemon file can outlive its listener. Once connected,
		// however, never turn a stalled or broken reply into an offline edit.
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return nil, fmt.Errorf("%w (daemon unreachable: %w)", errDaemonAbsent, err)
		}
		return nil, fmt.Errorf("fetching the leaf list: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("management API returned status %d", resp.StatusCode)
	}

	var result leafsAPIResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

func printLeafsFromConfig() error {
	// This table is the volunteer's stored PREFERENCES, not live head state. It
	// cannot show a leaf's runtime or whether this machine would fetch it —
	// both need the daemon — so it says so rather than letting the columns it
	// does have be read as the whole answer (TB-4).
	fmt.Println("Without a running daemon this shows your saved leaf preferences only —")
	fmt.Println("not each leaf's runtime, nor whether this machine would actually fetch it.")
	fmt.Println("Start the daemon (`lettuce-volunteer start`) for that, or run `lettuce-volunteer doctor`.")
	fmt.Println()

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "SERVER\tMODE\tWEIGHT\tENABLED SLUGS\tDISABLED SLUGS\n")
	for _, srv := range cfg.Servers {
		name := srv.DisplayName()
		mode := srv.LeafPreferences.Mode
		if mode == "" {
			mode = "ALL"
		}
		weight := srv.Weight
		if weight <= 0 {
			weight = 100
		}
		enabled := "-"
		if len(srv.LeafPreferences.Enabled) > 0 {
			enabled = fmt.Sprintf("%v", srv.LeafPreferences.Enabled)
		}
		disabled := "-"
		if len(srv.LeafPreferences.Disabled) > 0 {
			disabled = fmt.Sprintf("%v", srv.LeafPreferences.Disabled)
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", name, mode, weight, enabled, disabled)
	}
	w.Flush()

	// These are the saved overrides. Only the daemon can say what the
	// machine can actually grant a task.
	hasOverrides := false
	for _, srv := range cfg.Servers {
		lp := srv.LeafPreferences
		for _, slug := range savedLeafSlugs(lp.Weights, lp.Cores, lp.MaxRunning) {
			if !hasOverrides {
				fmt.Fprintln(w, "\nSaved leaf settings for the next start (- means unset):")
				fmt.Fprintln(w, "SERVER\tSLUG\tWEIGHT\tCORES\tAT ONCE")
				hasOverrides = true
			}
			cell := func(settings map[string]int) string {
				if n, ok := settings[slug]; ok {
					return strconv.Itoa(n)
				}
				return "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", srv.DisplayName(), slug, cell(lp.Weights), cell(lp.Cores), cell(lp.MaxRunning))
		}
	}
	return w.Flush()
}

func savedLeafSlugs(settings ...map[string]int) []string {
	slugs := make(map[string]int)
	for _, m := range settings {
		maps.Copy(slugs, m)
	}
	return slices.Sorted(maps.Keys(slugs))
}

// --- leafs enable ---

func newLeafsEnableCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "enable <slug>",
		Short: "Enable a leaf on a server",
		Args:  cobra.ExactArgs(1),
		RunE:  runLeafsEnable,
	}
	cmd.Flags().String("server", "", "server name (applies to all if omitted)")
	return cmd
}

func runLeafsEnable(cmd *cobra.Command, args []string) error {
	slug := args[0]
	serverFilter, _ := cmd.Flags().GetString("server")

	modified := false
	for i := range cfg.Servers {
		name := cfg.Servers[i].DisplayName()
		if serverFilter != "" && name != serverFilter {
			continue
		}

		lp := &cfg.Servers[i].LeafPreferences
		mode := lp.Mode
		if mode == "" {
			mode = "ALL"
		}

		switch mode {
		case "ALL":
			// Switch to BLOCKLIST and ensure slug is not in Disabled.
			lp.Mode = "BLOCKLIST"
			lp.Disabled = removeFromSlice(lp.Disabled, slug)
		case "BLOCKLIST":
			lp.Disabled = removeFromSlice(lp.Disabled, slug)
		case "SPECIFIC":
			if !contains(lp.Enabled, slug) {
				lp.Enabled = append(lp.Enabled, slug)
			}
		}
		modified = true
		fmt.Printf("Enabled leaf %q on server %q (mode: %s)\n", slug, name, lp.Mode)
	}

	if !modified {
		return fmt.Errorf("no matching server found")
	}

	if err := cfg.Save(cfgPath); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}
	return nil
}

// --- leafs disable ---

func newLeafsDisableCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "disable <slug>",
		Short: "Disable a leaf on a server",
		Args:  cobra.ExactArgs(1),
		RunE:  runLeafsDisable,
	}
	cmd.Flags().String("server", "", "server name (applies to all if omitted)")
	return cmd
}

func runLeafsDisable(cmd *cobra.Command, args []string) error {
	slug := args[0]
	serverFilter, _ := cmd.Flags().GetString("server")

	modified := false
	for i := range cfg.Servers {
		name := cfg.Servers[i].DisplayName()
		if serverFilter != "" && name != serverFilter {
			continue
		}

		lp := &cfg.Servers[i].LeafPreferences
		mode := lp.Mode
		if mode == "" {
			mode = "ALL"
		}

		switch mode {
		case "ALL":
			lp.Mode = "BLOCKLIST"
			if !contains(lp.Disabled, slug) {
				lp.Disabled = append(lp.Disabled, slug)
			}
		case "BLOCKLIST":
			if !contains(lp.Disabled, slug) {
				lp.Disabled = append(lp.Disabled, slug)
			}
		case "SPECIFIC":
			lp.Enabled = removeFromSlice(lp.Enabled, slug)
		}
		modified = true
		fmt.Printf("Disabled leaf %q on server %q (mode: %s)\n", slug, name, lp.Mode)
		// An empty SPECIFIC list is the legitimate "none of this head's
		// leaves" state (TB-65); say so, since the server stays attached
		// and simply asks for nothing.
		if lp.Mode == "SPECIFIC" && len(lp.Enabled) == 0 {
			fmt.Printf("No leaves remain enabled on server %q; it stays attached and is asked for no work until you enable one.\n", name)
		}
	}

	if !modified {
		return fmt.Errorf("no matching server found")
	}

	if err := cfg.Save(cfgPath); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}
	return nil
}

// --- leafs weight ---

func newLeafsWeightCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "weight <slug> <weight>",
		Short: "Set a leaf's share of its head's compute time on this machine",
		Long: `Set a custom weight for a leaf.

Within a head, the leafs share the head's part of this machine's compute
time by weight: a leaf at 200 gets about twice the compute time of one at 100,
however long each leaf's units run. A leaf with no weight set uses the head's
default for it (usually 100). Weights steer only which leaf is asked for work:
they cannot make this machine run a leaf it is not eligible for, such as one
that needs more memory than the limit allows. ` + "`lettuce-volunteer leafs reset`" + `
clears the weights.

The change is saved to config.yaml and takes effect on the next daemon start.`,
		Args: cobra.ExactArgs(2),
		RunE:  runLeafsWeight,
	}
	cmd.Flags().String("server", "", "server name (applies to all if omitted)")
	return cmd
}

func runLeafsWeight(cmd *cobra.Command, args []string) error {
	slug := args[0]
	weight, err := strconv.Atoi(args[1])
	if err != nil || weight <= 0 {
		return fmt.Errorf("weight must be a positive integer, got %q", args[1])
	}
	serverFilter, _ := cmd.Flags().GetString("server")

	modified := false
	for i := range cfg.Servers {
		name := cfg.Servers[i].DisplayName()
		if serverFilter != "" && name != serverFilter {
			continue
		}

		lp := &cfg.Servers[i].LeafPreferences
		if lp.Weights == nil {
			lp.Weights = make(map[string]int)
		}
		// An absent key reads as Go's zero value, but an unweighted leaf is not
		// weighted 0 — the daemon selects it at the default 100. Printing the
		// raw map value made a first-time `leafs weight` claim the leaf had
		// previously been ignored (TB-9); normalize the way `heads list` does.
		oldWeight := lp.Weights[slug]
		if oldWeight <= 0 {
			oldWeight = 100
		}
		lp.Weights[slug] = weight
		modified = true
		fmt.Printf("Set weight for leaf %q on server %q: %d → %d\n", slug, name, oldWeight, weight)
	}

	if !modified {
		return fmt.Errorf("no matching server found")
	}

	if err := cfg.Save(cfgPath); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}
	return nil
}

// --- leafs reset ---

func newLeafsResetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Reset leaf preferences to researcher defaults",
		RunE:  runLeafsReset,
	}
	cmd.Flags().String("server", "", "server name (applies to all if omitted)")
	return cmd
}

func runLeafsReset(cmd *cobra.Command, args []string) error {
	serverFilter, _ := cmd.Flags().GetString("server")

	modified := false
	for i := range cfg.Servers {
		name := cfg.Servers[i].DisplayName()
		if serverFilter != "" && name != serverFilter {
			continue
		}

		cfg.Servers[i].LeafPreferences = config.LeafPreferences{Mode: "ALL"}
		modified = true
		fmt.Printf("Reset leaf preferences for server %q to ALL (researcher defaults)\n", name)
	}

	if !modified {
		return fmt.Errorf("no matching server found")
	}

	if err := cfg.Save(cfgPath); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}
	return nil
}

// --- helpers ---

func removeFromSlice(s []string, val string) []string {
	var result []string
	for _, v := range s {
		if v != val {
			result = append(result, v)
		}
	}
	return result
}

func contains(s []string, val string) bool {
	for _, v := range s {
		if v == val {
			return true
		}
	}
	return false
}
