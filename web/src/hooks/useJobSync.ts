import { useCallback, useEffect, useRef, useState } from 'react';
import { getJobs, getSyncSnapshot, subscribeEvents, type EventSubscription } from '../api';
import type { ConnectionState } from '../components/AppShell';
import { reconcileJobsFromSnapshot, removeJobs, replaceJobsFromInitialLoad, upsertJob } from '../jobState';
import type { Job, QueueSnapshot } from '../types';

const RETRY_DELAYS_MS = [0, 1_000, 2_000, 5_000, 10_000, 30_000];
/** Only updates that keep running this long prove that the connection works again. */
const STABLE_AFTER_MS = 5_000;

interface JobSyncOptions {
  refreshQueue: () => void;
  setQueueSnapshot: (snapshot: QueueSnapshot) => void;
}

/** The list of downloads, kept up to date by live events and loaded again whenever events were missed. */
export function useJobSync({ refreshQueue, setQueueSnapshot }: JobSyncOptions) {
  const [jobs, setJobs] = useState<Job[]>([]);
  const [initialLoading, setInitialLoading] = useState(true);
  const [loadFailed, setLoadFailed] = useState(false);
  const [connectionState, setConnectionState] = useState<ConnectionState>('connecting');
  const [streamTrigger, setStreamTrigger] = useState(0);

  const jobsRef = useRef<Job[]>([]);
  const cursorRef = useRef(0);
  const generationRef = useRef(0);
  const failuresRef = useRef(0);
  const loadingRef = useRef(false);
  const loadedRef = useRef(false);
  const subscriptionRef = useRef<EventSubscription | null>(null);
  const retryTimerRef = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const stableTimerRef = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

  const updateJobs = useCallback((change: (current: Job[]) => Job[]) => {
    jobsRef.current = change(jobsRef.current);
    setJobs(jobsRef.current);
  }, []);

  const handleEvent = useCallback(
    (eventType: string, job: Job, sequence?: number) => {
      if (sequence !== undefined && sequence > 0) {
        if (sequence <= cursorRef.current) return;
        cursorRef.current = sequence;
      }
      if (!job?.id) return;

      const before = jobsRef.current.find((candidate) => candidate.id === job.id);
      if (eventType === 'job.deleted') {
        updateJobs((current) => removeJobs(current, new Set([job.id])));
        if (before) refreshQueue();
        return;
      }

      updateJobs((current) => upsertJob(current, job));
      const after = jobsRef.current.find((candidate) => candidate.id === job.id);
      if (!before || before.status !== after?.status || before.priority !== after?.priority) refreshQueue();
    },
    [refreshQueue, updateJobs],
  );

  /** Loads list and queue again; runs again by itself, with growing pauses, until that works. */
  const load = useCallback(
    async (initial: boolean) => {
      clearTimeout(retryTimerRef.current);
      const generation = ++generationRef.current;
      loadingRef.current = true;
      if (!initial) failuresRef.current += 1;
      try {
        const snapshot = await getSyncSnapshot();
        if (generation !== generationRef.current) return;
        // The updates that already run fit a list without any earlier event: nothing they brought may get lost.
        const keepStream = initial && snapshot.cursor === 0;
        updateJobs((current) =>
          keepStream
            ? replaceJobsFromInitialLoad(current, snapshot.jobs)
            : reconcileJobsFromSnapshot(current, snapshot.jobs),
        );
        setQueueSnapshot(snapshot.queue);
        loadedRef.current = true;
        setLoadFailed(false);
        if (!keepStream) {
          cursorRef.current = snapshot.cursor;
          setStreamTrigger((trigger) => trigger + 1);
        }
      } catch (err) {
        if (generation !== generationRef.current) return;
        console.error('Failed to rehydrate state from sync snapshot:', err);
        setConnectionState('reconnecting');
        clearTimeout(stableTimerRef.current);
        failuresRef.current = Math.max(failuresRef.current, 1);
        if (!loadedRef.current) {
          setLoadFailed(true);
          getJobs()
            .then((loaded) => {
              if (generation === generationRef.current) {
                updateJobs((current) => replaceJobsFromInitialLoad(current, loaded));
              }
            })
            .catch(() => undefined);
        }
        retryTimerRef.current = setTimeout(() => void load(false), retryDelay(failuresRef.current));
      } finally {
        if (generation === generationRef.current) {
          loadingRef.current = false;
          setInitialLoading(false);
        }
      }
    },
    [setQueueSnapshot, updateJobs],
  );

  const handleSyncRequired = useCallback(async () => {
    setConnectionState('reconnecting');
    clearTimeout(stableTimerRef.current);
    closeQuietly(subscriptionRef.current);
    subscriptionRef.current = null;

    clearTimeout(retryTimerRef.current);
    const delay = loadingRef.current ? 0 : retryDelay(failuresRef.current);
    if (delay === 0) {
      await load(false);
    } else {
      retryTimerRef.current = setTimeout(() => void load(false), delay);
    }
  }, [load]);

  useEffect(() => {
    void load(true);
    return () => {
      generationRef.current += 1;
      clearTimeout(retryTimerRef.current);
    };
  }, [load]);

  // The first subscription must not wait for the list: it also tells the update helper that this version works.
  useEffect(() => {
    const subscription = subscribeEvents({
      onEvent: handleEvent,
      onSyncRequired: handleSyncRequired,
      getCursor: () => cursorRef.current,
      onConnected: () => {
        setConnectionState('connected');
        clearTimeout(stableTimerRef.current);
        stableTimerRef.current = setTimeout(() => {
          failuresRef.current = 0;
        }, STABLE_AFTER_MS);
      },
      onError: () => void handleSyncRequired(),
    });
    subscriptionRef.current = subscription;

    return () => {
      clearTimeout(stableTimerRef.current);
      if (subscriptionRef.current === subscription) {
        closeQuietly(subscription);
        subscriptionRef.current = null;
      }
    };
  }, [streamTrigger, handleEvent, handleSyncRequired]);

  return { jobs, jobsRef, updateJobs, initialLoading, loadFailed, connectionState };
}

function retryDelay(failures: number): number {
  return RETRY_DELAYS_MS[Math.min(failures, RETRY_DELAYS_MS.length - 1)];
}

function closeQuietly(subscription: EventSubscription | null) {
  try {
    subscription?.close();
  } catch {
    // It is replaced anyway.
  }
}
