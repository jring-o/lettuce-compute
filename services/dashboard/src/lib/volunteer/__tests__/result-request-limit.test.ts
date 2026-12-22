/**
 * @jest-environment node
 */
// End-to-end checks of the signed request limit for browser results. The real
// pool, worker, client, and WASI shim run together; only the Worker thread,
// the network, the GPU, and the clock are replaced. A generated WASM program
// writes its output file through the shim, as a leaf's module would.

import { createHash, webcrypto } from "node:crypto";
import type {
  MainToWorkerMessage,
  WorkerToMainMessage,
  WorkUnitResponse,
} from "../types";
import type { VolunteerIdentity } from "../identity";
import { PoolManager, type PoolStats } from "../pool-manager";

// The body limit on signed requests at the head and at its proxy.
const REQUEST_LIMIT = 10_485_760;

jest.setTimeout(60_000);

const mockDispatchGPUCompute = jest.fn();
jest.mock("../webgpu-dispatch", () => ({
  dispatchGPUCompute: (...args: unknown[]) => mockDispatchGPUCompute(...args),
}));

// A clock the scenarios advance by hand, so the reported run time (and with
// it the size of the metrics) is deterministic.
let clockMs = 0;
Object.defineProperty(globalThis, "performance", {
  value: { now: () => clockMs },
  configurable: true,
  writable: true,
});

// Node's Web Crypto rejects buffers from the test's realm; hand it copies.
const subtle = webcrypto.subtle;
const nodeBytes = (data: BufferSource): Buffer =>
  ArrayBuffer.isView(data)
    ? Buffer.from(data.buffer, data.byteOffset, data.byteLength)
    : Buffer.from(data);
Object.defineProperty(globalThis, "crypto", {
  value: {
    subtle: {
      digest: (algorithm: string, data: BufferSource) =>
        subtle.digest(algorithm, nodeBytes(data)),
      sign: (algorithm: AlgorithmIdentifier, key: CryptoKey, data: BufferSource) =>
        subtle.sign(algorithm, key, nodeBytes(data)),
    },
  },
  configurable: true,
  writable: true,
});

// Runs the real worker module in this thread. Messages cross in a later turn
// of the event loop, as they would between threads.
class InThreadWorker {
  onmessage: ((event: MessageEvent<WorkerToMainMessage>) => void) | null = null;
  onerror: ((event: ErrorEvent) => void) | null = null;
  onmessageerror: ((event: MessageEvent) => void) | null = null;
  private readonly scope = {
    postMessage: (msg: WorkerToMainMessage) => {
      setImmediate(() => this.onmessage?.({ data: msg } as MessageEvent<WorkerToMainMessage>));
    },
    onmessage: null as ((event: MessageEvent<MainToWorkerMessage>) => void) | null,
  };
  private readonly loaded: Promise<void>;

  constructor() {
    const scope = this.scope;
    this.loaded = jest.isolateModulesAsync(async () => {
      Object.defineProperty(globalThis, "self", { value: scope, configurable: true, writable: true });
      await import("../volunteer-worker");
    });
  }

  postMessage(msg: MainToWorkerMessage): void {
    void this.loaded.then(() =>
      setImmediate(() => this.scope.onmessage?.({ data: msg } as MessageEvent<MainToWorkerMessage>))
    );
  }

  terminate(): void {}
}
Object.defineProperty(globalThis, "Worker", { value: InThreadWorker, configurable: true, writable: true });

