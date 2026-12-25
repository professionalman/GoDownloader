import { useEffect, useState } from 'react';
import { getJobCapabilities } from '../api';
import type { Job, JobCapabilities } from '../types';

const cache = new Map<string, JobCapabilities>();

/** A card renders with every progress event. After a failed request it waits this long before it asks again. */
const FAILURE_HOLD_MS = 30_000;
const failedAt = new Map<string, number>();
const pending = new Map<string, Promise<JobCapabilities>>();

function forget<T>(map: Map<string, T>, jobId: string) {
  for (const key of map.keys()) {
    if (key.startsWith(jobId + ':')) map.delete(key);
  }
}

export function clearJobCapabilitiesCache(jobId?: string) {
  if (jobId) {
    forget(cache, jobId);
    forget(failedAt, jobId);
    forget(pending, jobId);
  } else {
    cache.clear();
    failedAt.clear();
    pending.clear();
  }
}

/** Asks the backend once, however many renders want the answer. */
function request(jobId: string, key: string): Promise<JobCapabilities> {
  const running = pending.get(key);
  if (running) return running;
  const asked = getJobCapabilities(jobId).then(
    (result) => {
      if (pending.get(key) === asked) {
        pending.delete(key);
        failedAt.delete(key);
        cache.set(key, result);
      }
      return result;
    },
    (error: unknown) => {
      if (pending.get(key) === asked) {
        pending.delete(key);
        failedAt.set(key, Date.now());
      }
      throw error;
    },
  );
  pending.set(key, asked);
  return asked;
}

export function invalidateJobCapabilities(jobId?: string) {
  clearJobCapabilitiesCache(jobId);
}

export function useJobCapabilities(job: Job | string | null | undefined): {
  capabilities: JobCapabilities | null;
  loading: boolean;
  refetch: () => void;
} {
  const jobId = typeof job === 'string' ? job : job?.id;
  const jobStatus = typeof job === 'string' ? '' : job?.status ?? '';
  const updatedAt = typeof job === 'string' ? '' : job?.updatedAt ?? '';

  const cacheKey = jobId ? `${jobId}:${jobStatus}` : '';

  const cached = cacheKey ? cache.get(cacheKey) ?? null : null;
  const [capabilities, setCapabilities] = useState<JobCapabilities | null>(cached);
  const [loading, setLoading] = useState(!cached && !!jobId);

  useEffect(() => {
    if (!jobId) {
      setCapabilities(null);
      setLoading(false);
      return;
    }

    const key = `${jobId}:${jobStatus}`;
    const existing = cache.get(key);
    if (existing) {
      setCapabilities(existing);
      setLoading(false);
      return;
    }
    if (Date.now() - (failedAt.get(key) ?? -Infinity) < FAILURE_HOLD_MS) {
      setCapabilities(null);
      setLoading(false);
      return;
    }

    let cancelled = false;
    setLoading(true);

    request(jobId, key)
      .then((result) => {
        if (!cancelled) setCapabilities(result);
      })
      .catch(() => {
        if (!cancelled) setCapabilities(null);
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });

    return () => {
      cancelled = true;
    };
  }, [jobId, jobStatus, updatedAt]);

  const refetch = () => {
    if (jobId) {
      clearJobCapabilitiesCache(jobId);
      setLoading(true);
      request(jobId, `${jobId}:${jobStatus}`)
        .then(setCapabilities)
        .catch(() => setCapabilities(null))
        .finally(() => setLoading(false));
    }
  };

  return { capabilities, loading, refetch };
}
