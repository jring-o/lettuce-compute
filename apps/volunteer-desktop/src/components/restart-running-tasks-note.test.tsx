import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { RestartRunningTasksNote } from "./restart-running-tasks-note";
import { makeTask } from "./tasks/test-helpers";

const restartTask = vi.fn(() => Promise.resolve());
vi.mock("@/hooks/use-api", () => ({
  useClient: () => ({ client: { restartTask }, error: null }),
}));

const tasks = [
  makeTask({ work_unit_id: "wu-1", leaf_name: "Alpha", progress_pct: 95 }),
  makeTask({ work_unit_id: "wu-2", leaf_name: "Alpha", progress_pct: 2 }),
];

describe("RestartRunningTasksNote", () => {
  beforeEach(() => vi.clearAllMocks());

  it("lists progress and restarts only the tasks the volunteer selects", async () => {
    const user = userEvent.setup();
    const onDone = vi.fn();
    render(<RestartRunningTasksNote tasks={tasks} onDone={onDone} />);
    expect(screen.getByText(/applies to tasks started from now on/)).toBeInTheDocument();
    expect(screen.getByText(/The 2 running tasks keep the cores and settings they started with/)).toBeInTheDocument();
    await user.click(screen.getByText("Restart them with the new settings…"));
    expect(screen.getByText("Choose tasks to restart")).toBeInTheDocument();
    expect(screen.getByText(/lost unless its leaf saves checkpoints/)).toBeInTheDocument();
    const nearDone = screen.getByRole("checkbox", { name: /wu-1.*95%/ });
    const justStarted = screen.getByRole("checkbox", { name: /wu-2.*2%/ });
    await user.click(nearDone);
    await user.click(justStarted);
    expect(screen.getByRole("button", { name: "Restart" })).toBeDisabled();
    await user.click(justStarted);
    await user.click(screen.getByRole("button", { name: "Restart" }));
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(["wu-2"]));
    expect(restartTask).toHaveBeenCalledTimes(1);
    expect(restartTask).toHaveBeenCalledWith("wu-2");
  });

  it("does not restart a task that finished while the dialog was open", async () => {
    const user = userEvent.setup();
    const onDone = vi.fn();
    const { rerender } = render(<RestartRunningTasksNote tasks={tasks} onDone={onDone} />);
    await user.click(screen.getByText("Restart them with the new settings…"));
    rerender(<RestartRunningTasksNote tasks={[tasks[0]]} onDone={onDone} />);
    await user.click(screen.getByRole("button", { name: "Restart" }));
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(["wu-1"]));
    expect(restartTask).toHaveBeenCalledTimes(1);
  });

  it("keeps a failed restart available for retry", async () => {
    const user = userEvent.setup();
    const onDone = vi.fn();
    restartTask.mockRejectedValueOnce(new Error("busy"));
    render(<RestartRunningTasksNote tasks={tasks} onDone={onDone} />);
    await user.click(screen.getByText("Restart them with the new settings…"));
    await user.click(screen.getByRole("button", { name: "Restart" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Could not restart 1 of 2");
    expect(onDone).toHaveBeenCalledWith(["wu-2"]);
    expect(screen.getByText("Restart them with the new settings…")).toBeEnabled();
  });

  it("shows nothing without a candidate", () => {
    const { container } = render(<RestartRunningTasksNote tasks={[]} onDone={vi.fn()} />);
    expect(container.firstChild).toBeNull();
  });
});