// A WASI command that creates /work/<name> and writes `size` zero bytes to it.
function wasiProgram(name: string, size: number): Uint8Array {
  const leb = (n: number): number[] => (n < 128 ? [n] : [(n & 127) | 128, ...leb(n >>> 7)]);
  const vec = (items: number[]) => [...leb(items.length), ...items];
  const section = (id: number, items: number[]) => [id, ...vec(items)];
  const text = (s: string) => vec([...Buffer.from(s)]);
  const I32 = 0x7f;
  const I64 = 0x7e;
  // Signed LEB128 constants; every constant here is below 64, so one byte.
  const i32 = (n: number) => [0x41, n];
  const i64 = (n: number) => [0x42, n];
  const call = (index: number) => [0x10, index];
  const drop = 0x1a;
  const wasiImport = (field: string, type: number) => [
    ...text("wasi_snapshot_preview1"), ...text(field), 0, type,
  ];
  // Memory: the file name at 0, the new descriptor at 16, the count written
  // at 20, one iovec at 24 pointing at `size` zero bytes from offset 64.
  const header = Buffer.alloc(32);
  header.write(name);
  header.writeUInt32LE(64, 24);
  header.writeUInt32LE(size, 28);
  const code = [
    0,
    // path_open(/work, 0, name, length, O_CREAT, 0, 0, 0, &descriptor)
    ...i32(3), ...i32(0), ...i32(0), ...i32(name.length), ...i32(1),
    ...i64(0), ...i64(0), ...i32(0), ...i32(16), ...call(0), drop,
    // fd_write(descriptor, iovec, 1, &written)
    ...i32(16), 0x28, 2, 0, ...i32(24), ...i32(1), ...i32(20), ...call(1), drop,
    0x0b,
  ];
  return Uint8Array.from([
    0, 0x61, 0x73, 0x6d, 1, 0, 0, 0,
    ...section(1, [
      3,
      0x60, 9, I32, I32, I32, I32, I32, I64, I64, I32, I32, 1, I32,
      0x60, 4, I32, I32, I32, I32, 1, I32,
      0x60, 0, 0,
    ]),
    ...section(2, [2, ...wasiImport("path_open", 0), ...wasiImport("fd_write", 1)]),
    ...section(3, [1, 2]),
    ...section(5, [1, 0, ...leb(Math.ceil((64 + size) / 65536))]),
    ...section(7, [2, ...text("memory"), 2, 0, ...text("_start"), 0, 2]),
    ...section(10, [1, ...vec(code)]),
    ...section(11, [1, 0, ...i32(0), 0x0b, ...vec([...header])]),
  ]);
}

const sha256 = (data: string | Uint8Array) => createHash("sha256").update(data).digest("hex");
const unitId = (n: number) => `00000000-0000-4000-8000-${String(n + 1).padStart(12, "0")}`;

interface Job {
  gpu: boolean;
  // Bytes the module writes: the shader input for a GPU job (the answer has
  // the same length), the result itself for a CPU job.
  fileBytes: number;
  shader?: (input: Uint8Array) => Uint8Array;
  shaderMs?: number;
  downloadMs?: number;
}

interface Sent {
  body: string;
  bytes: number;
  authorization: string;
}

function response(status: number, body: unknown): Response {
  const text = typeof body === "string" ? body : JSON.stringify(body);
  return {
    ok: status >= 200 && status < 300,
    status,
    text: async () => text,
    json: async () => JSON.parse(text),
  } as unknown as Response;
}

