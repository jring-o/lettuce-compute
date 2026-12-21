import { useState } from "react";
import { useClient } from "@/hooks/use-api";
import type { ActiveTaskInfo } from "@/api/client";
import { formatDuration } from "@/lib/utils";
import { ConfirmDialog } from "@/components/ui/confirm-dialog";
import { RESTART_TASK_DESCRIPTION } from "@/components/tasks/task-context-menu";

/** Only offer the runs captured when the volunteer changed the core setting. */
export function RestartRunningTasksNote({ tasks, onDone }: {
  tasks: ActiveTaskInfo[];
  onDone: (ids: string[]) => void;
}) {
  const { client } = useClient();
  const [selected, setSelected] = useState<string[] | null>(null);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState<string | null>(null);
  const chosen = tasks.filter((task) => selected?.includes(task.work_unit_id));

  if (!tasks.length) return null;

  const restart = async () => {
    if (!client || busy || !chosen.length) return;
    setSelected(null);
    setBusy(true);
    const restarted: string[] = [];
    for (const task of chosen) {
      try {
        await client.restartTask(task.work_unit_id);
        restarted.push(task.work_unit_id);
      } catch {
        // Leave a refused task available to retry while it still runs.
      }
    }
    const failed = chosen.length - restarted.length;
    setMessage(failed ? `Could not restart ${failed} of ${chosen.length}. Try again in a moment.` : null);
    setBusy(false);
    onDone(restarted);
  };

  return (
    <div className="rounded-md border border-amber-300 bg-amber-50 px-3 py-2 text-xs text-amber-900 dark:border-amber-800 dark:bg-amber-950 dark:text-amber-200 space-y-1" data-testid="restart-running-note">
      <p>
        This applies to tasks started from now on.{" "}
        {tasks.length === 1
          ? "The running task keeps the cores and settings it started with until it finishes."
          : `The ${tasks.length} running tasks keep the cores and settings they started with until they finish.`}
      </p>
      {message && <p role="alert">{message}</p>}
      <button
        disabled={!client || busy}
        onClick={() => setSelected(tasks.map((t) => t.work_unit_id))}
        className="text-blue-600 hover:underline"
      >
        {busy ? "Restarting…" : tasks.length === 1 ? "Restart it with the new settings…" : "Restart them with the new settings…"}
      </button>
      <ConfirmDialog
        open={selected !== null}
        onOpenChange={(open) => { if (!open) setSelected(null); }}
        title={tasks.length === 1 ? "Restart the running task?" : "Choose tasks to restart"}
        description={RESTART_TASK_DESCRIPTION}
        confirmLabel="Restart"
        confirmDisabled={!client || !chosen.length || busy}
        onConfirm={() => void restart()}
      >
        <div className="max-h-[35vh] overflow-y-auto space-y-2 text-sm">
          {tasks.map((t) => (
            <label key={t.work_unit_id} className="flex items-start gap-2 p-1">
              <input
                type="checkbox"
                checked={selected?.includes(t.work_unit_id) ?? false}
                onChange={(e) => setSelected(e.target.checked
                  ? [...(selected ?? []), t.work_unit_id]
                  : (selected ?? []).filter((id) => id !== t.work_unit_id))}
              />
              <span className="break-words">
                {t.leaf_name} · {t.work_unit_id.slice(0, 8)} · {t.progress_pct}%
                <span className="block text-xs text-muted-foreground">
                  {formatDuration(t.elapsed_seconds)} elapsed · {t.deadline_seconds === 0
                    ? "No deadline"
                    : t.deadline_seconds < 0
                      ? "Past deadline"
                      : `Deadline in ${formatDuration(t.deadline_seconds)}`}
                </span>
              </span>
            </label>
          ))}
        </div>
      </ConfirmDialog>
    </div>
  );
}
