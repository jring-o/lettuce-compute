import { useCallback, useEffect, useState } from "react";
import {
  useHeads,
  useWriteLeafPreferences,
  useWriteHeadTrust,
  useRaiseDiskAllowance,
  useRaiseMemoryAllowance,
  useDebouncedHeadWeight,
  useDebouncedLeafWeight,
  useWriteLeafCPUOverride,
} from "@/hooks/use-heads";
import { useClient } from "@/hooks/use-api";
import { useContainerRuntime } from "@/hooks/use-container-runtime";
import { useSystemMetrics } from "@/hooks/use-metrics";
import { memoryAllowanceCeilingMb } from "@/lib/resource-limits";
import { HeadSection } from "@/components/heads/head-section";
import { RunPreviewCard } from "@/components/run-preview-card";
import { RestartRunningTasksNote } from "@/components/restart-running-tasks-note";
import { clearTaskRestarts, useTaskRestarts } from "@/hooks/use-task-restarts";
import { AddServerDialog } from "@/components/heads/add-server-dialog";
import { markRestartRequired } from "@/hooks/use-restart-required";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { ApiError, type HeadInfo } from "@/api/client";

function SkeletonCard() {
  return (
    <Card>
      <CardContent className="p-4 space-y-3">
        <div className="h-4 w-2/3 animate-pulse rounded bg-muted" />
        <div className="h-3 w-1/2 animate-pulse rounded bg-muted" />
        <div className="h-8 w-full animate-pulse rounded bg-muted" />
      </CardContent>
    </Card>
  );
}