async function run(jobs: Job[]) {
  const key = (await subtle.generateKey({ name: "Ed25519" }, true, ["sign", "verify"])) as CryptoKeyPair;
  const publicKey = new Uint8Array(await subtle.exportKey("raw", key.publicKey));
  const identity: VolunteerIdentity = {
    publicKey,
    privateKey: key.privateKey,
    publicKeyBase64url: Buffer.from(publicKey).toString("base64url"),
    fingerprint: "0123456789abcdef",
  };

  const downloads = new Map<string, { bytes: Uint8Array; ms: number }>();
  const shaders = new Map<string, Job>();
  const queue: WorkUnitResponse[] = jobs.map((job, i) => {
    const wasm = wasiProgram(job.gpu ? "gpu_input.bin" : "output.dat", job.fileBytes);
    const wasmUrl = `https://example.org/${i}.wasm`;
    const wgslUrl = `https://example.org/${i}.wgsl`;
    downloads.set(wasmUrl, { bytes: wasm, ms: job.downloadMs ?? 0 });
    shaders.set(wgslUrl, job);
    const binaries: Record<string, string> = { wasm: wasmUrl };
    const binaryChecksums: Record<string, string> = { wasm: sha256(wasm) };
    if (job.gpu) {
      binaries.wgsl = wgslUrl;
      binaryChecksums.wgsl = "a".repeat(64);
    }
    return {
      work_unit_id: unitId(i),
      leaf_id: "00000000-0000-4000-8000-0000000000ff",
      runtime: "WASM",
      deadline_seconds: 3600,
      execution_spec: {
        binaries,
        binary_checksums: binaryChecksums,
        gpu_required: job.gpu,
        max_memory_mb: 256,
        max_disk_mb: 256,
        network_access: false,
      },
    };
  });

  mockDispatchGPUCompute.mockImplementation(
    async ({ wgslShaderUrl, inputData }: { wgslShaderUrl: string; inputData: Uint8Array }) => {
      const job = shaders.get(wgslShaderUrl)!;
      clockMs += job.shaderMs ?? 0;
      return job.shader ? job.shader(inputData) : inputData.map((b) => b ^ 0x5a);
    }
  );

  // The pool asks for more work once every unit is done; wait for that
  // request so its retry timer is set while the timers are still fake.
  let idle = () => {};
  const idled = new Promise<void>((resolve) => (idle = resolve));
  const sent: Sent[] = [];
  global.fetch = jest.fn(async (input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    const download = downloads.get(url);
    if (download) {
      clockMs += download.ms;
      return { ok: true, status: 200, arrayBuffer: async () => download.bytes.slice().buffer } as unknown as Response;
    }
    const path = new URL(url).pathname;
    if (path === "/api/v1/volunteers/request-work") {
      const next = queue.shift();
      if (next) return response(200, next);
      idle();
      return response(404, { error: { code: "NOT_FOUND", message: "no work" } });
    }
    if (path === "/api/v1/volunteers/submit-result") {
      const body = String(init?.body);
      const bytes = Buffer.byteLength(body);
      sent.push({ body, bytes, authorization: (init?.headers as Record<string, string>).Authorization });
      // The proxy refuses a body over the limit before the head sees it.
      return bytes > REQUEST_LIMIT
        ? response(413, "Request Entity Too Large")
        : response(200, { accepted: true, validation_status: "VALIDATION_PENDING" });
    }
    throw new Error(`unexpected request to ${url}`);
  }) as typeof fetch;

  const failures: { workUnitId: string; message: string }[] = [];
  let stats: PoolStats | null = null;
  let settle = () => {};
  const settled = new Promise<void>((resolve) => (settle = resolve));
  const pool = new PoolManager({
    serverUrl: "https://head.example.org",
    identity,
    workerCount: 1,
    gpuEnabled: true,
    onProgress: (s: PoolStats) => {
      stats = s;
      if (s.completedWorkUnits + s.failedWorkUnits === jobs.length) settle();
    },
    onWorkUnitFailed: (workUnitId: string, message: string) => {
      failures.push({ workUnitId, message });
    },
  } as ConstructorParameters<typeof PoolManager>[0]);
  await pool.start();
  await Promise.all([settled, idled]);
  await new Promise((resolve) => setImmediate(resolve));
  await pool.stop();
  return { sent, failures, stats: stats as PoolStats | null, publicKey: key.publicKey };
}

// Checks the request's signature the way the head does.
async function signatureValid(publicKey: CryptoKey, sent: Sent): Promise<boolean> {
  const [pub, sig, ts] = sent.authorization.replace("Ed25519 ", "").split(":");
  expect(pub).toBeTruthy();
  const message = `${ts}:POST:/api/v1/volunteers/submit-result:${sha256(sent.body)}`;
  return subtle.verify("Ed25519", publicKey, Buffer.from(sig, "base64url"), Buffer.from(message));
}

