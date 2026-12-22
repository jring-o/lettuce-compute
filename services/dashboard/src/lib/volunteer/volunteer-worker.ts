// Web Worker script for browser volunteer WASM execution.
// Runs in a dedicated Worker thread via `new Worker()`.

import { BrowserWASI, WASIExitError } from "./wasi-shim";
import { sha256Hex, verifiedArtifact } from "./artifact";
import { bytesToBase64 } from "./identity";
import { dispatchGPUCompute } from "./webgpu-dispatch";
import {
  MAX_SIGNED_REQUEST_BYTES,
  RequestTooLargeError,
  base64Length,
  resultRequestBytes,
  utf8ByteLength,
} from "./request-limit";
import type {
  MainToWorkerMessage,
  WorkerToMainMessage,
  WorkUnitResponse,
  ExecutionMetrics,
} from "./types";

const ctx = self as unknown as { postMessage(msg: unknown): void; onmessage: ((ev: MessageEvent) => void) | null };

function post(msg: WorkerToMainMessage): void {
  ctx.postMessage(msg);
}

let aborted = false;

// The head stores JSON, so a shader's binary answer travels in this object.
function gpuResultJSON(outputBase64: string): string {
  return JSON.stringify({ gpu_output_base64: outputBase64 });
}

// Compilation can be reused only after verifying this unit's download.
// Bounded to MAX_MODULE_CACHE_SIZE entries to prevent unbounded memory growth.
const MAX_MODULE_CACHE_SIZE = 8;
const moduleCache = new Map<string, WebAssembly.Module>();

async function getOrCompileModule(url: string, checksum?: string): Promise<WebAssembly.Module> {
  if (!checksum || !/^[0-9a-f]{64}$/.test(checksum)) {
    throw new Error("Missing or invalid WASM checksum");
  }
  const response = await fetch(url, { cache: "no-cache" });
  if (!response.ok) throw new Error(`WASM download failed: ${response.status}`);
  const bytes = await verifiedArtifact(response, checksum, "WASM");
  const cached = moduleCache.get(checksum);
  if (cached) return cached;

  const wasmModule = await WebAssembly.compile(bytes);

  // Evict oldest entry if cache is full (Map iteration order = insertion order).
  if (moduleCache.size >= MAX_MODULE_CACHE_SIZE) {
    const oldest = moduleCache.keys().next().value;
    if (oldest !== undefined) {
      moduleCache.delete(oldest);
    }
  }

  moduleCache.set(checksum, wasmModule);
  return wasmModule;
}

