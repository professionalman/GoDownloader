import { useCallback, useEffect, useRef, useState } from 'react';
import { getQueueSnapshot } from '../api';
import type { QueueSnapshot } from '../types';

const MERGE_REFRESHES_MS = 250;
const RELOAD_WHILE_WAITING_MS = 15_000;

/** The waiting queue. Many changes in a row cause one reload, and an answer that arrives too late is dropped. */
export function useQueueRefresh() {
  const [queueSnapshot, setSnapshot] = useState<QueueSnapshot | null>(null);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const newestRequest = useRef(0);

  const setQueueSnapshot = useCallback((snapshot: QueueSnapshot) => {
    newestRequest.current += 1;
    setSnapshot(snapshot);
  }, []);

  /** Reloads at once. For what the user just did: the next click must already see the result. */
  const reloadQueue = useCallback(() => {
    if (timer.current !== null) clearTimeout(timer.current);
    timer.current = null;
    const request = ++newestRequest.current;
    getQueueSnapshot()
      .then((snapshot) => {
        if (request === newestRequest.current) setSnapshot(snapshot);
      })
      // The last known queue stays on screen; the next change or the regular reload tries again.
      .catch(() => undefined);
  }, []);

  /** Reloads soon, together with other changes that follow. */
  const refreshQueue = useCallback(() => {
    if (timer.current === null) timer.current = setTimeout(reloadQueue, MERGE_REFRESHES_MS);
  }, [reloadQueue]);

  // Why a download waits can change without any download changing.
  const waiting = (queueSnapshot?.queuedDownloads ?? 0) > 0;
  useEffect(() => {
    if (!waiting) return;
    const interval = setInterval(refreshQueue, RELOAD_WHILE_WAITING_MS);
    return () => clearInterval(interval);
  }, [waiting, refreshQueue]);

  useEffect(
    () => () => {
      if (timer.current !== null) clearTimeout(timer.current);
      timer.current = null;
      newestRequest.current += 1;
    },
    [],
  );

  return { queueSnapshot, setQueueSnapshot, refreshQueue, reloadQueue };
}
