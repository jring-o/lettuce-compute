import { useCallback, useEffect, useSyncExternalStore } from "react";
import type { ActiveTaskInfo } from "@/api/client";
import { useClient } from "./use-api";
import { useDaemonStatus } from "./use-daemon-status";

type Page = "projects" | "settings";
type Offer = {
  revision: number;
  page: Page;
  tasks: Map<string, ActiveTaskInfo>;
};

// Keep the latest change across tab switches. Never persist an invitation
// to discard work across app launches.
let pending: Offer | null = null;
let revision = 0;
const listeners = new Set<() => void>();

function publish(next: Offer | null) {
  pending = next;
  for (const listener of listeners) listener();
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

function read() {
  return pending;
}

/** Also invalidate a response still on its way from the daemon. */
export function clearTaskRestarts() {
  revision++;
  publish(null);
}

function sameRun(offer: Offer, task: ActiveTaskInfo) {
  const saved = offer.tasks.get(task.work_unit_id);
  return saved && saved.leaf_id === task.leaf_id && saved.head_name === task.head_name
    && saved.process_id === task.process_id && saved.cpu_cores === task.cpu_cores
    && task.elapsed_seconds >= saved.elapsed_seconds;
}

export function useTaskRestarts(page: Page) {
  const { client } = useClient();
  const { status, error } = useDaemonStatus(5000);
  const offer = useSyncExternalStore(subscribe, read);

  // The save handler closes over the snapshot from before the write. Do
  // not add new tasks from subsequent polls, even if their leaf matches.
  const coresSaved = useCallback(async (leafId?: string) => {
    clearTaskRestarts();
    const change = revision;
    const candidates = status?.active_tasks.filter((task) =>
      task.leaf_id && (leafId === undefined || task.leaf_id === leafId));
    if (!client || error || !candidates?.length) return;
    try {
      // The daemon accounts for overrides, the host limit and VM clipping.
      // Inside the resulting range a restart could give the very same grant.
      const { heads } = await client.headsAndMachine();
      if (revision !== change) return;
      const ranges = new Map(heads.flatMap((h) => h.leafs.map((l) => [l.id, l.cpu] as const)));
      const tasks = new Map<string, ActiveTaskInfo>();
      for (const task of candidates) {
        const cpu = task.leaf_id && ranges.get(task.leaf_id);
        if (cpu && task.cpu_cores !== undefined &&
          (task.cpu_cores < cpu.task_cores_min || task.cpu_cores > cpu.task_cores_max)) {
          tasks.set(task.work_unit_id, task);
        }
      }
      if (tasks.size) publish({ revision: change, page, tasks });
    } catch {
      // The save succeeded, but without fresh grants we cannot recommend a restart.
    }
  }, [client, error, page, status]);

  useEffect(() => {
    if (!offer || !status || error || pending !== offer) return;
    const active = status.active_tasks.filter((task) => sameRun(offer, task));
    if (active.length !== offer.tasks.size) {
      publish(active.length ? { ...offer, tasks: new Map(active.map((t) => [t.work_unit_id, t])) } : null);
    }
  }, [offer, status, error]);

  const tasks = offer?.page === page && status && !error
    ? status.active_tasks.filter((task) => sameRun(offer, task))
    : [];
  const dismiss = (ids: string[]) => {
    if (!pending || pending.revision !== offer?.revision) return;
    const remaining = new Map(pending.tasks);
    for (const id of ids) remaining.delete(id);
    publish(remaining.size ? { ...pending, tasks: remaining } : null);
  };
  return { tasks, coresSaved, dismiss };
}
