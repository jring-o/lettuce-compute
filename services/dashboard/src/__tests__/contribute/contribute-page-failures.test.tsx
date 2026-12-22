import { act, render, screen, fireEvent, waitFor } from "@testing-library/react";
import { PoolManager } from "@/lib/volunteer/pool-manager";

// Exercises the page's wiring of work unit failures into the activity log. The
// pool is mocked; the reasons it reports are pinned by the volunteer library's
// own tests.

jest.mock("@/lib/volunteer/register-flow", () => ({
  registerWithPow: jest.fn(() => ({
    promise: Promise.resolve({ volunteer_id: "vol-1", registered_at: "2026-07-09T00:00:00Z" }),
    cancel: jest.fn(),
  })),
}));

jest.mock("@/lib/volunteer/identity", () => ({
  getOrCreateIdentity: jest.fn().mockResolvedValue({
    publicKey: new Uint8Array(32),
    privateKey: {},
    publicKeyBase64url: "mock-pub-key",
    fingerprint: "ab:cd:ef:12:34",
  }),
  createNewIdentity: jest.fn(),
  deleteIdentity: jest.fn(),
}));

jest.mock("@/lib/volunteer/pool-manager", () => ({
  PoolManager: jest.fn(() => ({
    start: jest.fn().mockResolvedValue(undefined),
    stop: jest.fn().mockResolvedValue(undefined),
    setWorkerCount: jest.fn(),
  })),
}));

jest.mock("@/lib/volunteer/webgpu-dispatch", () => ({
  isWebGPUAvailable: jest.fn().mockResolvedValue(false),
}));

global.fetch = jest.fn().mockResolvedValue({
  ok: true,
  json: () =>
    Promise.resolve({
      name: "Test Head",
      leafs: [
        {
          id: "leaf-1",
          name: "Leaf One",
          description: "",
          state: "ACTIVE",
          queued_work_units: 3,
          execution_spec: { binaries: { wasm: "https://example.test/a.wasm" } },
        },
      ],
    }),
});

import { ContributePage } from "@/components/contribute/contribute-page";

describe("ContributePage work unit failures", () => {
  beforeEach(() => {
    jest.clearAllMocks();
    Object.defineProperty(navigator, "hardwareConcurrency", { value: 8, configurable: true });
  });

  it("shows the reason a work unit failed in the activity log", async () => {
    render(<ContributePage />);
    fireEvent.click(await screen.findByRole("switch", { name: "Enable Leaf One" }));
    const start = screen.getByRole("button", { name: "Start Contributing" });
    await waitFor(() => expect(start).toBeEnabled());
    fireEvent.click(start);
    await screen.findByRole("button", { name: "Stop Contributing" });

    const options = (PoolManager as unknown as jest.Mock).mock.calls[0][0] as {
      onWorkUnitFailed?: (workUnitId: string, message: string) => void;
    };
    expect(options.onWorkUnitFailed).toBeDefined();
    const reason =
      "Result not submitted: the request would be 11,185,090 bytes, " +
      "over the head's 10,485,760-byte request limit";
    act(() => options.onWorkUnitFailed!("0123abcd-0000-4000-8000-000000000001", reason));

    expect(screen.getByText(`Work unit 0123abcd failed. ${reason}`)).toBeInTheDocument();
  });
});
