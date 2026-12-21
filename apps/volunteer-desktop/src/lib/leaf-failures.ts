import type { FailingLeaf } from "@/api/client";

// A leaf's total survives a successful run and the end of a cooldown.
export function isLeafFailing(leaf: FailingLeaf): boolean {
  return leaf.consecutive_failures > 0 || leaf.paused;
}
