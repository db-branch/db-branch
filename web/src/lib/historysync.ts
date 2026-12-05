// A change made to a Branch's checkpoints or history (a checkpoint saved, a
// restore started) is announced here, so the panels that show them read again
// at once instead of at their next poll.
import { useEffect, useRef } from "react";

const listeners = new Set<(branch: string) => void>();

// onHistoryChanged calls fn for every announced change; it returns the way to stop.
export function onHistoryChanged(fn: (branch: string) => void): () => void {
  listeners.add(fn);
  return () => void listeners.delete(fn);
}

export function announceHistoryChange(branch: string): void {
  for (const fn of [...listeners]) fn(branch);
}

// useHistoryChanged runs fn while mounted, for changes of the branch.
export function useHistoryChanged(branch: string, fn: () => void): void {
  const latest = useRef(fn);
  latest.current = fn;
  useEffect(() => onHistoryChanged((b) => b === branch && latest.current()), [branch]);
}