export function ProjectsPage() {
  const { heads, machine, trustByHead, isLoading, error, refetch, setHeads, setTrustByHead } =
    useHeads();
  const { write: writeLeafPrefs } = useWriteLeafPreferences();
  const { write: writeHeadTrust } = useWriteHeadTrust();
  const { raise: raiseDiskAllowance } = useRaiseDiskAllowance();
  const { raise: raiseMemoryAllowance } = useRaiseMemoryAllowance();
  const { write: writeHeadWeight } = useDebouncedHeadWeight();
  const { write: writeLeafWeight } = useDebouncedLeafWeight();
  const { write: writeLeafCPUOverride } = useWriteLeafCPUOverride();
  const { client } = useClient();
  const { status: containerStatus } = useContainerRuntime();
  // The Memory slider's ceiling (90 % of this machine's RAM), so a leaf card
  // offers to raise the allowance only to a stop the slider can reach; null
  // until the host has been measured.
  const { system } = useSystemMetrics(30000);
  const memoryCeilingMb =
    system && system.memory_total_mb > 0 ? memoryAllowanceCeilingMb(system.memory_total_mb) : null;
  const [toast, setToast] = useState<string | null>(null);
  const [toastType, setToastType] = useState<"error" | "warning">("error");
  const [addDialogOpen, setAddDialogOpen] = useState(false);
  // Both settings refresh the preview, but only a core change can affect a running task.
  const [cpuSettingsSaved, setCpuSettingsSaved] = useState(0);
  const { tasks, coresSaved, dismiss } = useTaskRestarts("projects");

  useEffect(() => {
    if (toast) {
      const id = setTimeout(() => setToast(null), 3000);
      return () => clearTimeout(id);
    }
  }, [toast]);

  // Detach by gRPC address: the daemon matches `server_name` against the
  // config alias, which is not the display name the heads response carries.
  const handleDetach = useCallback(
    async (head: HeadInfo) => {
      if (!client) return;
      try {
        await client.detachHead({ server_address: head.grpc_address });
        refetch();
      } catch (err) {
        setToastType("error");
        setToast(err instanceof ApiError ? err.message : "Failed to detach server");
      }
    },
    [client, refetch]
  );

  const handleLeafToggle = useCallback(
    (head: HeadInfo, leafSlug: string, enabled: boolean) => {
      // Warn if enabling a container leaf without a running container runtime
      if (enabled) {
        const leaf = head.leafs.find((l) => l.slug === leafSlug);
        if (leaf?.execution_spec?.image && containerStatus?.status !== "running") {
          setToastType("warning");
          setToast("This leaf requires a container runtime. Go to Settings to set up Podman.");
        }
      }

      // Update local state immediately — UI is source of truth
      setHeads((prev) =>
        prev.map((h) =>
          h.grpc_address === head.grpc_address
            ? { ...h, leafs: h.leafs.map((l) => l.slug === leafSlug ? { ...l, enabled } : l) }
            : h
        )
      );

      // Write to config immediately (no debounce for discrete actions)
      const enabledSlugs = head.leafs
        .filter((l) => (l.slug === leafSlug ? enabled : l.enabled))
        .map((l) => l.slug);

      // No box checked is SPECIFIC with an empty list — "stay attached, take
      // none of this head's work" — which the daemon accepts and reads as
      // nothing, never as all (TB-65).
      const prefs = enabledSlugs.length === head.leafs.length
        ? { mode: "ALL" as const }
        : { mode: "SPECIFIC" as const, enabled: enabledSlugs };

      writeLeafPrefs(head, prefs).catch((err: unknown) => {
        // Roll back on failure
        setHeads((prev) =>
          prev.map((h) =>
            h.grpc_address === head.grpc_address
              ? { ...h, leafs: h.leafs.map((l) => l.slug === leafSlug ? { ...l, enabled: !enabled } : l) }
              : h
          )
        );
        setToastType("error");
        // The daemon's own reason (its validation text, a connection error),
        // not a fixed string that hid it (TB-65).
        setToast(
          err instanceof Error
            ? `Failed to save leaf preference: ${err.message}`
            : "Failed to save leaf preference"
        );
      });
    },
    [setHeads, writeLeafPrefs, containerStatus]
  );

  const handleLeafWeightChange = useCallback(
    (head: HeadInfo, leafSlug: string, weight: number) => {
      // Update local state immediately
      setHeads((prev) =>
        prev.map((h) =>
          h.grpc_address === head.grpc_address
            ? { ...h, leafs: h.leafs.map((l) => l.slug === leafSlug ? { ...l, effective_weight: weight } : l) }
            : h
        )
      );

      // Debounced write for continuous slider input: this leaf's weight only.
      writeLeafWeight(head, leafSlug, weight);
    },
    [setHeads, writeLeafWeight]
  );

  // A leaf's cores or running-task cap: saved, then the heads re-read so the
  // card shows what the daemon makes of it (a figure kept inside the leaf's
  // range, how many now run at once).
  const handleLeafCPUOverride = useCallback(
    async (head: HeadInfo, leafSlug: string, key: "cores" | "max_running", value: number | null) => {
      await writeLeafCPUOverride(head, leafSlug, key, value);
      refetch();
      setCpuSettingsSaved((n) => n + 1);
      const leaf = head.leafs.find((l) => l.slug === leafSlug);
      if (key === "cores" && leaf) void coresSaved(leaf.id);
      else clearTaskRestarts();
    },
    [writeLeafCPUOverride, refetch, coresSaved]
  );

  // Every leaf on, no leaf weights and no CPU overrides: the head's defaults,
  // as `leafs reset` does. The empty maps are what clear the saved ones — a
  // body without a key keeps it. The head publishes each leaf's default
  // weight, so the page shows what the daemon reads back rather than
  // assuming 100.
  const handleResetDefaults = useCallback(
    (head: HeadInfo) => {
      writeLeafPrefs(head, { mode: "ALL", weights: {}, cores: {}, max_running: {} })
        .then(() => {
          clearTaskRestarts();
          refetch();
        })
        .catch((err: unknown) => {
          setToastType("error");
          setToast(
            err instanceof Error
              ? `Failed to reset leaf preferences: ${err.message}`
              : "Failed to reset leaf preferences"
          );
        });
    },
    [writeLeafPrefs, refetch]
  );

  // `useWriteHeadTrust` records the pending restart itself (trust is read
  // when the daemon starts); this page only mirrors the saved list locally.
  const handleTrustChange = useCallback(
    async (head: HeadInfo, trustedRuntimes: string[]) => {
      await writeHeadTrust(head, trustedRuntimes);
      setTrustByHead((prev) => ({ ...prev, [head.grpc_address]: trustedRuntimes }));
    },
    [writeHeadTrust, setTrustByHead]
  );

  // Re-read the heads so a cleared disk gate shows straight away; the hook
  // records a restart when the daemon asks for one.
  const handleRaiseDisk = useCallback(
    async (gb: number) => {
      await raiseDiskAllowance(gb);
      refetch();
    },
    [raiseDiskAllowance, refetch]
  );

  // Same for memory: the card's shortfall clears on the re-read (the hook
  // records the restart the heads need to learn the new figure).
  const handleRaiseMemory = useCallback(
    async (mb: number) => {
      await raiseMemoryAllowance(mb);
      refetch();
    },
    [raiseMemoryAllowance, refetch]
  );

  /**
   * The daemon connects to its heads when it starts, so a newly attached
   * head sends no work until the next restart.
   */
  const handleServerAdded = useCallback(
    (headName: string) => {
      refetch();
      markRestartRequired(
        `${headName} is attached. Lettuce starts fetching work from it the next time it starts.`
      );
    },
    [refetch]
  );

  const showHeadWeight = heads.length >= 2;

  return (
    <div className="p-6 space-y-4 max-w-3xl mx-auto">
      {/* Toast */}
      {toast && (
        <div
          className={
            toastType === "warning"
              ? "fixed top-4 right-4 z-50 rounded-md px-4 py-2 text-sm font-medium shadow-lg bg-yellow-100 text-yellow-800 border border-yellow-300"
              : "fixed top-4 right-4 z-50 rounded-md px-4 py-2 text-sm font-medium shadow-lg bg-destructive text-destructive-foreground"
          }
        >
          {toast}
        </div>
      )}

      {/* Loading state */}
      {isLoading && heads.length === 0 && (
        <div className="space-y-4">
          <SkeletonCard />
          <SkeletonCard />
        </div>
      )}

      {/* Empty state */}
      {!isLoading && heads.length === 0 && (
        <p className="text-sm text-muted-foreground py-8 text-center">
          No servers connected. Add a server to start contributing.
        </p>
      )}

      {/* Error state */}
      {error && (
        <p className="text-sm text-destructive py-4 text-center">
          Failed to load servers: {error.message}
        </p>
      )}

      {/* What runs together under the current settings */}
      {heads.length > 0 && <RunPreviewCard refreshKey={cpuSettingsSaved} page="projects" />}
      {tasks.length > 0 && <RestartRunningTasksNote tasks={tasks} onDone={dismiss} />}

      {/* Head sections */}
      {heads.map((head) => (
        <HeadSection
          key={head.grpc_address}
          head={head}
          showHeadWeight={showHeadWeight}
          containerStatus={containerStatus}
          machine={machine}
          trustedRuntimes={trustByHead[head.grpc_address] ?? null}
          onHeadWeightChange={(weight) => {
            setHeads((prev) =>
              prev.map((h) => h.grpc_address === head.grpc_address ? { ...h, weight } : h)
            );
            writeHeadWeight(head, weight);
          }}
          onLeafToggle={(slug, enabled) =>
            handleLeafToggle(head, slug, enabled)
          }
          onLeafWeightChange={(slug, weight) =>
            handleLeafWeightChange(head, slug, weight)
          }
          onLeafCoresChange={(slug, cores) => handleLeafCPUOverride(head, slug, "cores", cores)}
          onLeafMaxRunningChange={(slug, count) =>
            handleLeafCPUOverride(head, slug, "max_running", count)
          }
          onResetDefaults={() => handleResetDefaults(head)}
          onDetach={() => handleDetach(head)}
          onTrustChange={(runtimes) => handleTrustChange(head, runtimes)}
          onRaiseDisk={handleRaiseDisk}
          onRaiseMemory={handleRaiseMemory}
          memoryCeilingMb={memoryCeilingMb}
        />
      ))}

      {/* Add Server button */}
      <Button
        variant="outline"
        className="w-full"
        onClick={() => setAddDialogOpen(true)}
      >
        + Add Server
      </Button>

      <AddServerDialog
        open={addDialogOpen}
        onOpenChange={setAddDialogOpen}
        onServerAdded={handleServerAdded}
        machine={machine}
      />
    </div>
  );
}
