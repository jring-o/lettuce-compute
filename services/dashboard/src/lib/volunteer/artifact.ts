import { bytesToHex } from "./identity";

export async function sha256Hex(bytes: ArrayBuffer): Promise<string> {
  const hash = await crypto.subtle.digest("SHA-256", bytes);
  return bytesToHex(new Uint8Array(hash));
}

// Verify the exact bytes that will be handed to the compiler, before decoding
// text or looking up a previously compiled module.
export async function verifiedArtifact(
  response: Response,
  expected: string,
  kind: "WASM" | "WGSL",
): Promise<ArrayBuffer> {
  const bytes = await response.arrayBuffer();
  if ((await sha256Hex(bytes)) !== expected) {
    throw new Error(`${kind} checksum mismatch`);
  }
  return bytes;
}
