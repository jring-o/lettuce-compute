import {
  MAX_SIGNED_REQUEST_BYTES,
  RequestTooLargeError,
  base64Length,
  resultRequest,
  resultRequestBytes,
} from "../request-limit";

const id = "00000000-0000-4000-8000-000000000001";
const gpuResultBytes = (shaderBytes: number) =>
  JSON.stringify({ gpu_output_base64: "" }).length + base64Length(shaderBytes);

describe("request limit", () => {
  it("matches the head's and the proxy's 10 MiB limit on signed requests", () => {
    expect(MAX_SIGNED_REQUEST_BYTES).toBe(10_485_760);
  });

  it("predicts the exact serialized request, base64 padding included", () => {
    for (let outputBytes = 0; outputBytes <= 7; outputBytes++) {
      for (const metrics of [
        { wall_clock_seconds: 0, cpu_seconds_user: 0, peak_memory_mb: 1 },
        { wall_clock_seconds: 12345, cpu_seconds_user: 12345, peak_memory_mb: 4096 },
      ]) {
        const output = Buffer.alloc(outputBytes, 0xff);
        const body = JSON.stringify(
          resultRequest(id, output.toString("base64"), "f".repeat(64), 0, metrics)
        );
        expect(resultRequestBytes(id, outputBytes, 0, metrics)).toBe(Buffer.byteLength(body));
      }
    }
  });

  it("fits 5,898,075 shader bytes with the widest metrics a browser reports", () => {
    // Up to 999,999 seconds (about 11 days) and 4,096 MiB of 32-bit WASM memory.
    const widest = { wall_clock_seconds: 999_999, cpu_seconds_user: 999_999, peak_memory_mb: 4096 };
    expect(resultRequestBytes(id, gpuResultBytes(5_898_075), 0, widest)).toBe(10_485_759);
    expect(resultRequestBytes(id, gpuResultBytes(5_898_076), 0, widest)).toBe(10_485_763);
  });

  it("states the request size and the limit", () => {
    const err = new RequestTooLargeError(11_185_090);
    expect(err.message).toBe(
      "the request would be 11,185,090 bytes, over the head's 10,485,760-byte request limit"
    );
    expect(err.requestBytes).toBe(11_185_090);
    expect(err.limitBytes).toBe(10_485_760);
    expect(new RequestTooLargeError(10_485_762, true).message).toContain("at least 10,485,762 bytes");
  });
});