describe("browser results and the signed request limit", () => {
  beforeEach(() => {
    clockMs = 0;
    mockDispatchGPUCompute.mockReset();
    jest.useFakeTimers({
      doNotFake: ["nextTick", "setImmediate", "clearImmediate", "queueMicrotask", "performance", "Date", "hrtime"],
    });
    jest.spyOn(console, "error").mockImplementation(() => {});
  });

  afterEach(() => {
    jest.clearAllTimers();
    jest.useRealTimers();
    jest.restoreAllMocks();
  });

  it("submits a small GPU result unchanged", async () => {
    const { sent, failures, stats } = await run([
      { gpu: true, fileBytes: 4, shader: () => Uint8Array.of(0x29, 0, 0, 0) },
    ]);
    const envelope = '{"gpu_output_base64":"KQAAAA=="}';
    expect(failures).toEqual([]);
    expect(sent.map((s) => s.body)).toEqual([
      JSON.stringify({
        work_unit_id: unitId(0),
        output_data: Buffer.from(envelope).toString("base64"),
        output_checksum: sha256(envelope),
        exit_code: 0,
        metrics: { wall_clock_seconds: 0, cpu_seconds_user: 0, peak_memory_mb: 1 },
      }),
    ]);
    expect(stats).toMatchObject({ completedWorkUnits: 1, failedWorkUnits: 0 });
  });

  it("sends a GPU result whose complete request is exactly the limit", async () => {
    // 5,898,081 shader bytes and a 10-second run: 248 bytes of metadata and
    // 10,485,512 characters of twice-encoded output, ending in padding.
    const { sent, failures, stats, publicKey } = await run([
      { gpu: true, fileBytes: 5_898_081, shaderMs: 10_000 },
    ]);
    expect(failures).toEqual([]);
    expect(sent.map((s) => s.bytes)).toEqual([REQUEST_LIMIT]);
    const request = JSON.parse(sent[0].body);
    expect(request.metrics.wall_clock_seconds).toBe(10);
    expect(request.output_data.endsWith("==")).toBe(true);
    const envelope = Buffer.from(request.output_data, "base64");
    expect(request.output_checksum).toBe(sha256(envelope));
    expect(Buffer.from(JSON.parse(envelope.toString()).gpu_output_base64, "base64")).toHaveLength(5_898_081);
    expect(await signatureValid(publicKey, sent[0])).toBe(true);
    expect(stats).toMatchObject({ completedWorkUnits: 1, failedWorkUnits: 0 });
  });

  it("refuses a GPU job before the shader runs when its request cannot fit", async () => {
    // One more shader byte adds base64 padding to both layers: 10,485,762.
    const { sent, failures, stats } = await run([
      { gpu: true, fileBytes: 5_898_082, shaderMs: 10_000 },
    ]);
    expect(mockDispatchGPUCompute).not.toHaveBeenCalled();
    expect(sent.map((s) => s.bytes)).toEqual([]);
    expect(failures).toEqual([
      {
        workUnitId: unitId(0),
        message:
          "Refused before the GPU run: the request would be at least 10,485,762 bytes, " +
          "over the head's 10,485,760-byte request limit",
      },
    ]);
    expect(stats).toMatchObject({ completedWorkUnits: 0, failedWorkUnits: 1 });
  });

  it("does not send a GPU result whose final metrics push the request over the limit", async () => {
    // The size fits before the shader runs, but a 100-second run adds two
    // bytes of metrics that only the exact check before sending can see.
    const { sent, failures, stats } = await run([
      { gpu: true, fileBytes: 5_898_081, shaderMs: 100_000 },
    ]);
    expect(mockDispatchGPUCompute).toHaveBeenCalledTimes(1);
    expect(sent.map((s) => s.bytes)).toEqual([]);
    expect(failures).toEqual([
      {
        workUnitId: unitId(0),
        message:
          "Result not submitted: the request would be 10,485,762 bytes, " +
          "over the head's 10,485,760-byte request limit",
      },
    ]);
    expect(stats).toMatchObject({ completedWorkUnits: 0, failedWorkUnits: 1 });
  });

  it("sends a CPU result whose complete request is exactly the limit", async () => {
    const { sent, failures } = await run([
      { gpu: false, fileBytes: 7_864_134, downloadMs: 10_000 },
    ]);
    expect(failures).toEqual([]);
    expect(sent.map((s) => s.bytes)).toEqual([REQUEST_LIMIT]);
    expect(Buffer.from(JSON.parse(sent[0].body).output_data, "base64")).toHaveLength(7_864_134);
  });

  it("does not send a CPU result whose request is over the limit", async () => {
    const { sent, failures, stats } = await run([
      { gpu: false, fileBytes: 7_864_135, downloadMs: 10_000 },
    ]);
    expect(sent.map((s) => s.bytes)).toEqual([]);
    expect(failures).toEqual([
      {
        workUnitId: unitId(0),
        message:
          "Result not submitted: the request would be 10,485,764 bytes, " +
          "over the head's 10,485,760-byte request limit",
      },
    ]);
    expect(stats).toMatchObject({ completedWorkUnits: 0, failedWorkUnits: 1 });
  });

  it("moves on to the next unit after refusing an oversized one", async () => {
    const { sent, failures, stats } = await run([
      { gpu: true, fileBytes: 6 * 1024 * 1024 },
      { gpu: true, fileBytes: 4, shader: () => Uint8Array.of(0x29, 0, 0, 0) },
    ]);
    expect(mockDispatchGPUCompute).toHaveBeenCalledTimes(1);
    expect(failures).toEqual([
      {
        workUnitId: unitId(0),
        message:
          "Refused before the GPU run: the request would be at least 11,185,090 bytes, " +
          "over the head's 10,485,760-byte request limit",
      },
    ]);
    expect(sent.map((s) => JSON.parse(s.body).work_unit_id)).toEqual([unitId(1)]);
    expect(stats).toMatchObject({ completedWorkUnits: 1, failedWorkUnits: 1, activeWorkers: 0 });
  });
});