async function executeWorkUnit(
  workUnit: WorkUnitResponse,
  gpuEnabled: boolean
): Promise<void> {
  const startTime = performance.now();
  aborted = false;

  // Prepare input data.
  let inputData = new Uint8Array(0);
  if (workUnit.input_data) {
    inputData = Uint8Array.from(atob(workUnit.input_data), (c) =>
      c.charCodeAt(0)
    );
  }

  // Prepare parameters.
  const paramsData = workUnit.parameters_json
    ? new TextEncoder().encode(workUnit.parameters_json)
    : new Uint8Array(0);

  // Prepare env vars.
  const env: Record<string, string> = { ...workUnit.env_vars };
  env["LETTUCE_WORK_UNIT_ID"] = workUnit.work_unit_id;
  env["LETTUCE_LEAF_ID"] = workUnit.leaf_id;

  // Set up in-memory filesystem.
  const preopens: Record<string, Record<string, Uint8Array>> = {
    "/work": {},
  };
  if (inputData.length > 0) {
    preopens["/work"]["input.dat"] = inputData;
  }
  if (paramsData.length > 0) {
    preopens["/work"]["params.json"] = paramsData;
  }

  const wasi = new BrowserWASI({
    args: ["lettuce-compute"],
    env,
    preopens,
  });

  // Fetch and compile WASM module.
  const wasmUrl =
    workUnit.execution_spec.binaries?.wasm ||
    workUnit.code_artifact_url;
  if (!wasmUrl) {
    post({ type: "error", message: "No WASM binary URL in work unit", fatal: true });
    return;
  }

  let wasmModule: WebAssembly.Module;
  try {
    wasmModule = await getOrCompileModule(wasmUrl, workUnit.execution_spec.binary_checksums?.wasm);
  } catch (err) {
    post({
      type: "error",
      message: `WASM compilation failed: ${err}`,
      fatal: true,
    });
    return;
  }

  if (aborted) {
    post({ type: "error", message: "aborted", fatal: false });
    return;
  }

  // Instantiate with WASI imports.
  const imports = wasi.getImports();
  let instance: WebAssembly.Instance;
  try {
    instance = await WebAssembly.instantiate(wasmModule, imports);
  } catch (err) {
    post({
      type: "error",
      message: `WASM instantiation failed: ${err}`,
      fatal: true,
    });
    return;
  }

  // Set WASM memory reference on WASI shim.
  const wasmMemory = instance.exports.memory as WebAssembly.Memory;
  if (wasmMemory) {
    wasi.setMemory(wasmMemory);
  }

  const measure = (): ExecutionMetrics => {
    const wallClockSeconds = Math.round((performance.now() - startTime) / 1000);
    return {
      wall_clock_seconds: wallClockSeconds,
      cpu_seconds_user: wallClockSeconds, // Approximate — no per-thread CPU tracking in browsers.
      peak_memory_mb: wasmMemory
        ? Math.ceil(wasmMemory.buffer.byteLength / (1024 * 1024))
        : 0,
    };
  };

  if (aborted) {
    post({ type: "error", message: "aborted", fatal: false });
    return;
  }

  // Execute _start (WASI command entry point).
  try {
    const start = instance.exports._start as () => void;
    if (start) {
      start();
    }
  } catch (err) {
    if (!(err instanceof WASIExitError)) {
      post({
        type: "error",
        message: `WASM execution error: ${err}`,
        fatal: true,
      });
      return;
    }
    // WASIExitError is expected — proc_exit was called.
  }

  if (aborted) {
    post({ type: "error", message: "aborted", fatal: false });
    return;
  }

  // An external shader is the final computation. Its input comes from
  // WASM, whose entry point has already returned. Only CPU jobs use the
  // module's output.dat or stdout as the result.
  const shader = workUnit.execution_spec.binaries?.wgsl;
  let output: Uint8Array;
  if (workUnit.execution_spec.gpu_required && shader !== undefined) {
    try {
      if (!gpuEnabled) throw new Error("GPU computation is disabled");
      if (!shader.trim()) throw new Error("Missing WGSL shader URL");
      if (wasi.getExitCode() !== 0) throw new Error("WASM input preparation failed");
      const input = wasi.getFileContents("/work/gpu_input.bin");
      if (!input?.byteLength) throw new Error("Missing or empty /work/gpu_input.bin");

      // The answer has the input's length, so the size of the request that
      // will carry it is known before the shader runs. Only the metrics can
      // still grow, which makes this a lower bound: refuse here only when
      // even that cannot fit, and leave the exact check to the client.
      const minimumRequest = resultRequestBytes(
        workUnit.work_unit_id,
        utf8ByteLength(gpuResultJSON("")) + base64Length(input.byteLength),
        wasi.getExitCode(),
        measure()
      );
      if (minimumRequest > MAX_SIGNED_REQUEST_BYTES) {
        throw new RequestTooLargeError(minimumRequest, true);
      }

      const bytes = await dispatchGPUCompute({
        wgslShaderUrl: shader,
        wgslChecksum: workUnit.execution_spec.binary_checksums?.wgsl,
        inputData: input,
        outputSize: input.byteLength,
      });
      if (bytes.byteLength !== input.byteLength) throw new Error("Incomplete GPU readback");
      // The head stores JSON. Hash and send the exact UTF-8 bytes of the
      // envelope, preserving arbitrary binary data in its base64 field.
      output = new TextEncoder().encode(gpuResultJSON(bytesToBase64(bytes)));
    } catch (err) {
      const message =
        err instanceof RequestTooLargeError
          ? `Refused before the GPU run: ${err.message}`
          : `WebGPU dispatch failed: ${err}`;
      post({ type: "error", message, fatal: true });
      return;
    }
  } else {
    const file = wasi.getFileContents("/work/output.dat");
    output = file?.byteLength ? file : wasi.getStdout();
  }

  const metrics = measure();
  const checksum = await sha256Hex(new Uint8Array(output).buffer);

  if (aborted) {
    post({ type: "error", message: "aborted", fatal: false });
    return;
  }

  post({
    type: "result",
    output: (output.buffer as ArrayBuffer).slice(
      output.byteOffset,
      output.byteOffset + output.byteLength
    ),
    checksum,
    exitCode: wasi.getExitCode(),
    metrics,
  });
}

ctx.onmessage = (event: MessageEvent<MainToWorkerMessage>) => {
  const msg = event.data;

  switch (msg.type) {
    case "execute":
      executeWorkUnit(msg.workUnit, msg.gpuEnabled).catch((err) => {
        post({
          type: "error",
          message: `Unexpected error: ${err}`,
          fatal: true,
        });
      });
      break;

    case "abort":
      aborted = true;
      break;
  }
};

// Signal readiness.
post({ type: "ready" });
