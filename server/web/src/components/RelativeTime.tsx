import React, { useSyncExternalStore } from 'react';

// Single shared 1-second clock for all RelativeTime elements on the page.
// Starts when the first subscriber mounts and stops when the last unmounts.
let nowMs = Date.now();
let timer: ReturnType<typeof setInterval> | null = null;
const listeners = new Set<() => void>();

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  if (!timer) {
    nowMs = Date.now();
    timer = setInterval(() => {
      nowMs = Date.now();
      listeners.forEach((l) => l());
    }, 1000);
  }
  return () => {
    listeners.delete(listener);
    if (listeners.size === 0 && timer) {
      clearInterval(timer);
      timer = null;
    }
  };
}

function getSnapshot(): number {
  return nowMs;
}

export function formatAgo(isoString?: string, now: number = Date.now()): string {
  if (!isoString) return 'never';
  const ts = new Date(isoString).getTime();
  if (Number.isNaN(ts)) return 'never';
  const sec = Math.max(0, Math.round((now - ts) / 1000));
  if (sec < 60) return `${sec}s ago`;
  const min = Math.round(sec / 60);
  if (min < 60) return `${min}m ago`;
  const hr = Math.round(min / 60);
  if (hr < 24) return `${hr}h ago`;
  return `${Math.round(hr / 24)}d ago`;
}

interface RelativeTimeProps {
  iso?: string;
  format?: (ago: string) => string;
}

export const RelativeTime: React.FC<RelativeTimeProps> = ({ iso, format }) => {
  const now = useSyncExternalStore(subscribe, getSnapshot, getSnapshot);
  const ago = formatAgo(iso, now);
  const text = format ? format(ago) : ago;
  const title = iso ? new Date(iso).toLocaleString() : undefined;
  return <span title={title}>{text}</span>;
};
