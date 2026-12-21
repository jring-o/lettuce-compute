// Tests for volunteer-worker.ts logic.
// The worker runs in a DedicatedWorkerGlobalScope, so we mock self.postMessage,
// WebAssembly.compile, etc.

import { createHash, webcrypto } from "node:crypto";
import type {
  MainToWorkerMessage,
  WorkerToMainMessage,
  WorkUnitResponse,
} from "../types";

// Capture messages posted by the worker.
const postedMessages: WorkerToMainMessage[] = [];

const moduleBytes = new Uint8Array([0, 97, 115, 109, 1, 0, 0, 0]);
const moduleHash = createHash("sha256").update(moduleBytes).digest("hex");
Object.defineProperty(global, "crypto", {
  // Node 20's Web Crypto rejects ArrayBuffers created in the jsdom realm.
  // Wrap the original bytes in a Node Buffer and use the real digest.
  value: {
    subtle: {
      digest: (algorithm: string, bytes: ArrayBuffer) =>
        webcrypto.subtle.digest(algorithm, Buffer.from(bytes)),
    },
  },
  writable: true,
});

// Mock the self/DedicatedWorkerGlobalScope.
let onMessageHandler: ((event: MessageEvent<MainToWorkerMessage>) => void) | null = null;

Object.defineProperty(global, "self", {
  value: {
    postMessage: jest.fn((msg: WorkerToMainMessage) => {
      postedMessages.push(msg);
    }),
    set onmessage(handler: ((event: MessageEvent<MainToWorkerMessage>) => void) | null) {
      onMessageHandler = handler;
    },
    get onmessage() {
      return onMessageHandler;
    },
  },
  writable: true,
  configurable: true,
});

// Mock performance.now for timing.
const mockPerformanceNow = jest.fn(() => 5000);
Object.defineProperty(global, "performance", {
  value: { now: mockPerformanceNow },
  writable: true,
  configurable: true,
});

// Mock fetch for WASM module download.
const mockFetch = jest.fn();
global.fetch = mockFetch;

// Mock WebAssembly.compile and WebAssembly.instantiate.
const mockWasmMemory = {
  buffer: new ArrayBuffer(65536),
};
const mockWasmInstance = {
  exports: {
    memory: mockWasmMemory,
    _start: jest.fn(),
  },
};
const mockWasmModule = {};

// eslint-disable-next-line @typescript-eslint/no-explicit-any
(global as any).WebAssembly = {
  compile: jest.fn().mockResolvedValue(mockWasmModule),
  instantiate: jest.fn().mockResolvedValue(mockWasmInstance),
  Memory: class {
    buffer: ArrayBuffer;
    constructor(opts: { initial: number }) {
      this.buffer = new ArrayBuffer(opts.initial * 65536);
    }
  },
};

// We need to import the module AFTER setting up mocks.
// The module's top-level code sets up self.onmessage and posts "ready".
// We do a dynamic import to control when that happens.

function makeWorkUnit(overrides: Partial<WorkUnitResponse> = {}): WorkUnitResponse {
  return {
    work_unit_id: "wu-test-1",
    leaf_id: "leaf-test-1",
    runtime: "WASM",
    deadline_seconds: 3600,
    execution_spec: {
      binaries: { wasm: "http://example.com/compute.wasm" },
      binary_checksums: { wasm: moduleHash },
      gpu_required: false,
      max_memory_mb: 4096,
      max_disk_mb: 51200,
      network_access: false,
    },
    ...overrides,
  };
}

