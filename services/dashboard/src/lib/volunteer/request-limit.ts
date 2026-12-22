// The size limit on signed volunteer requests, and the arithmetic that checks a
// result against it before the work or the upload is spent.

import type { ExecutionMetrics, SubmitResultRequest } from "./types";

// The largest body, in bytes, of a signed request (request-work and
// submit-result). It must match both server-side limits that enforce it:
//   - ed25519MaxBodySize in
//     services/infrastructure/internal/server/ed25519_auth.go (the head), and
//   - the signed-route limit in the repository's Caddyfile (the
//     @oversized_signed matcher and the @signed_routes request_body block,
//     enforced by the reverse proxy in front of the head).
// A body of exactly this many bytes is accepted; one byte more is refused.
//
// This limit is separate from a leaf's max_output_size_bytes, which the head
// applies to the decoded result. The request carries that result base64-encoded
// (4 characters for every 3 bytes, padded) plus its metadata, so it reaches
// this limit well before the result reaches a typical leaf limit.
export const MAX_SIGNED_REQUEST_BYTES = 10 * 1024 * 1024;

const SHA256_HEX_LENGTH = 64;

function formatBytes(n: number): string {
  return n.toLocaleString("en-US");
}

// Raised instead of sending a request whose body would be over the limit.
export class RequestTooLargeError extends Error {
  readonly requestBytes: number;
  readonly limitBytes: number;

  // atLeast marks a lower bound computed before the work ran.
  constructor(requestBytes: number, atLeast = false) {
    super(
      `the request would be ${atLeast ? "at least " : ""}${formatBytes(requestBytes)} bytes, ` +
        `over the head's ${formatBytes(MAX_SIGNED_REQUEST_BYTES)}-byte request limit`
    );
    this.name = "RequestTooLargeError";
    this.requestBytes = requestBytes;
    this.limitBytes = MAX_SIGNED_REQUEST_BYTES;
  }
}

export function utf8ByteLength(text: string): number {
  return new TextEncoder().encode(text).byteLength;
}

// Length of the padded standard base64 encoding of byteLength bytes.
export function base64Length(byteLength: number): number {
  return 4 * Math.ceil(byteLength / 3);
}

// The submit-result request for one finished work unit.
export function resultRequest(
  workUnitId: string,
  outputBase64: string,
  checksum: string,
  exitCode: number,
  metrics: ExecutionMetrics
): SubmitResultRequest {
  return {
    work_unit_id: workUnitId,
    output_data: outputBase64,
    output_checksum: checksum,
    exit_code: exitCode,
    metrics,
  };
}

// Exact body size, in bytes, of the submit-result request that would carry an
// output of outputBytes bytes, computed without building the base64 text.
// Base64 characters need no JSON escaping, so the body is the serialized
// metadata plus the encoded output.
export function resultRequestBytes(
  workUnitId: string,
  outputBytes: number,
  exitCode: number,
  metrics: ExecutionMetrics
): number {
  const metadata = JSON.stringify(
    resultRequest(workUnitId, "", "0".repeat(SHA256_HEX_LENGTH), exitCode, metrics)
  );
  return utf8ByteLength(metadata) + base64Length(outputBytes);
}