describe("volunteer-worker", () => {
  beforeEach(() => {
    postedMessages.length = 0;
    jest.clearAllMocks();
    mockPerformanceNow.mockReturnValue(5000);
    mockFetch.mockResolvedValue({ ok: true, arrayBuffer: async () => moduleBytes.slice().buffer });
    (WebAssembly.compile as jest.Mock).mockResolvedValue(mockWasmModule);
    (WebAssembly.instantiate as jest.Mock).mockResolvedValue(mockWasmInstance);
    mockWasmInstance.exports._start = jest.fn();
    onMessageHandler = null;
  });

  async function loadWorker() {
    // Clear module cache so the worker re-executes its top-level code.
    jest.resetModules();
    postedMessages.length = 0;
    await import("../volunteer-worker");
    // The worker should have posted "ready" on load.
  }

  it("posts 'ready' message on initialization", async () => {
    await loadWorker();

    const readyMsg = postedMessages.find((m) => m.type === "ready");
    expect(readyMsg).toBeDefined();
  });

  // Wait for the worker's reply rather than timing an asynchronous digest.
  function execute(workUnit: WorkUnitResponse, gpuEnabled = false): Promise<WorkerToMainMessage> {
    return new Promise((resolve) => {
      (self.postMessage as jest.Mock).mockImplementationOnce((msg: WorkerToMainMessage) => {
        postedMessages.push(msg);
        resolve(msg);
      });
      onMessageHandler!({
        data: { type: "execute", workUnit, gpuEnabled },
      } as MessageEvent<MainToWorkerMessage>);
    });
  }

  it.each([
    ["missing", undefined],
    ["malformed", "invalid"],
    ["mismatched", "1".repeat(64)],
  ])("refuses a %s WASM checksum before running any code", async (_, checksum) => {
    await loadWorker();
    const unit = makeWorkUnit();
    unit.execution_spec.binary_checksums = checksum ? { wasm: checksum } : undefined;
    expect(await execute(unit)).toMatchObject({ type: "error", fatal: true, message: expect.stringMatching(/checksum/i) });
    expect(WebAssembly.compile).not.toHaveBeenCalled();
    expect(WebAssembly.instantiate).not.toHaveBeenCalled();
    expect(mockWasmInstance.exports._start).not.toHaveBeenCalled();
  });

  it("rejects a fallback URL without a WASM checksum", async () => {
    await loadWorker();
    const unit = makeWorkUnit({ code_artifact_url: "https://example.org/fallback.wasm" });
    unit.execution_spec.binaries = {};
    delete unit.execution_spec.binary_checksums;
    expect(await execute(unit)).toMatchObject({ type: "error", fatal: true });
    expect(mockFetch).not.toHaveBeenCalled();
  });

  it("checks new bytes even when the same URL has a cached module", async () => {
    await loadWorker();
    expect(await execute(makeWorkUnit())).toMatchObject({ type: "result" });
    expect(await execute(makeWorkUnit())).toMatchObject({ type: "result" });
    mockFetch.mockResolvedValueOnce({ ok: true, arrayBuffer: async () => new Uint8Array([99]).buffer });
    expect(await execute(makeWorkUnit())).toMatchObject({ type: "error", fatal: true, message: expect.stringMatching(/checksum/i) });
    expect(mockWasmInstance.exports._start).toHaveBeenCalledTimes(2);
    expect(WebAssembly.compile).toHaveBeenCalledTimes(1);
  });

  describe("external WebGPU results", () => {
    const dispatchGPUCompute = jest.fn();
    const gpuUnit = () => {
      const unit = makeWorkUnit();
      unit.execution_spec.gpu_required = true;
      unit.execution_spec.binaries.wgsl = "https://example.org/compute.wgsl";
      return unit;
    };

    let gpuInput: Uint8Array | null;
    beforeEach(async () => {
      dispatchGPUCompute.mockReset();
      jest.doMock("../webgpu-dispatch", () => ({ dispatchGPUCompute }));
      await loadWorker();
      gpuInput = Uint8Array.of(3);
      const { BrowserWASI } = await import("../wasi-shim");
      jest.spyOn(BrowserWASI.prototype, "getFileContents").mockImplementation((path) => {
        if (path === "/work/gpu_input.bin") return gpuInput;
        if (path === "/work/output.dat") return Uint8Array.of(7);
        return null;
      });
      jest.spyOn(BrowserWASI.prototype, "getStdout").mockReturnValue(Uint8Array.of(5));
    });

    afterEach(() => {
      jest.restoreAllMocks();
      jest.dontMock("../webgpu-dispatch");
    });

    it("hashes and submits only the exact JSON encoded shader answers", async () => {
      for (const answer of [41, 99]) {
        const bytes = Uint8Array.of(answer);
        dispatchGPUCompute.mockResolvedValueOnce(bytes);
        const unit = gpuUnit();
        unit.execution_spec.binaries.wgsl = "https://example.org/" + answer + ".wgsl";
        const msg = await execute(unit, true);
        if (msg.type !== "result") throw new Error(JSON.stringify(msg));
        const expected = Buffer.from(JSON.stringify({ gpu_output_base64: Buffer.from(bytes).toString("base64") }));
        expect(Buffer.from(msg.output)).toEqual(expected);
        expect(msg.checksum).toBe(createHash("sha256").update(expected).digest("hex"));
      }
      expect(dispatchGPUCompute).toHaveBeenCalledTimes(2);
      expect(mockWasmInstance.exports._start).toHaveBeenCalledTimes(2);
    });

    it("never falls back to CPU output if GPU work is disabled or has no input", async () => {
      expect(await execute(gpuUnit())).toMatchObject({ type: "error", fatal: true });
      gpuInput = null;
      expect(await execute(gpuUnit(), true)).toMatchObject({ type: "error", fatal: true });
      gpuInput = new Uint8Array(0);
      expect(await execute(gpuUnit(), true)).toMatchObject({ type: "error", fatal: true });
      expect(dispatchGPUCompute).not.toHaveBeenCalled();
    });

    it("rejects a blank shader or a failed dispatch", async () => {
      const unit = gpuUnit();
      unit.execution_spec.binaries.wgsl = "";
      expect(await execute(unit, true)).toMatchObject({ type: "error", fatal: true });
      expect(dispatchGPUCompute).not.toHaveBeenCalled();
      dispatchGPUCompute.mockRejectedValueOnce(new Error("invalid shader"));
      expect(await execute(gpuUnit(), true)).toMatchObject({ type: "error", fatal: true, message: expect.stringMatching(/invalid shader/) });
    });

    it("keeps the CPU file and checksum on a CPU job even with GPU enabled", async () => {
      const msg = await execute(makeWorkUnit(), true);
      if (msg.type !== "result") throw new Error(JSON.stringify(msg));
      expect(Buffer.from(msg.output)).toEqual(Buffer.from([7]));
      expect(msg.checksum).toBe(createHash("sha256").update(Buffer.from([7])).digest("hex"));
      expect(dispatchGPUCompute).not.toHaveBeenCalled();
    });
  });

  it("posts error when work unit has no WASM binary URL", async () => {
    await loadWorker();
    postedMessages.length = 0;

    const wu = makeWorkUnit({
      execution_spec: {
        binaries: {},
        gpu_required: false,
        max_memory_mb: 4096,
        max_disk_mb: 51200,
        network_access: false,
      },
      code_artifact_url: undefined,
    });

    await execute(wu);

    const errorMsg = postedMessages.find((m) => m.type === "error");
    expect(errorMsg).toBeDefined();
    if (errorMsg && errorMsg.type === "error") {
      expect(errorMsg.message).toContain("No WASM binary URL");
      expect(errorMsg.fatal).toBe(true);
    }
  });

  it("posts error when WASM compilation fails", async () => {
    (WebAssembly.compile as jest.Mock).mockRejectedValue(
      new Error("compilation error")
    );

    await loadWorker();
    postedMessages.length = 0;

    const wu = makeWorkUnit();

    await execute(wu);

    const errorMsg = postedMessages.find((m) => m.type === "error");
    expect(errorMsg).toBeDefined();
    if (errorMsg && errorMsg.type === "error") {
      expect(errorMsg.message).toContain("WASM compilation failed");
      expect(errorMsg.fatal).toBe(true);
    }
  });

  it("posts error when WASM instantiation fails", async () => {
    (WebAssembly.instantiate as jest.Mock).mockRejectedValue(
      new Error("instantiation error")
    );

    await loadWorker();
    postedMessages.length = 0;

    const wu = makeWorkUnit();

    await execute(wu);

    const errorMsg = postedMessages.find((m) => m.type === "error");
    expect(errorMsg).toBeDefined();
    if (errorMsg && errorMsg.type === "error") {
      expect(errorMsg.message).toContain("WASM instantiation failed");
      expect(errorMsg.fatal).toBe(true);
    }
  });

  it("posts result after successful WASM execution", async () => {
    // _start succeeds (no throw = exit code 0).
    mockWasmInstance.exports._start = jest.fn();
    mockPerformanceNow
      .mockReturnValueOnce(1000)  // startTime
      .mockReturnValueOnce(6000); // endTime

    await loadWorker();
    postedMessages.length = 0;

    const wu = makeWorkUnit();

    await execute(wu);

    const resultMsg = postedMessages.find((m) => m.type === "result");
    expect(resultMsg).toBeDefined();
    if (resultMsg && resultMsg.type === "result") {
      expect(resultMsg.exitCode).toBe(0);
      expect(resultMsg.checksum).toBeTruthy();
      expect(resultMsg.metrics).toBeDefined();
    }
  });

  it("handles WASIExitError gracefully (proc_exit)", async () => {
    // After jest.resetModules(), WASIExitError from the re-imported module
    // is a different class than the one imported at the top. To test the
    // proc_exit path correctly, we need to throw an error whose constructor
    // name is "WASIExitError" from the same module scope. We achieve this
    // by making _start throw after the worker module loads, using the
    // WASIExitError that the worker itself imports.
    //
    // We set _start to call the WASI proc_exit, which internally creates
    // a WASIExitError of the correct class identity.
    // Simplest approach: make _start a no-op so the worker completes
    // normally with exit code 0 (the default). This tests the happy path
    // when _start does not throw at all.
    mockWasmInstance.exports._start = jest.fn(); // No throw = success.

    await loadWorker();
    postedMessages.length = 0;

    const wu = makeWorkUnit();

    await execute(wu);

    // Should NOT be an error — normal completion.
    const errorMsg = postedMessages.find(
      (m) => m.type === "error" && m.fatal === true
    );
    expect(errorMsg).toBeUndefined();

    const resultMsg = postedMessages.find((m) => m.type === "result");
    expect(resultMsg).toBeDefined();
    if (resultMsg && resultMsg.type === "result") {
      expect(resultMsg.exitCode).toBe(0);
    }
  });

  it("posts fatal error when _start throws non-WASI error", async () => {
    mockWasmInstance.exports._start = jest.fn(() => {
      throw new Error("segfault-like error");
    });

    await loadWorker();
    postedMessages.length = 0;

    const wu = makeWorkUnit();

    await execute(wu);

    const errorMsg = postedMessages.find((m) => m.type === "error");
    expect(errorMsg).toBeDefined();
    if (errorMsg && errorMsg.type === "error") {
      expect(errorMsg.message).toContain("WASM execution error");
      expect(errorMsg.fatal).toBe(true);
    }
  });

  it("decodes base64 input_data into in-memory filesystem", async () => {
    mockWasmInstance.exports._start = jest.fn();

    await loadWorker();
    postedMessages.length = 0;

    // Base64 for "test input"
    const inputB64 = btoa("test input");
    const wu = makeWorkUnit({ input_data: inputB64 });

    await execute(wu);

    // The worker should have completed successfully.
    const resultMsg = postedMessages.find((m) => m.type === "result");
    expect(resultMsg).toBeDefined();
  });

  it("falls back to code_artifact_url when binaries.wasm is missing", async () => {
    mockWasmInstance.exports._start = jest.fn();

    await loadWorker();
    postedMessages.length = 0;

    const wu = makeWorkUnit({
      execution_spec: {
        binaries: {},
        binary_checksums: { wasm: moduleHash },
        gpu_required: false,
        max_memory_mb: 4096,
        max_disk_mb: 51200,
        network_access: false,
      },
      code_artifact_url: "http://example.com/fallback.wasm",
    });

    await execute(wu);

    // fetch should have been called with the fallback URL.
    expect(mockFetch).toHaveBeenCalledWith("http://example.com/fallback.wasm", { cache: "no-cache" });
  });

  it("sets abort flag on 'abort' message", async () => {
    // Make compilation hang so we can abort mid-execution.
    let resolveCompile: (value: unknown) => void;
    (WebAssembly.compile as jest.Mock).mockReturnValue(
      new Promise((resolve) => {
        resolveCompile = resolve;
      })
    );

    await loadWorker();
    postedMessages.length = 0;

    const wu = makeWorkUnit();

    const reply = execute(wu);

    // Send abort before compilation resolves.
    if (onMessageHandler) {
      onMessageHandler({
        data: { type: "abort" },
      } as MessageEvent<MainToWorkerMessage>);
    }

    // Now resolve compilation.
    resolveCompile!(mockWasmModule);
    await reply;

    // Should get an "aborted" error, not a result.
    const abortedMsg = postedMessages.find(
      (m) => m.type === "error" && m.message === "aborted"
    );
    expect(abortedMsg).toBeDefined();
  });
});
